// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// inFailureDomain returns an element named name whose resolved failure domain
// is domain.
func inFailureDomain(name, domain string) cometv1alpha1.NetworkElement {
	e := readyElement()
	e.Name = name
	e.Spec.Lifecycle = cometv1alpha1.LifecycleActive
	e.Status.Resolved = &cometv1alpha1.ResolvedReach{FailureDomain: domain}

	return *e
}

func wantReason(t *testing.T, err error, reason string) {
	t.Helper()
	var refused *targetError
	switch {
	case reason == "" && err != nil:
		t.Errorf("err = %v, want none", err)
	case reason != "" && (!errors.As(err, &refused) || refused.reason != reason):
		t.Errorf("err = %v, want a targetError with reason %s", err, reason)
	}
}

func TestDomainMembers(t *testing.T) {
	in := func(name, domain string, lifecycle cometv1alpha1.Lifecycle) cometv1alpha1.NetworkElement {
		e := inFailureDomain(name, domain)
		e.Spec.Lifecycle = lifecycle

		return e
	}
	elements := []cometv1alpha1.NetworkElement{
		inFailureDomain("element-2", "rack-1"),
		inFailureDomain("element-1", "rack-1"),
		in("element-3", "rack-1", cometv1alpha1.LifecycleRetired),
		in("element-8", "rack-1", cometv1alpha1.LifecycleDecommissioning),
		in("element-9", "rack-1", cometv1alpha1.LifecycleActive),
		// A target that is no member is in no domain.
		in("element-10", "rack-4", cometv1alpha1.LifecycleDecommissioning),
		// Not enrolled, and still a member.
		inFailureDomain("element-4", "rack-1"),
		inFailureDomain("element-5", "rack-2"),
		inFailureDomain("element-6", ""),
		inFailureDomain("element-7", "rack-3"),
	}
	release := testRelease("release-1", 1, member("element-1"), member("element-5"), member("element-6"), member("element-10"))
	got := domainMembers(release, elements)
	want := map[domainKey][]string{{"rack-1", "site-a"}: {"element-1", "element-2", "element-4", "element-9"}, {"rack-2", "site-a"}: {"element-5"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("members = %v, want %v", got, want)
	}
	if domains := recordDomains(got); len(domains) != 2 || domains[0].Name != "rack-1" || domains[0].Site != "site-a" || domains[0].Phase != cometv1alpha1.DomainPhasePending {
		t.Errorf("recorded = %+v, want rack-1 and rack-2 at site-a Pending, in name order", domains)
	}
}

// TestDomainMembersBySite is the regression test for #137: a domain name at
// two sites is two domains.
func TestDomainMembersBySite(t *testing.T) {
	at := func(name, site string) cometv1alpha1.NetworkElement {
		e := inFailureDomain(name, "rack-1")
		e.Spec.Site = site

		return e
	}
	elements := []cometv1alpha1.NetworkElement{at("element-1", "site-a"), at("element-2", "site-b"), at("element-3", "site-b")}
	release := testRelease("release-1", 1, member("element-1"), member("element-2"), member("element-3"))
	got := domainMembers(release, elements)
	want := map[domainKey][]string{{"rack-1", "site-a"}: {"element-1"}, {"rack-1", "site-b"}: {"element-2", "element-3"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("members = %v, want %v", got, want)
	}
	domains := recordDomains(got)
	if len(domains) != 2 || keyOf(&domains[0]) != (domainKey{"rack-1", "site-a"}) || keyOf(&domains[1]) != (domainKey{"rack-1", "site-b"}) {
		t.Errorf("recorded = %+v, want rack-1 at site-a, then at site-b", domains)
	}
	// A member that moves to the other site changes both domains.
	moved := []cometv1alpha1.NetworkElement{at("element-1", "site-a"), at("element-2", "site-a"), at("element-3", "site-b")}
	wantReason(t, membershipChange(domains, domainMembers(release, moved)), cometv1alpha1.ReleaseReasonMembershipChanged)
}

func TestCheckDomainSizes(t *testing.T) {
	names := func(domain string, n int) []string {
		var members []string
		for i := range n {
			members = append(members, fmt.Sprintf("%s-element-%d", domain, i))
		}

		return members
	}
	domains := func(count, size int) map[domainKey][]string {
		members := map[domainKey][]string{}
		for i := range count {
			name := fmt.Sprintf("rack-%d", i)
			members[domainKey{name, "site-a"}] = names(name, size)
		}

		return members
	}
	for name, tc := range map[string]struct {
		members map[domainKey][]string
		reason  string
	}{
		"none":                  {nil, ""},
		"32 members":            {domains(1, maxDomainMembers), ""},
		"33 members":            {domains(1, maxDomainMembers+1), cometv1alpha1.ReleaseReasonDomainTooLarge},
		"1024 members in all":   {domains(maxReleaseMembers/maxDomainMembers, maxDomainMembers), ""},
		"1056 members in all":   {domains(maxReleaseMembers/maxDomainMembers+1, maxDomainMembers), cometv1alpha1.ReleaseReasonDomainTooLarge},
		"1025 members, smaller": {domains(1025, 1), cometv1alpha1.ReleaseReasonDomainTooLarge},
	} {
		t.Run(name, func(t *testing.T) { wantReason(t, checkDomainSizes(tc.members), tc.reason) })
	}
}

func TestMembershipChange(t *testing.T) {
	recorded := []cometv1alpha1.DomainStatus{
		{Name: "rack-1", Site: "site-a", Phase: cometv1alpha1.DomainPhaseComplete, Members: []string{"element-1", "element-2"}},
		{Name: "rack-2", Site: "site-a", Phase: cometv1alpha1.DomainPhasePending, Members: []string{"element-3", "element-4"}},
	}
	rack1, rack2, rack9 := domainKey{"rack-1", "site-a"}, domainKey{"rack-2", "site-a"}, domainKey{"rack-9", "site-a"}
	for name, tc := range map[string]struct {
		live   map[domainKey][]string
		reason string
	}{
		"same":                {map[domainKey][]string{rack1: {"element-1", "element-2"}, rack2: {"element-3", "element-4"}}, ""},
		"a started one moved": {map[domainKey][]string{rack1: {"element-1"}, rack2: {"element-3", "element-4"}}, ""},
		"one left":            {map[domainKey][]string{rack1: {"element-1", "element-2"}, rack2: {"element-3"}}, cometv1alpha1.ReleaseReasonMembershipChanged},
		"one joined": {
			map[domainKey][]string{rack1: {"element-1", "element-2"}, rack2: {"element-3", "element-4", "element-5"}},
			cometv1alpha1.ReleaseReasonMembershipChanged,
		},
		"a target joined another": {
			map[domainKey][]string{rack1: {"element-1", "element-2"}, rack2: {"element-3", "element-4"}, rack9: {"element-9"}},
			cometv1alpha1.ReleaseReasonMembershipChanged,
		},
		"the pending one moved site": {
			map[domainKey][]string{rack1: {"element-1", "element-2"}, {"rack-2", "site-b"}: {"element-3", "element-4"}},
			cometv1alpha1.ReleaseReasonMembershipChanged,
		},
	} {
		t.Run(name, func(t *testing.T) { wantReason(t, membershipChange(recorded, tc.live), tc.reason) })
	}
}

func TestNotTargeted(t *testing.T) {
	release := testRelease("release-1", 1, member("element-1"), member("element-2"))
	release.Status.Domains = []cometv1alpha1.DomainStatus{{Name: "rack-1", Members: []string{"element-1", "element-2"}}}
	wantReason(t, notTargeted(release), "")
	release.Status.Domains[0].Members = append(release.Status.Domains[0].Members, "element-3")
	wantReason(t, notTargeted(release), cometv1alpha1.ReleaseReasonMemberNotTargeted)
}

func TestMemberPhaseOf(t *testing.T) {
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
	for name, tc := range map[string]struct {
		change func(rel, dep)
		want   memberPhase
	}{
		"not promoted": {func(rel, dep) {}, memberWaiting},
		"committed before": {func(r rel, d dep) {
			activate(d, oldRevision(d.Namespace, "a"), 1, "earlier-uid")
			d.Spec.ActiveRevisionRef.Name = r.Spec.Deployments[0].Revision
			applied(d)
		}, memberCommitted},
		"left to a later withdrawal": {func(_ rel, d dep) {
			activate(d, oldRevision(d.Namespace, "w"), 2, "withdrawal-1-uid")
			applied(d)
		}, memberSuperseded},
		"recreated":  {func(_ rel, d dep) { d.UID = "new-uid" }, memberLost},
		"activating": {forward, memberActivating},
		"recovering": {func(r rel, d dep) { forward(r, d); reportStage(d, cometv1alpha1.ActivationStageApplyFailed) }, memberActivating},
		"committed":  {func(r rel, d dep) { forward(r, d); applied(d) }, memberCommitted},
		"refused": {func(r rel, d dep) {
			forward(r, d)
			reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
		}, memberFailed},
		"recovered": {func(r rel, d dep) {
			forward(r, d)
			reportStage(d, cometv1alpha1.ActivationStageRecovered)
			d.Status.AppliedRevision = previous.Name
		}, memberFailed},
		"degraded":  {func(r rel, d dep) { forward(r, d); reportStage(d, cometv1alpha1.ActivationStageDegraded) }, memberLost},
		"returning": {back, memberReturning},
		"returned":  {func(r rel, d dep) { back(r, d); applied(d) }, memberReturned},
		"return failed": {func(r rel, d dep) {
			back(r, d)
			reportStage(d, cometv1alpha1.ActivationStageDegraded)
		}, memberReturnFailed},
	} {
		t.Run(name, func(t *testing.T) {
			m := member("element-1")
			release := inPhase(testRelease("release-1", 1, m), cometv1alpha1.ReleasePhaseStarted)
			withdrawal := inPhase(withdrawalOf("withdrawal-1", 2, m), cometv1alpha1.ReleasePhaseCompleted)
			withdrawal.Status.StartedAt = &metav1.Time{Time: release.Status.StartedAt.Add(time.Second)}
			tc.change(release, m.deployment)
			authorizations := []cometv1alpha1.ReleaseAuthorization{*release, *withdrawal}
			if got := memberPhaseOf(m.deployment, release, &release.Spec.Deployments[0], authorizations); got != tc.want {
				t.Errorf("phase = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestReturnRevision also checks that heldRevision holds the previous revision
// of a member that its domain returns.
func TestReturnRevision(t *testing.T) {
	previous := oldRevision(elementKey.Namespace, "b")
	pair := []string{"element-1", "element-2"}
	for name, tc := range map[string]struct {
		failed, phase string
		recovery      bool
		returning     bool
		members       []string
		want          string
	}{
		"domain runs":        {"", "InProgress", true, false, pair, ""},
		"domain returns":     {"element-2", "InProgress", true, false, pair, previous.Name},
		"in flight":          {"element-2", "InProgress", true, true, pair, previous.Name},
		"no recovery target": {"element-2", "InProgress", false, false, pair, ""},
		"domain rolled back": {"element-2", "RolledBack", true, false, pair, ""},
		// Another target's failure returns a larger domain, and leaves a
		// domain of one as it is.
		"target elsewhere failed":              {"element-9", "InProgress", true, false, pair, previous.Name},
		"target elsewhere failed, domain of 1": {"element-9", "InProgress", true, false, []string{"element-1"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			m := member("element-1")
			release := testRelease("release-1", 1, m)
			release.Status.Phase = cometv1alpha1.ReleasePhaseStarted
			release.Status.Domains = []cometv1alpha1.DomainStatus{{
				Name: "rack-1", Phase: cometv1alpha1.DomainPhase(tc.phase), Members: tc.members, FailedMember: tc.failed,
			}}
			d := m.deployment
			activate(d, m.revision, 2, string(release.UID))
			if tc.recovery {
				d.Spec.Recovery = &cometv1alpha1.Recovery{TargetRevisionRef: revisionRef(previous), TargetDependencyDigest: previous.Spec.ActivationDependencyDigest}
			}
			applied(d)
			if tc.returning {
				activate(d, previous, 3, string(release.UID))
			}
			if got := returnRevision(d, release); got != tc.want {
				t.Errorf("return revision = %q, want %q", got, tc.want)
			}
			if got := heldRevision(d, []cometv1alpha1.ReleaseAuthorization{*release}); tc.want != "" && got != tc.want {
				t.Errorf("held = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUnhealthy(t *testing.T) {
	condition := func(kind string, status metav1.ConditionStatus, reason string, generation int64) func(*cometv1alpha1.ConfigDeployment) {
		return func(d *cometv1alpha1.ConfigDeployment) {
			meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{Type: kind, Status: status, Reason: reason, ObservedGeneration: generation})
		}
	}
	ready := cometv1alpha1.DeploymentConditionReady
	for name, tc := range map[string]struct {
		change func(*cometv1alpha1.ConfigDeployment)
		want   bool
	}{
		"no report":                   {func(*cometv1alpha1.ConfigDeployment) {}, false},
		"Ready":                       {condition(ready, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted, 3), false},
		"Unhealthy":                   {condition(ready, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonUnhealthy, 3), true},
		"Unhealthy, older generation": {condition(ready, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonUnhealthy, 2), false},
		"session lost":                {condition(ready, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonNoSession, 3), false},
		// A health check that fails before the commit: the epoch's outcome
		// comes from status.epochs, and the domain waits for it.
		"health check failed":        {condition(ready, metav1.ConditionFalse, "HealthCheckFailed", 3), false},
		"Unknown":                    {condition(ready, metav1.ConditionUnknown, cometv1alpha1.DeploymentReasonUnhealthy, 3), false},
		"Degraded":                   {condition(cometv1alpha1.DeploymentConditionDegraded, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonFailedEpoch, 3), true},
		"Degraded, older generation": {condition(cometv1alpha1.DeploymentConditionDegraded, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonFailedEpoch, 1), false},
		"Degraded False":             {condition(cometv1alpha1.DeploymentConditionDegraded, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonCommitted, 3), false},
	} {
		t.Run(name, func(t *testing.T) {
			d := member("element-1").deployment
			tc.change(d)
			if got := unhealthy(d); got != tc.want {
				t.Errorf("unhealthy = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestPolicyConflict(t *testing.T) {
	enrollment := func(policy string) *cometv1alpha1.Enrollment {
		e := fakeEnrollment(managed)
		e.Spec.RolloutPolicyRef.Name = policy

		return e
	}
	if got := policyConflict([]*cometv1alpha1.Enrollment{enrollment("default"), enrollment("default"), nil}); got != "" {
		t.Errorf("conflict = %q, want none", got)
	}
	if got := policyConflict([]*cometv1alpha1.Enrollment{enrollment("fast"), enrollment("default"), enrollment("fast")}); got != "default, fast" {
		t.Errorf("conflict = %q, want default, fast", got)
	}
}

func TestDomainInProgress(t *testing.T) {
	release := testRelease("release-1", 1, member("element-1"), member("element-2"))
	release.Status.Phase = cometv1alpha1.ReleasePhaseStarted
	release.Status.Domains = []cometv1alpha1.DomainStatus{
		{Name: "rack-1", Site: "site-a", Phase: cometv1alpha1.DomainPhaseInProgress, Members: []string{"element-1", "element-2"}},
		{Name: "rack-2", Site: "site-a", Phase: cometv1alpha1.DomainPhasePending, Members: []string{"element-3"}},
	}
	withdrawal := testRelease("withdrawal-1", 2, member("element-1"))
	withdrawal.Spec.Type = cometv1alpha1.ReleaseTypeEmergencyWithdrawal
	withdrawal.Status = release.Status
	all := []cometv1alpha1.ReleaseAuthorization{*withdrawal, *release}
	if got, domain := domainInProgress("element-2", all); got == nil || got.Name != "release-1" || domain != (domainKey{"rack-1", "site-a"}) {
		t.Errorf("in progress = %v %q, want release-1 rack-1", got, domain)
	}
	for _, name := range []string{"element-3", "element-4"} {
		if got, _ := domainInProgress(name, all); got != nil {
			t.Errorf("%s: in progress under %s, want none", name, got.Name)
		}
	}
	release.Status.Phase = cometv1alpha1.ReleasePhaseFailed
	if got, _ := domainInProgress("element-1", []cometv1alpha1.ReleaseAuthorization{*release}); got != nil {
		t.Error("a failed release holds its domain")
	}
	release.Status.Domains[1].Phase = cometv1alpha1.DomainPhaseSplit
	if !split(release) || slices.ContainsFunc(release.Status.Domains[:1], func(d cometv1alpha1.DomainStatus) bool { return d.Phase == cometv1alpha1.DomainPhaseSplit }) {
		t.Error("split does not see the Split domain")
	}
}

// TestReturnToRevokedPrefix has element-1's previous revision originate a
// prefix that is revoked at its deployment. The agent does not check a return
// against revoked prefixes, so the controller must not promote it, and the
// domain is split.
func TestReturnToRevokedPrefix(t *testing.T) {
	one, two := originating(t, "element-1"), member("element-2")
	release := inPhase(testRelease("release-1", 2, one, two), cometv1alpha1.ReleasePhaseStarted)
	release.Status.Domains = []cometv1alpha1.DomainStatus{{
		Name: "rack-1", Phase: cometv1alpha1.DomainPhaseInProgress, Members: []string{"element-1", "element-2"}, FailedMember: "element-2",
	}}
	d := one.deployment
	activate(d, one.revision, 2, string(release.UID))
	d.Spec.Recovery = &cometv1alpha1.Recovery{
		TargetRevisionRef: revisionRef(one.previous), TargetDependencyDigest: one.previous.Spec.ActivationDependencyDigest,
		RevokedPrefixes: []string{withdrawnPrefix},
	}
	applied(d)
	stageRevision(d, one.previous, cometv1alpha1.ChangeClassNonDisruptive)
	w := newRollout(append(members(one, two), one.previous, release)...)
	w.step(t, release)
	got := w.want(t, release, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainSplit)
	w.epoch(t, "element-1", 2)
	if got.Status.RecoveryVerified {
		t.Error("recovery is verified on a Split domain")
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionDomainSplit)
	if cond == nil || cond.Status != metav1.ConditionTrue || !strings.Contains(cond.Message, "failure domain rack-1") || !strings.Contains(cond.Message, withdrawnPrefix) {
		t.Errorf("DomainSplit = %+v, want True naming rack-1 and the revoked prefix", cond)
	}
}

// TestReturnRevokesRestoredPrefix returns element-1 under a release that
// restored withdrawnPrefix there: the return revokes it again, recorded at
// the return's epoch, and keeps the prefix revoked that the release did not
// restore.
func TestReturnRevokesRestoredPrefix(t *testing.T) {
	one, two := member("element-1"), member("element-2")
	previous := revisionOf(one.element, "b")
	setResources(t, previous, network(keptPrefix))
	setResources(t, one.revision, network(withdrawnPrefix, keptPrefix))
	release := inPhase(testRelease("release-1", 2, one, two), cometv1alpha1.ReleasePhaseStarted)
	release.Spec.RestoredPrefixes = []string{withdrawnPrefix}
	release.Status.Domains = []cometv1alpha1.DomainStatus{{
		Name: "rack-1", Phase: cometv1alpha1.DomainPhaseInProgress, Members: []string{"element-1", "element-2"}, FailedMember: "element-2",
	}}
	// The release's promotion lifted withdrawnPrefix and kept otherRevoked.
	d := one.deployment
	activate(d, one.revision, 2, string(release.UID))
	d.Spec.Recovery = &cometv1alpha1.Recovery{
		TargetRevisionRef: revisionRef(previous), TargetDependencyDigest: previous.Spec.ActivationDependencyDigest,
		RevokedPrefixes: []string{otherRevoked}, Revocations: []cometv1alpha1.Revocation{{Prefix: otherRevoked, Epoch: 1}},
	}
	applied(d)
	stageRevision(d, previous, cometv1alpha1.ChangeClassNonDisruptive)
	w := newRollout(append(members(one, two), previous, release)...)
	w.step(t, release)
	w.want(t, release, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonPromoting)
	got := w.deployment(t, "element-1")
	if got.Spec.ActivationEpoch != 3 || activeRevision(got) != previous.Name || got.Spec.AuthorizationRef.UID != string(release.UID) {
		t.Fatalf("spec = %+v, want a return to %s at epoch 3 under %s", got.Spec, previous.Name, release.Name)
	}
	r := got.Spec.Recovery
	if r == nil || !slices.Equal(r.RevokedPrefixes, []string{otherRevoked, withdrawnPrefix}) {
		t.Fatalf("recovery = %+v, want %s and %s revoked", r, otherRevoked, withdrawnPrefix)
	}
	want := []cometv1alpha1.Revocation{{Prefix: otherRevoked, Epoch: 1}, {Prefix: withdrawnPrefix, Epoch: 3}}
	if !slices.Equal(r.Revocations, want) {
		t.Errorf("revocations = %+v, want %+v", r.Revocations, want)
	}
	// The release's revision originates the restored prefix, so the return
	// has no recovery target.
	if r.TargetRevisionRef != nil {
		t.Errorf("recovery target = %s, want none", r.TargetRevisionRef.Name)
	}

	t.Run("a previous revision that originates it splits the domain", func(t *testing.T) {
		setResources(t, previous, network(withdrawnPrefix, keptPrefix))
		release.Status.Domains[0].Phase = cometv1alpha1.DomainPhaseInProgress
		w := newRollout(append(members(one, two), previous, release)...)
		w.step(t, release)
		w.want(t, release, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainSplit)
		w.epoch(t, "element-1", 2)
	})
}

// TestPromotedByReleaseSince decides whether a NotOnlyWithdrawal refusal at a
// withdrawal's target is a release overtaking it or the withdrawal's own.
func TestPromotedByReleaseSince(t *testing.T) {
	m := member("element-1")
	release := inPhase(testRelease("release-1", 1, m), cometv1alpha1.ReleasePhaseStarted)
	withdrawal := inPhase(withdrawalOf("withdrawal-1", 2, m), cometv1alpha1.ReleasePhaseStarted)
	other := inPhase(withdrawalOf("withdrawal-0", 3, m), cometv1alpha1.ReleasePhaseFailed)
	for name, tc := range map[string]struct {
		epoch         int64
		authorization string
		startEpochs   []cometv1alpha1.StartEpoch
		want          bool
	}{
		"release promoted it since":          {3, "release-1-uid", []cometv1alpha1.StartEpoch{{Deployment: "element-1", Epoch: 2}}, true},
		"no promotion since, wrong revision": {2, "release-1-uid", []cometv1alpha1.StartEpoch{{Deployment: "element-1", Epoch: 2}}, false},
		"the withdrawal promoted it":         {3, "withdrawal-1-uid", []cometv1alpha1.StartEpoch{{Deployment: "element-1", Epoch: 2}}, false},
		"another withdrawal promoted it":     {3, "withdrawal-0-uid", []cometv1alpha1.StartEpoch{{Deployment: "element-1", Epoch: 2}}, false},
		"its release is gone":                {3, "deleted-uid", []cometv1alpha1.StartEpoch{{Deployment: "element-1", Epoch: 2}}, false},
		"no start epoch for it":              {3, "release-1-uid", []cometv1alpha1.StartEpoch{{Deployment: "element-2", Epoch: 0}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			d := m.deployment.DeepCopy()
			activate(d, m.revision, tc.epoch, tc.authorization)
			w := withdrawal.DeepCopy()
			w.Status.StartEpochs = tc.startEpochs
			authorizations := []cometv1alpha1.ReleaseAuthorization{*release, *w, *other}
			if got := promotedByReleaseSince(d, w, authorizations); got != tc.want {
				t.Errorf("promoted by a release since = %t, want %t", got, tc.want)
			}
		})
	}
}
