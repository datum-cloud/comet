// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/providers/reference"
	"go.datum.net/comet/internal/testenv"
	"go.datum.net/comet/pkg/gnmitest"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// otherDigest is a well-formed digest that nothing renders to.
const otherDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// recordingApplier records each epoch it is asked to apply, and applies
// nothing. It holds each one as applying for good, so the reconciler leaves
// them Accepted.
type recordingApplier struct {
	mu    sync.Mutex
	calls map[types.NamespacedName][]int64
}

func newRecordingApplier() *recordingApplier {
	return &recordingApplier{calls: map[types.NamespacedName][]int64{}}
}

func (a *recordingApplier) Apply(_ context.Context, activation *Activation) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	d := activation.Deployment
	if activation.Rendered.Digest != d.Spec.RenderedDigest || journalEpoch(activation.Journal, d.Spec.ActivationEpoch) == nil {
		return errors.New("the activation is not the accepted promotion")
	}
	if activation.Session == nil || activation.Platform == nil || activation.Revision == nil {
		return errors.New("the activation has no session, platform or revision")
	}
	key := types.NamespacedName{Namespace: d.Namespace, Name: d.Name}
	a.calls[key] = append(a.calls[key], d.Spec.ActivationEpoch)

	return nil
}

func (a *recordingApplier) Applying(key types.NamespacedName, epoch int64) bool {
	return slices.Contains(a.epochs(key), epoch)
}

func (a *recordingApplier) epochs(key types.NamespacedName) []int64 {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.calls[key]
}

// activationElement is a ready element managed out of band, whose port eth1
// has an MTU of 1500.
func activationElement(t *testing.T, e *stagingEnv, name string) *stagingFixture {
	t.Helper()

	return e.elementWith(t, name, reference.OSTrain,
		[]string{eth1Config, iface("mgmt0", 0, "ipv4", "127.0.0.1")},
		[]string{instance("default", "DEFAULT_INSTANCE"), instance("mgmt", "L3VRF", "mgmt0.0")})
}

// stage makes the revision the candidate, waits until the agent has staged
// it, and returns its rendered digest.
func (f *stagingFixture) stage(t *testing.T, revision string) string {
	t.Helper()
	f.change(t, candidate(revision))
	var d *cometv1alpha1.ConfigDeployment
	until(t, "revision "+revision+" is staged", func() bool {
		d = f.deployment(t)
		s := d.Status.Staged

		return s != nil && s.Revision == revision && d.Status.ObservedGeneration == d.Generation && stagedCondition(d).Status == metav1.ConditionTrue
	})

	return d.Status.Staged.RenderedDigest
}

// managed creates the deployment on Shadow, stages the revision, moves the
// deployment to Managed and returns the revision's rendered digest.
func (f *stagingFixture) managed(t *testing.T, revision string) string {
	t.Helper()
	f.deploy(t, cometv1alpha1.ConfigSourceShadow, "")
	rendered := f.stage(t, revision)
	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) { s.Source = cometv1alpha1.ConfigSourceManaged })

	return rendered
}

// release creates a Release that names each deployment target.
func (f *stagingFixture) release(t *testing.T, name string, targets ...cometv1alpha1.ReleaseTarget) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	r := &cometv1alpha1.ReleaseAuthorization{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.key.Namespace, Name: name},
		Spec: cometv1alpha1.ReleaseAuthorizationSpec{
			Type: cometv1alpha1.ReleaseTypeRelease, ReleaseID: name, Sequence: 1, Deployments: targets,
		},
	}
	if err := f.Create(t.Context(), r); err != nil {
		t.Fatal(err)
	}

	return r
}

// releaseTarget names the deployment as it is now with the revision.
func (f *stagingFixture) releaseTarget(t *testing.T, revision string) cometv1alpha1.ReleaseTarget {
	t.Helper()
	d := f.deployment(t)

	return cometv1alpha1.ReleaseTarget{
		Deployment: d.Name, DeploymentUID: string(d.UID), Revision: revision, ActivationDependencyDigest: digestOf(revision),
	}
}

// digestOf is the activation dependency digest that newRevision gives the
// revision. Its name holds the first ten digits; the tests look the rest up.
var revisionDigests sync.Map

func digestOf(revision string) string {
	digest, _ := revisionDigests.Load(revision)

	return digest.(string)
}

func (f *stagingFixture) activationRevision(t *testing.T, mtu int) string {
	t.Helper()
	r := newRevision(t, f.element(t), f.env.platform, eth1Intent(mtu))
	if err := f.Create(t.Context(), r); err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	revisionDigests.Store(r.Name, r.Spec.ActivationDependencyDigest)

	return r.Name
}

// promote writes the next epoch as comet-controller does. With a recovery
// target it revokes the prefixes, or 192.0.2.0/24 if none are given.
func (f *stagingFixture) promote(t *testing.T, revision, rendered string, authorization cometv1alpha1.ObjectIdentity, recovery string, revoked ...string) {
	t.Helper()
	if len(revoked) == 0 {
		revoked = []string{"192.0.2.0/24"}
	}
	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) {
		var before []cometv1alpha1.Revocation
		if s.Recovery != nil {
			before = s.Recovery.Revocations
		}
		s.ActivationEpoch++
		s.ActiveRevisionRef = &cometv1alpha1.RolloutObjectReference{Name: revision}
		s.ActivationDependencyDigest, s.RenderedDigest = digestOf(revision), rendered
		s.AuthorizationRef = &authorization
		s.Activation = &cometv1alpha1.ActivationSettings{ApplyTimeoutSeconds: 30}
		s.Recovery = nil
		if recovery != "" {
			s.Recovery = &cometv1alpha1.Recovery{
				TargetRevisionRef: &cometv1alpha1.RolloutObjectReference{Name: recovery}, TargetDependencyDigest: digestOf(recovery),
				RevokedPrefixes: revoked,
				Revocations:     revocations(revoked, before, s.ActivationEpoch),
			}
		}
	})
}

