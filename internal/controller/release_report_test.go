// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// testStuckTargetAfter is the stuck-target threshold of the envtest cases.
const testStuckTargetAfter = 2 * time.Second

func TestReleaseEvents(t *testing.T) {
	release := func(phase cometv1alpha1.ReleasePhase, change func(*cometv1alpha1.ReleaseAuthorizationStatus)) *cometv1alpha1.ReleaseAuthorization {
		r := testRelease("release-1", 4)
		r.Status.Phase = phase
		r.Status.Domains = []cometv1alpha1.DomainStatus{{Name: "rack-1", Phase: cometv1alpha1.DomainPhasePending, Members: []string{"element-1", "element-2"}}}
		if change != nil {
			change(&r.Status)
		}

		return r
	}
	domain := func(phase cometv1alpha1.DomainPhase, failed string) func(*cometv1alpha1.ReleaseAuthorizationStatus) {
		return func(s *cometv1alpha1.ReleaseAuthorizationStatus) {
			s.Domains[0].Phase, s.Domains[0].FailedMember = phase, failed
		}
	}
	ended := func(reason string, verified bool) func(*cometv1alpha1.ReleaseAuthorizationStatus) {
		return func(s *cometv1alpha1.ReleaseAuthorizationStatus) {
			s.RecoveryVerified = verified
			meta.SetStatusCondition(&s.Conditions, metav1.Condition{Type: cometv1alpha1.ReleaseConditionProgressing, Status: metav1.ConditionFalse, Reason: reason, Message: "why"})
		}
	}
	both := func(changes ...func(*cometv1alpha1.ReleaseAuthorizationStatus)) func(*cometv1alpha1.ReleaseAuthorizationStatus) {
		return func(s *cometv1alpha1.ReleaseAuthorizationStatus) {
			for _, change := range changes {
				change(s)
			}
		}
	}
	stuck := func(s *cometv1alpha1.ReleaseAuthorizationStatus) {
		meta.SetStatusCondition(&s.Conditions, metav1.Condition{
			Type: cometv1alpha1.ReleaseConditionTargetStuck, Status: metav1.ConditionTrue, Reason: cometv1alpha1.DeploymentReasonEpochSpent, Message: "deployment element-1 has waited",
		})
	}
	splitCondition := func(status metav1.ConditionStatus, reason string) func(*cometv1alpha1.ReleaseAuthorizationStatus) {
		return func(s *cometv1alpha1.ReleaseAuthorizationStatus) {
			meta.SetStatusCondition(&s.Conditions, metav1.Condition{
				Type: cometv1alpha1.ReleaseConditionDomainSplit, Status: status, Reason: reason, Message: "repairs dealt with every member the split left behind",
			})
		}
	}
	started, failed := cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleasePhaseFailed

	for name, tc := range map[string]struct {
		before, after *cometv1alpha1.ReleaseAuthorization
		want          []string
	}{
		"nothing changed":     {release(started, nil), release(started, nil), nil},
		"first seen":          {release("", nil), release(cometv1alpha1.ReleasePhasePending, nil), nil},
		"started":             {release(cometv1alpha1.ReleasePhasePending, nil), release(started, nil), []string{eventReleaseStarted}},
		"silent agent":        {release(started, nil), release(cometv1alpha1.ReleasePhaseUnknown, nil), nil},
		"silence ends":        {release(cometv1alpha1.ReleasePhaseUnknown, nil), release(started, nil), nil},
		"domain started":      {release(started, nil), release(started, domain(cometv1alpha1.DomainPhaseInProgress, "")), []string{eventDomainStarted}},
		"domain complete":     {release(started, domain(cometv1alpha1.DomainPhaseInProgress, "")), release(started, domain(cometv1alpha1.DomainPhaseComplete, "")), nil},
		"domain returns":      {release(started, domain(cometv1alpha1.DomainPhaseInProgress, "")), release(started, domain(cometv1alpha1.DomainPhaseInProgress, "element-2")), []string{eventDomainReturning}},
		"still returning":     {release(started, domain(cometv1alpha1.DomainPhaseInProgress, "element-2")), release(started, domain(cometv1alpha1.DomainPhaseInProgress, "element-2")), nil},
		"completed":           {release(started, nil), release(cometv1alpha1.ReleasePhaseCompleted, ended(cometv1alpha1.ReleaseReasonCompleted, false)), []string{eventReleaseCompleted}},
		"cancelled":           {release(cometv1alpha1.ReleasePhasePending, nil), release(cometv1alpha1.ReleasePhaseCancelled, ended(cometv1alpha1.ReleaseReasonSuperseded, false)), []string{eventReleaseCancelled}},
		"recovery verified":   {release(failed, nil), release(failed, ended(cometv1alpha1.ReleaseReasonTargetFailed, true)), []string{eventRecoveryVerified}},
		"stuck":               {release(started, nil), release(started, stuck), []string{eventTargetStuck}},
		"still stuck":         {release(started, stuck), release(started, stuck), nil},
		"stuck, then cleared": {release(started, stuck), release(started, nil), nil},
		"rolled back": {
			release(started, domain(cometv1alpha1.DomainPhaseInProgress, "element-2")),
			release(failed, both(domain(cometv1alpha1.DomainPhaseRolledBack, "element-2"), ended(cometv1alpha1.ReleaseReasonDomainRolledBack, true))),
			[]string{eventDomainRolledBack, eventReleaseFailed},
		},
		"one member fails at once": {
			release(started, domain(cometv1alpha1.DomainPhaseInProgress, "")),
			release(failed, both(domain(cometv1alpha1.DomainPhaseRolledBack, "element-1"), ended(cometv1alpha1.ReleaseReasonTargetFailed, true))),
			[]string{eventDomainReturning, eventDomainRolledBack, eventReleaseFailed},
		},
		"repair stopped": {
			release(started, domain(cometv1alpha1.DomainPhaseInProgress, "")),
			release(failed, both(domain(cometv1alpha1.DomainPhaseStopped, "element-2"), ended(cometv1alpha1.ReleaseReasonRepairFailed, false))),
			[]string{eventDomainStopped, eventReleaseFailed},
		},
		"repair stopped by another domain": {
			release(started, domain(cometv1alpha1.DomainPhaseInProgress, "")),
			release(failed, both(domain(cometv1alpha1.DomainPhaseStopped, ""), ended(cometv1alpha1.ReleaseReasonRepairFailed, false))),
			[]string{eventDomainStopped, eventReleaseFailed},
		},
		"site backfilled": {
			release(started, domain(cometv1alpha1.DomainPhaseInProgress, "element-2")),
			release(started, both(domain(cometv1alpha1.DomainPhaseInProgress, "element-2"), func(s *cometv1alpha1.ReleaseAuthorizationStatus) { s.Domains[0].Site = "site-a" })),
			nil,
		},
		"same name at another site": {
			release(started, both(domain(cometv1alpha1.DomainPhaseInProgress, ""), func(s *cometv1alpha1.ReleaseAuthorizationStatus) { s.Domains[0].Site = "site-a" })),
			release(started, func(s *cometv1alpha1.ReleaseAuthorizationStatus) {
				s.Domains[0].Site = "site-a"
				s.Domains[0].Phase = cometv1alpha1.DomainPhaseInProgress
				s.Domains = append(s.Domains, cometv1alpha1.DomainStatus{Name: "rack-1", Site: "site-b", Phase: cometv1alpha1.DomainPhaseInProgress, Members: []string{"element-3"}})
			}),
			nil,
		},
		"split repaired": {
			release(failed, splitCondition(metav1.ConditionTrue, cometv1alpha1.ReleaseReasonDomainSplit)),
			release(failed, both(splitCondition(metav1.ConditionFalse, cometv1alpha1.ReleaseReasonRepaired), ended(cometv1alpha1.ReleaseReasonDomainSplit, true))),
			[]string{eventRecoveryVerified},
		},
		"split": {
			release(started, domain(cometv1alpha1.DomainPhaseInProgress, "element-2")),
			release(failed, both(domain(cometv1alpha1.DomainPhaseSplit, "element-2"), ended(cometv1alpha1.ReleaseReasonDomainSplit, false))),
			[]string{eventDomainSplit, eventReleaseFailed},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			for _, e := range releaseEvents(tc.before, tc.after) {
				got = append(got, e.reason)
				if !strings.HasPrefix(e.note, "Release release-1 (sequence 4): ") {
					t.Errorf("note %q does not name the authorization", e.note)
				}
				if e.reason == eventDomainStopped && name == "repair stopped" && !strings.Contains(e.note, " at element-2,") {
					t.Errorf("note %q does not name the member", e.note)
				}
				if e.reason == eventDomainStopped && name != "repair stopped" && !strings.Contains(e.note, "another domain failed") {
					t.Errorf("note %q does not name the member", e.note)
				}
				if name == "split repaired" && !strings.Contains(e.note, "split left behind") {
					t.Errorf("note %q does not say the split was repaired", e.note)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("events = %v, want %v", got, tc.want)
			}
		})
	}
}

