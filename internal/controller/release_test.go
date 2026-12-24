// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	testingclock "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// rollout runs the release reconciler one step at a time on a fake clock. The
// test stands in for the agent.
type rollout struct {
	client.WithWatch
	r   *releaseReconciler
	clk *testingclock.FakeClock
}

func newRollout(objects ...client.Object) *rollout {
	c := fakeClient(objects...)
	clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))

	return &rollout{WithWatch: c, clk: clk, r: &releaseReconciler{client: c, live: c, clock: clk}}
}

// members returns the objects of the members and of their rollout policy.
func members(all ...*targetObjects) []client.Object {
	objects := []client.Object{testPolicy()}
	for _, m := range all {
		objects = append(objects, m.list()...)
	}

	return objects
}

// step reconciles the release once.
func (w *rollout) step(t *testing.T, release *cometv1alpha1.ReleaseAuthorization) time.Duration {
	t.Helper()
	result, err := w.r.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(release)})
	if err != nil {
		t.Fatal(err)
	}

	return result.RequeueAfter
}

// want fails unless the release has this phase and reason.
func (w *rollout) want(t *testing.T, release *cometv1alpha1.ReleaseAuthorization, phase cometv1alpha1.ReleasePhase, reason string) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	got := &cometv1alpha1.ReleaseAuthorization{}
	if err := w.Get(t.Context(), client.ObjectKeyFromObject(release), got); err != nil {
		t.Fatal(err)
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing)
	if got.Status.Phase != phase || cond == nil || cond.Reason != reason {
		t.Fatalf("%s: phase = %s, condition = %+v, want %s %s", release.Name, got.Status.Phase, cond, phase, reason)
	}

	return got
}

func (w *rollout) deployment(t *testing.T, name string) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	d := &cometv1alpha1.ConfigDeployment{}
	if err := w.Get(t.Context(), client.ObjectKey{Namespace: elementKey.Namespace, Name: name}, d); err != nil {
		t.Fatal(err)
	}

	return d
}

func (w *rollout) change(t *testing.T, name string, mutate func(*cometv1alpha1.ConfigDeployment)) {
	t.Helper()
	d := w.deployment(t, name)
	mutate(d)
	if err := w.Update(t.Context(), d); err != nil {
		t.Fatal(err)
	}
}

// begin takes a new release to Started, and to its first promotion.
func (w *rollout) begin(t *testing.T, release *cometv1alpha1.ReleaseAuthorization) {
	t.Helper()
	w.step(t, release) // Pending
	w.step(t, release)
	w.want(t, release, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonPromoting)
	w.step(t, release)
}

func (w *rollout) epoch(t *testing.T, name string, want int64) {
	t.Helper()
	if got := w.deployment(t, name).Spec.ActivationEpoch; got != want {
		t.Fatalf("epoch of %s = %d, want %d", name, got, want)
	}
}

func beat(clk *testingclock.FakeClock) func(*cometv1alpha1.ConfigDeployment) {
	return func(d *cometv1alpha1.ConfigDeployment) {
		now := metav1.NewTime(clk.Now())
		d.Status.HeartbeatTime = &now
	}
}

