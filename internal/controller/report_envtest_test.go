// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// releaseNamed reads a release the case created.
func (f *fixture) releaseNamed(t *testing.T, name string) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	r := &cometv1alpha1.ReleaseAuthorization{}
	if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: name}, r); err != nil {
		t.Fatal(err)
	}

	return r
}

// eventCounts counts the events about the release by reason. Each must name
// the release, and none may be a repeat the recorder folded into a series.
// TargetStuck is left out: whether an envtest target waits past the short
// threshold depends on the machine's speed.
func (f *fixture) eventCounts(t *testing.T, r *cometv1alpha1.ReleaseAuthorization) (map[string]int, error) {
	t.Helper()
	var list eventsv1.EventList
	if err := f.List(t.Context(), &list, client.InNamespace(f.ns)); err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, e := range list.Items {
		if e.Regarding.UID != r.UID || e.Reason == eventTargetStuck {
			continue
		}
		if e.Series != nil {
			return nil, fmt.Errorf("event %s %s repeated %d times", e.Reason, e.Note, e.Series.Count)
		}
		if !strings.Contains(e.Note, "Release "+r.Name+" ") {
			return nil, fmt.Errorf("event %s %q does not name %s", e.Reason, e.Note, r.Name)
		}
		counts[e.Reason]++
	}

	return counts, nil
}

// wantEventsOnce waits for exactly these events about the release, then
// restarts the controller and checks that the new one, which holds nothing in
// memory, emits none of them again.
func (f *fixture) wantEventsOnce(t *testing.T, env *controllerEnv, name string, want map[string]int) {
	t.Helper()
	r := f.releaseNamed(t, name)
	check := func() error {
		got, err := f.eventCounts(t, r)
		if err != nil {
			return err
		}
		if !maps.Equal(got, want) {
			return fmt.Errorf("events about %s = %v, want %v", name, got, want)
		}

		return nil
	}
	eventually(t, check)
	env.restart(t)
	f.cached = env.cached
	f.patch(t, r, func() { metav1.SetMetaDataAnnotation(&r.ObjectMeta, "test.comet.datumapis.com/touch", "1") })
	// The new controller reconciles every release when it starts, and again
	// on the change. Nothing reports that it is done with them.
	time.Sleep(2 * time.Second)
	if err := check(); err != nil {
		t.Error(err)
	}
}

func testEventsComplete(t *testing.T, f *fixture, env *controllerEnv) {
	testDomainInOrder(t, f, env)
	f.wantEventsOnce(t, env, "release-1", map[string]int{
		eventReleaseStarted: 1, eventDomainStarted: 1, eventPromoted: 2, eventReleaseCompleted: 1,
	})
}

func testEventsRolledBack(t *testing.T, f *fixture, env *controllerEnv) {
	testDomainRolledBack(t, f, env)
	// Two promotions forward and one return.
	f.wantEventsOnce(t, env, "release-1", map[string]int{
		eventReleaseStarted: 1, eventDomainStarted: 1, eventPromoted: 3, eventDomainReturning: 1, eventDomainRolledBack: 1, eventReleaseFailed: 1,
	})
}

func testEventsSplit(t *testing.T, f *fixture, env *controllerEnv) {
	testDomainSplitFailedReturn(t, f, env)
	// The release stays outstanding, so the new controller reconciles it.
	f.wantEventsOnce(t, env, "release-1", map[string]int{
		eventReleaseStarted: 1, eventDomainStarted: 1, eventPromoted: 3, eventDomainReturning: 1, eventDomainSplit: 1, eventReleaseFailed: 1,
	})
}

// waitStuck waits until the release reports its target stuck with this reason.
func (f *fixture) waitStuck(t *testing.T, r *cometv1alpha1.ReleaseAuthorization, reason string) *metav1.Condition {
	t.Helper()
	var cond *metav1.Condition
	eventually(t, func() error {
		got := f.releaseNamed(t, r.Name)
		cond = meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionTargetStuck)
		if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != reason {
			return fmt.Errorf("TargetStuck = %+v, want True with %s", cond, reason)
		}

		return nil
	})

	return cond
}

// stuckEvents counts the TargetStuck events about the release.
func (f *fixture) stuckEvents(t *testing.T, r *cometv1alpha1.ReleaseAuthorization) int {
	t.Helper()
	var list eventsv1.EventList
	if err := f.List(t.Context(), &list, client.InNamespace(f.ns)); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range list.Items {
		if e.Regarding.UID == r.UID && e.Reason == eventTargetStuck {
			if e.Series != nil {
				t.Errorf("TargetStuck repeated %d times", e.Series.Count)
			}
			n++
		}
	}

	return n
}

func testStuckRecoveryConflict(t *testing.T, f *fixture, env *controllerEnv) {
	f.member(t, "element-1")
	r := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1"))
	f.waitEpoch(t, "element-1", 1)
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) {
		meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{
			Type: cometv1alpha1.DeploymentConditionRecoveryConflict, Status: metav1.ConditionTrue, Reason: cometv1alpha1.DeploymentReasonRecoveryConflict,
			Message: "the journal is bound to another deployment UID", ObservedGeneration: d.Generation,
		})
		reportRefusal(d, cometv1alpha1.DeploymentReasonRecoveryConflict)
	})
	cond := f.waitStuck(t, r, cometv1alpha1.DeploymentReasonRecoveryConflict)
	if !strings.Contains(cond.Message, "deployment element-1 ") || !strings.Contains(cond.Message, "bound to another deployment") {
		t.Errorf("TargetStuck message %q does not name the deployment and the agent's message", cond.Message)
	}
	eventually(t, func() error {
		if n := f.stuckEvents(t, r); n != 1 {
			return fmt.Errorf("%d TargetStuck events, want 1", n)
		}

		return nil
	})

	// A new controller reads the wait from status: a new reason shows, and no
	// event repeats.
	env.restart(t)
	f.cached = env.cached
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) {
		meta.RemoveStatusCondition(&d.Status.Conditions, cometv1alpha1.DeploymentConditionRecoveryConflict)
		reportRefusal(d, cometv1alpha1.DeploymentReasonEpochSpent)
	})
	f.waitStuck(t, r, cometv1alpha1.DeploymentReasonEpochSpent)
	time.Sleep(time.Second)
	if n := f.stuckEvents(t, r); n != 1 {
		t.Errorf("%d TargetStuck events after a restart, want 1", n)
	}

	// The target moves on.
	f.report(t, "element-1", applied)
	got := f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	if got.Status.TargetWait != nil || meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionTargetStuck) != nil {
		t.Errorf("status = %+v, want the wait cleared", got.Status)
	}
}