// revocations records the epoch that revoked each prefix, as comet-controller
// does: a prefix revoked before keeps its epoch, and a new one gets epoch.
func revocations(revoked []string, before []cometv1alpha1.Revocation, epoch int64) []cometv1alpha1.Revocation {
	out := make([]cometv1alpha1.Revocation, 0, len(revoked))
	for _, p := range revoked {
		r := cometv1alpha1.Revocation{Prefix: p, Epoch: epoch}
		if i := slices.IndexFunc(before, func(b cometv1alpha1.Revocation) bool { return b.Prefix == p }); i >= 0 {
			r.Epoch = before[i].Epoch
		}
		out = append(out, r)
	}

	return out
}

func identity(r *cometv1alpha1.ReleaseAuthorization) cometv1alpha1.ObjectIdentity {
	return cometv1alpha1.ObjectIdentity{Name: r.Name, UID: string(r.UID)}
}

func acceptedCondition(d *cometv1alpha1.ConfigDeployment) metav1.Condition {
	return ptr.Deref(meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionAccepted), metav1.Condition{})
}

// waitAccepted waits until the Accepted condition of the current generation
// has the reason, and returns the deployment.
func (f *stagingFixture) waitAccepted(t *testing.T, reason string) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	var d *cometv1alpha1.ConfigDeployment
	defer func() {
		if t.Failed() && d != nil {
			t.Logf("deployment status: %+v", d.Status)
		}
	}()
	until(t, "the Accepted condition has reason "+reason, func() bool {
		d = f.deployment(t)
		c := acceptedCondition(d)

		return c.Reason == reason && c.ObservedGeneration == d.Generation
	})

	return d
}

// waitRecoveryConflict waits until RecoveryConflict has the status and its
// message the text.
func (f *stagingFixture) waitRecoveryConflict(t *testing.T, status metav1.ConditionStatus, text string) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	var d *cometv1alpha1.ConfigDeployment
	until(t, "RecoveryConflict is "+string(status), func() bool {
		d = f.deployment(t)
		c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionRecoveryConflict)

		return c != nil && c.Status == status && c.ObservedGeneration == d.Generation && strings.Contains(c.Message, text)
	})

	return d
}

func (f *stagingFixture) journal(t *testing.T) *cometv1alpha1.ActivationJournal {
	t.Helper()
	var j cometv1alpha1.ActivationJournal
	if err := f.Get(t.Context(), f.key, &j); err != nil {
		t.Fatal(err)
	}

	return &j
}

func (f *stagingFixture) waitJournal(t *testing.T) *cometv1alpha1.ActivationJournal {
	t.Helper()
	until(t, "the journal exists", func() bool {
		return f.Get(t.Context(), f.key, &cometv1alpha1.ActivationJournal{}) == nil
	})

	return f.journal(t)
}

// updateJournal changes the journal as #53 would, retrying on a conflict.
func (f *stagingFixture) updateJournal(t *testing.T, change func(*cometv1alpha1.ActivationJournal)) {
	t.Helper()
	f.eventually(t, "the journal is written", func() bool {
		j := f.journal(t)
		change(j)

		return f.Update(t.Context(), j) == nil
	})
}

// commit records the active epoch as Committed in the journal.
func (f *stagingFixture) commit(t *testing.T) {
	t.Helper()
	d := f.deployment(t)
	f.updateJournal(t, func(j *cometv1alpha1.ActivationJournal) {
		entry := journalEpoch(j, d.Spec.ActivationEpoch)
		if entry == nil {
			t.Fatalf("the journal has no epoch %d: %+v", d.Spec.ActivationEpoch, j.Spec)
		}
		entry.Stage = cometv1alpha1.ActivationStageCommitted
		j.Spec.Committed = &cometv1alpha1.JournalCommit{
			DeploymentUID: string(d.UID), Epoch: entry.Epoch, Revision: entry.Revision,
			ActivationDependencyDigest: entry.ActivationDependencyDigest, RenderedDigest: entry.RenderedDigest, CommittedAt: metav1.Now(),
		}
	})
}

// wantRefusedFor checks that the journal holds the refusal of the active
// epoch, with the high-water mark at it.
func wantRefusedFor(t *testing.T, f *stagingFixture, d *cometv1alpha1.ConfigDeployment, reason string) {
	t.Helper()
	j := f.journal(t)
	if r := j.Spec.Refused; r == nil || r.Epoch != d.Spec.ActivationEpoch || r.Reason != reason || j.Spec.HighWater < d.Spec.ActivationEpoch {
		t.Errorf("journal = %+v with refusal %+v, want epoch %d refused as %s at the high-water mark", j.Spec, j.Spec.Refused, d.Spec.ActivationEpoch, reason)
	}
	if c := acceptedCondition(d); c.Status != metav1.ConditionFalse || c.Message != j.Spec.Refused.Detail {
		t.Errorf("Accepted = %+v, want False with the journal's detail", c)
	}
}

// wantNothingAccepted checks that the journal accepted nothing and its
// high-water mark is at highWater.
func wantNothingAccepted(t *testing.T, f *stagingFixture, applier *recordingApplier, highWater int64) {
	t.Helper()
	j := f.journal(t)
	if len(j.Spec.Epochs) != 0 || j.Spec.HighWater != highWater || j.Spec.Refused != nil {
		t.Errorf("journal = %+v, want no epoch, no refusal and high-water mark %d", j.Spec, highWater)
	}
	if calls := applier.epochs(f.key); len(calls) != 0 {
		t.Errorf("the Applier applied epochs %v, want none", calls)
	}
}

// TestActivation runs one agent that accepts epochs against one API server.
// The tests write what comet-controller and #53 would. Each case has its own
// element and target, and no target ever gets a Set.
func TestActivation(t *testing.T) {
	applier := newRecordingApplier()
	env := newAgentsEnv(t, activationConfig{applier: applier})
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *stagingFixture, *recordingApplier)
	}{
		{"accepted", testActivationAccepted},
		{"digest-mismatch", testActivationDigestMismatch},
		{"refused", nil},
		{"out-of-band-rerun", testActivationInBand},
		{"return-to-previous", testActivationReturn},
		{"return-under-unrelated-release", testActivationUnrelatedReturn},
		{"recreated-deployment", testActivationRecreated},
		{"rebind-while-pending", testActivationRebindPending},
	} {
		if tc.run == nil {
			t.Run(tc.name, func(t *testing.T) { testActivationRefusals(t, env, applier) })

			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			f := activationElement(t, env, tc.name)
			t.Cleanup(func() { wantNoSets(t, env, f) })
			tc.run(t, f, applier)
		})
	}
	t.Run("managed-from-epoch", func(t *testing.T) { testActivationManagedFrom(t, env, applier) })
	t.Run("missing-journal", func(t *testing.T) {
		testActivationMissingJournal(t, env.Env, applier, cometv1alpha1.DeploymentReasonJournalMissing)
	})
}

