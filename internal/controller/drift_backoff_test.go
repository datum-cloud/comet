// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/events"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

func TestRestoreDelay(t *testing.T) {
	for count, want := range map[int32]time.Duration{
		-1: 0, 0: 0, 1: 5 * time.Minute, 2: 10 * time.Minute, 3: 20 * time.Minute, 4: 40 * time.Minute,
		5: time.Hour, 6: time.Hour, 1 << 30: time.Hour,
	} {
		if got := restoreDelay(count); got != want {
			t.Errorf("delay after %d restores = %s, want %s", count, got, want)
		}
	}
}

// restoredMember is a drifted member whose status records count restores in
// a row, the last at this epoch and time.
func restoredMember(count int32, epoch int64, at time.Time) (*targetObjects, *cometv1alpha1.ActivationJournal) {
	m, journal := driftedMember("element-1")
	m.deployment.Status.DriftRestore = &cometv1alpha1.DriftRestoreRecord{Count: count, Epoch: epoch, LastPromotedAt: metav1.NewTime(at)}

	return m, journal
}

func TestRestoreWait(t *testing.T) {
	now := time.Unix(1700000000, 0)
	m, _ := driftedMember("element-1")
	if got := restoreWait(m.deployment, now); got != 0 {
		t.Errorf("wait with no record = %s, want none", got)
	}
	for name, tc := range map[string]struct {
		count int32
		since time.Duration
		want  time.Duration
	}{
		"count reset":            {0, time.Second, 0},
		"right after the first":  {1, 0, 5 * time.Minute},
		"partway":                {1, 2 * time.Minute, 3 * time.Minute},
		"at the deadline":        {1, 5 * time.Minute, 0},
		"long after":             {3, 3 * time.Hour, 0},
		"after the third":        {3, time.Minute, 19 * time.Minute},
		"at the ceiling":         {9, time.Minute, 59 * time.Minute},
		"the controller's clock": {2, -time.Minute, 11 * time.Minute},
	} {
		m, _ := restoredMember(tc.count, 1, now.Add(-tc.since))
		if got := restoreWait(m.deployment, now); got != tc.want {
			t.Errorf("%s: wait = %s, want %s", name, got, tc.want)
		}
	}
}

// TestCountRestore changes one thing at a time in a deployment whose epoch 2
// was the second restore in a row.
func TestCountRestore(t *testing.T) {
	now := time.Unix(1700000000, 0)
	last := now.Add(-time.Hour)
	record := func(count int32, epoch int64, at time.Time) *cometv1alpha1.DriftRestoreRecord {
		return &cometv1alpha1.DriftRestoreRecord{Count: count, Epoch: epoch, LastPromotedAt: metav1.NewTime(at)}
	}
	type dep = *cometv1alpha1.ConfigDeployment
	driftFree := func(since time.Duration) func(dep) {
		return func(d dep) {
			meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{
				Type: cometv1alpha1.DeploymentConditionDrifted, Status: metav1.ConditionFalse, Reason: "MatchesCommitted", LastTransitionTime: metav1.NewTime(now.Add(-since)),
			})
			d.Status.Drift = nil
		}
	}
	for name, tc := range map[string]struct {
		change   func(dep)
		restored bool
		want     *cometv1alpha1.DriftRestoreRecord
		wait     time.Duration
	}{
		"the restore already counted": {func(dep) {}, true, record(2, 2, last), 0},
		"its commit":                  {applied, true, record(2, 2, last), 0},
		"the next restore":            {func(d dep) { d.Spec.ActivationEpoch = 3 }, true, record(3, 3, now), 0},
		"the next restore, after an unseen release": {func(d dep) {
			d.Spec.ActivationEpoch = 3
			applied(d)
			d.Spec.ActivationEpoch = 4
		}, true, record(1, 4, now), 0},
		"the first restore":                          {func(d dep) { d.Status.DriftRestore = nil }, true, record(1, 2, now), 0},
		"the first restore after a reset":            {func(d dep) { d.Status.DriftRestore = record(0, 1, last) }, true, record(1, 2, now), 0},
		"no record and no restore":                   {func(d dep) { d.Status.DriftRestore = nil }, false, nil, 0},
		"a release promoted, not committed":          {func(d dep) { d.Spec.ActivationEpoch = 3 }, false, record(2, 2, last), 0},
		"a release committed":                        {func(d dep) { d.Spec.ActivationEpoch = 3; applied(d) }, false, record(0, 2, last), 0},
		"a release committed, already reset":         {func(d dep) { d.Spec.ActivationEpoch = 3; applied(d); d.Status.DriftRestore = record(0, 2, last) }, false, record(0, 2, last), 0},
		"free of drift for an hour":                  {driftFree(time.Hour), true, record(2, 2, last), 23 * time.Hour},
		"free of drift a second short of the window": {driftFree(restoreResetWindow - time.Second), true, record(2, 2, last), time.Second},
		"free of drift for the window":               {driftFree(restoreResetWindow), true, record(0, 2, last), 0},
		"reset, and still its restore's epoch":       {func(d dep) { driftFree(restoreResetWindow)(d); d.Status.DriftRestore = record(0, 2, last) }, true, record(0, 2, last), 0},
		"Drifted for longer than the window": {func(d dep) {
			meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionDrifted).LastTransitionTime = metav1.NewTime(now.Add(-2 * restoreResetWindow))
		}, true, record(2, 2, last), 0},
		"off Managed, with no Drifted condition": {func(d dep) {
			meta.RemoveStatusCondition(&d.Status.Conditions, cometv1alpha1.DeploymentConditionDrifted)
		}, true, record(2, 2, last), 0},
	} {
		t.Run(name, func(t *testing.T) {
			m, _ := restoredMember(2, 2, last)
			d := m.deployment
			d.Spec.ActivationEpoch = 2
			tc.change(d)
			got, wait := countRestore(d, tc.restored, now)
			if !equality.Semantic.DeepEqual(got, tc.want) || wait != tc.wait {
				t.Errorf("record = %+v and wait %s, want %+v and %s", got, wait, tc.want, tc.wait)
			}
		})
	}
}