// TestReleaseSilence checks the phase Unknown and its timer.
func TestReleaseSilence(t *testing.T) {
	const (
		started = cometv1alpha1.ReleasePhaseStarted
		unknown = cometv1alpha1.ReleasePhaseUnknown
		silent  = cometv1alpha1.ReleaseReasonAgentSilent
		promote = cometv1alpha1.ReleaseReasonPromoting
	)
	setup := func() (*rollout, *cometv1alpha1.ReleaseAuthorization) {
		one, two := member("element-1"), member("element-2")
		release := testRelease("release-1", 1, two, one)

		return newRollout(append(members(one, two), release)...), release
	}

	t.Run("a heartbeat stops and returns", func(t *testing.T) {
		w, release := setup()
		w.change(t, "element-1", beat(w.clk))
		w.begin(t, release)
		w.epoch(t, "element-1", 1)
		w.clk.Step(20 * time.Second)
		if after := w.step(t, release); after != 40*time.Second {
			t.Errorf("looks again after %s, want 40s", after)
		}
		w.want(t, release, started, promote)
		w.clk.Step(40 * time.Second)
		w.step(t, release)
		w.want(t, release, unknown, silent)
		w.epoch(t, "element-2", 0)

		w.change(t, "element-1", beat(w.clk))
		if after := w.step(t, release); after != time.Minute {
			t.Errorf("looks again after %s, want 1m", after)
		}
		w.want(t, release, started, promote)
	})

	// Until an agent writes a heartbeat, the promotion of its epoch counts as one.
	t.Run("no heartbeat at all", func(t *testing.T) {
		w, release := setup()
		w.begin(t, release)
		if after := w.step(t, release); after != time.Minute {
			t.Errorf("looks again after %s, want 1m", after)
		}
		w.clk.Step(time.Minute)
		w.step(t, release)
		w.want(t, release, unknown, silent)
		w.change(t, "element-1", applied)
		w.step(t, release)
		w.want(t, release, started, promote)
		w.epoch(t, "element-2", 1)

		// element-2 was promoted a minute after the release started, and has
		// the whole timeout from then.
		if after := w.step(t, release); after != time.Minute {
			t.Errorf("looks again after %s, want 1m", after)
		}
		w.want(t, release, started, promote)
		w.change(t, "element-2", applied)
		w.step(t, release)
		w.want(t, release, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	})

	t.Run("a long release does not silence a target before its first heartbeat", func(t *testing.T) {
		w, release := setup()
		w.begin(t, release)
		w.change(t, "element-1", applied)
		w.clk.Step(30 * time.Minute)
		w.step(t, release)
		w.epoch(t, "element-2", 1)
		w.clk.Step(20 * time.Second)
		if after := w.step(t, release); after != 40*time.Second {
			t.Errorf("looks again after %s, want 40s", after)
		}
		w.want(t, release, started, promote)
		w.clk.Step(40 * time.Second)
		w.step(t, release)
		w.want(t, release, unknown, silent)
	})

	t.Run("a restarted controller counts from when it sees the epoch", func(t *testing.T) {
		w, release := setup()
		w.begin(t, release)
		w.change(t, "element-1", applied)
		w.clk.Step(30 * time.Minute)
		w.step(t, release)
		w.epoch(t, "element-2", 1)
		w.r.promoted = nil
		w.clk.Step(10 * time.Minute)
		w.step(t, release)
		w.want(t, release, started, promote)
	})

	t.Run("a failure ends a silence", func(t *testing.T) {
		w, release := setup()
		w.begin(t, release)
		w.clk.Step(time.Hour)
		w.step(t, release)
		w.want(t, release, unknown, silent)
		w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageDegraded) })
		w.step(t, release)
		w.want(t, release, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonTargetFailed)
	})

	t.Run("the next target's agent is silent", func(t *testing.T) {
		w, release := setup()
		w.change(t, "element-1", beat(w.clk))
		w.clk.Step(time.Minute)
		w.begin(t, release)
		w.want(t, release, unknown, silent)
		w.epoch(t, "element-1", 0)
		w.change(t, "element-1", beat(w.clk))
		w.step(t, release)
		w.epoch(t, "element-1", 1)
	})

	t.Run("silent before it stages", func(t *testing.T) {
		w, release := setup()
		w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { beat(w.clk)(d); d.Status.Staged = nil })
		w.begin(t, release)
		w.want(t, release, started, cometv1alpha1.ReleaseReasonWaitingForStaging)
		if after := w.step(t, release); after != time.Minute {
			t.Errorf("looks again after %s, want 1m", after)
		}
		w.clk.Step(time.Minute)
		w.step(t, release)
		w.want(t, release, unknown, silent)
	})
}

