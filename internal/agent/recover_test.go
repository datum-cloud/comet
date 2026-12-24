// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/prototext"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/providers/reference"
	"go.datum.net/comet/internal/render"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// eth2Unused is an entry of /interfaces for a port at the reference
// provider's unused-port config.
const eth2Unused = `{"name": "eth2", "config": {"name": "eth2", "type": "iana-if-type:ethernetCsmacd", "enabled": false}}`

// descriptionPath is a leaf of the owned config that no revision here sets.
const descriptionPath = "/interfaces/interface[name=eth1]/config/description"

// recoverElement is activationElement with a port eth2 that no intent names.
func recoverElement(t *testing.T, e *applyEnv, name string) *stagingFixture {
	t.Helper()

	return e.elementWith(t, name, reference.OSTrain,
		[]string{eth1Config, eth2Unused, iface("mgmt0", 0, "ipv4", "127.0.0.1")},
		[]string{instance("default", "DEFAULT_INSTANCE"), instance("mgmt", "L3VRF", "mgmt0.0")})
}

func interfaceIntent(name string, kind cometv1alpha1.InterfaceType, mtu int) cometv1alpha1.RevisionResource {
	spec := fmt.Sprintf(`{"networkElementRef":{"name":"leaf1"},"name":%q,"type":%q}`, name, kind)
	if mtu != 0 {
		spec = fmt.Sprintf(`{"networkElementRef":{"name":"leaf1"},"name":%q,"type":%q,"mtu":%d}`, name, kind, mtu)
	}

	return cometv1alpha1.RevisionResource{
		APIVersion: cometv1alpha1.GroupVersion.String(), Kind: "Interface", Name: name,
		Spec: runtime.RawExtension{Raw: []byte(spec)},
	}
}

// recoveryTo names the revision as recovery target, and revokes the prefixes.
func recoveryTo(revision string, revoked ...string) *cometv1alpha1.Recovery {
	r := &cometv1alpha1.Recovery{}
	if revision != "" {
		r.TargetRevisionRef = &cometv1alpha1.RolloutObjectReference{Name: revision}
		r.TargetDependencyDigest = digestOf(revision)
	}
	for _, p := range revoked {
		r.RevokedPrefixes = append(r.RevokedPrefixes, p)
		r.Revocations = append(r.Revocations, cometv1alpha1.Revocation{Prefix: p})
	}

	return r
}

// commitFirst moves the deployment to Managed on a revision with eth1 at an
// MTU of 1500, which the element runs, commits it at epoch 1 and returns it
// and its rendered digest.
func commitFirst(t *testing.T, env *applyEnv, f *stagingFixture) (string, string) {
	t.Helper()
	revA, renderedA := managedWith(t, f, 1500)
	epoch := f.releaseWith(t, f.key.Name+"-1", revA, renderedA, healthSettings)
	env.waitWindow(t, f, epoch)
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	// Adoption starts from what status reports.
	until(t, "status reports the commit", func() bool { return f.deployment(t).Status.AppliedEpoch == epoch })

	return revA, renderedA
}

// promoteNext stages the revision and promotes it at the next epoch under a
// release of its own, with the recovery, waits for its window and returns
// the epoch and the release.
func promoteNext(t *testing.T, env *applyEnv, f *stagingFixture, revision string, recovery *cometv1alpha1.Recovery) (int64, *cometv1alpha1.ReleaseAuthorization) {
	t.Helper()
	epoch, release := promoteOnly(t, f, revision, recovery)
	env.waitWindow(t, f, epoch)

	return epoch, release
}

// promoteOnly is promoteNext without the wait for a window, for an epoch
// whose Set fails.
func promoteOnly(t *testing.T, f *stagingFixture, revision string, recovery *cometv1alpha1.Recovery) (int64, *cometv1alpha1.ReleaseAuthorization) {
	t.Helper()
	rendered := f.stage(t, revision)
	epoch := f.deployment(t).Spec.ActivationEpoch + 1
	release := f.release(t, fmt.Sprintf("%s-%d", f.key.Name, epoch), f.releaseTarget(t, revision))
	f.promoteWith(t, revision, rendered, identity(release), healthSettings, recovery)

	return epoch, release
}

// failHealth changes the owned config by hand, which fails the window.
func failHealth(t *testing.T, f *stagingFixture) {
	t.Helper()
	f.setLeaf(t, descriptionPath, "changed by hand")
}

// waitDegraded waits until the deployment is Degraded with the reason, for
// its generation.
func (f *stagingFixture) waitDegraded(t *testing.T, reason string) *cometv1alpha1.ConfigDeployment {
	t.Helper()

	return f.waitDeployment(t, cometv1alpha1.DeploymentConditionDegraded, metav1.ConditionTrue, reason)
}

// wantNotDegraded waits until the deployment has no Degraded condition, and
// checks for a while that it gets none.
func (f *stagingFixture) wantNotDegraded(t *testing.T) {
	t.Helper()
	notDegraded := func() bool {
		return meta.FindStatusCondition(f.deployment(t).Status.Conditions, cometv1alpha1.DeploymentConditionDegraded) == nil
	}
	until(t, "the deployment is not Degraded", notDegraded)
	stays(t, "the deployment is not Degraded", notDegraded)
}

// wantDigestOf checks that the Set at index i is the rendered request with
// the digest.
func wantDigestOf(t *testing.T, f *stagingFixture, i int, rendered string) {
	t.Helper()
	sets := f.target.SetRequests()
	if i >= len(sets) {
		t.Fatalf("the target received %d Sets, want one at %d", len(sets), i)
	}
	if got, err := render.RequestDigest(sets[i]); err != nil || got != rendered {
		t.Errorf("Set %d has digest %s (%v), want %s: the recovery target", i, got, err, rendered)
	}
}

// deleteJournal deletes the element's journal.
func (f *stagingFixture) deleteJournal(t *testing.T) {
	t.Helper()
	if err := f.Delete(t.Context(), f.journal(t)); err != nil {
		t.Fatal(err)
	}
}

// waitAdopted waits until the journal is adopted with its high-water mark at
// the active epoch, and the active epoch reads as spent.
func (f *stagingFixture) waitAdopted(t *testing.T) *cometv1alpha1.ActivationJournal {
	t.Helper()
	f.waitAccepted(t, cometv1alpha1.DeploymentReasonEpochSpent)
	j, epoch := f.journal(t), f.deployment(t).Spec.ActivationEpoch
	if epoch == 0 || j.Spec.HighWater != epoch || len(j.Spec.Epochs) != 0 || j.Spec.Refused != nil {
		t.Errorf("journal = %+v, want no epoch and high-water mark %d, the active epoch", j.Spec, epoch)
	}

	return j
}

