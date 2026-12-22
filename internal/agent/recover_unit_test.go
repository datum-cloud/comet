// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// TestRollbackDeadline checks that the deadline uses the epoch's own settings
// only while the deployment holds them, and otherwise the longest allowed.
func TestRollbackDeadline(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	entry := &cometv1alpha1.JournalEpoch{Epoch: 2, UpdatedAt: at}
	at2 := func(epoch int64, uid string) *cometv1alpha1.ConfigDeployment {
		return &cometv1alpha1.ConfigDeployment{
			ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid)},
			Spec: cometv1alpha1.ConfigDeploymentSpec{ActivationEpoch: epoch, Activation: &cometv1alpha1.ActivationSettings{
				StabilizationSeconds: 60, ApplyTimeoutSeconds: 30,
			}},
		}
	}
	for _, tc := range []struct {
		name string
		d    *cometv1alpha1.ConfigDeployment
		want time.Duration
	}{
		{"at the epoch", at2(2, "a"), 91 * time.Second},
		{"at a later epoch", at2(3, "a"), maxRollbackDuration + time.Second},
		{"another deployment", at2(2, "b"), maxRollbackDuration + time.Second},
		{"no deployment", nil, maxRollbackDuration + time.Second},
	} {
		if got := rollbackDeadline(entry, tc.d, "a").Sub(at.Time); got != tc.want {
			t.Errorf("%s: deadline %s after the record, want %s", tc.name, got, tc.want)
		}
	}
}

func TestAdoptable(t *testing.T) {
	const digest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	applied := func(epoch int64) cometv1alpha1.ConfigDeploymentStatus {
		return cometv1alpha1.ConfigDeploymentStatus{AppliedEpoch: epoch, AppliedRevision: "leaf1-0123456789", AppliedDigest: digest, AppliedRenderedDigest: digest}
	}
	for _, tc := range []struct {
		name          string
		status        cometv1alpha1.ConfigDeploymentStatus
		managedFrom   int64
		rebind        bool
		commit, ignor bool
	}{
		{name: "above managedFromEpoch", status: applied(3), managedFrom: 2, commit: true},
		{name: "at managedFromEpoch", status: applied(2), managedFrom: 2, ignor: true},
		{name: "nothing committed", status: cometv1alpha1.ConfigDeploymentStatus{}},
		{name: "carried over by a rebind", status: cometv1alpha1.ConfigDeploymentStatus{}, rebind: true, ignor: true},
		{name: "rebound and committed since", status: applied(1), rebind: true, commit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &cometv1alpha1.ConfigDeployment{Status: tc.status}
			d.UID = "uid-d"
			d.Spec.ManagedFromEpoch = tc.managedFrom
			if tc.rebind {
				d.Spec.Rebind = &cometv1alpha1.Rebind{FromDeploymentUID: "uid-old"}
			}
			commit, ignored := adoptable(d, metav1.Now())
			if (commit != nil) != tc.commit || ignored != tc.ignor {
				t.Fatalf("adoptable = %+v, %v; want commit %v, ignored %v", commit, ignored, tc.commit, tc.ignor)
			}
			if commit != nil && (commit.DeploymentUID != "uid-d" || commit.Epoch != tc.status.AppliedEpoch || commit.Revision != tc.status.AppliedRevision) {
				t.Errorf("commit = %+v, want the reported one under the deployment's UID", commit)
			}
		})
	}
}