func wantNoSets(t *testing.T, env *stagingEnv, f *stagingFixture) {
	t.Helper()
	env.provider.onCompile(nil)
	if n := len(f.target.SetRequests()); n != 0 {
		t.Errorf("the target received %d Sets, want none", n)
	}
}

func testActivationAccepted(t *testing.T, f *stagingFixture, applier *recordingApplier) {
	revision := f.activationRevision(t, 1500)
	rendered := f.managed(t, revision)
	if j := f.waitJournal(t); j.Spec.DeploymentUID != string(f.deployment(t).UID) || j.Spec.HighWater != 0 || j.Spec.ClusterID == "" ||
		j.Labels[cometv1alpha1.ManagedByLabel] != cometv1alpha1.ManagedByCometAgent {
		t.Errorf("journal = %+v, want one bound to the deployment at high-water mark 0", j)
	}
	release := f.release(t, "accepted", f.releaseTarget(t, revision))
	f.promote(t, revision, rendered, identity(release), "")
	d := f.waitAccepted(t, cometv1alpha1.DeploymentReasonAccepted)
	j := f.journal(t)
	if entry := journalEpoch(j, 1); entry == nil || entry.Stage != cometv1alpha1.ActivationStageAccepted || entry.RenderedDigest != rendered || j.Spec.HighWater != 1 {
		t.Errorf("journal = %+v, want epoch 1 Accepted at the high-water mark", j.Spec)
	}
	if calls := applier.epochs(f.key); len(calls) != 1 || calls[0] != 1 {
		t.Errorf("the Applier applied epochs %v, want [1]", calls)
	}
	if s := d.Status; s.JournalHighWater != 1 || len(s.Epochs) != 1 || s.Epochs[0].Stage != cometv1alpha1.ActivationStageAccepted ||
		s.BoundDeploymentUID != string(d.UID) || s.ClusterID != j.Spec.ClusterID || s.AppliedEpoch != 0 {
		t.Errorf("status = %+v, want the journal's epoch and nothing applied", s)
	}

	// A pause does not stop an epoch already accepted, and nothing is applied
	// twice.
	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) { s.Paused = true })
	f.waitAccepted(t, cometv1alpha1.DeploymentReasonAccepted)
	f.commit(t)
	d = f.deployment(t)
	until(t, "the commit is reported", func() bool {
		d = f.deployment(t)

		return d.Status.AppliedEpoch == 1 && d.Status.AppliedRevision == revision && d.Status.AppliedRenderedDigest == rendered
	})
	if calls := applier.epochs(f.key); len(calls) != 1 {
		t.Errorf("the Applier applied epochs %v, want [1]", calls)
	}

	// A committed epoch stays accepted once its authorization is gone, as
	// after a restart: the journal's entry decides before any live check.
	if err := f.Delete(t.Context(), release); err != nil {
		t.Fatal(err)
	}
	until(t, "the authorization is gone", func() bool {
		return apierrors.IsNotFound(f.Get(t.Context(), client.ObjectKeyFromObject(release), &cometv1alpha1.ReleaseAuthorization{}))
	})
	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) { s.Paused = false })
	d = f.waitAccepted(t, cometv1alpha1.DeploymentReasonAccepted)
	stays(t, "epoch 1 stays accepted without its authorization", func() bool {
		d = f.deployment(t)
		j := f.journal(t)

		return acceptedCondition(d).Status == metav1.ConditionTrue && acceptedCondition(d).ObservedGeneration == d.Generation &&
			j.Spec.Refused == nil && j.Spec.HighWater == 1
	})
}