// TestReleaseStart checks what starts, what waits and what is cancelled.
func TestReleaseStart(t *testing.T) {
	const (
		pending   = cometv1alpha1.ReleasePhasePending
		cancelled = cometv1alpha1.ReleasePhaseCancelled
		begun     = cometv1alpha1.ReleasePhaseStarted
		failed    = cometv1alpha1.ReleasePhaseFailed
		waits     = cometv1alpha1.ReleaseReasonWaitingForRelease
		promoting = cometv1alpha1.ReleaseReasonPromoting
	)
	other := func(sequence int64, phase cometv1alpha1.ReleasePhase) *cometv1alpha1.ReleaseAuthorization {
		r := testRelease("release-9", sequence, member("element-9"))
		r.Status.Phase = phase
		if phase != "" && phase != pending && phase != cancelled {
			r.Status.StartedAt = &metav1.Time{Time: time.Unix(1600000000, 0)}
		}

		return r
	}
	withdrawal := func(phase cometv1alpha1.ReleasePhase) *cometv1alpha1.ReleaseAuthorization {
		r := other(1, phase)
		if phase == pending {
			// It goes first whatever its sequence.
			r.Spec.Sequence = 3
		}
		r.Spec.Type = cometv1alpha1.ReleaseTypeEmergencyWithdrawal

		return r
	}
	drift := other(9, begun)
	drift.Spec.Type = cometv1alpha1.ReleaseTypeDriftRestore
	verified := other(1, failed)
	verified.Status.RecoveryVerified = true
	deadline := func(at int64) func(*cometv1alpha1.ReleaseAuthorization, *targetObjects) {
		return func(r *cometv1alpha1.ReleaseAuthorization, _ *targetObjects) {
			r.Spec.StartDeadline = &metav1.Time{Time: time.Unix(1700000000+at, 0)}
		}
	}

	for name, tc := range map[string]struct {
		other  *cometv1alpha1.ReleaseAuthorization
		change func(*cometv1alpha1.ReleaseAuthorization, *targetObjects)
		phase  cometv1alpha1.ReleasePhase
		reason string
		after  time.Duration
	}{
		"alone":                          {phase: begun, reason: promoting},
		"another is started":             {other: other(1, begun), phase: pending, reason: waits},
		"another is unknown":             {other: other(1, cometv1alpha1.ReleasePhaseUnknown), phase: pending, reason: waits},
		"another failed":                 {other: other(1, failed), phase: pending, reason: waits},
		"another failed and recovered":   {other: verified, phase: begun, reason: promoting},
		"another completed":              {other: other(1, cometv1alpha1.ReleasePhaseCompleted), phase: begun, reason: promoting},
		"a lower sequence is pending":    {other: other(1, pending), phase: pending, reason: waits},
		"a lower sequence is new":        {other: other(1, ""), phase: pending, reason: waits},
		"a higher sequence is pending":   {other: other(3, pending), phase: begun, reason: promoting},
		"a higher sequence started":      {other: other(3, begun), phase: cancelled, reason: cometv1alpha1.ReleaseReasonSuperseded},
		"a higher sequence completed":    {other: other(3, cometv1alpha1.ReleasePhaseCompleted), phase: cancelled, reason: cometv1alpha1.ReleaseReasonSuperseded},
		"the same sequence completed":    {other: other(2, cometv1alpha1.ReleasePhaseCompleted), phase: cancelled, reason: cometv1alpha1.ReleaseReasonSuperseded},
		"a higher sequence is cancelled": {other: other(3, cancelled), phase: begun, reason: promoting},
		"a drift restore is active":      {other: drift, phase: begun, reason: promoting},
		"a pending withdrawal":           {other: withdrawal(pending), phase: pending, reason: waits},
		"a withdrawal completed":         {other: withdrawal(cometv1alpha1.ReleasePhaseCompleted), phase: begun, reason: promoting},
		"a started withdrawal":           {other: withdrawal(begun), phase: pending, reason: waits},
		"before the deadline":            {change: deadline(1), phase: begun, reason: promoting},
		"at the deadline":                {change: deadline(0), phase: cancelled, reason: cometv1alpha1.ReleaseReasonStartDeadlinePassed},
		"waiting, with a deadline":       {other: other(1, begun), change: deadline(90), phase: pending, reason: waits, after: 90 * time.Second},
		"deadline passed while waiting":  {other: other(1, begun), change: deadline(-1), phase: cancelled, reason: cometv1alpha1.ReleaseReasonStartDeadlinePassed},
		"a target cannot be promoted": {
			change: func(_ *cometv1alpha1.ReleaseAuthorization, m *targetObjects) { m.enrollment.Spec.Paused = true },
			phase:  cancelled, reason: cometv1alpha1.ReleaseReasonDeploymentPaused,
		},
		"the manifest has an unused input": {
			change: func(r *cometv1alpha1.ReleaseAuthorization, _ *targetObjects) {
				r.Spec.InputManifest = []cometv1alpha1.RevisionInput{{Kind: "VLAN", Name: "a"}}
			},
			phase: cancelled, reason: cometv1alpha1.ReleaseReasonInputMismatch,
		},
		// The authorizations that raised these sequences are gone.
		"a target was promoted under a higher sequence": {
			change: func(_ *cometv1alpha1.ReleaseAuthorization, m *targetObjects) { m.deployment.Spec.ReleaseSequence = 3 },
			phase:  cancelled, reason: cometv1alpha1.ReleaseReasonSuperseded,
		},
		"a target was promoted under the same sequence": {
			change: func(_ *cometv1alpha1.ReleaseAuthorization, m *targetObjects) { m.deployment.Spec.ReleaseSequence = 2 },
			phase:  cancelled, reason: cometv1alpha1.ReleaseReasonSuperseded,
		},
		"a target was promoted under a lower sequence": {
			change: func(_ *cometv1alpha1.ReleaseAuthorization, m *targetObjects) { m.deployment.Spec.ReleaseSequence = 1 },
			phase:  begun, reason: promoting,
		},
		"a withdrawal to a target promoted under a higher sequence": {
			change: func(r *cometv1alpha1.ReleaseAuthorization, m *targetObjects) {
				r.Spec.Type = cometv1alpha1.ReleaseTypeEmergencyWithdrawal
				m.deployment.Spec.ReleaseSequence = 3
			},
			// The check that follows is that it only withdraws prefixes.
			phase: cancelled, reason: cometv1alpha1.ReleaseReasonNotCommitted,
		},
		"no rollout policy": {
			change: func(_ *cometv1alpha1.ReleaseAuthorization, m *targetObjects) {
				m.enrollment.Spec.RolloutPolicyRef.Name = "none"
			},
			phase: pending, reason: cometv1alpha1.ReleaseReasonWaitingForPolicy,
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := member("element-1")
			release := testRelease("release-1", 2, m)
			if tc.change != nil {
				tc.change(release, m)
			}
			objects := append(members(m), release)
			if tc.other != nil {
				objects = append(objects, tc.other)
			}
			w := newRollout(objects...)
			w.step(t, release)
			after := w.step(t, release)
			got := w.want(t, release, tc.phase, tc.reason)
			if after != tc.after {
				t.Errorf("looks again after %s, want %s", after, tc.after)
			}
			if got.Outstanding() != (tc.phase != cancelled) || (got.Status.StartedAt != nil) != (tc.phase == begun) {
				t.Errorf("status = %+v", got.Status)
			}
			w.epoch(t, "element-1", 0)
		})
	}
}