// replaceElement deletes the element and creates another under its name, at
// the same address and serial, and returns the old UID and the new one.
func (f *stagingFixture) replaceElement(t *testing.T) (old, replacement string) {
	t.Helper()
	e := f.element(t)
	if err := f.Delete(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	until(t, "the element is gone", func() bool {
		return apierrors.IsNotFound(f.Get(t.Context(), f.key, &cometv1alpha1.NetworkElement{}))
	})
	f.createElement(t, e.Spec.Site, e.Spec.Serial, e.Status.Resolved, metav1.Condition{
		Type: cometv1alpha1.NetworkElementReady, Status: metav1.ConditionTrue, Reason: cometv1alpha1.ReasonResolved, ObservedGeneration: 1,
	})
	f.updateStatus(t, func(s *cometv1alpha1.NetworkElementStatus) { s.ObservedGeneration = 1 })

	return string(e.UID), string(f.element(t).UID)
}

// TestRecover fails epochs and loses journals with an agent that recovers,
// against one API server and fake targets on one fake clock.
func TestRecover(t *testing.T) {
	env := newRecoverEnv(t, false)
	env.start(t)
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *applyEnv, *stagingFixture)
	}{
		{"restores-the-target", testRecoverRestores},
		{"recovery-set-refused", testRecoverRefused},
		{"recovery-set-slow", testRecoverSlowSet},
		{"recovery-set-never-applied", testRecoverSetNeverApplied},
		{"target-originates-a-revoked-prefix", testRecoverRevokedTarget},
		{"return-without-a-target", testRecoverReturnWithoutTarget},
		{"adopts-a-matching-element", testAdoptMatching},
		{"adopts-a-differing-element", testAdoptDiffering},
		{"reloaded-baseline", testReloadedBaseline},
		{"commit-at-managed-from-epoch", testAdoptManagedFrom},
		{"effective-source", testEffectiveSource},
		{"compares-again-after-recovery", testCompareAfterRecovery},
		{"target-gone-after-it-was-sent", testTargetGoneAfterSent},
		{"revoked-since-the-epoch", testRevokedSinceEpoch},
		{"baseline-error-does-not-block", testBaselineErrorDoesNotBlock},
		{"degraded-flips", testDegradedFlips},
		{"ready-after-recovery", testReadyAfterRecovery},
		{"element-replaced-before-recovery", testRecoverReplacedElement},
		{"element-replaced-before-adoption", testAdoptReplacedElement},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, env, recoverElement(t, env, tc.name))
		})
	}
	for _, fault := range setFaults {
		t.Run(fault.name+"-recovered", func(t *testing.T) {
			testRecoverFailedSet(t, env, recoverElement(t, env, fault.name+"-recovered"), fault)
		})
		t.Run(fault.name+"-unverified", func(t *testing.T) {
			testRecoverFailedSetUnverified(t, env, recoverElement(t, env, fault.name+"-unverified"), fault)
		})
	}
}

// setFault makes the Set of an epoch fail after it reached the element.
type setFault struct {
	name string
	// detail is the failure that the epoch's ApplyFailed detail names.
	detail string
	// applied is set when the element holds the epoch after the failure.
	applied bool
	// arm runs before the promotion, and sent once the Set is sent.
	arm  func(f *stagingFixture)
	sent func(t *testing.T, env *applyEnv, f *stagingFixture)
}

var setFaults = []setFault{
	{
		name: "set-refused", detail: "was refused by the element",
		arm:  func(f *stagingFixture) { f.target.RefuseLastOperation() },
		sent: func(*testing.T, *applyEnv, *stagingFixture) {},
	},
	{
		name: "set-times-out", detail: "got no answer within the apply timeout of 30s",
		arm: func(f *stagingFixture) { f.target.HoldNextSet() },
		sent: func(t *testing.T, env *applyEnv, f *stagingFixture) {
			until(t, "the Set of epoch 2 arrives", func() bool { return len(f.target.SetRequests()) == 2 })
			env.clock.Step(30 * time.Second)
		},
	},
	{
		name: "set-loses-its-connection", detail: "lost its connection before the element answered", applied: true,
		arm:  func(f *stagingFixture) { f.target.DropAfterSet() },
		sent: func(*testing.T, *applyEnv, *stagingFixture) {},
	},
}

// failSet commits epoch 1 with eth1 at an MTU of 1500, then promotes epoch 2,
// with eth1 at 9000 and epoch 1's revision as its recovery target, and fails
// its Set with the fault. Recovery waits until the returned function runs, so
// the test sees the epoch ApplyFailed first. It returns epoch 1's revision
// and rendered digest, and epoch 2.
func failSet(t *testing.T, env *applyEnv, f *stagingFixture, fault setFault) (revA, renderedA string, epoch int64, release func()) {
	t.Helper()
	release = env.holdRecovery(f)
	t.Cleanup(release)
	revA, renderedA = commitFirst(t, env, f)
	revB := f.applyRevision(t, 9000, bgpIntent()...)
	fault.arm(f)
	epoch, _ = promoteOnly(t, f, revB, recoveryTo(revA))
	fault.sent(t, env, f)
	entry := f.waitStage(t, epoch, cometv1alpha1.ActivationStageApplyFailed)
	if !strings.Contains(entry.Detail, fault.detail) || entry.NotSent {
		t.Fatalf("epoch %d = %+v, want it sent and failed as %q", epoch, entry, fault.detail)
	}
	if held := strings.Contains(string(f.target.TreeJSON()), `"mtu":9000`); held != fault.applied {
		t.Fatalf("the element holds epoch %d: %t, want %t", epoch, held, fault.applied)
	}

	return revA, renderedA, epoch, release
}

// testRecoverFailedSet recovers an epoch whose Set failed. A read decides:
// an element that does not hold the epoch is on the recovery target already
// and is sent nothing more; one that does is sent the target, and a second
// read finds it there.
func testRecoverFailedSet(t *testing.T, env *applyEnv, f *stagingFixture, fault setFault) {
	revA, renderedA, epoch, release := failSet(t, env, f, fault)
	release()

	f.waitStage(t, epoch, cometv1alpha1.ActivationStageRecovered)
	d := f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonRecovered)
	if d.Status.AppliedRevision != revA || d.Status.AppliedEpoch != 1 {
		t.Errorf("applied revision %q at epoch %d, want %s, the recovery target, at 1", d.Status.AppliedRevision, d.Status.AppliedEpoch, revA)
	}
	if strings.Contains(string(f.target.TreeJSON()), `"mtu":9000`) {
		t.Errorf("the element still holds epoch %d", epoch)
	}
	if !fault.applied {
		// Epochs 1 and 2 only.
		wantSets(t, f, 2)

		return
	}
	// Epochs 1 and 2, and the recovery target.
	wantSets(t, f, 3)
	wantDigestOf(t, f, 2, renderedA)
}

