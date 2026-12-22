// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

const (
	withdrawnPrefix = "192.0.2.0/24"
	keptPrefix      = "198.51.100.0/24"
)

// originating is a member that has a revision with both prefixes committed, and
// whose agent has staged one that only withdraws the first.
func originating(t *testing.T, name string) *targetObjects {
	t.Helper()
	m := member(name)
	m.previous = revisionOf(m.element, "b")
	setResources(t, m.previous, network(withdrawnPrefix, keptPrefix), cometv1alpha1.InterfaceSpec{Name: "uplink-1"})
	setResources(t, m.revision, network(keptPrefix), cometv1alpha1.InterfaceSpec{Name: "uplink-1"})
	m.commit(m.previous)
	stageRevision(m.deployment, m.revision, cometv1alpha1.ChangeClassNonDisruptive)

	return m
}

// withdrawalOf is an EmergencyWithdrawal of the first prefix at each member.
func withdrawalOf(name string, sequence int64, members ...*targetObjects) *cometv1alpha1.ReleaseAuthorization {
	w := testRelease(name, sequence, members...)
	w.Spec.Type, w.Spec.WithdrawnPrefixes = cometv1alpha1.ReleaseTypeEmergencyWithdrawal, []string{withdrawnPrefix}

	return w
}

func inPhase(r *cometv1alpha1.ReleaseAuthorization, phase cometv1alpha1.ReleasePhase) *cometv1alpha1.ReleaseAuthorization {
	r.Status.Phase = phase
	if started(r) {
		r.Status.StartedAt = &metav1.Time{Time: time.Unix(1600000000, 0)}
	}

	return r
}