// TestNextPromotion checks what keeps a started release from promoting a
// target, and what fails it.
func TestNextPromotion(t *testing.T) {
	type dep = *cometv1alpha1.ConfigDeployment
	const waits = cometv1alpha1.ReleaseReasonWaitingForStaging
	nonDisruptive := func(d dep) { d.Status.Staged.Class = cometv1alpha1.ChangeClassNonDisruptive }
	for name, tc := range map[string]struct {
		change func(dep)
		reason string
		failed bool
	}{
		"staged":                        {func(dep) {}, cometv1alpha1.ReleaseReasonPromoting, false},
		"nothing staged":                {func(d dep) { d.Status.Staged = nil }, waits, false},
		"another revision staged":       {func(d dep) { d.Status.Staged.Revision = "element-1-cccccccccc" }, waits, false},
		"another digest staged":         {func(d dep) { d.Status.Staged.Digest = "c" }, waits, false},
		"staged for an earlier version": {func(d dep) { d.Generation++; setStaged(d, metav1.ConditionTrue, "Staged", "") }, waits, false},
		"Staged is of an earlier version": {func(d dep) {
			d.Generation++
			d.Status.ObservedGeneration = d.Generation
		}, waits, false},
		"no Staged condition":          {func(d dep) { d.Status.Conditions = nil }, waits, false},
		"Staged is false":              {func(d dep) { setStaged(d, metav1.ConditionFalse, "Drifted", "") }, waits, false},
		"first promotion not NoChange": {nonDisruptive, cometv1alpha1.ReleaseReasonFirstPromotionChanges, true},
		"first since it returned, not NoChange": {func(d dep) {
			activate(d, oldRevision(d.Namespace, "b"), 1, "earlier-uid")
			applied(d)
			d.Spec.ManagedFromEpoch = 1
			nonDisruptive(d)
		}, cometv1alpha1.ReleaseReasonFirstPromotionChanges, true},
		"a change over a commit": {func(d dep) {
			activate(d, oldRevision(d.Namespace, "b"), 1, "earlier-uid")
			applied(d)
			nonDisruptive(d)
		}, cometv1alpha1.ReleaseReasonPromoting, false},
		"paused":   {func(d dep) { d.Spec.Paused = true }, cometv1alpha1.ReleaseReasonDeploymentPaused, true},
		"recalled": {func(d dep) { d.UID = "new-uid" }, cometv1alpha1.ReleaseReasonTargetFailed, true},
	} {
		t.Run(name, func(t *testing.T) {
			m := member("element-1")
			release := testRelease("release-1", 1, m)
			release.Status.Phase = cometv1alpha1.ReleasePhaseStarted
			release.Status.StartedAt = &metav1.Time{Time: time.Unix(1700000000, 0)}
			tc.change(m.deployment)
			before := m.deployment.Spec.ActivationEpoch
			w := newRollout(append(members(m), release)...)
			w.step(t, release)
			phase := cometv1alpha1.ReleasePhaseStarted
			if tc.failed {
				phase = cometv1alpha1.ReleasePhaseFailed
			}
			got := w.want(t, release, phase, tc.reason)
			if tc.reason == cometv1alpha1.ReleaseReasonPromoting {
				w.epoch(t, "element-1", before+1)

				return
			}
			w.epoch(t, "element-1", before)
			// Nothing was touched, so a failure needs no recovery.
			if got.Status.RecoveryVerified != tc.failed || (got.Status.FinishedAt != nil) != tc.failed {
				t.Errorf("status = %+v", got.Status)
			}
		})
	}
}

