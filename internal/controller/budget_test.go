// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	testingclock "k8s.io/utils/clock/testing"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

var changeClasses = []cometv1alpha1.ChangeClass{
	cometv1alpha1.ChangeClassNoChange,
	cometv1alpha1.ChangeClassNonDisruptive,
	cometv1alpha1.ChangeClassSessionReset,
	cometv1alpha1.ChangeClassInterfaceFlap,
	cometv1alpha1.ChangeClassDisruptive,
}

// TestMustNameDomain checks every class against every explicitFailureDomainsFrom
// value: the domain has to be named exactly when the class is at or above it.
// The commit-confirmed rule changes nothing, because explicitFailureDomainsFrom
// is at most Disruptive.
func TestMustNameDomain(t *testing.T) {
	froms := append([]cometv1alpha1.ChangeClass{""}, changeClasses...)
	for _, from := range froms {
		threshold := slices.Index(changeClasses, from)
		if from == "" {
			// Unset means the schema's default, Disruptive.
			threshold = len(changeClasses) - 1
		}
		for i, class := range changeClasses {
			for _, commitConfirmed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s from %q commit-confirmed %t", class, from, commitConfirmed), func(t *testing.T) {
					if got, want := mustNameDomain(class, from, commitConfirmed), i >= threshold; got != want {
						t.Errorf("mustNameDomain = %t, want %t", got, want)
					}
				})
			}
		}
	}
}

// inDomainStaged returns a member in a failure domain whose staged change has the
// class.
func inDomainStaged(name, domain string, class cometv1alpha1.ChangeClass) *targetObjects {
	o := member(name)
	o.element.Status.Resolved.FailureDomain = domain
	stageRevision(o.deployment, o.revision, class)

	return o
}

func TestUnnamedDomain(t *testing.T) {
	policy := testPolicy()
	platform := testPlatform("router-os-1")
	confirmed := platform.DeepCopy()
	confirmed.Spec.CommitConfirmed = true
	for name, tc := range map[string]struct {
		class    cometv1alpha1.ChangeClass
		from     cometv1alpha1.ChangeClass
		named    []string
		kind     cometv1alpha1.ReleaseType
		repair   bool
		platform *cometv1alpha1.Platform
		unstaged bool
		reason   string
		message  string
	}{
		"disruptive, not named": {
			class: cometv1alpha1.ChangeClassDisruptive, platform: platform, reason: cometv1alpha1.ReleaseReasonFailureDomainNotNamed,
			message: "failure domain rack-1 at site site-a is not named in spec.failureDomains: deployment element-1 has a Disruptive change staged",
		},
		"disruptive, named":                  {class: cometv1alpha1.ChangeClassDisruptive, platform: platform, named: []string{"rack-1"}},
		"disruptive, another domain named":   {class: cometv1alpha1.ChangeClassDisruptive, platform: platform, named: []string{"rack-2"}, reason: cometv1alpha1.ReleaseReasonFailureDomainNotNamed},
		"disruptive, commit-confirmed":       {class: cometv1alpha1.ChangeClassDisruptive, platform: confirmed, reason: cometv1alpha1.ReleaseReasonFailureDomainNotNamed},
		"disruptive, no platform":            {class: cometv1alpha1.ChangeClassDisruptive, reason: cometv1alpha1.ReleaseReasonFailureDomainNotNamed},
		"interface flap, default policy":     {class: cometv1alpha1.ChangeClassInterfaceFlap, platform: platform},
		"interface flap, from session reset": {class: cometv1alpha1.ChangeClassInterfaceFlap, from: cometv1alpha1.ChangeClassSessionReset, platform: platform, reason: cometv1alpha1.ReleaseReasonFailureDomainNotNamed, message: "rollout policy default needs the domain of every change from SessionReset named"},
		"disruptive, not staged yet":         {class: cometv1alpha1.ChangeClassDisruptive, platform: platform, unstaged: true},
		"disruptive, emergency withdrawal":   {class: cometv1alpha1.ChangeClassDisruptive, platform: platform, kind: cometv1alpha1.ReleaseTypeEmergencyWithdrawal},
		"disruptive, repair":                 {class: cometv1alpha1.ChangeClassDisruptive, platform: platform, repair: true},
	} {
		t.Run(name, func(t *testing.T) {
			o := inDomainStaged("element-1", "rack-1", tc.class)
			release := testRelease("release-1", 1, o)
			release.Spec.Type = cmp.Or(tc.kind, cometv1alpha1.ReleaseTypeRelease)
			release.Spec.FailureDomains = tc.named
			release.Spec.Repair = tc.repair
			if tc.unstaged {
				o.deployment.Status.Staged.Revision = "another"
			}
			p := policy.DeepCopy()
			p.Spec.ExplicitFailureDomainsFrom = tc.from
			err := unnamedDomain(release, &release.Spec.Deployments[0], o, p, tc.platform)
			wantReason(t, err, tc.reason)
			if err != nil && !strings.Contains(err.Error(), tc.message) {
				t.Errorf("err = %v, want it to say %q", err, tc.message)
			}
		})
	}
}

