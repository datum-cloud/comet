// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"slices"
	"testing"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// TestRecordSplit records the members of a Split domain by where each stands.
func TestRecordSplit(t *testing.T) {
	type (
		rel = *cometv1alpha1.ReleaseAuthorization
		dep = *cometv1alpha1.ConfigDeployment
	)
	previous := oldRevision(elementKey.Namespace, "b")
	forward := func(r rel, d dep) {
		activate(d, oldRevision(d.Namespace, "a"), 2, string(r.UID))
		d.Spec.ActiveRevisionRef.Name = r.Spec.Deployments[0].Revision
		d.Spec.Recovery = &cometv1alpha1.Recovery{TargetRevisionRef: revisionRef(previous), TargetDependencyDigest: previous.Spec.ActivationDependencyDigest}
	}
	back := func(r rel, d dep) {
		forward(r, d)
		applied(d)
		activate(d, previous, 3, string(r.UID))
	}
	split := func(epoch int64, revision string) *cometv1alpha1.LeftBehindMember {
		m := &cometv1alpha1.LeftBehindMember{Deployment: "element-1", DeploymentUID: "element-1-deployment-uid", Cause: cometv1alpha1.LeftBehindSplit, Epoch: epoch, Revision: revision}
		if revision != "" {
			m.ActivationDependencyDigest = previous.Spec.ActivationDependencyDigest
		}

		return m
	}
	for name, tc := range map[string]struct {
		change func(rel, dep)
		want   *cometv1alpha1.LeftBehindMember
	}{
		"not promoted": {func(rel, dep) {}, nil},
		"recreated":    {func(_ rel, d dep) { d.UID = "new-uid" }, split(0, "")},
		"handed back": {func(r rel, d dep) {
			forward(r, d)
			applied(d)
			d.Spec.Source, d.Status.EffectiveSource = cometv1alpha1.ConfigSourceBaseline, cometv1alpha1.ConfigSourceBaseline
		}, split(2, "")},
		"committed": {func(r rel, d dep) { forward(r, d); applied(d) }, split(2, previous.Name)},
		"degraded":  {func(r rel, d dep) { forward(r, d); reportStage(d, cometv1alpha1.ActivationStageDegraded) }, split(2, previous.Name)},
		"refused":   {func(r rel, d dep) { forward(r, d); reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused) }, nil},
		"recovered": {func(r rel, d dep) {
			forward(r, d)
			reportStage(d, cometv1alpha1.ActivationStageRecovered)
			d.Status.AppliedRevision = previous.Name
		}, nil},
		"no previous": {func(r rel, d dep) { forward(r, d); d.Spec.Recovery = nil; applied(d) }, split(2, "")},
		"returned":    {func(r rel, d dep) { back(r, d); applied(d) }, nil},
		"return failed": {func(r rel, d dep) {
			back(r, d)
			reportStage(d, cometv1alpha1.ActivationStageDegraded)
		}, split(3, previous.Name)},
	} {
		t.Run(name, func(t *testing.T) {
			m := member("element-1")
			release := inPhase(testRelease("release-1", 1, m), cometv1alpha1.ReleasePhaseStarted)
			domain := &cometv1alpha1.DomainStatus{Name: "rack-1", Members: []string{"element-1"}}
			tc.change(release, m.deployment)
			recordSplit(release, domain, map[string]*cometv1alpha1.ConfigDeployment{"element-1": m.deployment})
			if got := entryOf(release, "element-1"); tc.want == nil && got != nil || tc.want != nil && (got == nil || *got != *tc.want) {
				t.Errorf("left behind = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestDealtWith decides when a member left behind needs a repair no more.
func TestDealtWith(t *testing.T) {
	rev := oldRevision(elementKey.Namespace, "b")
	commitAt := func(epoch int64, r *cometv1alpha1.ConfigRevision) func(*cometv1alpha1.ConfigDeployment) {
		return func(d *cometv1alpha1.ConfigDeployment) {
			activate(d, r, epoch, "repair-uid")
			applied(d)
		}
	}
	degraded := cometv1alpha1.LeftBehindMember{Deployment: "element-1", DeploymentUID: "element-1-deployment-uid", Cause: cometv1alpha1.LeftBehindDegraded, Epoch: 2}
	split := degraded
	split.Cause, split.Revision, split.ActivationDependencyDigest = cometv1alpha1.LeftBehindSplit, rev.Name, rev.Spec.ActivationDependencyDigest
	unrepairable := split
	unrepairable.Revision, unrepairable.ActivationDependencyDigest = "", ""
	for name, tc := range map[string]struct {
		entry   cometv1alpha1.LeftBehindMember
		change  func(*cometv1alpha1.ConfigDeployment)
		element func(*cometv1alpha1.NetworkElement) *cometv1alpha1.NetworkElement
		known   bool
		want    bool
	}{
		"degraded, still":                      {entry: degraded, change: func(d *cometv1alpha1.ConfigDeployment) { activate(d, rev, 2, "x") }},
		"degraded, committed since":            {entry: degraded, change: commitAt(3, oldRevision(elementKey.Namespace, "c")), want: true},
		"degraded, recreated":                  {entry: degraded, change: func(d *cometv1alpha1.ConfigDeployment) { d.UID = "new-uid" }, want: true},
		"split, its revision committed since":  {entry: split, change: commitAt(3, rev), want: true},
		"split, another revision committed":    {entry: split, change: commitAt(3, oldRevision(elementKey.Namespace, "c"))},
		"split, its revision committed before": {entry: split, change: commitAt(2, rev)},
		"split, back on Managed since": {entry: unrepairable, change: func(d *cometv1alpha1.ConfigDeployment) {
			activate(d, rev, 2, "x")
			d.Spec.ManagedFromEpoch = 2
		}, want: true},
		"split, on Managed before": {entry: unrepairable, change: func(d *cometv1alpha1.ConfigDeployment) {
			activate(d, rev, 2, "x")
			d.Spec.ManagedFromEpoch = 1
		}},
		"split, recreated on Managed": {entry: unrepairable, change: func(d *cometv1alpha1.ConfigDeployment) { d.UID = "new-uid" }, want: true},
		"split, recreated on Shadow": {entry: unrepairable, change: func(d *cometv1alpha1.ConfigDeployment) {
			d.UID, d.Spec.Source = "new-uid", cometv1alpha1.ConfigSourceShadow
		}},
		"split, element retired": {entry: unrepairable, change: func(*cometv1alpha1.ConfigDeployment) {}, known: true, want: true,
			element: func(e *cometv1alpha1.NetworkElement) *cometv1alpha1.NetworkElement {
				e.Spec.Lifecycle = cometv1alpha1.LifecycleRetired

				return e
			}},
		"split, element gone": {entry: unrepairable, change: func(*cometv1alpha1.ConfigDeployment) {}, known: true, want: true,
			element: func(*cometv1alpha1.NetworkElement) *cometv1alpha1.NetworkElement { return nil }},
		"split, element not read": {entry: unrepairable, change: func(d *cometv1alpha1.ConfigDeployment) { activate(d, rev, 2, "x") },
			element: func(*cometv1alpha1.NetworkElement) *cometv1alpha1.NetworkElement { return nil }},
	} {
		t.Run(name, func(t *testing.T) {
			m := member("element-1")
			tc.change(m.deployment)
			element := m.element
			if tc.element != nil {
				element = tc.element(element)
			}
			if got := dealtWith(&tc.entry, m.deployment, element, tc.known); got != tc.want {
				t.Errorf("dealt with = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestCommittedBefore(t *testing.T) {
	rev := oldRevision(elementKey.Namespace, "b")
	m := member("element-1")
	d := m.deployment
	d.Spec.ManagedFromEpoch = 2
	journal := func(change func(*cometv1alpha1.ActivationJournalSpec)) *cometv1alpha1.ActivationJournal {
		j := &cometv1alpha1.ActivationJournal{Spec: cometv1alpha1.ActivationJournalSpec{DeploymentUID: string(d.UID)}}
		change(&j.Spec)

		return j
	}
	epoch := func(n int64, stage cometv1alpha1.ActivationStage) func(*cometv1alpha1.ActivationJournalSpec) {
		return func(s *cometv1alpha1.ActivationJournalSpec) {
			s.Epochs = append(s.Epochs, cometv1alpha1.JournalEpoch{Epoch: n, Revision: rev.Name, ActivationDependencyDigest: rev.Spec.ActivationDependencyDigest, Stage: stage})
		}
	}
	for name, tc := range map[string]struct {
		journal *cometv1alpha1.ActivationJournal
		want    bool
	}{
		"no journal":          {nil, false},
		"committed epoch":     {journal(epoch(3, cometv1alpha1.ActivationStageCommitted)), true},
		"at managedFromEpoch": {journal(epoch(2, cometv1alpha1.ActivationStageCommitted)), false},
		"recovered epoch":     {journal(epoch(3, cometv1alpha1.ActivationStageRecovered)), false},
		"bound to an earlier UID": {journal(func(s *cometv1alpha1.ActivationJournalSpec) {
			epoch(3, cometv1alpha1.ActivationStageCommitted)(s)
			s.DeploymentUID = "earlier-uid"
		}), false},
		"committed entry": {journal(func(s *cometv1alpha1.ActivationJournalSpec) {
			s.Committed = &cometv1alpha1.JournalCommit{DeploymentUID: string(d.UID), Epoch: 3, Revision: rev.Name, ActivationDependencyDigest: rev.Spec.ActivationDependencyDigest}
		}), true},
		"committed entry carried from an earlier UID": {journal(func(s *cometv1alpha1.ActivationJournalSpec) {
			s.Committed = &cometv1alpha1.JournalCommit{DeploymentUID: "earlier-uid", Epoch: 3, Revision: rev.Name, ActivationDependencyDigest: rev.Spec.ActivationDependencyDigest}
		}), false},
		"another digest": {journal(func(s *cometv1alpha1.ActivationJournalSpec) {
			epoch(3, cometv1alpha1.ActivationStageCommitted)(s)
			s.Epochs[0].ActivationDependencyDigest = oldRevision(elementKey.Namespace, "c").Spec.ActivationDependencyDigest
		}), false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := committedBefore(tc.journal, d, rev.Name, rev.Spec.ActivationDependencyDigest); got != tc.want {
				t.Errorf("committed before = %t, want %t", got, tc.want)
			}
		})
	}
}

// TestCheckRepairTarget takes element-1, which committed revision b at epoch 1
// and failed at epoch 2 under release-1, to each kind of target.
func TestCheckRepairTarget(t *testing.T) {
	committedJournal := func(m *targetObjects, rev *cometv1alpha1.ConfigRevision) *cometv1alpha1.ActivationJournal {
		return &cometv1alpha1.ActivationJournal{Spec: cometv1alpha1.ActivationJournalSpec{
			DeploymentUID: string(m.deployment.UID),
			Epochs:        []cometv1alpha1.JournalEpoch{{Epoch: 1, Revision: rev.Name, ActivationDependencyDigest: rev.Spec.ActivationDependencyDigest, Stage: cometv1alpha1.ActivationStageCommitted}},
		}}
	}
	for name, tc := range map[string]struct {
		cause      cometv1alpha1.LeftBehindCause
		withdrawal bool
		// target picks the target's revision from the committed one, b, and the
		// new one, a, and sets reactivate.
		target  func(committed, other *cometv1alpha1.ConfigRevision) (*cometv1alpha1.ConfigRevision, bool)
		noEntry bool
		noRev   bool
		keeps   bool
		other   []any
		changed bool
		reason  string
	}{
		"keeps its revision": {cause: cometv1alpha1.LeftBehindDegraded, keeps: true, target: func(c, _ *cometv1alpha1.ConfigRevision) (*cometv1alpha1.ConfigRevision, bool) { return c, false }},
		"not left behind": {noEntry: true, changed: true, reason: cometv1alpha1.ReleaseReasonNotLeftBehind,
			target: func(c, _ *cometv1alpha1.ConfigRevision) (*cometv1alpha1.ConfigRevision, bool) { return c, true }},
		"split, its revision": {cause: cometv1alpha1.LeftBehindSplit, changed: true,
			target: func(c, _ *cometv1alpha1.ConfigRevision) (*cometv1alpha1.ConfigRevision, bool) { return c, true }},
		"split, never committed": {cause: cometv1alpha1.LeftBehindSplit, changed: true, reason: cometv1alpha1.ReleaseReasonNotCommitted,
			target: func(_, o *cometv1alpha1.ConfigRevision) (*cometv1alpha1.ConfigRevision, bool) { return o, false }},
		"split, no revision": {cause: cometv1alpha1.LeftBehindSplit, noRev: true, changed: true, reason: cometv1alpha1.ReleaseReasonNotRepairable,
			target: func(c, _ *cometv1alpha1.ConfigRevision) (*cometv1alpha1.ConfigRevision, bool) { return c, true }},
		"degraded, reactivated": {cause: cometv1alpha1.LeftBehindDegraded, changed: true,
			target: func(c, _ *cometv1alpha1.ConfigRevision) (*cometv1alpha1.ConfigRevision, bool) { return c, true }},
		"degraded, without reactivate": {cause: cometv1alpha1.LeftBehindDegraded, changed: true, reason: cometv1alpha1.ReleaseReasonRepairMismatch,
			target: func(c, _ *cometv1alpha1.ConfigRevision) (*cometv1alpha1.ConfigRevision, bool) { return c, false }},
		"after a withdrawal, only drops the prefix": {cause: cometv1alpha1.LeftBehindDegraded, withdrawal: true, changed: true,
			target: func(_, o *cometv1alpha1.ConfigRevision) (*cometv1alpha1.ConfigRevision, bool) { return o, false }},
		"after a withdrawal, changes an interface": {cause: cometv1alpha1.LeftBehindDegraded, withdrawal: true, changed: true, reason: cometv1alpha1.ReleaseReasonNotOnlyWithdrawal,
			other:  []any{network(keptPrefix), cometv1alpha1.InterfaceSpec{Name: "uplink-2"}},
			target: func(_, o *cometv1alpha1.ConfigRevision) (*cometv1alpha1.ConfigRevision, bool) { return o, false }},
		"after a withdrawal, still originates": {cause: cometv1alpha1.LeftBehindDegraded, withdrawal: true, changed: true, reason: cometv1alpha1.ReleaseReasonRevokedPrefix,
			other:  []any{network(withdrawnPrefix, keptPrefix), cometv1alpha1.InterfaceSpec{Name: "uplink-2"}},
			target: func(_, o *cometv1alpha1.ConfigRevision) (*cometv1alpha1.ConfigRevision, bool) { return o, false }},
		"after a release, a new revision": {cause: cometv1alpha1.LeftBehindDegraded, changed: true, reason: cometv1alpha1.ReleaseReasonNotCommitted,
			target: func(_, o *cometv1alpha1.ConfigRevision) (*cometv1alpha1.ConfigRevision, bool) { return o, false }},
	} {
		t.Run(name, func(t *testing.T) {
			m := originating(t, "element-1")
			committedRev, other := m.previous, m.revision
			if tc.other != nil {
				setResources(t, other, tc.other...)
			}
			failed := inPhase(testRelease("release-1", 1, m), cometv1alpha1.ReleasePhaseFailed)
			if tc.withdrawal {
				failed = inPhase(withdrawalOf("withdrawal-1", 1, m), cometv1alpha1.ReleasePhaseFailed)
			}
			// The failed epoch left the element Degraded.
			d := m.deployment
			activate(d, committedRev, 2, string(failed.UID))
			reportStage(d, cometv1alpha1.ActivationStageDegraded)
			d.Spec.Recovery = &cometv1alpha1.Recovery{RevokedPrefixes: []string{withdrawnPrefix}}
			entry := cometv1alpha1.LeftBehindMember{Deployment: "element-1", DeploymentUID: string(d.UID), Cause: tc.cause, Epoch: 2}
			if tc.cause == cometv1alpha1.LeftBehindSplit && !tc.noRev {
				entry.Revision, entry.ActivationDependencyDigest = committedRev.Name, committedRev.Spec.ActivationDependencyDigest
			}
			entries := map[string]leftBehind{}
			if !tc.noEntry {
				entries["element-1"] = leftBehind{entry, failed}
			}
			rev, reactivate := tc.target(committedRev, other)
			if tc.keeps {
				applied(d)
			}
			target := &cometv1alpha1.ReleaseTarget{Deployment: "element-1", DeploymentUID: string(d.UID), Revision: rev.Name,
				ActivationDependencyDigest: rev.Spec.ActivationDependencyDigest, Reactivate: reactivate}
			m.revision = rev
			changed, err := checkRepairTarget(target, m, committedJournal(m, committedRev), entries)
			wantReason(t, err, tc.reason)
			if changed != tc.changed {
				t.Errorf("changed = %t, want %t", changed, tc.changed)
			}
		})
	}
}

// TestRestoreEntry has element-1, which committed its revision at epoch 1,
// promoted again at epoch 2. Only an epoch under a DriftRestore that ended
// Degraded makes it a member a repair may change, and then only back to its
// committed revision with reactivate.
func TestRestoreEntry(t *testing.T) {
	type dep = *cometv1alpha1.ConfigDeployment
	restore := standingRestore(byNames("element-1"))
	failed := inPhase(testRelease("release-1", 1), cometv1alpha1.ReleasePhaseFailed)
	degraded := func(d dep) { reportStage(d, cometv1alpha1.ActivationStageDegraded) }
	for name, tc := range map[string]struct {
		under  *cometv1alpha1.ReleaseAuthorization
		report func(dep)
		// deleted takes the standing authorization away.
		deleted bool
		// recorded has the failed release record the member as Split.
		recorded bool
		want     cometv1alpha1.LeftBehindCause
	}{
		"ended Degraded":           {under: restore, report: degraded, want: cometv1alpha1.LeftBehindDegraded},
		"activating":               {under: restore, report: func(dep) {}},
		"recovering":               {under: restore, report: func(d dep) { reportStage(d, cometv1alpha1.ActivationStageApplyFailed) }},
		"committed":                {under: restore, report: applied},
		"refused by the agent":     {under: restore, report: func(d dep) { reportRefusal(d, cometv1alpha1.DeploymentReasonDigestMismatch) }},
		"not sent":                 {under: restore, report: reportNotSent},
		"Degraded under a release": {under: failed, report: degraded},
		"Degraded, and the authorization is deleted":         {under: restore, report: degraded, deleted: true},
		"Degraded, and a failed release recorded the member": {under: restore, report: degraded, recorded: true, want: cometv1alpha1.LeftBehindSplit},
	} {
		t.Run(name, func(t *testing.T) {
			m, journal := driftedMember("element-1")
			d := m.deployment
			activate(d, m.revision, 2, string(tc.under.UID))
			tc.report(d)
			recorder := failed.DeepCopy()
			if tc.recorded {
				recorder.Status.LeftBehind = []cometv1alpha1.LeftBehindMember{{
					Deployment: d.Name, DeploymentUID: string(d.UID), Cause: cometv1alpha1.LeftBehindSplit, Epoch: 1,
					Revision: m.revision.Name, ActivationDependencyDigest: m.revision.Spec.ActivationDependencyDigest,
				}}
			}
			authorizations := []cometv1alpha1.ReleaseAuthorization{*recorder}
			if !tc.deleted {
				authorizations = append(authorizations, *restore)
			}

			entry, ok := restoreEntry(d, authorizations)
			derived := tc.want == cometv1alpha1.LeftBehindDegraded || tc.recorded
			want := cometv1alpha1.LeftBehindMember{Deployment: d.Name, DeploymentUID: string(d.UID), Cause: cometv1alpha1.LeftBehindDegraded, Epoch: 2}
			if ok != derived || ok && (entry.LeftBehindMember != want || entry.by.UID != restore.UID) {
				t.Errorf("restore entry = %+v, %t, want %+v, %t", entry.LeftBehindMember, ok, want, derived)
			}
			entries := repairEntries(d, authorizations)
			if got := entries[d.Name].Cause; got != tc.want {
				t.Errorf("cause = %q, want %q", got, tc.want)
			}

			target := &cometv1alpha1.ReleaseTarget{Deployment: d.Name, DeploymentUID: string(d.UID), Revision: m.revision.Name,
				ActivationDependencyDigest: m.revision.Spec.ActivationDependencyDigest, Reactivate: true}
			_, err := checkRepairTarget(target, m, journal, entries)
			wantReason(t, err, map[cometv1alpha1.LeftBehindCause]string{"": cometv1alpha1.ReleaseReasonNotLeftBehind}[tc.want])
			if tc.want != cometv1alpha1.LeftBehindDegraded {
				return
			}
			target.Reactivate = false
			_, err = checkRepairTarget(target, m, journal, entries)
			wantReason(t, err, cometv1alpha1.ReleaseReasonRepairMismatch)
			other := oldRevision(d.Namespace, "c")
			target.Revision, target.ActivationDependencyDigest = other.Name, other.Spec.ActivationDependencyDigest
			_, err = checkRepairTarget(target, m, journal, entries)
			wantReason(t, err, cometv1alpha1.ReleaseReasonNotCommitted)
		})
	}
}

// TestHeldBackByRepair lets a repair start past failed authorizations and
// pending ordinary releases, and nothing else.
func TestHeldBackByRepair(t *testing.T) {
	m := member("element-1")
	repair := inPhase(testRelease("repair-1", 5, m), cometv1alpha1.ReleasePhasePending)
	repair.Spec.Repair = true
	failedWithdrawal := inPhase(withdrawalOf("withdrawal-1", 2, m), cometv1alpha1.ReleasePhaseFailed)
	for name, tc := range map[string]struct {
		other                     *cometv1alpha1.ReleaseAuthorization
		holdsRepair, holdsRelease bool
	}{
		"failed release":    {inPhase(testRelease("release-1", 1, m), cometv1alpha1.ReleasePhaseFailed), false, true},
		"failed withdrawal": {failedWithdrawal, false, true},
		"verified failure": {func() *cometv1alpha1.ReleaseAuthorization {
			r := inPhase(testRelease("release-1", 1, m), cometv1alpha1.ReleasePhaseFailed)
			r.Status.RecoveryVerified = true
			return r
		}(), false, false},
		"started release":       {inPhase(testRelease("release-1", 1, m), cometv1alpha1.ReleasePhaseStarted), true, true},
		"running withdrawal":    {inPhase(withdrawalOf("withdrawal-1", 2, m), cometv1alpha1.ReleasePhaseStarted), true, true},
		"pending withdrawal":    {inPhase(withdrawalOf("withdrawal-1", 9, m), cometv1alpha1.ReleasePhasePending), true, true},
		"pending lower release": {inPhase(testRelease("release-1", 1, m), cometv1alpha1.ReleasePhasePending), false, true},
		"pending lower repair": {func() *cometv1alpha1.ReleaseAuthorization {
			r := inPhase(testRelease("repair-0", 1, m), cometv1alpha1.ReleasePhasePending)
			r.Spec.Repair = true

			return r
		}(), true, true},
	} {
		t.Run(name, func(t *testing.T) {
			others := []cometv1alpha1.ReleaseAuthorization{*tc.other}
			if got := heldBackBy(repair, others) != nil; got != tc.holdsRepair {
				t.Errorf("repair held back = %t, want %t", got, tc.holdsRepair)
			}
			ordinary := inPhase(testRelease("release-9", 5, m), cometv1alpha1.ReleasePhasePending)
			if got := heldBackBy(ordinary, others) != nil; got != tc.holdsRelease {
				t.Errorf("release held back = %t, want %t", got, tc.holdsRelease)
			}
		})
	}
}

// TestUnrecorded holds a repair back while a failed release has not recorded
// a Degraded target, or a target is still recovering.
func TestUnrecorded(t *testing.T) {
	m := member("element-1")
	failed := inPhase(testRelease("release-1", 1, m), cometv1alpha1.ReleasePhaseFailed)
	d := m.deployment
	activate(d, m.revision, 1, string(failed.UID))
	deployments := map[string]*cometv1alpha1.ConfigDeployment{"element-1": d}
	authorizations := func() []cometv1alpha1.ReleaseAuthorization { return []cometv1alpha1.ReleaseAuthorization{*failed} }

	reportStage(d, cometv1alpha1.ActivationStageApplyFailed)
	if unrecorded(authorizations(), deployments) == nil {
		t.Error("a target that is still recovering does not hold the repair back")
	}
	reportStage(d, cometv1alpha1.ActivationStageDegraded)
	if unrecorded(authorizations(), deployments) == nil {
		t.Error("an unrecorded Degraded target does not hold the repair back")
	}
	recordDegraded(failed, deployments)
	if got := entryOf(failed, "element-1"); got == nil || got.Cause != cometv1alpha1.LeftBehindDegraded || got.Epoch != 1 {
		t.Fatalf("left behind = %+v, want element-1 Degraded at epoch 1", got)
	}
	if other := unrecorded(authorizations(), deployments); other != nil {
		t.Errorf("held back by %s once it recorded element-1", other.Name)
	}
	if recoveredAll(failed, deployments, nil) {
		t.Error("recovery is verified with element-1 Degraded")
	}
}

// TestReleaseRevisionsLeftBehind keeps the revision a repair takes a member
// back to while the failed release is outstanding.
func TestReleaseRevisionsLeftBehind(t *testing.T) {
	m := member("element-1")
	failed := inPhase(testRelease("release-1", 1, m), cometv1alpha1.ReleasePhaseFailed)
	failed.Status.LeftBehind = []cometv1alpha1.LeftBehindMember{{Deployment: "element-1", Cause: cometv1alpha1.LeftBehindSplit, Revision: "element-1-previous"}}
	if got := releaseRevisions(failed); !slices.Contains(got, "element-1-previous") {
		t.Errorf("revisions = %v, want element-1-previous kept", got)
	}
	failed.Status.RecoveryVerified = true
	if got := releaseRevisions(failed); len(got) != 0 {
		t.Errorf("revisions = %v, want none once recovery is verified", got)
	}
}