// TestStagedTakenBack has the agent lose the element's session after it staged
// the target. It keeps the staged pair, and the release says why it waits.
func TestStagedTakenBack(t *testing.T) {
	m := member("element-1")
	setStaged(m.deployment, metav1.ConditionUnknown, "NoSession", "no session to the element")
	release := testRelease("release-1", 1, m)
	w := newRollout(append(members(m), release)...)
	w.begin(t, release)
	got := w.want(t, release, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForStaging)
	w.epoch(t, "element-1", 0)
	message := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing).Message
	if !strings.Contains(message, "element-1 as not staged: NoSession: no session to the element") {
		t.Errorf("message = %q, want the Staged reason and message", message)
	}
	w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { setStaged(d, metav1.ConditionTrue, "Staged", "") })
	w.step(t, release)
	w.epoch(t, "element-1", 1)
}

// TestReleaseWaitsForActivation checks that a release promotes nothing while
// another deployment's epoch is in flight, here under a drift restore.
func TestReleaseWaitsForActivation(t *testing.T) {
	one, busy := member("element-1"), member("element-2")
	restore := testRelease("restore-1", 1)
	restore.Spec.Type = cometv1alpha1.ReleaseTypeDriftRestore
	activate(busy.deployment, busy.revision, 1, string(restore.UID))
	release := testRelease("release-1", 1, one)
	w := newRollout(append(members(one, busy), restore, release)...)
	w.begin(t, release)
	w.want(t, release, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForActivation)
	w.epoch(t, "element-1", 0)
	w.change(t, "element-2", applied)
	w.step(t, release)
	w.epoch(t, "element-1", 1)
}