func TestEffectiveSource(t *testing.T) {
	journal := func(stage cometv1alpha1.ActivationStage) *cometv1alpha1.ActivationJournal {
		return &cometv1alpha1.ActivationJournal{Spec: cometv1alpha1.ActivationJournalSpec{Epochs: []cometv1alpha1.JournalEpoch{{Epoch: 2, Stage: stage}}}}
	}
	idle := func(int64) bool { return false }
	for _, tc := range []struct {
		name     string
		source   cometv1alpha1.ConfigSource
		journal  *cometv1alpha1.ActivationJournal
		applying func(int64) bool
		want     cometv1alpha1.ConfigSource
	}{
		{"managed", cometv1alpha1.ConfigSourceManaged, journal(cometv1alpha1.ActivationStageCommitted), idle, cometv1alpha1.ConfigSourceManaged},
		{"left with an epoch applied", cometv1alpha1.ConfigSourceBaseline, journal(cometv1alpha1.ActivationStageApplied), idle, cometv1alpha1.ConfigSourceManaged},
		{"left with an epoch failed", cometv1alpha1.ConfigSourceBaseline, journal(cometv1alpha1.ActivationStageApplyFailed), idle, cometv1alpha1.ConfigSourceManaged},
		{"left with a worker on a committed epoch", cometv1alpha1.ConfigSourceBaseline, journal(cometv1alpha1.ActivationStageCommitted),
			func(e int64) bool { return e == 2 }, cometv1alpha1.ConfigSourceManaged},
		{"left after recovery", cometv1alpha1.ConfigSourceBaseline, journal(cometv1alpha1.ActivationStageRecovered), idle, cometv1alpha1.ConfigSourceBaseline},
		{"shadow without a journal", cometv1alpha1.ConfigSourceShadow, nil, idle, cometv1alpha1.ConfigSourceShadow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &cometv1alpha1.ConfigDeployment{Spec: cometv1alpha1.ConfigDeploymentSpec{Source: tc.source, ActivationEpoch: 2}}
			if got := effectiveSource(d, tc.journal, tc.applying); got != tc.want {
				t.Errorf("effectiveSource = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestDegradedDetail(t *testing.T) {
	for _, reason := range []string{cometv1alpha1.DeploymentReasonNoEligibleRecovery, cometv1alpha1.DeploymentReasonRecoveryUnverified} {
		if got := degradedReason(degradedDetail(reason, "why")); got != reason {
			t.Errorf("degradedReason(degradedDetail(%s)) = %s", reason, got)
		}
	}
}

func TestSettled(t *testing.T) {
	j := &cometv1alpha1.ActivationJournal{Spec: cometv1alpha1.ActivationJournalSpec{Epochs: []cometv1alpha1.JournalEpoch{
		{Epoch: 1, Stage: cometv1alpha1.ActivationStageCommitted},
		{Epoch: 2, Stage: cometv1alpha1.ActivationStageApplied, Detail: "the peer dropped"},
	}}}
	out, err := settled(j, 2, cometv1alpha1.ActivationStageRecovered, "", metav1.Now())
	if err != nil {
		t.Fatal(err)
	}
	if e := journalEpoch(out, 2); e.Stage != cometv1alpha1.ActivationStageRecovered || e.Detail != "the peer dropped" {
		t.Errorf("epoch 2 = %+v, want Recovered with the failure's detail", e)
	}
	if _, err := settled(j, 1, cometv1alpha1.ActivationStageDegraded, "why", metav1.Now()); !errors.Is(err, errStage) {
		t.Errorf("settling a committed epoch: %v, want errStage", err)
	}
}

// idleApplier applies nothing and holds no epoch.
type idleApplier struct{}

func (idleApplier) Apply(context.Context, *Activation) error  { return nil }
func (idleApplier) Applying(types.NamespacedName, int64) bool { return false }

// TestUnfinished checks which Accepted epochs with no worker the agent
// records as ApplyFailed: one Accepted at its first read of the journal and
// one it accepted itself at once, and one another agent accepted since only
// after acceptedDeadline.
func TestUnfinished(t *testing.T) {
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	key := types.NamespacedName{Namespace: "comet-system", Name: "leaf1"}
	d := &cometv1alpha1.ConfigDeployment{
		ObjectMeta: metav1.ObjectMeta{UID: "uid-d"},
		Spec: cometv1alpha1.ConfigDeploymentSpec{ActivationEpoch: 2, Activation: &cometv1alpha1.ActivationSettings{
			StabilizationSeconds: 60, ApplyTimeoutSeconds: 30,
		}},
	}
	journal := func(uid types.UID, stages ...cometv1alpha1.ActivationStage) *cometv1alpha1.ActivationJournal {
		j := &cometv1alpha1.ActivationJournal{ObjectMeta: metav1.ObjectMeta{UID: uid}, Spec: cometv1alpha1.ActivationJournalSpec{DeploymentUID: "uid-d"}}
		for i, stage := range stages {
			j.Spec.Epochs = append(j.Spec.Epochs, cometv1alpha1.JournalEpoch{Epoch: int64(i + 1), Stage: stage, UpdatedAt: metav1.NewTime(at)})
		}

		return j
	}
	newReconciler := func() (*activationReconciler, *clocktesting.FakeClock) {
		clk := clocktesting.NewFakeClock(at)

		return &activationReconciler{clock: clk, config: activationConfig{applier: idleApplier{}}}, clk
	}
	failed := func(t *testing.T, r *activationReconciler, j *cometv1alpha1.ActivationJournal, want []int64, wantWait time.Duration) {
		t.Helper()
		next, epochs, wait, err := r.unfinished(key, d, j, "leaf1")
		if err != nil {
			t.Fatal(err)
		}
		if len(epochs) != len(want) || (len(want) > 0 && epochs[0] != want[0]) || (next == nil) != (len(want) == 0) {
			t.Errorf("unfinished recorded epochs %v as ApplyFailed, want %v", epochs, want)
		}
		if wait != wantWait {
			t.Errorf("unfinished waits %s, want %s", wait, wantWait)
		}
	}
	committed, accepted := cometv1alpha1.ActivationStageCommitted, cometv1alpha1.ActivationStageAccepted

	t.Run("accepted at the first read", func(t *testing.T) {
		r, _ := newReconciler()
		failed(t, r, journal("j1", committed, accepted), []int64{2}, 0)
	})
	t.Run("accepted by another agent since", func(t *testing.T) {
		r, clk := newReconciler()
		failed(t, r, journal("j1", committed), nil, 0)
		// Two apply timeouts, one for the peer read before the Set and one
		// for the Set, the lease duration, and a second for the recorded
		// time's precision.
		window := 2*30*time.Second + 15*time.Second + time.Second
		failed(t, r, journal("j1", committed, accepted), nil, window)
		clk.Step(window - time.Millisecond)
		failed(t, r, journal("j1", committed, accepted), nil, time.Millisecond)
		clk.Step(time.Millisecond)
		failed(t, r, journal("j1", committed, accepted), []int64{2}, 0)
	})
	t.Run("accepted by another agent at an earlier epoch", func(t *testing.T) {
		r, _ := newReconciler()
		failed(t, r, journal("j1"), nil, 0)
		// The deployment has moved on, so the longest apply timeout counts.
		failed(t, r, journal("j1", accepted), nil, 2*maxApplyTimeout+16*time.Second)
	})
	t.Run("accepted by this agent", func(t *testing.T) {
		r, _ := newReconciler()
		failed(t, r, journal("j1", committed), nil, 0)
		r.acceptedOwn(key, "j1", 2)
		failed(t, r, journal("j1", committed, accepted), []int64{2}, 0)
	})
	t.Run("a new journal", func(t *testing.T) {
		r, _ := newReconciler()
		failed(t, r, journal("j1", committed), nil, 0)
		// A journal with another UID is read for the first time.
		failed(t, r, journal("j2", committed, accepted), []int64{2}, 0)
	})
}

// TestRequeueAt checks that a reconcile with nothing else to return is queued
// again at the deadline of an epoch another agent accepted.
func TestRequeueAt(t *testing.T) {
	failed, baseline := errors.New("failed"), errors.New("baseline")
	for _, tc := range []struct {
		name        string
		result      reconcile.Result
		err         error
		baselineErr error
		deadline    time.Duration
		want        reconcile.Result
		wantErr     error
	}{
		{name: "nothing to do", want: reconcile.Result{}},
		{name: "a deadline", deadline: time.Minute, want: reconcile.Result{RequeueAfter: time.Minute}},
		{name: "an error", err: failed, deadline: time.Minute, wantErr: failed},
		{name: "a result of its own", result: reconcile.Result{RequeueAfter: time.Second}, deadline: time.Minute, want: reconcile.Result{RequeueAfter: time.Second}},
		{name: "a failed baseline comparison", baselineErr: baseline, wantErr: baseline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := requeueAt(tc.result, tc.err, tc.baselineErr, tc.deadline)
			if got != tc.want || !errors.Is(err, tc.wantErr) || (err == nil) != (tc.wantErr == nil) {
				t.Errorf("requeueAt = %+v, %v; want %+v, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}