func TestDomainsInProgress(t *testing.T) {
	element := func(name, domain, site string) *cometv1alpha1.NetworkElement {
		e := inFailureDomain(name, domain)
		e.Spec.Site = site

		return &e
	}
	elements := map[string]*cometv1alpha1.NetworkElement{
		"element-1": element("element-1", "rack-1", "site-a"),
		"element-5": element("element-5", "rack-5", "site-a"),
		"element-6": element("element-6", "rack-6", "site-b"),
		"element-7": element("element-7", "rack-7", "site-a"),
		"element-8": element("element-8", "rack-8", "site-a"),
	}
	release := testRelease("release-1", 2, member("element-1"))
	release.Status.Phase = cometv1alpha1.ReleasePhaseStarted
	release.Status.Domains = []cometv1alpha1.DomainStatus{
		{Name: "rack-1", Site: "site-a", Phase: cometv1alpha1.DomainPhaseInProgress, Members: []string{"element-1"}},
		{Name: "rack-2", Site: "site-a", Phase: cometv1alpha1.DomainPhasePending},
		{Name: "rack-3", Site: "site-a", Phase: cometv1alpha1.DomainPhaseComplete},
	}
	// The copy in the list is older; the release's own status counts.
	stale := release.DeepCopy()
	stale.Status.Domains[1].Phase = cometv1alpha1.DomainPhaseInProgress
	withdrawal := testRelease("withdrawal-1", 3, member("element-5"))
	withdrawal.Spec.Type = cometv1alpha1.ReleaseTypeEmergencyWithdrawal
	withdrawal.Status.Phase = cometv1alpha1.ReleasePhaseStarted
	inFlightUnder := func(name string, a *cometv1alpha1.ReleaseAuthorization) *cometv1alpha1.ConfigDeployment {
		d := member(name).deployment
		activate(d, oldRevision(d.Namespace, "b"), 4, string(a.UID))
		reportStage(d, cometv1alpha1.ActivationStageApplied)

		return d
	}
	committed := inFlightUnder("element-7", withdrawal)
	applied(committed)
	over := testRelease("release-0", 1, member("element-8"))
	over.Status.Phase = cometv1alpha1.ReleasePhaseFailed
	over.Status.RecoveryVerified = true
	deployments := map[string]*cometv1alpha1.ConfigDeployment{
		// The withdrawal holds rack-5 while its epoch is in flight there.
		"element-5": inFlightUnder("element-5", withdrawal),
		// A deployment at another site counts there.
		"element-6": inFlightUnder("element-6", withdrawal),
		// A committed epoch holds nothing.
		"element-7": committed,
		// Nor does one whose authorization is over, though no outcome came.
		"element-8": inFlightUnder("element-8", over),
	}
	busy := domainsInProgress(release, []cometv1alpha1.ReleaseAuthorization{*stale, *withdrawal, *over}, deployments, elements)
	want := map[domainKey]bool{{"rack-1", "site-a"}: true, {"rack-5", "site-a"}: true, {"rack-6", "site-b"}: true}
	if fmt.Sprint(busy) != fmt.Sprint(want) {
		t.Errorf("in progress = %v, want %v", busy, want)
	}
	if a, b := inProgressAt(busy, "site-a"), inProgressAt(busy, "site-b"); a != 2 || b != 1 {
		t.Errorf("in progress at site-a, site-b = %d, %d, want 2, 1", a, b)
	}
	if got := maxUnavailable(&cometv1alpha1.RolloutPolicy{}); got != 1 {
		t.Errorf("maxUnavailable unset = %d, want 1", got)
	}
}