// TestRefusalForgotten checks that a refused epoch holds back no later release
// once the deployment has a new generation, for which the agent, here because
// the element is paused, reports another reason.
func TestRefusalForgotten(t *testing.T) {
	one, two := member("element-1"), member("element-2")
	first, second := testRelease("release-1", 1, one), testRelease("release-2", 2, two)
	w := newRollout(append(members(one, two), first, second)...)
	w.begin(t, first)
	w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) {
		reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
	})
	w.step(t, first)
	if got := w.want(t, first, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonTargetFailed); !got.Status.RecoveryVerified {
		t.Error("a refused epoch needs recovery")
	}
	w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) {
		d.Generation++
		reportRefusal(d, cometv1alpha1.DeploymentReasonPaused)
	})
	w.begin(t, second)
	w.epoch(t, "element-2", 1)
}

// TestReleaseRecovery follows a failed target until it is recovered.
func TestReleaseRecovery(t *testing.T) {
	one, two := member("element-1"), member("element-2")
	previous := revisionOf(one.element, "b")
	one.commit(previous)
	stageRevision(one.deployment, one.revision, cometv1alpha1.ChangeClassDisruptive)
	release := testRelease("release-1", 1, one, two)
	w := newRollout(append(members(one, two), previous, release)...)
	w.begin(t, release)
	if r := w.deployment(t, "element-1").Spec.Recovery; r == nil || r.TargetRevisionRef.Name != previous.Name {
		t.Fatalf("recovery = %+v, want target %s", r, previous.Name)
	}
	w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageApplyFailed) })
	w.step(t, release)
	if got := w.want(t, release, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonTargetFailed); got.Status.RecoveryVerified || !got.Outstanding() {
		t.Errorf("status = %+v, want recovery not verified", got.Status)
	}
	w.epoch(t, "element-2", 0)
	w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageRecovered) })
	w.step(t, release)
	if got := w.want(t, release, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonTargetFailed); !got.Status.RecoveryVerified || got.Outstanding() {
		t.Errorf("status = %+v, want recovery verified", got.Status)
	}
	w.epoch(t, "element-2", 0)
}

// TestReleaseStaleReads checks promotions decided on something that has
// changed since.
func TestReleaseStaleReads(t *testing.T) {
	setup := func(change func(context.Context, client.WithWatch) error) (*rollout, *cometv1alpha1.ReleaseAuthorization) {
		m := member("element-1")
		release := testRelease("release-1", 1, m)
		release.Status.Phase = cometv1alpha1.ReleasePhaseStarted
		release.Status.StartedAt = &metav1.Time{Time: time.Unix(1700000000, 0)}
		w := newRollout(append(members(m), release)...)
		w.r.client = interceptor.NewClient(w.WithWatch, interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				if err := change(ctx, c); err != nil {
					return err
				}

				return c.Patch(ctx, obj, patch, opts...)
			},
		})

		return w, release
	}
	request := func(r *cometv1alpha1.ReleaseAuthorization) reconcile.Request {
		return reconcile.Request{NamespacedName: client.ObjectKeyFromObject(r)}
	}

	t.Run("deployment paused before the write", func(t *testing.T) {
		w, release := setup(func(ctx context.Context, c client.WithWatch) error {
			var d cometv1alpha1.ConfigDeployment
			if err := c.Get(ctx, elementKey, &d); err != nil {
				return err
			}
			d.Spec.Paused = true

			return c.Update(ctx, &d)
		})
		if _, err := w.r.Reconcile(t.Context(), request(release)); !apierrors.IsConflict(err) {
			t.Errorf("reconcile = %v, want a conflict", err)
		}
		w.epoch(t, "element-1", 0)
	})

	t.Run("refused by the schema", func(t *testing.T) {
		w, release := setup(func(context.Context, client.WithWatch) error { return nil })
		w.r.client = interceptor.NewClient(w.WithWatch, interceptor.Funcs{
			Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
				return apierrors.NewInvalid(cometv1alpha1.GroupVersion.WithKind("ConfigDeployment").GroupKind(), "element-1", nil)
			},
		})
		w.step(t, release)
		w.want(t, release, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonPromotionInvalid)
	})

	// The cache still shows the authorization.
	t.Run("authorization deleted", func(t *testing.T) {
		w, release := setup(func(context.Context, client.WithWatch) error { return nil })
		w.r.client = fakeClient(append(members(member("element-1")), release.DeepCopy())...)
		if err := w.Delete(t.Context(), release); err != nil {
			t.Fatal(err)
		}
		w.step(t, release)
		w.epoch(t, "element-1", 0)
		var cached cometv1alpha1.ConfigDeployment
		if err := w.r.client.Get(t.Context(), elementKey, &cached); err != nil || cached.Spec.ActivationEpoch != 0 {
			t.Errorf("epoch = %d (%v), want nothing promoted", cached.Spec.ActivationEpoch, err)
		}
	})

	// The controller stopped between the promotion and the status write.
	t.Run("restart after a promotion", func(t *testing.T) {
		m := member("element-1")
		release := testRelease("release-1", 1, m)
		w := newRollout(append(members(m), release)...)
		w.begin(t, release)
		w.epoch(t, "element-1", 1)
		w.r = &releaseReconciler{client: w.WithWatch, live: w.WithWatch, clock: w.clk}
		for range 3 {
			w.step(t, release)
		}
		w.epoch(t, "element-1", 1)
	})
}