// testRecoverFailedSetUnverified recovers an epoch whose Set failed, on an
// element changed by hand while recovery waited, and refuses the recovery's
// Set: the element differs from the target after it.
func testRecoverFailedSetUnverified(t *testing.T, env *applyEnv, f *stagingFixture, fault setFault) {
	revA, _, epoch, release := failSet(t, env, f, fault)
	failHealth(t, f)
	f.target.RefuseLastOperation()
	release()

	entry := f.waitStage(t, epoch, cometv1alpha1.ActivationStageDegraded)
	if want := "the agent sent ConfigRevision " + revA + ", the recovery target of epoch 2, and element " + f.key.Name + " still differs from it"; !strings.Contains(entry.Detail, want) {
		t.Errorf("detail = %q, want %q", entry.Detail, want)
	}
	d := f.waitDegraded(t, cometv1alpha1.DeploymentReasonRecoveryUnverified)
	if c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionProgrammed); c == nil || c.Reason != cometv1alpha1.DeploymentReasonRecoveryUnverified {
		t.Errorf("Programmed = %+v, want reason RecoveryUnverified", c)
	}
	// Epochs 1 and 2, and the refused recovery target.
	wantSets(t, f, 3)
}

// testRecoverRestores fails a revision that configures the unused port eth2
// and adds the loopback lo0. Recovery renders the target for the interfaces
// the element has then, so eth2 goes back to the unused-port config and lo0
// is deleted.
func testRecoverRestores(t *testing.T, env *applyEnv, f *stagingFixture) {
	revA, renderedA := commitFirst(t, env, f)
	revB := f.applyRevision(t, 1500, append(bgpIntent(),
		interfaceIntent("eth2", cometv1alpha1.InterfaceTypeEthernet, 9000), interfaceIntent("lo0", cometv1alpha1.InterfaceTypeLoopback, 0))...)
	epoch, _ := promoteNext(t, env, f, revB, recoveryTo(revA))
	if tree := string(f.target.TreeJSON()); !strings.Contains(tree, `"lo0"`) || !strings.Contains(tree, `"mtu":9000`) {
		t.Fatalf("the element does not hold epoch %d: %s", epoch, tree)
	}
	failHealth(t, f)

	entry := f.waitStage(t, epoch, cometv1alpha1.ActivationStageRecovered)
	if !strings.Contains(entry.Detail, "the owned config of element restores-the-target changed") {
		t.Errorf("detail = %q, want why the epoch failed", entry.Detail)
	}
	d := f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonRecovered)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonRecovered)
	if d.Status.AppliedRevision != revA || d.Status.AppliedEpoch != 1 {
		t.Errorf("applied revision %q at epoch %d, want %s, the recovery target, at 1", d.Status.AppliedRevision, d.Status.AppliedEpoch, revA)
	}
	tree := string(f.target.TreeJSON())
	if strings.Contains(tree, `"lo0"`) || strings.Contains(tree, `"mtu":9000`) || strings.Contains(tree, "changed by hand") {
		t.Errorf("the element still holds epoch %d or the change by hand: %s", epoch, tree)
	}
	// Three Sets: epoch 1, epoch 2 and the recovery target, rendered for the
	// interfaces eth2 and lo0 had then.
	wantSets(t, f, 3)
	if got, _ := render.RequestDigest(f.target.SetRequests()[2]); got == renderedA {
		t.Error("the recovery Set has the digest of the revision rendered before lo0 existed, want a delete of lo0 in it")
	}
	// The element now matches the recovery target, as staging finds.
	f.change(t, candidate(revA))
	if s := f.waitStaged(t, cometv1alpha1.ChangeClassNoChange, "").Status.Staged; s.RenderedDigest != renderedA {
		t.Errorf("revision %s stages with digest %s, want %s", revA, s.RenderedDigest, renderedA)
	}
	f.wantNotDegraded(t)
}

func testRecoverRefused(t *testing.T, env *applyEnv, f *stagingFixture) {
	revA, _ := commitFirst(t, env, f)
	revB := f.applyRevision(t, 9000, bgpIntent()...)
	epoch, _ := promoteNext(t, env, f, revB, recoveryTo(revA))
	// The next Set is the recovery's.
	f.target.RefuseLastOperation()
	failHealth(t, f)

	entry := f.waitStage(t, epoch, cometv1alpha1.ActivationStageDegraded)
	if !strings.Contains(entry.Detail, "still differs from it") {
		t.Errorf("detail = %q, want the element that still differs", entry.Detail)
	}
	if want := "The Set of the target " + setRefused; !strings.Contains(entry.Detail, want) {
		t.Errorf("detail = %q, want it to say %q", entry.Detail, want)
	}
	d := f.waitDegraded(t, cometv1alpha1.DeploymentReasonRecoveryUnverified)
	if c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionProgrammed); c == nil || c.Reason != cometv1alpha1.DeploymentReasonRecoveryUnverified {
		t.Errorf("Programmed = %+v, want reason RecoveryUnverified", c)
	}
	stays(t, "the epoch is never Recovered", func() bool {
		e := journalEpoch(f.journal(t), epoch)

		return e != nil && e.Stage == cometv1alpha1.ActivationStageDegraded
	})
	wantSets(t, f, 3)
}

// testRecoverRevokedTarget fails an epoch whose recovery target originates a
// prefix the promotion revokes. The reference provider renders no BGPNetwork,
// so that target was never staged: eligibility reads its intent, before any
// render.
// slowRecoverySet fails epoch 2 by hand, then holds the recovery's Set until
// the apply timeout ends, so the Set gets no answer and the element still
// differs from the target. It returns once the Set has timed out.
func slowRecoverySet(t *testing.T, env *applyEnv, f *stagingFixture) (epoch int64, recoverySet *gpb.SetRequest) {
	t.Helper()
	release := env.holdRecovery(f)
	defer release()
	revA, _ := commitFirst(t, env, f)
	revB := f.applyRevision(t, 9000, bgpIntent()...)
	epoch, _ = promoteNext(t, env, f, revB, recoveryTo(revA))
	failHealth(t, f)
	f.target.HoldNextSet()
	release()
	until(t, "the recovery's Set arrives", func() bool { return len(f.target.SetRequests()) == 3 })
	recoverySet = f.target.SetRequests()[2]
	env.clock.Step(30 * time.Second)

	return epoch, recoverySet
}

// testRecoverSlowSet recovers an epoch whose recovery Set timed out while
// the element went on applying it: the worker reads again and records
// Recovered, not Degraded.
func testRecoverSlowSet(t *testing.T, env *applyEnv, f *stagingFixture) {
	backedOff := make(chan struct{}, 1)
	env.mu.Lock()
	env.onBackingOff[f.key] = func() {
		select {
		case backedOff <- struct{}{}:
		default:
		}
	}
	env.mu.Unlock()
	defer func() {
		env.mu.Lock()
		delete(env.onBackingOff, f.key)
		env.mu.Unlock()
	}()
	epoch, recoverySet := slowRecoverySet(t, env, f)
	// The worker read the element, found it unchanged and waits to read again.
	select {
	case <-backedOff:
	case <-time.After(waitTimeout):
		t.Fatal("the worker did not wait to read again after the Set timed out")
	}
	// The element finishes applying the Set after the worker gave up on it.
	if err := f.target.ChangeOutOfBand(recoverySet); err != nil {
		t.Fatal(err)
	}
	until(t, "the epoch is Recovered", func() bool {
		env.clock.Step(time.Second)
		e := journalEpoch(f.journal(t), epoch)

		return e != nil && e.Stage == cometv1alpha1.ActivationStageRecovered
	})
	wantSets(t, f, 3)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonRecovered)
}