// TestInFlightOrphaned checks that an epoch whose authorization was deleted,
// such as a standing DriftRestore, stays in flight until it settles.
func TestInFlightOrphaned(t *testing.T) {
	elements := map[string]*cometv1alpha1.NetworkElement{}
	for _, name := range []string{"element-1", "element-2", "element-3", "element-4"} {
		e := inFailureDomain(name, "rack-"+name)
		e.Spec.Site = "site-a"
		elements[name] = &e
	}
	deployments := map[string]*cometv1alpha1.ConfigDeployment{}
	for name, stage := range map[string]cometv1alpha1.ActivationStage{
		"element-1": cometv1alpha1.ActivationStageApplied,
		"element-2": cometv1alpha1.ActivationStageApplyFailed,
		"element-3": "",
		"element-4": cometv1alpha1.ActivationStageDegraded,
	} {
		d := member(name).deployment
		activate(d, oldRevision(d.Namespace, "b"), 4, "deleted-restore-uid")
		if stage == "" {
			applied(d)
		} else {
			reportStage(d, stage)
		}
		deployments[name] = d
	}
	release := testRelease("release-1", 2, member("element-9"))
	release.Status.Phase = cometv1alpha1.ReleasePhaseStarted
	// No authorization in the list has the UID the deployments name.
	authorizations := []cometv1alpha1.ReleaseAuthorization{*release}
	if got, want := inFlight(deployments, authorizations), []string{"element-1", "element-2"}; !slices.Equal(got, want) {
		t.Errorf("in flight = %v, want %v", got, want)
	}
	if got := restoringMember([]string{"element-3", "element-2", "element-1"}, deployments, authorizations); got != "element-2" {
		t.Errorf("restoring member = %q, want element-2", got)
	}
	busy := domainsInProgress(release, authorizations, deployments, elements)
	want := map[domainKey]bool{{"rack-element-1", "site-a"}: true, {"rack-element-2", "site-a"}: true}
	if fmt.Sprint(busy) != fmt.Sprint(want) {
		t.Errorf("in progress = %v, want %v", busy, want)
	}
}

func TestBusyFor(t *testing.T) {
	release := testRelease("release-1", 1)
	release.Status.Domains = []cometv1alpha1.DomainStatus{
		{Name: "rack-1", Site: "site-a", Phase: cometv1alpha1.DomainPhaseInProgress, Members: []string{"element-1", "element-2"}},
		{Name: "rack-2", Site: "site-a", Phase: cometv1alpha1.DomainPhaseInProgress, Members: []string{"element-3"}},
		{Name: "rack-3", Site: "site-a", Phase: cometv1alpha1.DomainPhaseComplete, Members: []string{"element-4"}},
	}
	got := busyFor(release, &release.Status.Domains[0], []string{"element-2", "element-3", "element-4", "element-9"})
	if want := []string{"element-2", "element-4", "element-9"}; !slices.Equal(got, want) {
		t.Errorf("busy = %v, want %v", got, want)
	}
}

// TestStop checks that a failure fails the release only once no domain is in
// progress, and that the first failure, or a Split, decides the reason.
func TestStop(t *testing.T) {
	r := &releaseReconciler{clock: testingclock.NewFakeClock(time.Unix(1700000000, 0))}
	release := testRelease("release-1", 1)
	release.Status.Phase = cometv1alpha1.ReleasePhaseStarted
	release.Status.Domains = []cometv1alpha1.DomainStatus{
		{Name: "rack-1", Site: "site-a", Phase: cometv1alpha1.DomainPhaseRolledBack, Members: []string{"element-1"}, FailedMember: "element-1"},
		{Name: "rack-2", Site: "site-a", Phase: cometv1alpha1.DomainPhaseInProgress, Members: []string{"element-3", "element-4"}},
		{Name: "rack-3", Site: "site-b", Phase: cometv1alpha1.DomainPhaseInProgress, Members: []string{"element-5"}, FailedMember: "element-5"},
	}
	r.stop(release, nil, "element-1", cometv1alpha1.ReleaseReasonTargetFailed, "epoch 2 of deployment element-1 failed")
	if release.Status.Phase != cometv1alpha1.ReleasePhaseStarted || !stopping(release) {
		t.Fatalf("phase = %s, want Started and stopping while domains are in progress", release.Status.Phase)
	}
	if got := release.Status.Domains[1].FailedMember; got != "element-1" {
		t.Errorf("rack-2 failed member = %q, want element-1, so it returns", got)
	}
	if got := release.Status.Domains[2].FailedMember; got != "element-5" {
		t.Errorf("rack-3 failed member = %q, want its own element-5", got)
	}

	release.Status.Domains[1].Phase = cometv1alpha1.DomainPhaseRolledBack
	r.stop(release, nil, "element-1", cometv1alpha1.ReleaseReasonDomainRolledBack, "failure domain rack-2 at site site-a rolled back")
	if release.Status.Phase != cometv1alpha1.ReleasePhaseStarted {
		t.Fatalf("phase = %s, want Started while rack-3 is in progress", release.Status.Phase)
	}

	split := release.DeepCopy()
	r.splitDomain(split, &split.Status.Domains[2], nil, "the return of element-5 to its previous revision did not commit")
	wantProgress(t, split, cometv1alpha1.ReleaseReasonDomainSplit, "failure domain rack-3 at site site-b is split")
	if split.Status.RecoveryVerified {
		t.Error("a split release has its recovery verified")
	}

	release.Status.Domains[2].Phase = cometv1alpha1.DomainPhaseRolledBack
	r.stop(release, nil, "element-5", cometv1alpha1.ReleaseReasonTargetFailed, "epoch 3 of deployment element-5 failed")
	wantProgress(t, release, cometv1alpha1.ReleaseReasonTargetFailed, "epoch 2 of deployment element-1 failed")
	if meta.FindStatusCondition(release.Status.Conditions, cometv1alpha1.ReleaseConditionFailing) != nil {
		t.Error("a failed release keeps its Failing condition")
	}
}