// TestReleaseFinished checks that a release that is over is left as it is.
func TestReleaseFinished(t *testing.T) {
	m := member("element-1")
	release := testRelease("release-1", 1, m)
	w := newRollout(append(members(m), release)...)
	w.begin(t, release)
	w.change(t, "element-1", applied)
	w.step(t, release)
	done := w.want(t, release, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	if done.Status.FinishedAt == nil {
		t.Error("a completed release has no finishedAt")
	}
	w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { d.Spec.Paused = true })
	w.step(t, release)
	if got := w.want(t, release, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted); got.ResourceVersion != done.ResourceVersion {
		t.Error("a completed release was written again")
	}
	// A release of the same revision has nothing to do.
	again := testRelease("release-2", 2, m)
	if err := w.Create(t.Context(), again); err != nil {
		t.Fatal(err)
	}
	w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { d.Spec.Paused = false })
	w.begin(t, again)
	w.want(t, again, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	w.epoch(t, "element-1", 1)
}

// TestOutstandingReleases checks which releases another object's change wakes.
func TestOutstandingReleases(t *testing.T) {
	waiting, over := testRelease("release-1", 1), testRelease("release-2", 2)
	over.Status.Phase = cometv1alpha1.ReleasePhaseCompleted
	w := newRollout(waiting, over)
	var names []string
	for _, request := range w.r.outstandingReleases(t.Context(), member("element-1").deployment) {
		names = append(names, request.Name)
	}
	if !slices.Equal(names, []string{"release-1"}) {
		t.Errorf("wakes %v, want release-1", names)
	}
}

// recordingManager keeps what is added to the manager.
type recordingManager struct {
	ctrl.Manager
	added []manager.Runnable
}

func (m *recordingManager) Add(r manager.Runnable) error {
	m.added = append(m.added, r)

	return m.Manager.Add(r)
}

// TestReleasesNeedLeaderElection checks that the manager runs releases on the
// leader only.
func TestReleasesNeedLeaderElection(t *testing.T) {
	// Nothing listens here; the manager is never started.
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		Scheme:     fakeClient().Scheme(),
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	recorder := &recordingManager{Manager: mgr}
	if err := (&releaseReconciler{client: mgr.GetClient(), live: mgr.GetAPIReader()}).setup(recorder); err != nil {
		t.Fatal(err)
	}
	if len(recorder.added) != 1 {
		t.Fatalf("setup added %d runnables, want the one controller", len(recorder.added))
	}
	if r, ok := recorder.added[0].(manager.LeaderElectionRunnable); !ok || !r.NeedLeaderElection() {
		t.Error("the release controller does not need leader election")
	}
}