// drain returns the reasons of the events the fake recorder holds.
func drain(recorder *events.FakeRecorder) []string {
	var reasons []string
	for {
		select {
		case e := <-recorder.Events:
			reasons = append(reasons, strings.Fields(e)[1])
		default:
			return reasons
		}
	}
}

func TestTargetWait(t *testing.T) {
	setup := func(t *testing.T) (*rollout, *cometv1alpha1.ReleaseAuthorization, *events.FakeRecorder) {
		t.Helper()
		one, two := member("element-1"), member("element-2")
		release := testRelease("release-1", 1, one, two)
		w := newRollout(append(members(one, two), release)...)
		recorder := events.NewFakeRecorder(100)
		w.r.events, w.r.stuckAfter = recorder, 10*time.Minute
		w.change(t, "element-1", beat(w.clk))
		w.begin(t, release)
		w.epoch(t, "element-1", 1)
		if got := drain(recorder); !slices.Equal(got, []string{eventReleaseStarted, eventPromoted}) {
			t.Fatalf("events = %v, want a start and a promotion", got)
		}

		return w, release, recorder
	}
	// wait steps the clock and the release with the agent's heartbeat
	// current, so that it is not silent.
	wait := func(t *testing.T, w *rollout, release *cometv1alpha1.ReleaseAuthorization, d time.Duration) time.Duration {
		t.Helper()
		w.clk.Step(d)
		w.change(t, "element-1", beat(w.clk))

		return w.step(t, release)
	}
	get := func(t *testing.T, w *rollout, release *cometv1alpha1.ReleaseAuthorization) *cometv1alpha1.ReleaseAuthorization {
		t.Helper()

		return w.want(t, release, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonPromoting)
	}
	stuckGauge := func(t *testing.T, w *rollout, reason string) int {
		t.Helper()
		var list cometv1alpha1.ReleaseAuthorizationList
		if err := w.List(t.Context(), &list); err != nil {
			t.Fatal(err)
		}

		return countObjects(nil, nil, nil, list.Items).stuck[reason]
	}
	spent := cometv1alpha1.DeploymentReasonEpochSpent

	t.Run("a target that waits past the threshold, then moves on", func(t *testing.T) {
		w, release, recorder := setup(t)
		w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportRefusal(d, spent) })
		start := w.clk.Now()
		if after := wait(t, w, release, 0); after != time.Minute {
			t.Errorf("looks again after %s, want 1m for the heartbeat", after)
		}
		got := get(t, w, release)
		if tw := got.Status.TargetWait; tw == nil || tw.Deployment != "element-1" || tw.Epoch != 1 || !tw.Since.Time.Equal(start) {
			t.Fatalf("targetWait = %+v, want element-1 at epoch 1 since %s", tw, start)
		}
		if meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionTargetStuck) != nil {
			t.Fatal("TargetStuck is set before the threshold")
		}

		// Another reason keeps the start of the wait.
		w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) {
			reportRefusal(d, cometv1alpha1.DeploymentReasonJournalMissing)
		})
		wait(t, w, release, 9*time.Minute)
		w.clk.Step(30 * time.Second)
		w.change(t, "element-1", beat(w.clk))
		if after := w.step(t, release); after != 30*time.Second {
			t.Errorf("looks again after %s, want 30s for the threshold", after)
		}
		if got := drain(recorder); len(got) != 0 {
			t.Errorf("events before the threshold: %v", got)
		}

		wait(t, w, release, 30*time.Second)
		got = get(t, w, release)
		cond := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionTargetStuck)
		if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != cometv1alpha1.DeploymentReasonJournalMissing || !strings.Contains(cond.Message, "deployment element-1 ") {
			t.Fatalf("TargetStuck = %+v, want True with JournalMissing naming element-1", cond)
		}
		if n := stuckGauge(t, w, cometv1alpha1.DeploymentReasonJournalMissing); n != 1 {
			t.Errorf("stuck targets = %d, want 1", n)
		}
		wait(t, w, release, time.Minute)
		if got := drain(recorder); !slices.Equal(got, []string{eventTargetStuck}) {
			t.Errorf("events = %v, want one TargetStuck", got)
		}

		// The agent accepts the epoch.
		w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) {
			reportStage(d, cometv1alpha1.ActivationStageAccepted)
			meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{
				Type: cometv1alpha1.DeploymentConditionAccepted, Status: metav1.ConditionTrue, Reason: cometv1alpha1.DeploymentReasonAccepted, ObservedGeneration: d.Generation,
			})
		})
		wait(t, w, release, 0)
		got = get(t, w, release)
		if got.Status.TargetWait != nil || meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionTargetStuck) != nil {
			t.Errorf("status = %+v, want the wait cleared", got.Status)
		}
		if n := stuckGauge(t, w, cometv1alpha1.DeploymentReasonJournalMissing); n != 0 {
			t.Errorf("stuck targets = %d, want 0", n)
		}
	})

	t.Run("the next epoch starts a new wait", func(t *testing.T) {
		w, release, _ := setup(t)
		w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportRefusal(d, spent) })
		wait(t, w, release, 11*time.Minute)
		if cond := meta.FindStatusCondition(get(t, w, release).Status.Conditions, cometv1alpha1.ReleaseConditionTargetStuck); cond == nil {
			t.Fatal("no TargetStuck past the threshold")
		}
		w.change(t, "element-1", applied)
		w.step(t, release)
		w.epoch(t, "element-2", 1)
		w.change(t, "element-2", func(d *cometv1alpha1.ConfigDeployment) { reportRefusal(d, spent) })
		w.change(t, "element-2", beat(w.clk))
		w.step(t, release)
		got := get(t, w, release)
		if tw := got.Status.TargetWait; tw == nil || tw.Deployment != "element-2" || !tw.Since.Time.Equal(w.clk.Now()) {
			t.Errorf("targetWait = %+v, want element-2 from now", tw)
		}
		if meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionTargetStuck) != nil {
			t.Error("TargetStuck carried over to the next target")
		}
	})

	t.Run("a final refusal fails the target", func(t *testing.T) {
		w, release, recorder := setup(t)
		w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) {
			reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
		})
		wait(t, w, release, 11*time.Minute)
		got := w.want(t, release, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonTargetFailed)
		if got.Status.TargetWait != nil || meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionTargetStuck) != nil {
			t.Errorf("status = %+v, want no wait", got.Status)
		}
		if got := drain(recorder); !slices.Equal(got, []string{eventReleaseFailed}) {
			t.Errorf("events = %v, want the failure only", got)
		}
	})

	t.Run("a recovery conflict and an agent that has not reported", func(t *testing.T) {
		w, release, _ := setup(t)
		wait(t, w, release, 11*time.Minute)
		if cond := meta.FindStatusCondition(get(t, w, release).Status.Conditions, cometv1alpha1.ReleaseConditionTargetStuck); cond == nil || cond.Reason != cometv1alpha1.ReleaseReasonNotReported {
			t.Errorf("TargetStuck = %+v, want NotReported", cond)
		}
		w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) {
			meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{
				Type: cometv1alpha1.DeploymentConditionRecoveryConflict, Status: metav1.ConditionTrue, Reason: cometv1alpha1.DeploymentReasonRecoveryConflict, Message: "bound elsewhere",
			})
		})
		wait(t, w, release, 0)
		if cond := meta.FindStatusCondition(get(t, w, release).Status.Conditions, cometv1alpha1.ReleaseConditionTargetStuck); cond == nil || cond.Reason != cometv1alpha1.DeploymentReasonRecoveryConflict {
			t.Errorf("TargetStuck = %+v, want RecoveryConflict", cond)
		}
	})

	t.Run("a silent agent keeps the wait", func(t *testing.T) {
		w, release, _ := setup(t)
		w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportRefusal(d, spent) })
		wait(t, w, release, 0)
		before := get(t, w, release).Status.TargetWait
		w.clk.Step(2 * time.Minute)
		w.step(t, release)
		got := w.want(t, release, cometv1alpha1.ReleasePhaseUnknown, cometv1alpha1.ReleaseReasonAgentSilent)
		if got.Status.TargetWait == nil || !got.Status.TargetWait.Since.Equal(&before.Since) {
			t.Errorf("targetWait = %+v, want %+v kept", got.Status.TargetWait, before)
		}
	})
}