// TestWithdrawalChange changes one thing at a time in a target that only
// withdraws the prefix.
func TestWithdrawalChange(t *testing.T) {
	type (
		rel = *cometv1alpha1.ReleaseAuthorization
		obj = *targetObjects
	)
	uplink := cometv1alpha1.InterfaceSpec{Name: "uplink-1"}
	const (
		notOnly = cometv1alpha1.ReleaseReasonNotOnlyWithdrawal
		still   = cometv1alpha1.ReleaseReasonPrefixNotWithdrawn
	)
	resources := func(specs ...any) func(rel, obj) {
		return func(_ rel, o obj) { setResources(t, o.revision, specs...) }
	}
	revoked := func(n int) func(rel, obj) {
		return func(_ rel, o obj) {
			o.deployment.Spec.Recovery = &cometv1alpha1.Recovery{}
			for i := range n {
				o.deployment.Spec.Recovery.RevokedPrefixes = append(o.deployment.Spec.Recovery.RevokedPrefixes, fmt.Sprintf("203.0.113.%d/32", i))
			}
		}
	}
	for name, tc := range map[string]struct {
		change func(rel, obj)
		want   string
	}{
		"only the withdrawal": {func(rel, obj) {}, ""},
		"the whole network": {func(_ rel, o obj) {
			setResources(t, o.previous, uplink, network(withdrawnPrefix))
			setResources(t, o.revision, uplink)
		}, ""},
		"a prefix inside the withdrawn one": {func(_ rel, o obj) {
			setResources(t, o.previous, network("192.0.2.128/25", keptPrefix), uplink)
		}, ""},
		"other prefixes in another order": {func(_ rel, o obj) {
			setResources(t, o.previous, network("203.0.113.0/24", withdrawnPrefix, keptPrefix), uplink)
			setResources(t, o.revision, network(keptPrefix, "203.0.113.0/24"), uplink)
		}, ""},
		"the revision it has, without the prefix": {func(r rel, o obj) {
			o.previous = o.revision
			o.commit(o.revision)
		}, ""},
		"still originated":                {resources(network(withdrawnPrefix, keptPrefix), uplink), still},
		"part of it still originated":     {resources(network("192.0.2.128/25", keptPrefix), uplink), still},
		"an interface changed":            {resources(network(keptPrefix), cometv1alpha1.InterfaceSpec{Name: "uplink-2"}), notOnly},
		"an interface removed":            {resources(network(keptPrefix)), notOnly},
		"an interface added":              {resources(network(keptPrefix), uplink, uplink), notOnly},
		"another prefix withdrawn too":    {resources(network("203.0.113.0/24"), uplink), notOnly},
		"another prefix added":            {resources(network(keptPrefix, "203.0.113.0/24"), uplink), notOnly},
		"the network's policy changed":    {resources(cometv1alpha1.BGPNetworkSpec{Prefixes: []cometv1alpha1.IPPrefix{keptPrefix}, PolicyRef: &cometv1alpha1.LocalObjectRef{Name: "policy-1"}}, uplink), notOnly},
		"hardware replaced":               {func(_ rel, o obj) { o.previous.Spec.Target.Serial = "SN0000" }, notOnly},
		"another platform":                {func(_ rel, o obj) { o.previous.Spec.Platform.Name = "router-os-2" }, notOnly},
		"another semantics version":       {func(_ rel, o obj) { o.previous.Spec.Platform.SemanticsVersion = "0.9.0" }, notOnly},
		"nothing committed":               {func(_ rel, o obj) { o.deployment.Status.AppliedEpoch = 0 }, cometv1alpha1.ReleaseReasonNotCommitted},
		"committed before it returned":    {func(_ rel, o obj) { o.deployment.Spec.ManagedFromEpoch = 1 }, cometv1alpha1.ReleaseReasonNotCommitted},
		"the committed revision is gone":  {func(_ rel, o obj) { o.previous = nil }, cometv1alpha1.ReleaseReasonRevisionNotFound},
		"degraded":                        {func(_ rel, o obj) { failOver(o, cometv1alpha1.ActivationStageDegraded) }, cometv1alpha1.ReleaseReasonDeploymentDegraded},
		"an epoch in flight":              {func(_ rel, o obj) { failOver(o, cometv1alpha1.ActivationStageApplied) }, ""},
		"a failed epoch being recovered":  {func(_ rel, o obj) { failOver(o, cometv1alpha1.ActivationStageApplyFailed) }, ""},
		"63 other prefixes revoked":       {revoked(63), ""},
		"64 other prefixes revoked":       {revoked(64), cometv1alpha1.ReleaseReasonTooManyRevokedPrefixes},
		"64 prefixes revoked, this among": {func(r rel, o obj) { revoked(63)(r, o); o.revoke(withdrawnPrefix) }, ""},
	} {
		t.Run(name, func(t *testing.T) {
			m := originating(t, "element-1")
			w := withdrawalOf("withdrawal-1", 1, m)
			tc.change(w, m)
			wantRefusal(t, checkTarget(w, &w.Spec.Deployments[0], m), tc.want)
			// A Release may change anything.
			w.Spec.Type, w.Spec.WithdrawnPrefixes = cometv1alpha1.ReleaseTypeRelease, nil
			wantRefusal(t, checkTarget(w, &w.Spec.Deployments[0], m), "")
		})
	}
}

// failOver promotes another revision over the member's commit and reports how
// far it got.
func failOver(o *targetObjects, stage cometv1alpha1.ActivationStage) {
	activate(o.deployment, revisionOf(o.element, "c"), 2, "earlier-uid")
	reportStage(o.deployment, stage)
}

func (o *targetObjects) revoke(prefixes ...string) {
	if o.deployment.Spec.Recovery == nil {
		o.deployment.Spec.Recovery = &cometv1alpha1.Recovery{}
	}
	o.deployment.Spec.Recovery.RevokedPrefixes = append(o.deployment.Spec.Recovery.RevokedPrefixes, prefixes...)
	// The promotion that revoked them is the active one, or the first.
	epoch := max(o.deployment.Spec.ActivationEpoch, 1)
	for _, p := range prefixes {
		o.deployment.Spec.Recovery.Revocations = append(o.deployment.Spec.Recovery.Revocations, cometv1alpha1.Revocation{Prefix: p, Epoch: epoch})
	}
}