// testRecoverSetNeverApplied is the same, for an element that never applies
// the Set: the worker reads again for one apply timeout, then records
// Degraded, and sends nothing more.
func testRecoverSetNeverApplied(t *testing.T, env *applyEnv, f *stagingFixture) {
	epoch, _ := slowRecoverySet(t, env, f)
	// Still within the window: not settled yet.
	time.Sleep(50 * time.Millisecond)
	if e := journalEpoch(f.journal(t), epoch); e.Stage == cometv1alpha1.ActivationStageDegraded || e.Stage == cometv1alpha1.ActivationStageRecovered {
		t.Fatalf("epoch %d is %s right after the Set timed out, want a read again first", epoch, e.Stage)
	}
	until(t, "the epoch is Degraded", func() bool {
		env.clock.Step(5 * time.Second)
		e := journalEpoch(f.journal(t), epoch)

		return e != nil && e.Stage == cometv1alpha1.ActivationStageDegraded
	})
	entry := journalEpoch(f.journal(t), epoch)
	if !strings.Contains(entry.Detail, "still differs from it") || strings.Contains(entry.Detail, setRefused) {
		t.Errorf("detail = %q, want the element that still differs, and no refusal", entry.Detail)
	}
	f.waitDegraded(t, cometv1alpha1.DeploymentReasonRecoveryUnverified)
	wantSets(t, f, 3)
}

func testRecoverRevokedTarget(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitFirst(t, env, f)
	revA := f.applyRevision(t, 1500, append(bgpIntent(), bgpNetwork("198.51.100.0/24"))...)
	revC := f.applyRevision(t, 9000, bgpIntent()...)
	epoch, _ := promoteNext(t, env, f, revC, recoveryTo(revA, "198.51.100.0/24"))
	failHealth(t, f)

	entry := f.waitStage(t, epoch, cometv1alpha1.ActivationStageDegraded)
	if !strings.Contains(entry.Detail, "originates 198.51.100.0/24, which is revoked") {
		t.Errorf("detail = %q, want the revoked prefix", entry.Detail)
	}
	if entry.NotSent {
		t.Errorf("epoch %d is journaled as not sent, want sent: its Set reached the element", epoch)
	}
	f.waitDegraded(t, cometv1alpha1.DeploymentReasonNoEligibleRecovery)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonNoEligibleRecovery)
	// Epochs 1 and 2 only: recovery sent nothing.
	wantSets(t, f, 2)
}

// testRecoverReturnWithoutTarget fails a failure domain's return, which the
// rollout manager promotes with revoked prefixes and no recovery target.
func testRecoverReturnWithoutTarget(t *testing.T, env *applyEnv, f *stagingFixture) {
	revA, renderedA := commitFirst(t, env, f)
	revB := f.applyRevision(t, 9000, bgpIntent()...)
	epochB, releaseB := promoteNext(t, env, f, revB, recoveryTo(revA))
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, epochB, cometv1alpha1.ActivationStageCommitted)

	f.promoteWith(t, revA, renderedA, identity(releaseB), healthSettings, recoveryTo("", "203.0.113.0/24"))
	env.waitWindow(t, f, epochB+1)
	failHealth(t, f)
	entry := f.waitStage(t, epochB+1, cometv1alpha1.ActivationStageDegraded)
	if !strings.Contains(entry.Detail, "names no recovery target") {
		t.Errorf("detail = %q, want no recovery target", entry.Detail)
	}
	f.waitDegraded(t, cometv1alpha1.DeploymentReasonNoEligibleRecovery)
	wantSets(t, f, 3)
}

// testAdoptMatching loses the journal of an element that runs its committed
// revision. While the provider does not answer the deployment waits as
// JournalMissing; then the element is adopted, the spent epoch is never run
// again, and the next epoch is accepted.
func testAdoptMatching(t *testing.T, env *applyEnv, f *stagingFixture) {
	revA, renderedA := commitFirst(t, env, f)
	up := env.providerDown(t)
	f.deleteJournal(t)
	f.waitAccepted(t, cometv1alpha1.DeploymentReasonJournalMissing)
	if err := f.Get(t.Context(), f.key, &cometv1alpha1.ActivationJournal{}); !apierrors.IsNotFound(err) {
		t.Fatalf("get the journal: %v, want none before the comparison", err)
	}
	up()

	j := f.waitAdopted(t)
	d := f.deployment(t)
	if c := j.Spec.Committed; c == nil || c.DeploymentUID != string(d.UID) || c.Epoch != 1 || c.Revision != revA || c.RenderedDigest != renderedA {
		t.Errorf("committed = %+v, want epoch 1 of %s", c, revA)
	}
	if d.Status.AppliedEpoch != 1 || d.Status.AppliedRevision != revA {
		t.Errorf("applied epoch %d, revision %q, want epoch 1 of %s", d.Status.AppliedEpoch, d.Status.AppliedRevision, revA)
	}
	f.wantNotDegraded(t)
	wantSets(t, f, 1)

	// The spent epoch moves on with the next promotion.
	epoch := f.releaseWith(t, f.key.Name+"-2", revA, renderedA, healthSettings)
	env.waitWindow(t, f, epoch)
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	wantSets(t, f, 2)
}

func testAdoptDiffering(t *testing.T, env *applyEnv, f *stagingFixture) {
	revA, renderedA := commitFirst(t, env, f)
	f.changeOutOfBand(t, "/interfaces/interface[name=eth1]/config/mtu", "9000")
	f.deleteJournal(t)

	d := f.waitDegraded(t, cometv1alpha1.DeploymentReasonCommittedMismatch)
	if c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionDegraded); !strings.Contains(c.Message, "differs from ConfigRevision "+revA) {
		t.Errorf("Degraded message = %q, want the committed revision", c.Message)
	}
	j := f.waitAdopted(t)
	if c := j.Spec.Committed; c == nil || c.Epoch != 1 || c.Revision != revA {
		t.Errorf("committed = %+v, want epoch 1 of %s kept for the release that reactivates it", c, revA)
	}
	wantSets(t, f, 1)

	// A release that reactivates the committed revision clears it.
	epoch := f.releaseWith(t, f.key.Name+"-2", revA, renderedA, healthSettings)
	env.waitWindow(t, f, epoch)
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	f.wantNotDegraded(t)
}