// stays checks that cond holds for two seconds.
func stays(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !cond() {
			t.Fatalf("%s: it changed", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func testActivationDigestMismatch(t *testing.T, f *stagingFixture, applier *recordingApplier) {
	revision := f.activationRevision(t, 1500)
	f.managed(t, revision)
	f.waitJournal(t)
	f.promote(t, revision, otherDigest, identity(f.release(t, "digest-mismatch", f.releaseTarget(t, revision))), "")
	d := f.waitAccepted(t, cometv1alpha1.DeploymentReasonDigestMismatch)
	wantRefusedFor(t, f, d, cometv1alpha1.DeploymentReasonDigestMismatch)
	if !strings.Contains(acceptedCondition(d).Message, "promotes rendered digest "+otherDigest) {
		t.Errorf("Accepted = %+v, want it to name the promoted digest", acceptedCondition(d))
	}
	if calls := applier.epochs(f.key); len(calls) != 0 {
		t.Errorf("the Applier applied epochs %v, want none", calls)
	}
}

// testActivationRefusals refuses each promotion with its reason. Only the
// final reasons raise the high-water mark.
func testActivationRefusals(t *testing.T, env *stagingEnv, applier *recordingApplier) {
	for _, tc := range []struct {
		name   string
		reason string
		final  bool
		// promote promotes the deployment, which is on Managed with the
		// revision staged.
		promote func(t *testing.T, f *stagingFixture, revision, rendered string)
		// message is a line the Accepted condition's message holds, if set.
		message string
	}{
		{"missing-authorization", cometv1alpha1.DeploymentReasonPromotionRefused, true, func(t *testing.T, f *stagingFixture, revision, rendered string) {
			f.promote(t, revision, rendered, cometv1alpha1.ObjectIdentity{Name: "missing", UID: "uid-missing"}, "")
		}, ""},
		{"another-deployment-uid", cometv1alpha1.DeploymentReasonPromotionRefused, true, func(t *testing.T, f *stagingFixture, revision, rendered string) {
			target := f.releaseTarget(t, revision)
			target.DeploymentUID = "uid-another-deployment"
			f.promote(t, revision, rendered, identity(f.release(t, f.key.Name, target)), "")
		}, ""},
		{"another-revision", cometv1alpha1.DeploymentReasonPromotionRefused, true, func(t *testing.T, f *stagingFixture, revision, rendered string) {
			other := f.activationRevision(t, 9000)
			f.promote(t, revision, rendered, identity(f.release(t, f.key.Name, f.releaseTarget(t, other))), "")
		}, ""},
		{"paused", cometv1alpha1.DeploymentReasonPaused, false, func(t *testing.T, f *stagingFixture, revision, rendered string) {
			// The provider holds the promotion back until the pause lands.
			env.provider.onCompile(func(context.Context, *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
				return nil, errors.New("held")
			})
			f.promote(t, revision, rendered, identity(f.release(t, f.key.Name, f.releaseTarget(t, revision))), "")
			f.waitAccepted(t, cometv1alpha1.DeploymentReasonProviderUnavailable)
			f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) { s.Paused = true })
			env.provider.onCompile(nil)
		}, ""},
		{"spent-epoch-after-restart", cometv1alpha1.DeploymentReasonEpochSpent, false, func(t *testing.T, f *stagingFixture, revision, rendered string) {
			// An adoption, or an agent before a restart, spent epoch 1 and
			// left no record of it.
			f.updateJournal(t, func(j *cometv1alpha1.ActivationJournal) { j.Spec.HighWater = 1 })
			f.promote(t, revision, rendered, identity(f.release(t, f.key.Name, f.releaseTarget(t, revision))), "")
		}, ""},
		{"never-owned", cometv1alpha1.DeploymentReasonRequestRefused, false, func(t *testing.T, f *stagingFixture, revision, rendered string) {
			// The revision was staged as it rendered then. At activation the
			// provider renders a never-owned path into it, which the agent's
			// own render refuses before any digest is compared or Set sent.
			env.provider.onCompile(rendersNeverOwned)
			f.promote(t, revision, rendered, identity(f.release(t, f.key.Name, f.releaseTarget(t, revision))), "")
		}, "- /interfaces/interface[name=mgmt0]: the rendered request touches a never-owned path of the platform\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := activationElement(t, env, "refused-"+tc.name)
			t.Cleanup(func() { wantNoSets(t, env, f) })
			revision := f.activationRevision(t, 1500)
			rendered := f.managed(t, revision)
			highWater := f.waitJournal(t).Spec.HighWater
			tc.promote(t, f, revision, rendered)
			d := f.waitAccepted(t, tc.reason)
			if c := acceptedCondition(d); tc.message != "" && (c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, tc.message)) {
				t.Errorf("Accepted = %+v, want False with a message that holds %q", c, tc.message)
			}
			if tc.final {
				wantRefusedFor(t, f, d, tc.reason)
				if calls := applier.epochs(f.key); len(calls) != 0 {
					t.Errorf("the Applier applied epochs %v, want none", calls)
				}

				return
			}
			if tc.name == "spent-epoch-after-restart" {
				highWater = 1
			}
			wantNothingAccepted(t, f, applier, highWater)
		})
	}
}

// testActivationManagedFrom promotes the deployment, hands the element back
// to its baseline before the epoch is accepted, and moves it to Managed
// again, which sets managedFromEpoch to the active epoch. The epoch is
// refused for good, unless it is spent already: the high-water mark is
// checked first.
func testActivationManagedFrom(t *testing.T, env *stagingEnv, applier *recordingApplier) {
	for _, tc := range []struct {
		name  string
		spent bool
	}{{"refused", false}, {"spent", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := activationElement(t, env, "managed-from-"+tc.name)
			t.Cleanup(func() { wantNoSets(t, env, f) })
			revision := f.activationRevision(t, 1500)
			rendered := f.managed(t, revision)
			f.waitJournal(t)
			if tc.spent {
				f.updateJournal(t, func(j *cometv1alpha1.ActivationJournal) { j.Spec.HighWater = 1 })
			}
			// The provider holds the epoch back until the element is
			// Managed again.
			env.provider.onCompile(func(context.Context, *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
				return nil, errors.New("held")
			})
			f.promote(t, revision, rendered, identity(f.release(t, f.key.Name, f.releaseTarget(t, revision))), "")
			if tc.spent {
				f.waitAccepted(t, cometv1alpha1.DeploymentReasonEpochSpent)
			} else {
				f.waitAccepted(t, cometv1alpha1.DeploymentReasonProviderUnavailable)
			}
			f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) {
				s.Source, s.SourceHandoff = cometv1alpha1.ConfigSourceBaseline, &cometv1alpha1.SourceHandoff{BaselineTag: "baseline-1"}
			})
			if tc.spent {
				// A spent epoch reads as spent whatever the source.
				f.waitAccepted(t, cometv1alpha1.DeploymentReasonEpochSpent)
			} else {
				f.waitAccepted(t, cometv1alpha1.DeploymentReasonNotManaged)
			}
			env.provider.onCompile(nil)
			f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) {
				s.Source, s.SourceHandoff = cometv1alpha1.ConfigSourceShadow, nil
			})
			// comet-controller sets managedFromEpoch in the same write.
			f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) {
				s.Source, s.ManagedFromEpoch = cometv1alpha1.ConfigSourceManaged, s.ActivationEpoch
			})
			if d := f.deployment(t); d.Spec.ManagedFromEpoch != 1 {
				t.Fatalf("managedFromEpoch = %d, want 1", d.Spec.ManagedFromEpoch)
			}
			if tc.spent {
				f.waitAccepted(t, cometv1alpha1.DeploymentReasonEpochSpent)
				wantNothingAccepted(t, f, applier, 1)

				return
			}
			d := f.waitAccepted(t, cometv1alpha1.DeploymentReasonPromotionRefused)
			wantRefusedFor(t, f, d, cometv1alpha1.DeploymentReasonPromotionRefused)
			if !strings.Contains(acceptedCondition(d).Message, "at or below spec.managedFromEpoch 1") {
				t.Errorf("Accepted = %+v, want it to name managedFromEpoch", acceptedCondition(d))
			}
			if calls := applier.epochs(f.key); len(calls) != 0 {
				t.Errorf("the Applier applied epochs %v, want none", calls)
			}
		})
	}
}