// TestWithdrawalStart checks what a withdrawal waits for.
func TestWithdrawalStart(t *testing.T) {
	const (
		pending   = cometv1alpha1.ReleasePhasePending
		cancelled = cometv1alpha1.ReleasePhaseCancelled
		begun     = cometv1alpha1.ReleasePhaseStarted
		failed    = cometv1alpha1.ReleasePhaseFailed
		waits     = cometv1alpha1.ReleaseReasonWaitingForRelease
		promoting = cometv1alpha1.ReleaseReasonPromoting
	)
	release := func(sequence int64, phase cometv1alpha1.ReleasePhase) *cometv1alpha1.ReleaseAuthorization {
		return inPhase(testRelease("release-9", sequence, member("element-9")), phase)
	}
	withdrawal := func(sequence int64, phase cometv1alpha1.ReleasePhase) *cometv1alpha1.ReleaseAuthorization {
		return inPhase(withdrawalOf("withdrawal-9", sequence, member("element-9")), phase)
	}
	verified := withdrawal(1, failed)
	verified.Status.RecoveryVerified = true
	for name, tc := range map[string]struct {
		other  *cometv1alpha1.ReleaseAuthorization
		change func(*cometv1alpha1.ReleaseAuthorization)
		phase  cometv1alpha1.ReleasePhase
		reason string
	}{
		"a release is started":              {other: release(1, begun), phase: begun, reason: promoting},
		"a release with a higher sequence":  {other: release(3, begun), phase: begun, reason: promoting},
		"a release failed":                  {other: release(1, failed), phase: begun, reason: promoting},
		"a release is pending":              {other: release(1, pending), phase: begun, reason: promoting},
		"a withdrawal is started":           {other: withdrawal(1, begun), phase: pending, reason: waits},
		"a higher withdrawal is started":    {other: withdrawal(3, begun), phase: pending, reason: waits},
		"a withdrawal is unknown":           {other: withdrawal(1, cometv1alpha1.ReleasePhaseUnknown), phase: pending, reason: waits},
		"a withdrawal failed":               {other: withdrawal(1, failed), phase: begun, reason: promoting},
		"a higher withdrawal failed":        {other: withdrawal(3, failed), phase: begun, reason: promoting},
		"a withdrawal failed and recovered": {other: verified, phase: begun, reason: promoting},
		"a withdrawal completed":            {other: withdrawal(1, cometv1alpha1.ReleasePhaseCompleted), phase: begun, reason: promoting},
		"a higher withdrawal completed":     {other: withdrawal(3, cometv1alpha1.ReleasePhaseCompleted), phase: begun, reason: promoting},
		"a lower withdrawal is pending":     {other: withdrawal(1, pending), phase: pending, reason: waits},
		"a higher withdrawal is pending":    {other: withdrawal(3, pending), phase: begun, reason: promoting},
		"the deadline has passed": {change: func(w *cometv1alpha1.ReleaseAuthorization) {
			w.Spec.StartDeadline = &metav1.Time{Time: time.Unix(1700000000, 0)}
		}, phase: cancelled, reason: cometv1alpha1.ReleaseReasonStartDeadlinePassed},
		"a target would change more": {change: func(w *cometv1alpha1.ReleaseAuthorization) {
			w.Spec.WithdrawnPrefixes = []string{"203.0.113.0/24"}
		}, phase: cancelled, reason: cometv1alpha1.ReleaseReasonNotOnlyWithdrawal},
	} {
		t.Run(name, func(t *testing.T) {
			m := originating(t, "element-1")
			w := withdrawalOf("withdrawal-1", 2, m)
			if tc.change != nil {
				tc.change(w)
			}
			objects := append(members(m), m.previous, w)
			if tc.other != nil {
				objects = append(objects, tc.other)
			}
			run := newRollout(objects...)
			run.step(t, w)
			run.step(t, w)
			run.want(t, w, tc.phase, tc.reason)
			run.epoch(t, "element-1", 1)
		})
	}
}