// testReloadedBaseline resets the owned config while the element has no
// session: its identity is refused until the change is made. The next
// session finds the element off its committed revision.
func testReloadedBaseline(t *testing.T, env *applyEnv, f *stagingFixture) {
	revA, _ := commitFirst(t, env, f)
	f.wantNotDegraded(t)
	f.target.ReportSerial("another-serial")
	f.target.DropConnections()
	f.waitCondition(t, cometv1alpha1.NetworkElementIdentityVerified, metav1.ConditionFalse, cometv1alpha1.ReasonSerialMismatch)
	f.changeOutOfBand(t, "/interfaces/interface[name=eth1]/config/mtu", "9000")
	f.target.ReportSerial("")

	d := f.waitDegraded(t, cometv1alpha1.DeploymentReasonCommittedMismatch)
	if c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionDegraded); !strings.Contains(c.Message, revA) {
		t.Errorf("Degraded message = %q, want the committed revision", c.Message)
	}
	wantSets(t, f, 1)
}

// testAdoptManagedFrom loses the journal after the deployment went back to
// Managed: its only commit is at managedFromEpoch, which the agent ignores.
func testAdoptManagedFrom(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitFirst(t, env, f)
	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) {
		s.Source, s.SourceHandoff = cometv1alpha1.ConfigSourceBaseline, &cometv1alpha1.SourceHandoff{BaselineTag: "baseline-1"}
	})
	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) {
		s.Source, s.SourceHandoff = cometv1alpha1.ConfigSourceShadow, nil
	})
	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) {
		s.Source, s.ManagedFromEpoch = cometv1alpha1.ConfigSourceManaged, s.ActivationEpoch
	})
	until(t, "status still reports the commit at epoch 1", func() bool { return f.deployment(t).Status.AppliedEpoch == 1 })
	f.deleteJournal(t)

	if j := f.waitAdopted(t); j.Spec.Committed != nil {
		t.Errorf("committed = %+v, want none: the commit is at managedFromEpoch", j.Spec.Committed)
	}
	f.wantNotDegraded(t)
	wantSets(t, f, 1)
}

// testEffectiveSource fails an epoch, moves the deployment off Managed while
// recovery waits, and checks that the effective source stays Managed until
// the epoch has its outcome.
func testEffectiveSource(t *testing.T, env *applyEnv, f *stagingFixture) {
	revA, _ := commitFirst(t, env, f)
	until(t, "the effective source is Managed", func() bool {
		return f.deployment(t).Status.EffectiveSource == cometv1alpha1.ConfigSourceManaged
	})
	release := env.holdRecovery(f)
	defer release()
	revB := f.applyRevision(t, 9000, bgpIntent()...)
	epoch, _ := promoteNext(t, env, f, revB, recoveryTo(revA))
	failHealth(t, f)
	f.waitHealthCheckFailed(t, epoch, "changed")

	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) {
		s.Source, s.SourceHandoff = cometv1alpha1.ConfigSourceBaseline, &cometv1alpha1.SourceHandoff{BaselineTag: "baseline-1"}
	})
	f.waitAccepted(t, cometv1alpha1.DeploymentReasonAccepted)
	stays(t, "the effective source stays Managed while the epoch is pending", func() bool {
		return f.deployment(t).Status.EffectiveSource == cometv1alpha1.ConfigSourceManaged
	})

	release()
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageRecovered)
	until(t, "the effective source is Baseline", func() bool {
		return f.deployment(t).Status.EffectiveSource == cometv1alpha1.ConfigSourceBaseline
	})
	wantSets(t, f, 3)
}

// newSession ends the element's session after the change, so the next one
// compares the element with its committed revision.
func newSession(t *testing.T, f *stagingFixture, path, value string) {
	t.Helper()
	f.changeOutOfBand(t, path, value)
	f.target.DropConnections()
}

// testCompareAfterRecovery finds the element off its committed revision, then
// fails an epoch whose recovery puts it back on it, on the same session. The
// mismatch found before is gone.
func testCompareAfterRecovery(t *testing.T, env *applyEnv, f *stagingFixture) {
	revA, _ := commitFirst(t, env, f)
	newSession(t, f, mtuPath, "9000")
	f.waitDegraded(t, cometv1alpha1.DeploymentReasonCommittedMismatch)

	revB := f.applyRevision(t, 9100, bgpIntent()...)
	epoch, _ := promoteNext(t, env, f, revB, recoveryTo(revA))
	failHealth(t, f)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageRecovered)
	if strings.Contains(string(f.target.TreeJSON()), `"mtu":9000`) {
		t.Fatal("recovery left the change by hand")
	}
	f.wantNotDegraded(t)
}

// testTargetGoneAfterSent deletes the recovery target while its Set is in
// flight. The read decides, no second Set goes out, and the outcome says
// why the target would no longer be sent.
func testTargetGoneAfterSent(t *testing.T, env *applyEnv, f *stagingFixture) {
	revA, _ := commitFirst(t, env, f)
	revB := f.applyRevision(t, 9000, bgpIntent()...)
	epoch, _ := promoteNext(t, env, f, revB, recoveryTo(revA))
	release := f.target.HoldNextSet()
	defer release()
	failHealth(t, f)
	until(t, "the recovery Set arrives", func() bool { return len(f.target.SetRequests()) == 3 })
	target := &cometv1alpha1.ConfigRevision{}
	target.Namespace, target.Name = f.key.Namespace, revA
	if err := f.Delete(t.Context(), target); err != nil {
		t.Fatal(err)
	}
	release()

	entry := f.waitStage(t, epoch, cometv1alpha1.ActivationStageRecovered)
	if !strings.Contains(entry.Detail, "Since it was sent") || !strings.Contains(entry.Detail, "changed") {
		t.Errorf("detail = %q, want why the epoch failed and why the target would not be sent now", entry.Detail)
	}
	wantSets(t, f, 3)
}

// testRevokedSinceEpoch fails an epoch that revoked nothing, then promotes
// the next epoch with a revoked prefix before recovery starts. Only the
// journal holds the failed epoch now, and the prefix its target originates is
// revoked by the deployment's current spec.
func testRevokedSinceEpoch(t *testing.T, env *applyEnv, f *stagingFixture) {
	revA, renderedA := commitFirst(t, env, f)
	revT := f.applyRevision(t, 1500, append(bgpIntent(), bgpNetwork("198.51.100.0/24"))...)
	release := env.holdRecovery(f)
	defer release()
	revB := f.applyRevision(t, 9000, bgpIntent()...)
	epoch, releaseB := promoteNext(t, env, f, revB, recoveryTo(revT))
	failHealth(t, f)
	f.waitHealthCheckFailed(t, epoch, "changed")
	if e := journalEpoch(f.journal(t), epoch); e == nil || len(e.RevokedPrefixes) != 0 {
		t.Fatalf("epoch %d = %+v, want one that revoked nothing", epoch, e)
	}
	f.promoteWith(t, revA, renderedA, identity(releaseB), healthSettings, recoveryTo("", "198.51.100.0/24"))

	release()
	entry := f.waitStage(t, epoch, cometv1alpha1.ActivationStageDegraded)
	if !strings.Contains(entry.Detail, "originates 198.51.100.0/24, which is revoked") {
		t.Errorf("detail = %q, want the prefix the current spec revokes", entry.Detail)
	}
	// Epochs 1 and 2 only, before epoch 3.
	if sets := f.target.SetRequests(); len(sets) > 2 {
		if got, _ := render.RequestDigest(sets[2]); got != renderedA {
			t.Errorf("Set 3 has digest %s, want epoch 3's %s: recovery sent nothing", got, renderedA)
		}
	}
}