// wantProgress fails unless the release failed with the reason and a message
// that holds message.
func wantProgress(t *testing.T, release *cometv1alpha1.ReleaseAuthorization, reason, message string) {
	t.Helper()
	c := meta.FindStatusCondition(release.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing)
	if release.Status.Phase != cometv1alpha1.ReleasePhaseFailed || c == nil || c.Reason != reason || !strings.Contains(c.Message, message) || c.Status == metav1.ConditionTrue {
		t.Errorf("phase = %s, progressing = %+v, want Failed %s saying %q", release.Status.Phase, c, reason, message)
	}
}

// TestRecordSites gives domains recorded before sites were the site of a
// member, or unknown once none exists.
func TestRecordSites(t *testing.T) {
	e := inFailureDomain("element-1", "rack-1")
	e.Spec.Site = "site-b"
	w := newRollout(&e)
	release := testRelease("release-1", 1)
	release.Status.Domains = []cometv1alpha1.DomainStatus{
		{Name: "rack-1", Members: []string{"element-9", "element-1"}},
		{Name: "rack-2", Members: []string{"element-2"}},
		{Name: "rack-3", Site: "site-c", Members: []string{"element-3"}},
	}
	if err := w.r.recordSites(t.Context(), release); err != nil {
		t.Fatal(err)
	}
	var sites []string
	for _, d := range release.Status.Domains {
		sites = append(sites, d.Site)
	}
	if want := []string{"site-b", unknownSite, "site-c"}; !slices.Equal(sites, want) {
		t.Errorf("sites = %v, want %v", sites, want)
	}
}