// testActivationInBand moves the management address in band without ending
// the session, in a change that also alters the rendered digest. The check
// that ran for the session still reports it out of band, and the agent holds
// the epoch back on the check it repeats, which comes before the digest's.
func testActivationInBand(t *testing.T, f *stagingFixture, applier *recordingApplier) {
	revision := f.activationRevision(t, 1500)
	rendered := f.managed(t, revision)
	f.waitJournal(t)
	f.waitCondition(t, cometv1alpha1.NetworkElementOutOfBandManagement, metav1.ConditionTrue, cometv1alpha1.ReasonManagementOutOfBand)
	// The same change adds port eth2, which the intent does not name, so the
	// revision no longer renders to the staged digest either.
	err := f.target.ChangeOutOfBand(&gpb.SetRequest{Update: []*gpb.Update{{
		Path: gnmitest.MustParsePath(eth1Path + "/subinterfaces"),
		Val: &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: []byte(
			`{"subinterface": [{"index": 0, "ipv4": {"addresses": {"address": [{"ip": "127.0.0.1", "state": {"ip": "127.0.0.1"}}]}}}]}`)}},
	}, {
		Path: gnmitest.MustParsePath("/interfaces/interface[name=eth2]"),
		Val: &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: []byte(
			`{"name": "eth2", "config": {"name": "eth2", "type": "iana-if-type:ethernetCsmacd", "mtu": 1500}}`)}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	until(t, "staging sees the new rendered digest", func() bool {
		s := f.deployment(t).Status.Staged

		return s != nil && s.RenderedDigest != rendered
	})
	f.promote(t, revision, rendered, identity(f.release(t, f.key.Name, f.releaseTarget(t, revision))), "")
	d := f.waitAccepted(t, cometv1alpha1.DeploymentReasonInBandManagement)
	if c := acceptedCondition(d); !strings.Contains(c.Message, `is on interface "eth1"`) {
		t.Errorf("Accepted = %+v, want it to name the in-band interface", c)
	}
	if c := meta.FindStatusCondition(f.element(t).Status.Conditions, cometv1alpha1.NetworkElementOutOfBandManagement); c == nil || c.Status != metav1.ConditionTrue {
		t.Errorf("OutOfBandManagement = %+v, want the session's earlier result, True", c)
	}
	wantNothingAccepted(t, f, applier, 0)
}

// committedTwice commits revision A under release a and revision B under
// release b, which names B and so replaces A. It returns A, its rendered
// digest, and B.
func committedTwice(t *testing.T, f *stagingFixture) (revA, renderedA, revB string, releaseB *cometv1alpha1.ReleaseAuthorization) {
	t.Helper()
	revA, revB = f.activationRevision(t, 1500), f.activationRevision(t, 9000)
	renderedA = f.managed(t, revA)
	f.promote(t, revA, renderedA, identity(f.release(t, f.key.Name+"-a", f.releaseTarget(t, revA))), "")
	f.waitAccepted(t, cometv1alpha1.DeploymentReasonAccepted)
	f.commit(t)
	renderedB := f.stage(t, revB)
	releaseB = f.release(t, f.key.Name+"-b", f.releaseTarget(t, revB))
	f.promote(t, revB, renderedB, identity(releaseB), revA, "198.51.100.0/24")
	f.waitAccepted(t, cometv1alpha1.DeploymentReasonAccepted)
	f.commit(t)

	return revA, renderedA, revB, releaseB
}

func testActivationReturn(t *testing.T, f *stagingFixture, applier *recordingApplier) {
	revA, renderedA, revB, releaseB := committedTwice(t, f)
	// Revoked prefixes stay revoked, so epoch 3 revokes one more.
	f.promote(t, revA, renderedA, identity(releaseB), revB, "198.51.100.0/24", "203.0.113.0/24")
	f.waitAccepted(t, cometv1alpha1.DeploymentReasonAccepted)
	if calls := applier.epochs(f.key); len(calls) != 3 || calls[2] != 3 {
		t.Errorf("the Applier applied epochs %v, want [1 2 3]", calls)
	}
	j := f.journal(t)
	if entry := journalEpoch(j, 3); entry == nil || entry.Revision != revA || *entry.AuthorizationRef != identity(releaseB) ||
		!slices.Equal(entry.RevokedPrefixes, []string{"198.51.100.0/24", "203.0.113.0/24"}) {
		t.Errorf("epoch 3 = %+v, want revision %s under the release that replaced it, revoking 198.51.100.0/24 and 203.0.113.0/24", entry, revA)
	}
	// Each epoch keeps its own promotion's list.
	if entry := journalEpoch(j, 2); entry == nil || !slices.Equal(entry.RevokedPrefixes, []string{"198.51.100.0/24"}) {
		t.Errorf("epoch 2 = %+v, want it revoking 198.51.100.0/24 only", entry)
	}
}

func testActivationUnrelatedReturn(t *testing.T, f *stagingFixture, applier *recordingApplier) {
	revA, renderedA, revB, _ := committedTwice(t, f)
	unrelated := f.release(t, f.key.Name+"-c", f.releaseTarget(t, revB))
	f.promote(t, revA, renderedA, identity(unrelated), revB, "198.51.100.0/24")
	d := f.waitAccepted(t, cometv1alpha1.DeploymentReasonPromotionRefused)
	wantRefusedFor(t, f, d, cometv1alpha1.DeploymentReasonPromotionRefused)
	if calls := applier.epochs(f.key); len(calls) != 2 {
		t.Errorf("the Applier applied epochs %v, want [1 2]", calls)
	}
}

// recreate deletes the deployment, creates it again on Shadow, and returns
// the old UID.
func (f *stagingFixture) recreate(t *testing.T) string {
	t.Helper()
	old := f.deployment(t)
	if err := f.Delete(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	until(t, "the deployment is gone", func() bool {
		return apierrors.IsNotFound(f.Get(t.Context(), f.key, &cometv1alpha1.ConfigDeployment{}))
	})
	f.deploy(t, cometv1alpha1.ConfigSourceShadow, "")

	return string(old.UID)
}

func rebindFrom(uid string) func(*cometv1alpha1.ConfigDeploymentSpec) {
	return func(s *cometv1alpha1.ConfigDeploymentSpec) {
		s.Rebind = &cometv1alpha1.Rebind{FromDeploymentUID: uid, ApprovedBy: "operator", ApprovedAt: metav1.Now()}
	}
}

func testActivationRecreated(t *testing.T, f *stagingFixture, applier *recordingApplier) {
	revision := f.activationRevision(t, 1500)
	rendered := f.managed(t, revision)
	f.promote(t, revision, rendered, identity(f.release(t, f.key.Name+"-a", f.releaseTarget(t, revision))), "")
	f.waitAccepted(t, cometv1alpha1.DeploymentReasonAccepted)
	f.commit(t)
	committed := f.journal(t).Spec.Committed

	old := f.recreate(t)
	d := f.waitRecoveryConflict(t, metav1.ConditionTrue, "is bound to deployment UID "+old)
	if c := acceptedCondition(d); c.Reason != cometv1alpha1.DeploymentReasonRecoveryConflict || d.Status.BoundDeploymentUID != old ||
		d.Status.AppliedEpoch != 0 || d.Status.AppliedRevision != "" {
		t.Errorf("status = %+v, want RecoveryConflict and nothing applied", d.Status)
	}
	if j := f.journal(t); j.Spec.DeploymentUID != old || j.Spec.HighWater != 1 {
		t.Errorf("journal = %+v, want it still bound to %s", j.Spec, old)
	}

	f.change(t, rebindFrom(old))
	d = f.waitRecoveryConflict(t, metav1.ConditionFalse, "")
	j := f.journal(t)
	if j.Spec.DeploymentUID != string(d.UID) || j.Spec.HighWater != 0 || len(j.Spec.Epochs) != 0 || j.Spec.Committed == nil || *j.Spec.Committed != *committed {
		t.Errorf("journal = %+v, want it bound to %s with only the commit carried over", j.Spec, d.UID)
	}

	// Epoch 1 of the new deployment is accepted. The commit carried over has
	// the same epoch number, and is still not this deployment's.
	rendered = f.stage(t, revision)
	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) { s.Source = cometv1alpha1.ConfigSourceManaged })
	f.promote(t, revision, rendered, identity(f.release(t, f.key.Name+"-b", f.releaseTarget(t, revision))), "")
	d = f.waitAccepted(t, cometv1alpha1.DeploymentReasonAccepted)
	if s := d.Status; s.AppliedEpoch != 0 || s.AppliedRevision != "" || s.AppliedDigest != "" || s.AppliedRenderedDigest != "" ||
		s.JournalHighWater != 1 || s.BoundDeploymentUID != string(d.UID) {
		t.Errorf("status = %+v, want epoch 1 accepted and nothing applied under this deployment", s)
	}
	if calls := applier.epochs(f.key); len(calls) != 2 {
		t.Errorf("the Applier applied epochs %v, want [1 1]", calls)
	}
}