// testBaselineErrorDoesNotBlock fails every comparison with the committed
// revision. The next epoch is accepted and commits anyway.
func testBaselineErrorDoesNotBlock(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitFirst(t, env, f)
	env.provider.onCompile(func(_ context.Context, req *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
		if strings.Contains(prototext.Format(req), "1500") {
			return nil, status.Error(codes.Unavailable, "the provider is down")
		}

		return nil, nil
	})
	defer env.provider.onCompile(nil)
	f.target.DropConnections()

	revB := f.applyRevision(t, 9000, bgpIntent()...)
	rendered := f.stage(t, revB)
	epoch := f.releaseWith(t, f.key.Name+"-2", revB, rendered, healthSettings)
	env.waitWindow(t, f, epoch)
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
}

// testDegradedFlips finds the element off, on and off its committed revision
// again, on sessions that follow each other quickly, and checks what the API
// server holds at the end, each way.
func testDegradedFlips(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitFirst(t, env, f)
	for _, mtu := range []string{"9000", "1500", "9000"} {
		newSession(t, f, mtuPath, mtu)
	}
	f.waitDegraded(t, cometv1alpha1.DeploymentReasonCommittedMismatch)
	stays(t, "the deployment stays Degraded", func() bool {
		c := meta.FindStatusCondition(f.deployment(t).Status.Conditions, cometv1alpha1.DeploymentConditionDegraded)

		return c != nil && c.Reason == cometv1alpha1.DeploymentReasonCommittedMismatch
	})
	for _, mtu := range []string{"1500", "9000", "1500"} {
		newSession(t, f, mtuPath, mtu)
	}
	f.wantNotDegraded(t)

	// A patch of the agent's that reaches the cache only after a reconcile
	// that read the deployment without it, and so wrote nothing, leaves a
	// value on the API server that nothing else queues the deployment for.
	// The agent's watch of its own status puts it right.
	until(t, "the late patch is written", func() bool {
		// The agent's own writes can win the lock: read again and retry.
		d := f.deployment(t)
		meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{
			Type: cometv1alpha1.DeploymentConditionDegraded, Status: metav1.ConditionTrue, ObservedGeneration: d.Generation,
			Reason: cometv1alpha1.DeploymentReasonCommittedMismatch, Message: "a patch that arrived late",
		})
		d.Status.EffectiveSource = cometv1alpha1.ConfigSourceBaseline

		return f.Status().Update(t.Context(), d) == nil
	})
	f.wantNotDegraded(t)
	until(t, "the effective source is Managed again", func() bool {
		return f.deployment(t).Status.EffectiveSource == cometv1alpha1.ConfigSourceManaged
	})
}

// testReadyAfterRecovery checks which result Ready reports. For a committed
// active epoch it is the watch of its health after the commit. For a
// recovered one it is the epoch's stage, whatever that watch last said.
func testReadyAfterRecovery(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitWithPeers(t, env, f, committedPeer)
	revA := f.deployment(t).Status.AppliedRevision
	env.clock.Step(time.Hour)
	f.setLeaf(t, peerState(committedPeer), "ACTIVE")
	env.waitHeldUnhealthy(t, f, "required peer "+committedPeer+" is not Established")
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)

	revB := f.applyRevision(t, 9000, bgpIntent()...)
	epoch, _ := promoteNext(t, env, f, revB, recoveryTo(revA))
	failHealth(t, f)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageRecovered)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonRecovered)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonRecovered)
	// The neighbor is still down, and Ready keeps the recovered stage.
	stays(t, "Ready reports the recovered epoch", func() bool {
		c := meta.FindStatusCondition(f.deployment(t).Status.Conditions, cometv1alpha1.DeploymentConditionReady)

		return c != nil && c.Reason == cometv1alpha1.DeploymentReasonRecovered
	})
}

// testRecoverReplacedElement replaces the element while recovery waits. The
// session reaches the new element under the old name, and recovery sends it
// nothing.
func testRecoverReplacedElement(t *testing.T, env *applyEnv, f *stagingFixture) {
	revA, _ := commitFirst(t, env, f)
	release := env.holdRecovery(f)
	defer release()
	revB := f.applyRevision(t, 9000, bgpIntent()...)
	epoch, _ := promoteNext(t, env, f, revB, recoveryTo(revA))
	failHealth(t, f)
	f.waitHealthCheckFailed(t, epoch, "changed")
	old, replacement := f.replaceElement(t)

	release()
	entry := f.waitStage(t, epoch, cometv1alpha1.ActivationStageDegraded)
	if !strings.Contains(entry.Detail, "was replaced") || !strings.Contains(entry.Detail, old) || !strings.Contains(entry.Detail, replacement) {
		t.Errorf("detail = %q, want the replaced element and both UIDs", entry.Detail)
	}
	f.waitDegraded(t, cometv1alpha1.DeploymentReasonNoEligibleRecovery)
	// Epochs 1 and 2 only: nothing reached the new element.
	wantSets(t, f, 2)
	stays(t, "nothing is sent to the new element", func() bool { return len(f.target.SetRequests()) == 2 })
}

// testAdoptReplacedElement loses the journal of a replaced element. The
// deployment's status describes the old one, so the agent writes no journal.
func testAdoptReplacedElement(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitFirst(t, env, f)
	old, replacement := f.replaceElement(t)
	f.deleteJournal(t)

	d := f.waitAccepted(t, cometv1alpha1.DeploymentReasonJournalMissing)
	if c := acceptedCondition(d); !strings.Contains(c.Message, old) || !strings.Contains(c.Message, replacement) {
		t.Errorf("Accepted message = %q, want both UIDs", c.Message)
	}
	stays(t, "no journal is written for the new element", func() bool {
		return apierrors.IsNotFound(f.Get(t.Context(), f.key, &cometv1alpha1.ActivationJournal{}))
	})
	wantSets(t, f, 1)
}

