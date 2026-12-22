// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// TestReleases runs the whole controller, with the test as the deployment repo
// and the agent.
func TestReleases(t *testing.T) {
	env := startController(t)

	for name, test := range map[string]func(*testing.T, *fixture){
		"one deployment at a time":     testOneAtATime,
		"digest mismatch":              testMismatchedTarget,
		"failed target":                testFailedTarget,
		"intent changes during it":     testIntentDuringRelease,
		"paused after the start":       testPausedAfterStart,
		"element returned to Managed":  testReturnedToManaged,
		"rollout policy created later": testPolicyCreatedLater,
		"sequence after a deletion":    testSequenceAfterDeletion,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, env)
			f.platform(t, "router-os-1")
			f.declare(t, "router-os-1", intentCoverage())
			test(t, f)
		})
	}
}

func (f *fixture) policy(t *testing.T) {
	t.Helper()
	if err := f.Create(t.Context(), testPolicy()); err != nil {
		t.Fatal(err)
	}
}

// member takes a new element, which is a failure domain of its own, to
// Managed. An element is Ready only with a failure domain, so the domain has
// the element's name.
func (f *fixture) member(t *testing.T, name string) *cometv1alpha1.Enrollment {
	t.Helper()

	return f.memberOf(t, name, name)
}

// memberOf takes a new element in a failure domain at site-a to Managed.
func (f *fixture) memberOf(t *testing.T, domain, name string) *cometv1alpha1.Enrollment {
	t.Helper()

	return f.memberAt(t, "site-a", domain, name)
}

// memberAt takes a new element in a failure domain at a site to Managed.
func (f *fixture) memberAt(t *testing.T, site, domain, name string) *cometv1alpha1.Enrollment {
	t.Helper()
	f.element(t, func(e *cometv1alpha1.NetworkElement) {
		e.Name, e.Spec.Serial, e.Spec.Site, e.Spec.FailureDomain = name, "SN-"+name, site, domain
	})
	e := &cometv1alpha1.Enrollment{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: name},
		Spec:       cometv1alpha1.EnrollmentSpec{Source: shadow, RolloutPolicyRef: cometv1alpha1.RolloutObjectReference{Name: "default"}},
	}
	if err := f.Create(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	f.toManaged(t, e)

	return e
}

// toManaged takes an element on Shadow to Managed, and has the agent stage its
// candidate there.
func (f *fixture) toManaged(t *testing.T, e *cometv1alpha1.Enrollment) {
	t.Helper()
	d := f.waitDeploymentOf(t, e.Name, "Shadow with a candidate", func(d *cometv1alpha1.ConfigDeployment) bool {
		return d.Spec.Source == shadow && candidateName(d) != ""
	})
	f.stageOn(t, e.Name, candidateName(d), cometv1alpha1.ChangeClassNoChange)
	f.patch(t, e, func() { e.Spec.Source = managed })
	f.waitDeploymentOf(t, e.Name, "Managed", func(d *cometv1alpha1.ConfigDeployment) bool { return d.Spec.Source == managed })
	f.stageOn(t, e.Name, candidateName(d), cometv1alpha1.ChangeClassNoChange)
}

func (f *fixture) waitDeploymentOf(t *testing.T, element, what string, match func(*cometv1alpha1.ConfigDeployment) bool) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	var d *cometv1alpha1.ConfigDeployment
	eventually(t, func() error {
		d = &cometv1alpha1.ConfigDeployment{}
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: element}, d); err != nil {
			return err
		}
		if !match(d) {
			return fmt.Errorf("deployment %s: spec = %+v, want %s", element, d.Spec, what)
		}

		return nil
	})

	return d
}

func (f *fixture) waitEpoch(t *testing.T, element string, epoch int64) *cometv1alpha1.ConfigDeployment {
	t.Helper()

	return f.waitDeploymentOf(t, element, fmt.Sprintf("epoch %d", epoch), func(d *cometv1alpha1.ConfigDeployment) bool { return d.Spec.ActivationEpoch == epoch })
}