// TestRestoreDelayed runs a DriftRestore at a deployment whose last restore
// was recorded now: it asks to run again at the deadline, warns once, and
// promotes then.
func TestRestoreDelayed(t *testing.T) {
	clk := time.Unix(1700000000, 0)
	m, journal := restoredMember(1, 1, clk)
	stageRevision(m.deployment, m.revision, cometv1alpha1.ChangeClassNonDisruptive)
	a := standingRestore(byNames("element-1"))
	objects := append(m.list(), restorePolicy(a.Name), journal, a)
	w := newRollout(objects...)
	recorder := events.NewFakeRecorder(10)
	w.r.events = recorder

	for range 2 {
		if got := w.step(t, a); got != 5*time.Minute {
			t.Fatalf("requeue after %s, want 5m", got)
		}
	}
	w.epoch(t, "element-1", 1)
	if got := drain(recorder); !slices.Equal(got, []string{eventRestoreDelayed}) {
		t.Errorf("events = %v, want one %s", got, eventRestoreDelayed)
	}

	w.clk.Step(5*time.Minute - time.Second)
	if got := w.step(t, a); got != time.Second {
		t.Fatalf("requeue after %s, want 1s", got)
	}
	w.epoch(t, "element-1", 1)
	w.clk.Step(time.Second)
	if got := w.step(t, a); got != 0 {
		t.Errorf("requeue after %s, want none after the promotion", got)
	}
	w.epoch(t, "element-1", 2)
	if got := drain(recorder); !slices.Equal(got, []string{eventRestoreStarted}) {
		t.Errorf("events = %v, want one %s", got, eventRestoreStarted)
	}
}

func TestCheckDeploymentStatus(t *testing.T) {
	deployment := func(status map[string]any) *unstructured.Unstructured {
		o := &unstructured.Unstructured{Object: map[string]any{}}
		if status != nil {
			o.Object["status"] = status
		}

		return o
	}
	record := func(count int64) map[string]any {
		return map[string]any{"count": count, "epoch": int64(2), "lastPromotedAt": "2026-01-01T00:00:00Z"}
	}
	with := func(record map[string]any, epoch int64) map[string]any {
		status := map[string]any{"appliedEpoch": epoch}
		if record != nil {
			status["driftRestore"] = record
		}

		return status
	}
	for name, tc := range map[string]struct {
		before, after     map[string]any
		controller, agent bool
	}{
		"nothing changed":                              {with(record(1), 1), with(record(1), 1), false, false},
		"no status at all":                             {nil, nil, false, false},
		"the record set on an empty status":            {nil, map[string]any{"driftRestore": record(1)}, false, true},
		"the record set":                               {with(nil, 1), with(record(1), 1), false, true},
		"the record changed":                           {with(record(1), 1), with(record(2), 1), false, true},
		"the record removed":                           {with(record(1), 1), with(nil, 1), false, true},
		"another field changed":                        {with(record(1), 1), with(record(1), 2), true, false},
		"another field set on an empty status":         {nil, with(nil, 1), true, false},
		"the record and another field changed":         {with(record(1), 1), with(record(2), 2), true, true},
		"the record set and every other field removed": {with(nil, 1), map[string]any{"driftRestore": record(1)}, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			before, after := deployment(tc.before), deployment(tc.after)
			if err := checkDeploymentStatus(true, before, after); (err != nil) != tc.controller {
				t.Errorf("by the controller: error = %v, want refused = %t", err, tc.controller)
			}
			if err := checkDeploymentStatus(false, before, after); (err != nil) != tc.agent {
				t.Errorf("by the agent: error = %v, want refused = %t", err, tc.agent)
			}
		})
	}
}