func TestStopRepair(t *testing.T) {
	r := &releaseReconciler{clock: testingclock.NewFakeClock(time.Unix(1700000000, 0))}
	repair := func() *cometv1alpha1.ReleaseAuthorization {
		release := testRelease("repair-1", 2)
		release.Spec.Repair = true
		release.Status.Phase = cometv1alpha1.ReleasePhaseStarted
		release.Status.Domains = []cometv1alpha1.DomainStatus{
			{Name: "rack-1", Site: "site-a", Phase: cometv1alpha1.DomainPhaseInProgress, Members: []string{"element-1", "element-2"}},
			{Name: "rack-2", Site: "site-a", Phase: cometv1alpha1.DomainPhaseInProgress, Members: []string{"element-3", "element-4"}},
			{Name: "rack-3", Site: "site-a", Phase: cometv1alpha1.DomainPhasePending, Members: []string{"element-5"}},
		}

		return release
	}
	want := func(t *testing.T, release *cometv1alpha1.ReleaseAuthorization, reason, failed string) {
		t.Helper()
		wantProgress(t, release, reason, "")
		got := release.Status.Domains
		if got[0].Phase != cometv1alpha1.DomainPhaseStopped || got[0].FailedMember != failed {
			t.Errorf("rack-1 = %s/%q, want Stopped/%q", got[0].Phase, got[0].FailedMember, failed)
		}
		// The other domain stops where it is: a repair returns nothing.
		if got[1].Phase != cometv1alpha1.DomainPhaseStopped || got[1].FailedMember != "" {
			t.Errorf("rack-2 = %s/%q, want Stopped with no failed member", got[1].Phase, got[1].FailedMember)
		}
		if got[2].Phase != cometv1alpha1.DomainPhasePending {
			t.Errorf("rack-3 = %s, want Pending", got[2].Phase)
		}
		if !stopping(release) {
			t.Error("a stopped repair is not stopping")
		}
	}

	t.Run("a member fails", func(t *testing.T) {
		release := repair()
		stopRepair(release, &release.Status.Domains[0], "element-2", "epoch 3 of deployment element-2 failed", r.clock.Now(), nil)
		want(t, release, cometv1alpha1.ReleaseReasonRepairFailed, "element-2")
	})
	t.Run("a domain cannot start", func(t *testing.T) {
		release := repair()
		release.Status.Domains[0].Phase = cometv1alpha1.DomainPhaseStopped
		release.Status.Domains[0].FailedMember = "element-2"
		r.stop(release, nil, "element-2", cometv1alpha1.ReleaseReasonSuperseded, "failure domain rack-1 at site site-a cannot start")
		want(t, release, cometv1alpha1.ReleaseReasonSuperseded, "element-2")
	})
	t.Run("Stopped alone is a recorded failure", func(t *testing.T) {
		release := repair()
		release.Status.Domains[1].Phase = cometv1alpha1.DomainPhaseStopped
		if !stopping(release) {
			t.Error("a release with a Stopped domain is not stopping")
		}
	})
}

// TestOwnFailureReplacesCause has a member of a domain that returns after
// another domain's failure end Degraded: the domain names it, rolls back and
// leaves it to a repair, and the release keeps the first failure.
func TestOwnFailureReplacesCause(t *testing.T) {
	r := &releaseReconciler{clock: testingclock.NewFakeClock(time.Unix(1700000000, 0))}
	objects := []*targetObjects{member("element-1"), member("element-2"), member("element-3"), member("element-4")}
	release := inPhase(testRelease("release-1", 2, objects...), cometv1alpha1.ReleasePhaseStarted)
	deployments := map[string]*cometv1alpha1.ConfigDeployment{}
	for _, o := range objects {
		deployments[o.deployment.Name] = o.deployment
	}
	for _, name := range []string{"element-1", "element-3"} {
		o := objects[slices.IndexFunc(objects, func(o *targetObjects) bool { return o.deployment.Name == name })]
		activate(o.deployment, o.revision, 2, string(release.UID))
		reportStage(o.deployment, cometv1alpha1.ActivationStageDegraded)
	}
	first := "failure domain rack-1 at site site-a rolled back after element-1 failed"
	meta.SetStatusCondition(&release.Status.Conditions, metav1.Condition{
		Type: cometv1alpha1.ReleaseConditionFailing, Status: metav1.ConditionTrue, Reason: cometv1alpha1.ReleaseReasonDomainRolledBack, Message: first,
	})
	release.Status.Domains = []cometv1alpha1.DomainStatus{
		{Name: "rack-1", Site: "site-a", Phase: cometv1alpha1.DomainPhaseRolledBack, Members: []string{"element-1", "element-2"}, FailedMember: "element-1"},
		// rack-1's failure made rack-2 return; then element-3 ended Degraded.
		{Name: "rack-2", Site: "site-a", Phase: cometv1alpha1.DomainPhaseInProgress, Members: []string{"element-3", "element-4"}, FailedMember: "element-1"},
	}

	if _, _, err := r.runDomain(t.Context(), release, &release.Status.Domains[1], deployments, nil, "release-1"); err != nil {
		t.Fatal(err)
	}
	if got := release.Status.Domains[1]; got.Phase != cometv1alpha1.DomainPhaseRolledBack || got.FailedMember != "element-3" {
		t.Errorf("rack-2 = %s/%q, want RolledBack/element-3", got.Phase, got.FailedMember)
	}
	wantProgress(t, release, cometv1alpha1.ReleaseReasonDomainRolledBack, first)
	if got := entryOf(release, "element-3"); got == nil || got.Cause != cometv1alpha1.LeftBehindDegraded {
		t.Errorf("element-3 left behind = %+v, want Degraded", got)
	}
	if meta.FindStatusCondition(release.Status.Conditions, cometv1alpha1.ReleaseConditionDomainSplit) != nil {
		t.Error("rack-2 split")
	}
}