// wantEpoch fails unless the deployment is at this epoch now.
func (f *fixture) wantEpoch(t *testing.T, element string, epoch int64) {
	t.Helper()
	if got := f.deploymentOf(t, element).Spec.ActivationEpoch; got != epoch {
		t.Errorf("epoch of %s = %d, want %d", element, got, epoch)
	}
}

// releaseOf returns a Release of the deployments' candidates.
func (f *fixture) releaseOf(t *testing.T, name string, sequence int64, elements ...string) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	r := &cometv1alpha1.ReleaseAuthorization{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: name},
		Spec:       cometv1alpha1.ReleaseAuthorizationSpec{Type: cometv1alpha1.ReleaseTypeRelease, ReleaseID: name, Sequence: sequence},
	}
	for _, element := range elements {
		d := f.deploymentOf(t, element)
		var rev cometv1alpha1.ConfigRevision
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: candidateName(d)}, &rev); err != nil {
			t.Fatal(err)
		}
		r.Spec.Deployments = append(r.Spec.Deployments, cometv1alpha1.ReleaseTarget{
			Deployment: element, DeploymentUID: string(d.UID), Revision: rev.Name, ActivationDependencyDigest: rev.Spec.ActivationDependencyDigest,
		})
	}

	return r
}

func (f *fixture) authorize(t *testing.T, r *cometv1alpha1.ReleaseAuthorization) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	if err := f.Create(t.Context(), r); err != nil {
		t.Fatal(err)
	}

	return r
}

func (f *fixture) waitRelease(t *testing.T, r *cometv1alpha1.ReleaseAuthorization, phase cometv1alpha1.ReleasePhase, reason string) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	var got *cometv1alpha1.ReleaseAuthorization
	eventually(t, func() error {
		got = &cometv1alpha1.ReleaseAuthorization{}
		if err := f.Get(t.Context(), client.ObjectKeyFromObject(r), got); err != nil {
			return err
		}
		cond := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing)
		if got.Status.Phase != phase || cond == nil || cond.Reason != reason {
			return fmt.Errorf("release %s: phase = %s, condition = %+v, want %s %s", r.Name, got.Status.Phase, cond, phase, reason)
		}

		return nil
	})

	return got
}

func onSource(source cometv1alpha1.ConfigSource) func(*cometv1alpha1.ConfigDeployment) bool {
	return func(d *cometv1alpha1.ConfigDeployment) bool { return d.Spec.Source == source }
}