// TestRecoverCommitConfirmed recovers epochs sent with the commit-confirmed
// extension.
func TestRecoverCommitConfirmed(t *testing.T) {
	env := newRecoverEnv(t, true)
	env.start(t)
	// sentThenFailed commits epoch 1, which has no recovery target and so no
	// extension, sends epoch 2 with it and fails epoch 2's health.
	sentThenFailed := func(t *testing.T, name string) (*stagingFixture, int64) {
		t.Helper()
		f := recoverElement(t, env, name)
		revA, _ := commitFirst(t, env, f)
		revB := f.applyRevision(t, 9000, bgpIntent()...)
		epoch, _ := promoteNext(t, env, f, revB, recoveryTo(revA))
		if !f.target.CommitPending() {
			t.Fatal("the target holds no pending commit")
		}
		failHealth(t, f)

		return f, epoch
	}
	wantCancelOnly := func(t *testing.T, f *stagingFixture, epoch int64) {
		t.Helper()
		f.waitStage(t, epoch, cometv1alpha1.ActivationStageRecovered)
		f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonRecovered)
		sets := f.target.SetRequests()
		if len(sets) != 3 {
			t.Fatalf("the target received %d Sets, want 3: epochs 1 and 2 and the cancel", len(sets))
		}
		cancel := sets[2]
		ext := cancel.GetExtension()
		if len(ext) != 1 || ext[0].GetCommit().GetCancel() == nil || len(cancel.GetReplace())+len(cancel.GetDelete())+len(cancel.GetUpdate()) != 0 {
			t.Fatalf("Set 3 = %v, want a cancel and nothing else", cancel)
		}
		if want := fmt.Sprintf("comet-%s-%d", f.deployment(t).UID, epoch); ext[0].GetCommit().GetId() != want {
			t.Errorf("cancel of commit %q, want %q", ext[0].GetCommit().GetId(), want)
		}
		if f.target.CommitPending() {
			t.Error("the commit is still pending")
		}
		if strings.Contains(string(f.target.TreeJSON()), `"mtu":9000`) {
			t.Error("the element still holds epoch 2")
		}
	}

	t.Run("rebind-waits-for-recovery", func(t *testing.T) {
		f := recoverElement(t, env, "rebind-waits")
		release := env.holdRecovery(f)
		defer release()
		revA, _ := commitFirst(t, env, f)
		revB := f.applyRevision(t, 9000, bgpIntent()...)
		epoch, _ := promoteNext(t, env, f, revB, recoveryTo(revA))
		failHealth(t, f)
		f.waitHealthCheckFailed(t, epoch, "changed")
		old := f.recreate(t)
		f.change(t, rebindFrom(old))
		stays(t, "the journal stays bound to the old deployment while its epoch is pending", func() bool {
			return f.journal(t).Spec.DeploymentUID == old
		})

		release()
		select {
		case got := <-env.recoveredOf(f.key):
			if got != epoch {
				t.Errorf("recovered epoch %d, want %d", got, epoch)
			}
		case <-time.After(waitTimeout):
			t.Fatalf("epoch %d of the old deployment was never recovered", epoch)
		}
		f.waitRecoveryConflict(t, metav1.ConditionFalse, "")
		if uid := f.journal(t).Spec.DeploymentUID; uid == old {
			t.Errorf("the journal is still bound to %s, want the new deployment", old)
		}
		sets := f.target.SetRequests()
		if len(sets) != 3 {
			t.Fatalf("the target received %d Sets, want 3: epochs 1 and 2 and the cancel", len(sets))
		}
		if want, got := fmt.Sprintf("comet-%s-%d", old, epoch), sets[2].GetExtension()[0].GetCommit().GetId(); got != want {
			t.Errorf("cancel of commit %q, want %q: the old deployment's", got, want)
		}
	})
	t.Run("cancels-the-pending-commit", func(t *testing.T) {
		f, epoch := sentThenFailed(t, "cancels")
		wantCancelOnly(t, f, epoch)
	})
	// An epoch whose Set failed is recovered the same way: its commit, if the
	// element holds one, is cancelled before anything else is sent, and a
	// read then finds the element on the target. The agent cannot tell
	// whether a failed Set left a commit pending, so it sends the cancel
	// after a refused or timed-out Set too, and the element answers that it
	// holds no such commit.
	for _, fault := range setFaults {
		t.Run(fault.name, func(t *testing.T) {
			f := recoverElement(t, env, fault.name)
			_, _, epoch, release := failSet(t, env, f, fault)
			if pending := f.target.CommitPending(); pending != fault.applied {
				t.Fatalf("the element holds a pending commit: %t, want %t", pending, fault.applied)
			}
			release()
			wantCancelOnly(t, f, epoch)
		})
	}
	t.Run("after-the-element-rolled-back", func(t *testing.T) {
		f := recoverElement(t, env, "rolled-back")
		release := env.holdRecovery(f)
		defer release()
		revA, _ := commitFirst(t, env, f)
		revB := f.applyRevision(t, 9000, bgpIntent()...)
		epoch, _ := promoteNext(t, env, f, revB, recoveryTo(revA))
		failHealth(t, f)
		f.waitHealthCheckFailed(t, epoch, "changed")
		// The rollback duration of 90s ends before recovery starts.
		env.clock.Step(90 * time.Second)
		until(t, "the element rolls epoch 2 back", func() bool { return !f.target.CommitPending() })

		release()
		// The cancel is refused, since nothing is pending, and the read finds
		// the element on the target.
		wantCancelOnly(t, f, epoch)
	})
	t.Run("cancel-fails-until-the-deadline", func(t *testing.T) {
		f := recoverElement(t, env, "cancel-fails")
		release := env.holdRecovery(f)
		defer release()
		revA, _ := commitFirst(t, env, f)
		revB := f.applyRevision(t, 9000, bgpIntent()...)
		epoch, _ := promoteNext(t, env, f, revB, recoveryTo(revA))
		failHealth(t, f)
		f.waitHealthCheckFailed(t, epoch, "changed")
		f.target.FailSets(codes.Internal)
		defer f.target.FailSets(codes.OK)
		onlyCancels := func() bool {
			for _, s := range f.target.SetRequests()[2:] {
				if s.GetExtension()[0].GetCommit().GetCancel() == nil || len(s.GetReplace())+len(s.GetDelete())+len(s.GetUpdate()) != 0 {
					return false
				}
			}

			return true
		}
		// armedAfter is the most Sets the target had received when the worker
		// last armed its backoff timer.
		var mu sync.Mutex
		armedAfter := 0
		env.mu.Lock()
		env.onBackingOff[f.key] = func() {
			n := len(f.target.SetRequests())
			mu.Lock()
			armedAfter = max(armedAfter, n)
			mu.Unlock()
		}
		env.mu.Unlock()
		defer func() {
			env.mu.Lock()
			delete(env.onBackingOff, f.key)
			env.mu.Unlock()
		}()

		release()
		// The cancel fails, so the commit may still be pending: recovery sends
		// the cancel again with backoff, and nothing else, until the element's
		// rollback deadline 90s after the commit. The clock is stepped only once
		// the worker has armed the backoff timer that follows each cancel: a step
		// before it would leave the timer armed at the new time, unfired.
		backedOff := func(want int) {
			t.Helper()
			until(t, fmt.Sprintf("cancel %d is sent", want-2), func() bool { return len(f.target.SetRequests()) >= want })
			until(t, fmt.Sprintf("the worker backs off after cancel %d", want-2), func() bool {
				mu.Lock()
				defer mu.Unlock()

				return armedAfter >= want
			})
		}
		for want := 3; want <= 5; want++ {
			backedOff(want)
			env.clock.Step(5 * time.Second)
		}
		backedOff(6)
		if !onlyCancels() {
			t.Fatalf("Sets = %v, want cancels only after epoch 2", f.target.SetRequests()[2:])
		}
		if e := journalEpoch(f.journal(t), epoch); e.Stage == cometv1alpha1.ActivationStageRecovered {
			t.Fatal("the epoch is Recovered while its commit may be pending")
		}
		// The deadline passes, and the element rolls epoch 2 back on its own.
		env.clock.Step(90 * time.Second)
		f.waitStage(t, epoch, cometv1alpha1.ActivationStageRecovered)
		if f.target.CommitPending() || strings.Contains(string(f.target.TreeJSON()), `"mtu":9000`) {
			t.Error("the element still holds epoch 2")
		}
		if !onlyCancels() {
			t.Errorf("Sets = %v, want cancels only after epoch 2: the read found the element on the target", f.target.SetRequests()[2:])
		}
	})
}