// TestWithdrawalBesideRelease withdraws a prefix at one of a release's targets
// while the release is on another.
func TestWithdrawalBesideRelease(t *testing.T) {
	one, two, three := originating(t, "element-1"), originating(t, "element-2"), originating(t, "element-3")
	release := testRelease("release-1", 1, one, two, three)
	withdrawn := revisionOf(two.element, "c")
	withdrawn.Spec.Configuration = two.revision.Spec.Configuration
	w := newRollout(append(members(one, two, three), one.previous, two.previous, three.previous, withdrawn, release)...)
	w.begin(t, release)
	w.epoch(t, "element-1", 2)

	two.revision = withdrawn
	withdrawal := withdrawalOf("withdrawal-1", 2, two)
	if err := w.Create(t.Context(), withdrawal); err != nil {
		t.Fatal(err)
	}
	w.change(t, "element-2", func(d *cometv1alpha1.ConfigDeployment) {
		stageRevision(d, withdrawn, cometv1alpha1.ChangeClassNonDisruptive)
	})
	w.begin(t, withdrawal)
	w.want(t, withdrawal, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForActivation)
	w.epoch(t, "element-2", 1)

	// The release's target commits first, and the release then stands back.
	w.change(t, "element-1", applied)
	w.step(t, release)
	w.want(t, release, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForRelease)
	w.epoch(t, "element-2", 1)
	w.step(t, withdrawal)
	w.epoch(t, "element-2", 2)
	if r := w.deployment(t, "element-2").Spec.Recovery; r == nil || r.TargetRevisionRef != nil || !slices.Equal(r.RevokedPrefixes, []string{withdrawnPrefix}) {
		t.Errorf("recovery = %+v, want no target and %s revoked", r, withdrawnPrefix)
	}
	w.step(t, release)
	w.want(t, release, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForRelease)
	w.epoch(t, "element-3", 1)

	w.change(t, "element-2", applied)
	w.step(t, withdrawal)
	w.want(t, withdrawal, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	w.step(t, release)
	w.epoch(t, "element-3", 2)
	w.change(t, "element-3", applied)
	w.step(t, release)
	got := w.want(t, release, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	if active := activeRevision(w.deployment(t, "element-2")); active != withdrawn.Name {
		t.Errorf("active revision of element-2 = %s, want the withdrawal's %s", active, withdrawn.Name)
	}
	message := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing).Message
	if want := "2 of 3 targets committed; left to an emergency withdrawal: element-2"; message != want {
		t.Errorf("message = %q, want %q", message, want)
	}
}

// TestWithdrawalOvertaken has the release commit another revision at the
// withdrawal's target after the withdrawal started. The withdrawal would now
// undo that change too.
func TestWithdrawalOvertaken(t *testing.T) {
	m := originating(t, "element-1")
	released := revisionOf(m.element, "c")
	setResources(t, released, network(withdrawnPrefix, keptPrefix), cometv1alpha1.InterfaceSpec{Name: "uplink-2"})
	activate(m.deployment, released, 2, "release-1-uid")
	release := inPhase(testRelease("release-1", 1, m), cometv1alpha1.ReleasePhaseStarted)
	release.Spec.Deployments[0].Revision = released.Name
	withdrawal := withdrawalOf("withdrawal-1", 2, m)
	w := newRollout(append(members(m), m.previous, released, release, withdrawal)...)
	w.begin(t, withdrawal)
	w.want(t, withdrawal, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForActivation)
	w.change(t, "element-1", applied)
	w.step(t, withdrawal)
	if got := w.want(t, withdrawal, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonNotOnlyWithdrawal); !got.Status.RecoveryVerified {
		t.Error("recovery is not verified, though the withdrawal touched nothing")
	}
	w.epoch(t, "element-1", 2)
}

// TestFailedWithdrawal follows a withdrawal whose target fails, which has no
// recovery target, until the element is back on the baseline.
func TestFailedWithdrawal(t *testing.T) {
	one, two := originating(t, "element-1"), originating(t, "element-2")
	release := inPhase(testRelease("release-1", 1, two), cometv1alpha1.ReleasePhaseStarted)
	withdrawal := withdrawalOf("withdrawal-1", 2, one)
	w := newRollout(append(members(one, two), one.previous, two.previous, release, withdrawal)...)
	w.begin(t, withdrawal)
	w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageDegraded) })
	w.step(t, withdrawal)
	if got := w.want(t, withdrawal, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonTargetFailed); got.Status.RecoveryVerified {
		t.Error("recovery is verified on a Degraded element")
	}
	w.step(t, release)
	w.want(t, release, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForRelease)
	w.epoch(t, "element-2", 1)

	w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { d.Spec.Source, d.Status.EffectiveSource = baseline, baseline })
	w.step(t, withdrawal)
	if got := w.want(t, withdrawal, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonTargetFailed); !got.Status.RecoveryVerified {
		t.Error("recovery is not verified after the element was handed back")
	}
	w.step(t, release)
	w.epoch(t, "element-2", 2)
}