func testOneAtATime(t *testing.T, f *fixture) {
	f.neighbor(t, nil)
	f.policy(t)
	f.member(t, "element-1")
	f.member(t, "element-2")
	first := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-2", "element-1"))
	second := f.authorize(t, f.releaseOf(t, "release-2", 2, "element-2"))

	d := f.waitEpoch(t, "element-1", 1)
	if d.Spec.AuthorizationRef.UID != string(first.UID) || activeRevision(d) != first.Spec.Deployments[1].Revision ||
		d.Spec.RenderedDigest != renderedDigest(activeRevision(d)) || !slices.Equal(d.Spec.Activation.RequiredPeers, []string{"192.0.2.1"}) || d.Spec.Recovery != nil {
		t.Errorf("spec = %+v, want release-1's target with its peer required and no recovery", d.Spec)
	}
	f.waitRelease(t, second, cometv1alpha1.ReleasePhasePending, cometv1alpha1.ReleaseReasonWaitingForRelease)
	// A report that is not a commit moves nothing on.
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageApplied) })
	f.waitCollected(t, f.oldRevision(t, "b"))
	f.waitRelease(t, first, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonPromoting)
	f.wantEpoch(t, "element-2", 0)

	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 1)
	f.report(t, "element-2", applied)
	f.waitRelease(t, first, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	// Its revision is committed already.
	f.waitRelease(t, second, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.wantEpoch(t, "element-2", 1)
	f.waitRelease(t, f.authorize(t, f.releaseOf(t, "release-3", 1, "element-1")), cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonSuperseded)
	f.remove(t, first)
}

func testMismatchedTarget(t *testing.T, f *fixture) {
	f.policy(t)
	f.member(t, "element-1")
	f.member(t, "element-2")
	r := f.releaseOf(t, "release-1", 1, "element-1", "element-2")
	r.Spec.Deployments[1].ActivationDependencyDigest = strings.Repeat("0", 64)
	f.waitRelease(t, f.authorize(t, r), cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonDigestMismatch)
	f.wantEpoch(t, "element-1", 0)
	f.wantEpoch(t, "element-2", 0)
}

// testFailedTarget also hands the failed element back to the baseline, which is
// how a release without a recovery target is cleared.
func testFailedTarget(t *testing.T, f *fixture) {
	f.policy(t)
	enrollment := f.member(t, "element-1")
	f.member(t, "element-2")
	first := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1", "element-2"))
	f.waitEpoch(t, "element-1", 1)
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageDegraded) })
	if got := f.waitRelease(t, first, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonTargetFailed); got.Status.RecoveryVerified {
		t.Error("recovery is verified on a Degraded element")
	}
	second := f.authorize(t, f.releaseOf(t, "release-2", 2, "element-2"))
	f.waitRelease(t, second, cometv1alpha1.ReleasePhasePending, cometv1alpha1.ReleaseReasonWaitingForRelease)
	wantRefused(t, "delete of a failed release", f.clients[deploymentRepo], func(c client.Client) error {
		return c.Delete(t.Context(), first.DeepCopy())
	}, "is Failed; it can be deleted once")

	f.patch(t, enrollment, func() { enrollment.Spec.Source, enrollment.Spec.SourceHandoff = baseline, handoff })
	f.waitDeploymentOf(t, "element-1", "Baseline", onSource(baseline))
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { d.Status.EffectiveSource = baseline })

	f.waitRelease(t, second, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonPromoting)
	f.waitEpoch(t, "element-2", 1)
	if got := f.waitRelease(t, first, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonTargetFailed); !got.Status.RecoveryVerified {
		t.Error("recovery is not verified after the element was handed back")
	}
	f.remove(t, first)
}

// testIntentDuringRelease changes the element's intent once the release has
// started, before its revision is staged.
func testIntentDuringRelease(t *testing.T, f *fixture) {
	f.policy(t)
	f.member(t, "element-1")
	r := f.releaseOf(t, "release-1", 1, "element-1")
	released := r.Spec.Deployments[0].Revision
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { d.Status.Staged = nil })
	f.authorize(t, r)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForStaging)

	f.neighbor(t, nil)
	current := ""
	eventually(t, func() error {
		var e cometv1alpha1.NetworkElement
		if err := f.Get(t.Context(), elementKey, &e); err != nil {
			return err
		}
		if e.Status.CurrentRevisionRef == nil || e.Status.CurrentRevisionRef.Name == released {
			return fmt.Errorf("current revision = %+v, want another than %s", e.Status.CurrentRevisionRef, released)
		}
		current = e.Status.CurrentRevisionRef.Name

		return nil
	})
	f.waitCollected(t, f.oldRevision(t, "b"))
	if got := candidateName(f.deploymentOf(t, "element-1")); got != released {
		t.Fatalf("candidate = %s, want %s held for the release", got, released)
	}
	f.stageOn(t, "element-1", released, cometv1alpha1.ChangeClassNoChange)
	if d := f.waitEpoch(t, "element-1", 1); activeRevision(d) != released {
		t.Errorf("active revision = %s, want %s", activeRevision(d), released)
	}
	f.report(t, "element-1", applied)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.waitDeploymentOf(t, "element-1", "candidate "+current, func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) == current })
}