// TestRecoverRestart stops the agent in the middle of an epoch. The agent
// that replaces it finishes the recovery and never applies the epoch again.
func TestRecoverRestart(t *testing.T) {
	env := newRecoverEnv(t, false)
	t.Run("stopped-after-accepted", func(t *testing.T) {
		stop := env.start(t)
		f := recoverElement(t, env, "after-accepted")
		revA, _ := commitFirst(t, env, f)
		revB := f.applyRevision(t, 9000, bgpIntent()...)
		renderedB := f.stage(t, revB)
		f.target.HoldNextSet()
		release := f.release(t, f.key.Name+"-2", f.releaseTarget(t, revB))
		f.promoteWith(t, revB, renderedB, identity(release), healthSettings, recoveryTo(revA))
		until(t, "the Set arrives", func() bool { return len(f.target.SetRequests()) == 2 })
		stop()
		f.wantStageWithDetail(t, 2, cometv1alpha1.ActivationStageAccepted)

		env.start(t)
		entry := f.waitStage(t, 2, cometv1alpha1.ActivationStageRecovered)
		if !strings.Contains(entry.Detail, "the agent stopped after it accepted epoch 2") {
			t.Errorf("detail = %q, want the agent that stopped", entry.Detail)
		}
		// The held Set was never applied, so the element is on the target and
		// recovery sends nothing.
		wantSets(t, f, 2)
	})
	t.Run("stopped-after-applied", func(t *testing.T) {
		stop := env.start(t)
		f := recoverElement(t, env, "after-applied")
		revA, renderedA := commitFirst(t, env, f)
		revB := f.applyRevision(t, 9000, bgpIntent()...)
		epoch, _ := promoteNext(t, env, f, revB, recoveryTo(revA))
		stop()
		f.wantStageWithDetail(t, epoch, cometv1alpha1.ActivationStageApplied)

		env.start(t)
		f.waitStage(t, epoch, cometv1alpha1.ActivationStageRecovered)
		// Epoch 2 is not sent again: the third Set is the recovery target.
		wantSets(t, f, 3)
		wantDigestOf(t, f, 2, renderedA)
		f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonRecovered)
	})
	t.Run("commit-carried-over-by-a-rebind", func(t *testing.T) {
		stop := env.start(t)
		f := recoverElement(t, env, "carried-over")
		revA, renderedA := commitFirst(t, env, f)
		old := f.recreate(t)
		f.change(t, rebindFrom(old))
		f.waitRecoveryConflict(t, metav1.ConditionFalse, "")
		if c := f.journal(t).Spec.Committed; c == nil || c.DeploymentUID != old {
			t.Fatalf("committed = %+v, want the commit under %s carried over", c, old)
		}
		stop()
		// While no agent runs, the new deployment is promoted, and the journal
		// with the carried commit is lost.
		f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) {
			s.Source, s.ManagedFromEpoch = cometv1alpha1.ConfigSourceManaged, s.ActivationEpoch
		})
		f.promoteWith(t, revA, renderedA, identity(f.release(t, f.key.Name+"-new", f.releaseTarget(t, revA))), healthSettings, nil)
		f.deleteJournal(t)

		env.start(t)
		if j := f.waitAdopted(t); j.Spec.Committed != nil {
			t.Errorf("committed = %+v, want none: the only commit was carried over", j.Spec.Committed)
		}
		f.wantNotDegraded(t)
		wantSets(t, f, 1)
	})
	t.Run("nothing-committed-survives-a-restart", func(t *testing.T) {
		stop := env.start(t)
		f := recoverElement(t, env, "nothing-committed")
		revA, renderedA := managedWith(t, f, 1500)
		stop()
		// While no agent runs, the deployment is promoted on Managed and its
		// journal is lost, so no commit is recorded.
		f.promoteWith(t, revA, renderedA, identity(f.release(t, f.key.Name+"-1", f.releaseTarget(t, revA))), healthSettings, nil)
		f.deleteJournal(t)
		stop = env.start(t)
		f.waitAdopted(t)
		f.waitDegraded(t, cometv1alpha1.DeploymentReasonNothingCommitted)
		stop()

		// The next agent has compared nothing, and finds no commit to compare
		// with: the condition stays once it holds a session again.
		f.updateStatus(t, func(s *cometv1alpha1.NetworkElementStatus) {
			meta.RemoveStatusCondition(&s.Conditions, cometv1alpha1.NetworkElementIdentityVerified)
		})
		env.start(t)
		f.waitCondition(t, cometv1alpha1.NetworkElementIdentityVerified, metav1.ConditionTrue, cometv1alpha1.ReasonSerialMatches)
		stays(t, "the deployment stays Degraded with NothingCommitted", func() bool {
			c := meta.FindStatusCondition(f.deployment(t).Status.Conditions, cometv1alpha1.DeploymentConditionDegraded)

			return c != nil && c.Status == metav1.ConditionTrue && c.Reason == cometv1alpha1.DeploymentReasonNothingCommitted
		})
		// A commit clears it.
		epoch := f.releaseWith(t, f.key.Name+"-2", revA, renderedA, healthSettings)
		env.waitWindow(t, f, epoch)
		env.clock.Step(stabilization * time.Second)
		f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
		f.wantNotDegraded(t)
	})
}