// TestWithdrawalAfterFailedOne withdraws the prefix at the element that a
// failed withdrawal never reached, while the one it failed on is still
// recovering and then Degraded. A release waits for both.
func TestWithdrawalAfterFailedOne(t *testing.T) {
	one, two := originating(t, "element-1"), originating(t, "element-2")
	first := withdrawalOf("withdrawal-1", 1, one, two)
	second := withdrawalOf("withdrawal-2", 2, two)
	again := withdrawalOf("withdrawal-3", 3, one)
	release := testRelease("release-4", 4, two)
	w := newRollout(append(members(one, two), one.previous, two.previous, first, second, again, release)...)
	w.begin(t, first)
	w.epoch(t, "element-1", 2)
	w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageApplyFailed) })
	w.step(t, first)
	w.want(t, first, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonTargetFailed)

	w.begin(t, second)
	w.want(t, second, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForActivation)
	w.epoch(t, "element-2", 1)
	w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageDegraded) })
	w.step(t, second)
	w.epoch(t, "element-2", 2)
	w.change(t, "element-2", applied)
	w.step(t, second)
	w.want(t, second, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	w.step(t, again)
	w.step(t, again)
	w.want(t, again, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonDeploymentDegraded)
	w.epoch(t, "element-1", 2)

	w.step(t, release)
	w.step(t, release)
	w.want(t, release, cometv1alpha1.ReleasePhasePending, cometv1alpha1.ReleaseReasonWaitingForRelease)
	w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { d.Spec.Source, d.Status.EffectiveSource = baseline, baseline })
	w.step(t, first)
	w.step(t, release)
	w.want(t, release, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonPromoting)
}