func testActivationRebindPending(t *testing.T, f *stagingFixture, _ *recordingApplier) {
	revision := f.activationRevision(t, 1500)
	rendered := f.managed(t, revision)
	f.promote(t, revision, rendered, identity(f.release(t, f.key.Name, f.releaseTarget(t, revision))), "")
	f.waitAccepted(t, cometv1alpha1.DeploymentReasonAccepted)
	before := f.journal(t)

	old := f.recreate(t)
	f.change(t, rebindFrom(old))
	f.waitRecoveryConflict(t, metav1.ConditionTrue, "whose epoch 1 is pending (Accepted)")
	if j := f.journal(t); j.ResourceVersion != before.ResourceVersion {
		t.Errorf("journal = %+v, want it unchanged while an epoch is pending", j.Spec)
	}
}

// testActivationMissingJournal promotes a deployment to epoch 3 while its
// element is at another site, then moves the element to the agent's site.
// The agent must not create a journal for it.
func testActivationMissingJournal(t *testing.T, env *testenv.Env, applier *recordingApplier, reason string) {
	f := &stagingFixture{fixture: newFixture(t, env, nil, "missing-journal")}
	f.createElement(t, "site-b", testSerial, &cometv1alpha1.ResolvedReach{})
	f.deploy(t, cometv1alpha1.ConfigSourceShadow, "")
	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) { s.Source = cometv1alpha1.ConfigSourceManaged })
	revision := f.key.Name + "-" + otherDigest[:10]
	revisionDigests.Store(revision, otherDigest)
	for range 3 {
		f.promote(t, revision, otherDigest, cometv1alpha1.ObjectIdentity{Name: "release", UID: "uid-release"}, "")
	}
	f.eventually(t, "the element moves to the agent's site", func() bool {
		e := f.element(t)
		e.Spec.Site = testSite

		return f.Update(t.Context(), e) == nil
	})
	d := f.waitAccepted(t, reason)
	if d.Spec.ActivationEpoch != 3 {
		t.Fatalf("deployment at epoch %d, want 3", d.Spec.ActivationEpoch)
	}
	if err := f.Get(t.Context(), f.key, &cometv1alpha1.ActivationJournal{}); !apierrors.IsNotFound(err) {
		t.Errorf("get the journal: %v, want none created", err)
	}
	if calls := applier.epochs(f.key); len(calls) != 0 {
		t.Errorf("the Applier applied epochs %v, want none", calls)
	}
}

// TestActivationNotSupported runs an agent without an Applier, as
// comet-agent is until it can apply. It accepts nothing, and binds a journal
// only for a deployment that was never promoted.
func TestActivationNotSupported(t *testing.T) {
	env := newAgentsEnv(t, activationConfig{})
	t.Run("epoch-zero", func(t *testing.T) {
		f := activationElement(t, env, "not-supported")
		t.Cleanup(func() { wantNoSets(t, env, f) })
		f.deploy(t, cometv1alpha1.ConfigSourceShadow, "")
		d := f.waitAccepted(t, cometv1alpha1.DeploymentReasonActivationNotSupported)
		j := f.waitJournal(t)
		if j.Spec.DeploymentUID != string(d.UID) || j.Spec.ClusterID == "" || j.Spec.HighWater != 0 || len(j.Spec.Epochs) != 0 {
			t.Errorf("journal = %+v, want one bound to deployment %s at high-water mark 0", j.Spec, d.UID)
		}
		until(t, "the binding is reported", func() bool {
			d = f.deployment(t)

			return d.Status.BoundDeploymentUID == string(d.UID) && d.Status.ClusterID == j.Spec.ClusterID
		})
	})
	t.Run("promoted", func(t *testing.T) {
		testActivationMissingJournal(t, env.Env, newRecordingApplier(), cometv1alpha1.DeploymentReasonActivationNotSupported)
	})
}

