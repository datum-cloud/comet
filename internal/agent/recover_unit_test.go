// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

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