// TestWithdrawalsBesideRelease has one withdrawal fail and the next complete
// beside a running release, which stands back until the first is recovered.
func TestWithdrawalsBesideRelease(t *testing.T) {
	one, two, three := originating(t, "element-1"), originating(t, "element-2"), originating(t, "element-3")
	release := inPhase(testRelease("release-1", 1, three), cometv1alpha1.ReleasePhaseStarted)
	failed := inPhase(withdrawalOf("withdrawal-1", 2, one), cometv1alpha1.ReleasePhaseFailed)
	second := withdrawalOf("withdrawal-2", 3, two)
	activate(one.deployment, one.revision, 2, string(failed.UID))
	reportStage(one.deployment, cometv1alpha1.ActivationStageDegraded)
	w := newRollout(append(members(one, two, three), one.previous, two.previous, three.previous, release, failed, second)...)
	w.begin(t, second)
	w.epoch(t, "element-2", 2)
	w.change(t, "element-2", applied)
	w.step(t, second)
	w.want(t, second, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	w.step(t, release)
	w.want(t, release, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForRelease)
	w.epoch(t, "element-3", 1)
	w.change(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { d.Spec.Source, d.Status.EffectiveSource = baseline, baseline })
	w.step(t, failed)
	w.step(t, release)
	w.epoch(t, "element-3", 2)
}

// TestWithdrawalPromotesCommitted checks that a withdrawal promotes a revision
// that is committed already, because the promotion also revokes the prefix.
func TestWithdrawalPromotesCommitted(t *testing.T) {
	m := originating(t, "element-1")
	m.commit(m.revision)
	withdrawal := withdrawalOf("withdrawal-1", 1, m)
	w := newRollout(append(members(m), withdrawal)...)
	w.begin(t, withdrawal)
	w.epoch(t, "element-1", 2)
	if r := w.deployment(t, "element-1").Spec.Recovery; r == nil || !slices.Equal(r.RevokedPrefixes, []string{withdrawnPrefix}) {
		t.Errorf("recovery = %+v, want %s revoked", r, withdrawnPrefix)
	}
}

// TestSuperseded checks when an epoch under a withdrawal settles a release's
// target.
func TestSuperseded(t *testing.T) {
	nothing := func(*cometv1alpha1.ConfigDeployment) {}
	for name, tc := range map[string]struct {
		after  time.Duration
		epoch  string
		report func(*cometv1alpha1.ConfigDeployment)
		want   targetState
	}{
		"committed after the release started":  {time.Second, "withdrawal-1-uid", applied, targetSuperseded},
		"committed before the release started": {-time.Second, "withdrawal-1-uid", applied, targetWaiting},
		"in flight":                            {time.Second, "withdrawal-1-uid", nothing, targetWaiting},
		"refused": {time.Second, "withdrawal-1-uid", func(d *cometv1alpha1.ConfigDeployment) {
			reportRefusal(d, cometv1alpha1.DeploymentReasonDigestMismatch)
		}, targetWaiting},
		"another authorization's epoch":  {time.Second, "earlier-uid", applied, targetWaiting},
		"the release's epoch, in flight": {time.Second, "release-1-uid", nothing, targetActivating},
	} {
		t.Run(name, func(t *testing.T) {
			m := originating(t, "element-1")
			release := inPhase(testRelease("release-1", 1, m), cometv1alpha1.ReleasePhaseStarted)
			withdrawal := inPhase(withdrawalOf("withdrawal-1", 2, m), cometv1alpha1.ReleasePhaseStarted)
			withdrawal.Status.StartedAt = &metav1.Time{Time: release.Status.StartedAt.Add(tc.after)}
			activate(m.deployment, revisionOf(m.element, "c"), 2, tc.epoch)
			tc.report(m.deployment)
			authorizations := []cometv1alpha1.ReleaseAuthorization{*release, *withdrawal}
			if got := stateOf(m.deployment, release, &release.Spec.Deployments[0], authorizations); got != tc.want {
				t.Errorf("state = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestStartTime checks that an authorization's start time is after every
// earlier one, also in the same second and on a clock that runs behind.
func TestStartTime(t *testing.T) {
	now := time.Unix(1700000000, 5e8)
	for name, tc := range map[string]struct{ latest, want int64 }{
		"long after the other": {1600000000, 1700000000},
		"in the same second":   {1700000000, 1700000001},
		"on a clock behind":    {1700000060, 1700000061},
	} {
		t.Run(name, func(t *testing.T) {
			latest, earlier := testRelease("release-1", 1), testRelease("release-2", 2)
			latest.Status.StartedAt = &metav1.Time{Time: time.Unix(tc.latest, 0)}
			earlier.Status.StartedAt = &metav1.Time{Time: time.Unix(1500000000, 0)}
			got := startTime(now, []cometv1alpha1.ReleaseAuthorization{*latest, *earlier, *testRelease("release-3", 3)})
			if !got.Time.Equal(time.Unix(tc.want, 0)) {
				t.Errorf("start time = %d, want %d", got.Unix(), tc.want)
			}
		})
	}
}

// TestWithdrawalRefusedBesideRelease has the agent refuse the withdrawal at one
// of a running release's targets, or recover it without ever sending it. The
// release does not count the target as done: the prefix is revoked there, and
// its own revision originates it.
func TestWithdrawalRefusedBesideRelease(t *testing.T) {
	for name, report := range map[string]func(*cometv1alpha1.ConfigDeployment){
		"refused": func(d *cometv1alpha1.ConfigDeployment) {
			reportRefusal(d, cometv1alpha1.DeploymentReasonDigestMismatch)
		},
		"never sent": reportNotSent,
	} {
		t.Run(name, func(t *testing.T) {
			m := originating(t, "element-1")
			released := revisionOf(m.element, "c")
			released.Spec.Configuration = m.previous.Spec.Configuration
			release := inPhase(testRelease("release-1", 1, m), cometv1alpha1.ReleasePhaseStarted)
			release.Spec.Deployments[0].Revision = released.Name
			release.Spec.Deployments[0].ActivationDependencyDigest = released.Spec.ActivationDependencyDigest
			withdrawal := withdrawalOf("withdrawal-1", 2, m)
			w := newRollout(append(members(m), m.previous, released, release, withdrawal)...)
			w.begin(t, withdrawal)
			w.epoch(t, "element-1", 2)
			w.step(t, release)
			w.want(t, release, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForRelease)
			w.change(t, "element-1", report)
			w.step(t, withdrawal)
			got := w.want(t, withdrawal, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonTargetFailed)
			if !got.Status.RecoveryVerified {
				t.Errorf("an epoch %s needs recovery", name)
			}
			if len(got.Status.LeftBehind) != 0 {
				t.Errorf("leftBehind = %+v, want none: an epoch %s changed nothing", got.Status.LeftBehind, name)
			}
			w.step(t, release)
			w.want(t, release, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonRevokedPrefix)
			w.epoch(t, "element-1", 2)
		})
	}
}

// TestHeldForWithdrawal checks which of a release and a withdrawal decides the
// candidate of a deployment that both target.
func TestHeldForWithdrawal(t *testing.T) {
	m := originating(t, "element-1")
	release := inPhase(testRelease("release-1", 1, m), cometv1alpha1.ReleasePhaseStarted)
	released := m.revision
	m.revision = revisionOf(m.element, "c")
	withdrawal := inPhase(withdrawalOf("withdrawal-1", 2, m), cometv1alpha1.ReleasePhaseStarted)
	withdrawal.Status.StartedAt = &metav1.Time{Time: release.Status.StartedAt.Add(time.Second)}
	withdrawn := m.revision
	want := func(what, name string) {
		t.Helper()
		// The order of the list decides nothing.
		for _, authorizations := range [][]cometv1alpha1.ReleaseAuthorization{{*release, *withdrawal}, {*withdrawal, *release}} {
			if got := heldRevision(m.deployment, authorizations); got != name {
				t.Errorf("%s, %s first: held = %q, want %q", what, authorizations[0].Name, got, name)
			}
		}
	}

	want("neither has promoted", withdrawn.Name)
	activate(m.deployment, released, 2, string(release.UID))
	want("the release's epoch is in flight", released.Name)
	reportRefusal(m.deployment, cometv1alpha1.DeploymentReasonPromotionRefused)
	want("the release's epoch is refused, not recorded yet", released.Name)
	m.deployment.Status.Conditions = nil
	applied(m.deployment)
	want("the release's epoch is committed", withdrawn.Name)
	activate(m.deployment, withdrawn, 3, string(withdrawal.UID))
	want("the withdrawal's epoch is in flight", withdrawn.Name)
	applied(m.deployment)
	want("the withdrawal's epoch is committed", "")
	withdrawal.Status.Phase = cometv1alpha1.ReleasePhaseCompleted
	want("the withdrawal is over", "")
}

// TestCheckReleaseDelete checks which authorizations their writer may delete.
func TestCheckReleaseDelete(t *testing.T) {
	const once = "it can be deleted once"
	for _, tc := range []struct {
		kind    cometv1alpha1.ReleaseType
		phase   cometv1alpha1.ReleasePhase
		message string
	}{
		{cometv1alpha1.ReleaseTypeEmergencyWithdrawal, "", ""},
		{cometv1alpha1.ReleaseTypeEmergencyWithdrawal, cometv1alpha1.ReleasePhasePending, ""},
		{cometv1alpha1.ReleaseTypeEmergencyWithdrawal, cometv1alpha1.ReleasePhaseCancelled, ""},
		{cometv1alpha1.ReleaseTypeEmergencyWithdrawal, cometv1alpha1.ReleasePhaseStarted, once},
		{cometv1alpha1.ReleaseTypeEmergencyWithdrawal, cometv1alpha1.ReleasePhaseUnknown, once},
		{cometv1alpha1.ReleaseTypeEmergencyWithdrawal, cometv1alpha1.ReleasePhaseFailed, once},
		{cometv1alpha1.ReleaseTypeEmergencyWithdrawal, cometv1alpha1.ReleasePhaseCompleted, ""},
		{cometv1alpha1.ReleaseTypeRelease, cometv1alpha1.ReleasePhaseStarted, once},
		{cometv1alpha1.ReleaseTypeDriftRestore, cometv1alpha1.ReleasePhaseStarted, ""},
	} {
		t.Run(string(tc.kind)+" "+string(tc.phase), func(t *testing.T) {
			r := testRelease("release-1", 1)
			r.Spec.Type, r.Status.Phase = tc.kind, tc.phase
			content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(r)
			if err != nil {
				t.Fatal(err)
			}
			err = checkReleaseDelete(&unstructured.Unstructured{Object: content})
			if (err != nil) != (tc.message != "") || err != nil && !strings.Contains(err.Error(), tc.message) {
				t.Errorf("delete = %v, want %q", err, tc.message)
			}
		})
	}
}