// TestActivationChangedBetweenPasses refuses an epoch for good on the first
// pass, and changes the element before the second. The agent records no
// refusal and reports what the element says now.
func TestActivationChangedBetweenPasses(t *testing.T) {
	applier := newRecordingApplier()
	var (
		once    sync.Once
		reached = make(chan struct{})
		proceed = make(chan struct{})
	)
	between := func(types.NamespacedName) {
		once.Do(func() {
			close(reached)
			select {
			case <-proceed:
			case <-time.After(waitTimeout):
			}
		})
	}
	env := newAgentsEnv(t, activationConfig{applier: applier, between: between})
	f := activationElement(t, env, "between")
	t.Cleanup(func() { wantNoSets(t, env, f) })
	revision := f.activationRevision(t, 1500)
	f.managed(t, revision)
	f.waitJournal(t)
	// The promoted rendered digest is not the revision's, so the first pass
	// refuses the epoch as DigestMismatch.
	f.promote(t, revision, otherDigest, identity(f.release(t, "between", f.releaseTarget(t, revision))), "")
	select {
	case <-reached:
	case <-time.After(waitTimeout):
		t.Fatal("the agent did not reach the second pass")
	}
	f.updateStatus(t, func(s *cometv1alpha1.NetworkElementStatus) {
		s.Resolved.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: "missing"}
	})
	close(proceed)
	f.waitAccepted(t, cometv1alpha1.DeploymentReasonPlatformNotSupported)
	wantNothingAccepted(t, f, applier, 0)
}

// TestActivationRace runs two agents on one element. Both check the same
// epoch and reach the Accepted write together; the journal takes one write.
func TestActivationRace(t *testing.T) {
	applier := newRecordingApplier()
	var (
		mu      sync.Mutex
		arrived int
		both    = make(chan struct{})
	)
	accepting := func(types.NamespacedName) {
		mu.Lock()
		if arrived++; arrived == 2 {
			close(both)
		}
		mu.Unlock()
		select {
		case <-both:
		case <-time.After(waitTimeout):
		}
	}
	config := activationConfig{applier: applier, accepting: accepting}
	env := newAgentsEnv(t, config, config)
	f := activationElement(t, env, "race")
	t.Cleanup(func() { wantNoSets(t, env, f) })
	revision := f.activationRevision(t, 1500)
	rendered := f.managed(t, revision)
	f.waitJournal(t)
	f.promote(t, revision, rendered, identity(f.release(t, "race", f.releaseTarget(t, revision))), "")

	select {
	case <-both:
	case <-time.After(waitTimeout):
		t.Fatal("the two agents did not both reach the Accepted write")
	}
	f.waitAccepted(t, cometv1alpha1.DeploymentReasonAccepted)
	// The agent that lost reads the journal again and applies nothing.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if calls := applier.epochs(f.key); len(calls) != 1 {
			t.Fatalf("the Applier applied epochs %v, want [1]", calls)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if j := f.journal(t); len(j.Spec.Epochs) != 1 || j.Spec.Epochs[0].Stage != cometv1alpha1.ActivationStageAccepted {
		t.Errorf("journal = %+v, want epoch 1 Accepted once", j.Spec)
	}
}

// TestAcceptedBeforeApply holds the agent that wins the Accepted write
// between the write and Apply, while the other agent reconciles the epoch.
// The epoch is the winner's, which is live, so the other agent leaves it
// Accepted. Each agent has an Applier of its own, as two processes would.
func TestAcceptedBeforeApply(t *testing.T) {
	appliers := []*recordingApplier{newRecordingApplier(), newRecordingApplier()}
	var (
		mu      sync.Mutex
		arrived int
		both    = make(chan struct{})
		held    = make(chan struct{})
		release = make(chan struct{})
	)
	// Both agents read the journal before either writes it.
	accepting := func(types.NamespacedName) {
		mu.Lock()
		if arrived++; arrived == 2 {
			close(both)
		}
		mu.Unlock()
		select {
		case <-both:
		case <-time.After(waitTimeout):
		}
	}
	accepted := func(types.NamespacedName) {
		close(held)
		<-release
	}
	env := newAgentsEnv(t,
		activationConfig{applier: appliers[0], accepting: accepting, accepted: accepted},
		activationConfig{applier: appliers[1], accepting: accepting, accepted: accepted})
	f := activationElement(t, env, "window")
	t.Cleanup(func() { wantNoSets(t, env, f) })
	revision := f.activationRevision(t, 1500)
	rendered := f.managed(t, revision)
	f.waitJournal(t)
	f.promote(t, revision, rendered, identity(f.release(t, "window", f.releaseTarget(t, revision))), "")

	select {
	case <-held:
	case <-time.After(waitTimeout):
		t.Fatal("no agent wrote Accepted")
	}
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	// The winner is held before it reports, so a report of the epoch comes
	// from the other agent's reconcile, after the Accepted write.
	until(t, "the other agent reconciles the Accepted epoch", func() bool {
		if e := journalEpoch(f.journal(t), 1); e != nil && e.Stage != cometv1alpha1.ActivationStageAccepted {
			return true
		}
		d := f.deployment(t)
		c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionProgrammed)

		return c != nil && c.Reason == cometv1alpha1.DeploymentReasonApplying && c.ObservedGeneration == d.Generation
	})
	if e := journalEpoch(f.journal(t), 1); e == nil || e.Stage != cometv1alpha1.ActivationStageAccepted {
		t.Fatalf("epoch 1 = %+v while its agent is between the Accepted write and Apply, want Accepted", e)
	}
	close(release)
	released = true
	until(t, "the winner applies the epoch", func() bool {
		return len(appliers[0].epochs(f.key))+len(appliers[1].epochs(f.key)) == 1
	})
	f.waitAccepted(t, cometv1alpha1.DeploymentReasonAccepted)
	if e := journalEpoch(f.journal(t), 1); e == nil || e.Stage != cometv1alpha1.ActivationStageAccepted {
		t.Errorf("epoch 1 = %+v after Apply, want Accepted", e)
	}
	if n := len(appliers[0].epochs(f.key)) + len(appliers[1].epochs(f.key)); n != 1 {
		t.Errorf("the Appliers applied epoch 1 %d times, want once", n)
	}
}