func testPausedAfterStart(t *testing.T, f *fixture) {
	f.policy(t)
	f.member(t, "element-1")
	two := f.member(t, "element-2")
	r := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1", "element-2"))
	f.waitEpoch(t, "element-1", 1)
	f.patch(t, two, func() { two.Spec.Paused = true })
	f.waitDeploymentOf(t, "element-2", "paused", func(d *cometv1alpha1.ConfigDeployment) bool { return d.Spec.Paused })
	f.report(t, "element-1", applied)
	if got := f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDeploymentPaused); !got.Status.RecoveryVerified {
		t.Error("recovery is not verified, though the paused element was not touched")
	}
	f.wantEpoch(t, "element-2", 0)
}

// testReturnedToManaged releases the revision that was committed before the
// baseline had the element.
func testReturnedToManaged(t *testing.T, f *fixture) {
	f.policy(t)
	e := f.member(t, "element-1")
	first := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1"))
	f.waitEpoch(t, "element-1", 1)
	f.report(t, "element-1", applied)
	f.waitRelease(t, first, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	f.patch(t, e, func() { e.Spec.Source, e.Spec.SourceHandoff = baseline, handoff })
	f.waitDeploymentOf(t, "element-1", "Baseline", onSource(baseline))
	f.patch(t, e, func() { e.Spec.Source, e.Spec.SourceHandoff = shadow, nil })
	f.toManaged(t, e)
	if got := f.deploymentOf(t, "element-1").Spec.ManagedFromEpoch; got != 1 {
		t.Fatalf("managedFromEpoch = %d, want 1", got)
	}
	f.authorize(t, f.releaseOf(t, "release-2", 2, "element-1"))
	if d := f.waitEpoch(t, "element-1", 2); d.Spec.Recovery != nil || d.Spec.ManagedFromEpoch != 1 {
		t.Errorf("spec = %+v, want no recovery and managedFromEpoch 1", d.Spec)
	}
}

func testPolicyCreatedLater(t *testing.T, f *fixture) {
	f.member(t, "element-1")
	r := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1"))
	f.waitRelease(t, r, cometv1alpha1.ReleasePhasePending, cometv1alpha1.ReleaseReasonWaitingForPolicy)
	f.policy(t)
	f.waitEpoch(t, "element-1", 1)
}

// reactivating asks for a new epoch at every target, so that a release of the
// committed revision promotes it again.
func reactivating(r *cometv1alpha1.ReleaseAuthorization) *cometv1alpha1.ReleaseAuthorization {
	for i := range r.Spec.Deployments {
		r.Spec.Deployments[i].Reactivate = true
	}

	return r
}

// wantSequence fails unless the deployment has this release sequence now.
func (f *fixture) wantSequence(t *testing.T, element string, sequence int64) {
	t.Helper()
	if got := f.deploymentOf(t, element).Spec.ReleaseSequence; got != sequence {
		t.Errorf("releaseSequence of %s = %d, want %d", element, got, sequence)
	}
}

// testSequenceAfterDeletion applies an older release again once the newer one
// is deleted.
func testSequenceAfterDeletion(t *testing.T, f *fixture) {
	f.policy(t)
	f.member(t, "element-1")
	fifth := f.authorize(t, f.releaseOf(t, "release-5", 5, "element-1"))
	f.waitEpoch(t, "element-1", 1)
	f.report(t, "element-1", applied)
	f.waitRelease(t, fifth, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.wantSequence(t, "element-1", 5)
	f.remove(t, fifth)
	// The promotion changed the generation that the revision was staged for.
	f.stageOn(t, "element-1", candidateName(f.deploymentOf(t, "element-1")), cometv1alpha1.ChangeClassNoChange)

	fourth := f.waitRelease(t, f.authorize(t, reactivating(f.releaseOf(t, "release-4", 4, "element-1"))),
		cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonSuperseded)
	message := meta.FindStatusCondition(fourth.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing).Message
	if want := "sequence 5, at or above this release's 4"; !strings.Contains(message, want) {
		t.Errorf("message = %q, want it to contain %q", message, want)
	}
	f.wantEpoch(t, "element-1", 1)

	sixth := f.authorize(t, reactivating(f.releaseOf(t, "release-6", 6, "element-1")))
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", applied)
	f.waitRelease(t, sixth, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.wantSequence(t, "element-1", 6)
}