// TestAcceptedByAnotherAgent writes Accepted for the agent's epoch after the
// agent first read the journal, as another agent would during a change of
// leader. The agent leaves the epoch Accepted until acceptedDeadline passes
// on its clock, and then records it as ApplyFailed.
func TestAcceptedByAnotherAgent(t *testing.T) {
	clk := clocktesting.NewFakeClock(time.Now())
	applier := newRecordingApplier()
	var once sync.Once
	reading, write := make(chan struct{}), make(chan struct{})
	// The agent holds its first Accepted write until the other one is in.
	accepting := func(types.NamespacedName) {
		once.Do(func() {
			close(reading)
			<-write
		})
	}
	env := newAgentsEnv(t, activationConfig{applier: applier, accepting: accepting, clock: clk})
	f := activationElement(t, env, "foreign")
	t.Cleanup(func() { wantNoSets(t, env, f) })
	revision := f.activationRevision(t, 1500)
	rendered := f.managed(t, revision)
	f.waitJournal(t)
	f.promote(t, revision, rendered, identity(f.release(t, "foreign", f.releaseTarget(t, revision))), "")

	select {
	case <-reading:
	case <-time.After(waitTimeout):
		t.Fatal("the agent did not reach the Accepted write")
	}
	d := f.deployment(t)
	err := f.Update(t.Context(), accepted(f.journal(t), d, rendered, metav1.NewTime(clk.Now())))
	close(write)
	if err != nil {
		t.Fatal(err)
	}

	// The agent's own write fails, and it reconciles the other agent's epoch.
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonApplying)
	entry := journalEpoch(f.journal(t), 1)
	if entry == nil || entry.Stage != cometv1alpha1.ActivationStageAccepted {
		t.Fatalf("epoch 1 = %+v before its deadline, want Accepted", entry)
	}
	if calls := applier.epochs(f.key); len(calls) != 0 {
		t.Fatalf("the agent applied epochs %v, want none: the other agent accepted the epoch", calls)
	}

	clk.SetTime(acceptedDeadline(entry, d, string(d.UID)))
	// The requeue at the deadline waits on the workqueue's own clock, so a
	// change to the journal queues the deployment instead.
	j := f.journal(t)
	patch := client.MergeFrom(j.DeepCopy())
	j.Annotations = map[string]string{"test": "deadline"}
	if err := f.Patch(t.Context(), j, patch); err != nil {
		t.Fatal(err)
	}
	until(t, "epoch 1 is ApplyFailed", func() bool {
		e := journalEpoch(f.journal(t), 1)

		return e != nil && e.Stage == cometv1alpha1.ActivationStageApplyFailed
	})
	if e := journalEpoch(f.journal(t), 1); !strings.Contains(e.Detail, "the agent stopped after it accepted epoch 1") {
		t.Errorf("detail = %q, want the agent that stopped", e.Detail)
	}
	if calls := applier.epochs(f.key); len(calls) != 0 {
		t.Errorf("the agent applied epochs %v, want none", calls)
	}
}

// readingApplier is a recordingApplier that reads the deployment of each
// activation on a goroutine of its own until it is stopped, as the agent's
// apply worker reads it while the reconciler goes on.
type readingApplier struct {
	*recordingApplier
	once    sync.Once
	stopped chan struct{}
	readers sync.WaitGroup
	handed  []*cometv1alpha1.ConfigDeployment
}

func newReadingApplier() *readingApplier {
	return &readingApplier{recordingApplier: newRecordingApplier(), stopped: make(chan struct{})}
}

func (a *readingApplier) Apply(ctx context.Context, activation *Activation) error {
	if err := a.recordingApplier.Apply(ctx, activation); err != nil {
		return err
	}
	d := activation.Deployment
	a.mu.Lock()
	a.handed = append(a.handed, d)
	a.mu.Unlock()
	a.readers.Go(func() {
		for {
			// The copy reads every field.
			_ = d.DeepCopy()
			select {
			case <-a.stopped:
				return
			case <-time.After(time.Millisecond):
			}
		}
	})

	return nil
}

// stop ends the readers and returns the deployments Apply was handed.
func (a *readingApplier) stop() []*cometv1alpha1.ConfigDeployment {
	a.once.Do(func() { close(a.stopped) })
	a.readers.Wait()
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.handed
}

// TestApplierOwnsDeployment accepts an epoch with an Applier that reads the
// deployment it was handed while the agent reports the acceptance. The agent
// writes that report into its own deployment, never into the Applier's: under
// the race detector a shared one fails the test.
func TestApplierOwnsDeployment(t *testing.T) {
	applier := newReadingApplier()
	t.Cleanup(func() { applier.stop() })
	env := newAgentsEnv(t, activationConfig{applier: applier})
	f := activationElement(t, env, "handed")
	t.Cleanup(func() { wantNoSets(t, env, f) })
	revision := f.activationRevision(t, 1500)
	rendered := f.managed(t, revision)
	f.waitJournal(t)
	f.promote(t, revision, rendered, identity(f.release(t, "handed", f.releaseTarget(t, revision))), "")
	// The report of the acceptance is in, so the agent has written it.
	f.waitAccepted(t, cometv1alpha1.DeploymentReasonAccepted)

	handed := applier.stop()
	if len(handed) != 1 {
		t.Fatalf("the Applier was handed %d deployments, want 1", len(handed))
	}
	// The deployment is as it was when the epoch was accepted, before the
	// report.
	if c := acceptedCondition(handed[0]); c.Reason == cometv1alpha1.DeploymentReasonAccepted && c.ObservedGeneration == handed[0].Generation {
		t.Errorf("the Applier's deployment holds the report of its own acceptance, %+v: the agent wrote to it after Apply", c)
	}
}
