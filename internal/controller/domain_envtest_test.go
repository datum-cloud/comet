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
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// TestFailureDomains runs the whole controller, with the test as the
// deployment repo and the agent, on releases whose targets share failure
// domains.
func TestFailureDomains(t *testing.T) {
	env := startController(t)

	for name, test := range map[string]func(*testing.T, *fixture, *controllerEnv){
		"in name order":                                testDomainInOrder,
		"not started, paused":                          testDomainNotStartedPaused,
		"not started, not Ready":                       testDomainNotStartedNotReady,
		"not started, not targeted":                    testDomainNotStartedNotTargeted,
		"not started, not enrolled":                    testDomainNotStartedNotEnrolled,
		"rolled back":                                  testDomainRolledBack,
		"committed member unhealthy":                   testCommittedMemberUnhealthy,
		"split, failed return":                         testDomainSplitFailedReturn,
		"split, no recovery target":                    testDomainSplitNoRecoveryTarget,
		"membership changed":                           testMembershipChanged,
		"withdrawal waits for the domain":              testWithdrawalWaitsForDomain,
		"release finishes its domain":                  testReleaseFinishesDomainBesideWithdrawal,
		"silent agent in another domain":               testSilentAgentOtherDomain,
		"policy conflict":                              testPolicyConflict,
		"controller restarted between members":         testRestartBetweenMembers,
		"split, failed member gone":                    testDomainSplitFailedMemberGone,
		"target elsewhere fails":                       testTargetElsewhereFails,
		"member left to a withdrawal":                  testMemberLeftToWithdrawal,
		"decommissioning element":                      testDecommissioningElement,
		"withdrawal after the domain returns":          testWithdrawalAfterDomainReturns,
		"return revokes a restored prefix":             testReturnRevokesRestoredPrefix,
		"maxUnavailable 1, one domain at a time":       testBudgetOne,
		"maxUnavailable 2, two domains at a time":      testBudgetTwo,
		"sites have their own budgets":                 testBudgetPerSite,
		"a disruptive change names its domain":         testDomainNamed,
		"a disruptive change staged after the start":   testDomainNamedAfterStart,
		"one domain name at two sites":                 testSameNameTwoSites,
		"a failure returns every domain in progress":   testFailureReturnsEveryDomain,
		"a second failure in a returning domain":       testSecondFailure,
		"a domain that is not ready holds up no other": testWaitingDomainHoldsNothing,
		"a disruptive change staged mid-domain":        testDomainNamedMidDomain,
		"events, complete":                             testEventsComplete,
		"events, rolled back":                          testEventsRolledBack,
		"events, split":                                testEventsSplit,
		"stuck on a recovery conflict":                 testStuckRecoveryConflict,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, env)
			f.platform(t, "router-os-1")
			f.declare(t, "router-os-1", testDeclaration("BGPNetwork.spec", "VLAN.spec"))
			f.policy(t)
			test(t, f, env)
		})
	}
}

// pairDomain is the failure domain of the pairs the tests roll out.
const pairDomain = "rack-1"

// waitDomain waits until the release records the pair's domain in this phase.
func (f *fixture) waitDomain(t *testing.T, r *cometv1alpha1.ReleaseAuthorization, phase cometv1alpha1.DomainPhase) *cometv1alpha1.DomainStatus {
	t.Helper()
	domain := pairDomain
	var got *cometv1alpha1.DomainStatus
	eventually(t, func() error {
		var release cometv1alpha1.ReleaseAuthorization
		if err := f.Get(t.Context(), client.ObjectKeyFromObject(r), &release); err != nil {
			return err
		}
		got = domainByName(&release, domain)
		if got == nil || got.Phase != phase {
			return fmt.Errorf("release %s: domains = %+v, want %s %s", r.Name, release.Status.Domains, domain, phase)
		}

		return nil
	})

	return got
}

func domainByName(release *cometv1alpha1.ReleaseAuthorization, name string) *cometv1alpha1.DomainStatus {
	for i := range release.Status.Domains {
		if release.Status.Domains[i].Name == name {
			return &release.Status.Domains[i]
		}
	}

	return nil
}

// vlan creates a VLAN of the element, whose name the test changes.
func (f *fixture) vlan(t *testing.T, element string) *cometv1alpha1.VLAN {
	t.Helper()
	v := &cometv1alpha1.VLAN{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: element + "-vlan"},
		Spec:       cometv1alpha1.VLANSpec{NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: element}, VLANID: 10, Name: "old"},
	}
	if err := f.Create(t.Context(), v); err != nil {
		t.Fatal(err)
	}

	return v
}

// network creates a BGPNetwork of the element that originates both test
// prefixes.
func (f *fixture) network(t *testing.T, element string) *cometv1alpha1.BGPNetwork {
	t.Helper()
	n := &cometv1alpha1.BGPNetwork{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: element + "-network"},
		Spec: cometv1alpha1.BGPNetworkSpec{
			NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: element}, AddressFamily: "ipv4",
			Prefixes: []cometv1alpha1.IPPrefix{withdrawnPrefix, keptPrefix},
		},
	}
	if err := f.Create(t.Context(), n); err != nil {
		t.Fatal(err)
	}

	return n
}

// newCandidate changes the element's intent, waits for the candidate that
// follows, and has the agent stage it.
func (f *fixture) newCandidate(t *testing.T, element string, change func()) {
	t.Helper()
	before := candidateName(f.deploymentOf(t, element))
	change()
	d := f.waitDeploymentOf(t, element, "a new candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != before })
	f.stageOn(t, element, candidateName(d), cometv1alpha1.ChangeClassNonDisruptive)
}

// committedPair takes element-1 and element-2 in rack-1, each with a VLAN, to
// Managed and commits their first revisions. It then renames each VLAN and has
// the agent stage the change. It returns the first revisions.
func (f *fixture) committedPair(t *testing.T) map[string]string {
	t.Helper()
	vlans := map[string]*cometv1alpha1.VLAN{}
	for _, element := range []string{"element-1", "element-2"} {
		vlans[element] = f.vlan(t, element)
		f.memberOf(t, "rack-1", element)
	}
	first := f.authorize(t, f.releaseOf(t, "release-0", 1, "element-1", "element-2"))
	committed := map[string]string{}
	for _, element := range []string{"element-1", "element-2"} {
		committed[element] = activeRevision(f.waitEpoch(t, element, 1))
		f.report(t, element, applied)
	}
	f.waitRelease(t, first, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	for element, v := range vlans {
		f.newCandidate(t, element, func() { f.patch(t, v, func() { v.Spec.Name = "new" }) })
	}

	return committed
}

// setHealth writes element-1's Ready condition as the agent does once a
// revision has committed.
func (f *fixture) setHealth(t *testing.T, status metav1.ConditionStatus, reason string) {
	t.Helper()
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) {
		meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{
			Type: cometv1alpha1.DeploymentConditionReady, Status: status, Reason: reason, ObservedGeneration: d.Generation,
		})
	})
}

// recovered reports the active epoch as failed and the element as back on its
// recovery target, which is the revision it last committed.
func reportRecovered(d *cometv1alpha1.ConfigDeployment) {
	reportStage(d, cometv1alpha1.ActivationStageRecovered)
}

// waitReturn waits until the member's candidate is its previous revision, has
// the agent stage it, and waits for its promotion as the next epoch.
func (f *fixture) waitReturn(t *testing.T, r *cometv1alpha1.ReleaseAuthorization, element, previous string) {
	t.Helper()
	epoch := f.deploymentOf(t, element).Spec.ActivationEpoch + 1
	f.waitDeploymentOf(t, element, "candidate "+previous, func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) == previous })
	// Nothing is promoted before the agent has staged it.
	f.wantEpoch(t, element, epoch-1)
	f.stageOn(t, element, previous, cometv1alpha1.ChangeClassNonDisruptive)
	d := f.waitEpoch(t, element, epoch)
	if activeRevision(d) != previous || d.Spec.RenderedDigest != renderedDigest(previous) || d.Spec.AuthorizationRef.UID != string(r.UID) {
		t.Errorf("spec = %+v, want a return to %s under %s with its staged digest", d.Spec, previous, r.Name)
	}
}

func testDomainInOrder(t *testing.T, f *fixture, _ *controllerEnv) {
	f.memberOf(t, "rack-1", "element-2")
	f.memberOf(t, "rack-1", "element-1")
	r := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-2", "element-1"))
	if got := f.waitDomain(t, r, cometv1alpha1.DomainPhaseInProgress); !slices.Equal(got.Members, []string{"element-1", "element-2"}) {
		t.Errorf("members = %v, want element-1 and element-2", got.Members)
	}
	f.waitEpoch(t, "element-1", 1)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonPromoting)
	f.wantEpoch(t, "element-2", 0)
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageApplied) })
	f.wantEpoch(t, "element-2", 0)

	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 1)
	f.report(t, "element-2", applied)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.waitDomain(t, r, cometv1alpha1.DomainPhaseComplete)
}

// pair takes element-1 and element-2 in rack-1 to Managed, and returns
// element-2's enrollment.
func (f *fixture) pair(t *testing.T) *cometv1alpha1.Enrollment {
	t.Helper()
	f.memberOf(t, pairDomain, "element-1")

	return f.memberOf(t, pairDomain, "element-2")
}

// wantNotStarted waits for the release to show the reason, and checks that
// neither member was promoted.
func (f *fixture) wantNotStarted(t *testing.T, r *cometv1alpha1.ReleaseAuthorization, phase cometv1alpha1.ReleasePhase, reason string) {
	t.Helper()
	f.waitRelease(t, r, phase, reason)
	f.wantEpoch(t, "element-1", 0)
	f.wantEpoch(t, "element-2", 0)
}

func testDomainNotStartedPaused(t *testing.T, f *fixture, _ *controllerEnv) {
	two := f.pair(t)
	f.patch(t, two, func() { two.Spec.Paused = true })
	f.waitDeploymentOf(t, "element-2", "paused", func(d *cometv1alpha1.ConfigDeployment) bool { return d.Spec.Paused })
	r := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1", "element-2"))
	f.wantNotStarted(t, r, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonDeploymentPaused)
}

func testDomainNotStartedNotReady(t *testing.T, f *fixture, _ *controllerEnv) {
	f.pair(t)
	f.setOutOfBandOf(t, "element-2", metav1.ConditionFalse, cometv1alpha1.ReasonManagementAddressNotFound, "no interface holds the address")
	r := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1", "element-2"))
	f.wantNotStarted(t, r, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForDomain)
	f.setOutOfBandOf(t, "element-2", metav1.ConditionTrue, cometv1alpha1.ReasonManagementOutOfBand, "passed")
	f.waitEpoch(t, "element-1", 1)
}

func testDomainNotStartedNotTargeted(t *testing.T, f *fixture, _ *controllerEnv) {
	f.pair(t)
	r := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1"))
	f.wantNotStarted(t, r, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonMemberNotTargeted)
}

func testDomainNotStartedNotEnrolled(t *testing.T, f *fixture, _ *controllerEnv) {
	f.memberOf(t, "rack-1", "element-1")
	f.element(t, func(e *cometv1alpha1.NetworkElement) {
		e.Name, e.Spec.Serial, e.Spec.FailureDomain = "element-2", "SN-element-2", "rack-1"
	})
	// The release records the members it sees first, so element-2 has to be
	// in rack-1 by then.
	eventually(t, func() error {
		if domain := failureDomain(f.networkElement(t, "element-2")); domain.name != "rack-1" {
			return fmt.Errorf("element-2 is in failure domain %s, want rack-1", domain)
		}

		return nil
	})
	r := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1"))
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonMemberNotTargeted)
	f.wantEpoch(t, "element-1", 0)
}

func testDomainRolledBack(t *testing.T, f *fixture, _ *controllerEnv) {
	previous := f.committedPair(t)
	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1", "element-2"))
	d := f.waitEpoch(t, "element-1", 2)
	if rec := d.Spec.Recovery; rec == nil || rec.TargetRevisionRef == nil || rec.TargetRevisionRef.Name != previous["element-1"] {
		t.Fatalf("recovery = %+v, want %s", rec, previous["element-1"])
	}
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 2)

	// element-2 fails health and is still recovering: nothing returns yet.
	f.report(t, "element-2", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageApplyFailed) })
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonPromoting)
	f.wantEpoch(t, "element-1", 2)
	if got := candidateName(f.deploymentOf(t, "element-1")); got == previous["element-1"] {
		t.Errorf("candidate of element-1 is %s before element-2 recovered", got)
	}

	f.report(t, "element-2", reportRecovered)
	f.waitReturn(t, r, "element-1", previous["element-1"])
	f.wantEpoch(t, "element-2", 2)
	f.report(t, "element-1", applied)
	got := f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainRolledBack)
	if !got.Status.RecoveryVerified || meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionDomainSplit) != nil {
		t.Errorf("status = %+v, want recovery verified and no split", got.Status)
	}
	if domain := domainByName(got, "rack-1"); domain.Phase != cometv1alpha1.DomainPhaseRolledBack || domain.FailedMember != "element-2" {
		t.Errorf("domain = %+v, want RolledBack after element-2 failed", domain)
	}
}

// testCommittedMemberUnhealthy also has the member report Ready again before
// the domain returns: the failure holds.
func testCommittedMemberUnhealthy(t *testing.T, f *fixture, _ *controllerEnv) {
	previous := f.committedPair(t)
	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1", "element-2"))
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", applied)
	f.setHealth(t, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	f.waitEpoch(t, "element-2", 2)

	// A lost session is not a loss of health.
	f.setHealth(t, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonNoSession)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonPromoting)
	if got := f.waitDomain(t, r, cometv1alpha1.DomainPhaseInProgress); got.FailedMember != "" {
		t.Fatalf("domain failed on a lost session: %+v", got)
	}

	f.setHealth(t, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonUnhealthy)
	eventually(t, func() error {
		got := f.waitDomain(t, r, cometv1alpha1.DomainPhaseInProgress)
		if got.FailedMember != "element-1" {
			return fmt.Errorf("failed member = %q, want element-1", got.FailedMember)
		}

		return nil
	})
	f.setHealth(t, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)

	// element-2's epoch runs to its end and commits; then both return, the
	// last first.
	f.report(t, "element-2", applied)
	f.waitReturn(t, r, "element-2", previous["element-2"])
	f.wantEpoch(t, "element-1", 2)
	f.report(t, "element-2", applied)
	f.waitReturn(t, r, "element-1", previous["element-1"])
	f.report(t, "element-1", applied)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainRolledBack)
}

func testDomainSplitFailedReturn(t *testing.T, f *fixture, _ *controllerEnv) {
	previous := f.committedPair(t)
	v := f.vlan(t, "element-3")
	f.memberOf(t, "rack-2", "element-3")
	base := f.authorize(t, f.releaseOf(t, "release-0b", 2, "element-3"))
	f.waitEpoch(t, "element-3", 1)
	f.report(t, "element-3", applied)
	f.waitRelease(t, base, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.newCandidate(t, "element-3", func() { f.patch(t, v, func() { v.Spec.Name = "new" }) })

	r := f.authorize(t, f.releaseOf(t, "release-1", 3, "element-1", "element-2", "element-3"))
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 2)
	f.report(t, "element-2", func(d *cometv1alpha1.ConfigDeployment) {
		reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
	})
	f.waitReturn(t, r, "element-1", previous["element-1"])
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageDegraded) })
	wantSplit(t, f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainSplit), "rack-1")
	f.wantEpoch(t, "element-3", 1)
}

func testDomainSplitNoRecoveryTarget(t *testing.T, f *fixture, _ *controllerEnv) {
	f.pair(t)
	r := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1", "element-2"))
	if d := f.waitEpoch(t, "element-1", 1); d.Spec.Recovery != nil {
		t.Fatalf("recovery = %+v, want none on the first promotion", d.Spec.Recovery)
	}
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 1)
	f.report(t, "element-2", func(d *cometv1alpha1.ConfigDeployment) {
		reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
	})
	wantSplit(t, f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainSplit), "rack-1")
	f.wantEpoch(t, "element-1", 1)
}

func wantSplit(t *testing.T, r *cometv1alpha1.ReleaseAuthorization, domain string) {
	t.Helper()
	if r.Status.RecoveryVerified {
		t.Error("recovery is verified on a Split domain")
	}
	if got := domainByName(r, domain); got == nil || got.Phase != cometv1alpha1.DomainPhaseSplit {
		t.Errorf("domain = %+v, want %s Split", got, domain)
	}
	cond := meta.FindStatusCondition(r.Status.Conditions, cometv1alpha1.ReleaseConditionDomainSplit)
	if cond == nil || cond.Status != metav1.ConditionTrue || !strings.Contains(cond.Message, "failure domain "+domain+" ") {
		t.Errorf("DomainSplit = %+v, want True naming %s", cond, domain)
	}
}

// testMembershipChanged has element-2 leave rack-1 while the release for
// rack-1 waits for another one.
func testMembershipChanged(t *testing.T, f *fixture, _ *controllerEnv) {
	f.memberOf(t, "rack-1", "element-1")
	f.memberOf(t, "rack-1", "element-2")
	f.member(t, "element-3")
	first := f.authorize(t, f.releaseOf(t, "release-0", 1, "element-3"))
	f.waitEpoch(t, "element-3", 1)
	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1", "element-2"))
	if got := f.waitDomain(t, r, cometv1alpha1.DomainPhasePending); !slices.Equal(got.Members, []string{"element-1", "element-2"}) {
		t.Fatalf("members = %v, want element-1 and element-2", got.Members)
	}

	var e cometv1alpha1.NetworkElement
	if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: "element-2"}, &e); err != nil {
		t.Fatal(err)
	}
	f.patch(t, &e, func() { e.Spec.FailureDomain = "rack-2" })
	f.report(t, "element-3", applied)
	f.waitRelease(t, first, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonMembershipChanged)
	f.wantEpoch(t, "element-1", 0)

	next := f.authorize(t, f.releaseOf(t, "release-2", 3, "element-1"))
	f.waitEpoch(t, "element-1", 1)
	f.report(t, "element-1", applied)
	f.waitRelease(t, next, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
}

// withdrawPrefix takes the withdrawn prefix out of the element's intent and
// returns a withdrawal of the revision that follows.
func (f *fixture) withdrawPrefix(t *testing.T, n *cometv1alpha1.BGPNetwork, name string, sequence int64) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	element := n.Spec.NetworkElementRef.Name
	f.newCandidate(t, element, func() { f.patch(t, n, func() { n.Spec.Prefixes = []cometv1alpha1.IPPrefix{keptPrefix} }) })

	return f.withdrawalOf(t, name, sequence, element)
}

func testWithdrawalWaitsForDomain(t *testing.T, f *fixture, _ *controllerEnv) {
	n := f.network(t, "element-1")
	f.memberOf(t, "rack-1", "element-1")
	f.memberOf(t, "rack-1", "element-2")
	r := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1", "element-2"))
	f.waitEpoch(t, "element-1", 1)
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 1)

	w := f.authorize(t, f.withdrawPrefix(t, n, "withdrawal-1", 2))
	got := f.waitRelease(t, w, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForActivation)
	if message := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing).Message; !strings.Contains(message, "failure domain rack-1 at site site-a of element-1 is in progress under release release-1") {
		t.Errorf("message = %q, want it to name rack-1 and release-1", message)
	}
	f.wantEpoch(t, "element-1", 1)

	f.report(t, "element-2", applied)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", applied)
	f.waitRelease(t, w, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
}

// testReleaseFinishesDomainBesideWithdrawal starts a withdrawal at element-4
// while the release is half way through rack-1.
func testReleaseFinishesDomainBesideWithdrawal(t *testing.T, f *fixture, _ *controllerEnv) {
	n := f.network(t, "element-4")
	f.member(t, "element-4")
	base := f.authorize(t, f.releaseOf(t, "release-0", 1, "element-4"))
	f.waitEpoch(t, "element-4", 1)
	f.report(t, "element-4", applied)
	f.waitRelease(t, base, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	f.memberOf(t, "rack-1", "element-1")
	f.memberOf(t, "rack-1", "element-2")
	f.memberOf(t, "rack-3", "element-3")
	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1", "element-2", "element-3"))
	f.waitEpoch(t, "element-1", 1)

	// The withdrawal waits for the agent to stage its revision.
	w := f.withdrawPrefix(t, n, "withdrawal-1", 3)
	staged := f.deploymentOf(t, "element-4").Status.Staged
	f.report(t, "element-4", func(d *cometv1alpha1.ConfigDeployment) { d.Status.Staged = nil })
	f.authorize(t, w)
	f.waitRelease(t, w, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForActivation)

	// The release goes on in its domain while the withdrawal is started.
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 1)
	f.report(t, "element-2", applied)
	f.waitDomain(t, r, cometv1alpha1.DomainPhaseComplete)
	f.waitRelease(t, w, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForStaging)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForRelease)
	f.wantEpoch(t, "element-3", 0)

	f.stageOn(t, "element-4", staged.Revision, cometv1alpha1.ChangeClassNonDisruptive)
	f.waitEpoch(t, "element-4", 2)
	f.report(t, "element-4", applied)
	f.waitRelease(t, w, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.waitEpoch(t, "element-3", 1)
	f.report(t, "element-3", applied)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
}

// testSilentAgentOtherDomain has the agent of element-1, which activates under
// a release, go silent.
func testSilentAgentOtherDomain(t *testing.T, f *fixture, _ *controllerEnv) {
	networks := map[string]*cometv1alpha1.BGPNetwork{}
	for _, element := range []string{"element-2", "element-4"} {
		networks[element] = f.network(t, element)
	}
	f.pair(t)
	f.member(t, "element-4")
	base := f.authorize(t, f.releaseOf(t, "release-0", 1, "element-1", "element-2", "element-4"))
	// Domains go in name order: element-4's own, then rack-1.
	for _, element := range []string{"element-4", "element-1", "element-2"} {
		f.waitEpoch(t, element, 1)
		f.report(t, element, applied)
	}
	f.waitRelease(t, base, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.newCandidate(t, "element-1", func() { f.vlan(t, "element-1") })

	// element-2 keeps its committed revision.
	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1", "element-2"))
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) {
		d.Status.HeartbeatTime = &metav1.Time{Time: time.Now().Add(-2 * time.Minute)}
	})
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseUnknown, cometv1alpha1.ReleaseReasonAgentSilent)

	elsewhere := f.authorize(t, f.withdrawPrefix(t, networks["element-4"], "withdrawal-1", 3))
	f.waitEpoch(t, "element-4", 2)
	f.report(t, "element-4", applied)
	f.waitRelease(t, elsewhere, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	same := f.authorize(t, f.withdrawPrefix(t, networks["element-2"], "withdrawal-2", 4))
	f.waitRelease(t, same, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForActivation)
	f.wantEpoch(t, "element-2", 1)
}

func testPolicyConflict(t *testing.T, f *fixture, _ *controllerEnv) {
	other := testPolicy()
	other.Name = "other"
	if err := f.Create(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	one := f.memberOf(t, "rack-1", "element-1")
	two := f.memberOf(t, "rack-1", "element-2")
	f.patch(t, two, func() { two.Spec.RolloutPolicyRef.Name = "other" })
	for _, e := range []*cometv1alpha1.Enrollment{one, two} {
		f.waitEnrollmentReady(t, e, metav1.ConditionFalse, cometv1alpha1.EnrollmentReasonPolicyConflict)
	}
	r := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1", "element-2"))
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForDomain)
	f.wantEpoch(t, "element-1", 0)

	f.patch(t, two, func() { two.Spec.RolloutPolicyRef.Name = "default" })
	for _, e := range []*cometv1alpha1.Enrollment{one, two} {
		f.waitEnrollmentReady(t, e, metav1.ConditionTrue, cometv1alpha1.EnrollmentReasonReady)
	}
	f.waitEpoch(t, "element-1", 1)
}

func (f *fixture) waitEnrollmentReady(t *testing.T, e *cometv1alpha1.Enrollment, status metav1.ConditionStatus, reason string) {
	t.Helper()
	eventually(t, func() error {
		var got cometv1alpha1.Enrollment
		if err := f.Get(t.Context(), client.ObjectKeyFromObject(e), &got); err != nil {
			return err
		}
		c := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.EnrollmentConditionReady)
		if c == nil || c.Status != status || c.Reason != reason {
			return fmt.Errorf("enrollment %s: Ready = %+v, want %s %s", e.Name, c, status, reason)
		}

		return nil
	})
}

func testRestartBetweenMembers(t *testing.T, f *fixture, env *controllerEnv) {
	f.memberOf(t, "rack-1", "element-1")
	f.memberOf(t, "rack-1", "element-2")
	r := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1", "element-2"))
	f.waitEpoch(t, "element-1", 1)
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 1)

	env.restart(t)
	f.cached = env.cached
	// The new controller looks at the release again and finds element-2 in
	// flight.
	f.report(t, "element-2", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageApplied) })
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonPromoting)
	f.wantEpoch(t, "element-1", 1)
	f.wantEpoch(t, "element-2", 1)
	f.report(t, "element-2", applied)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.wantEpoch(t, "element-1", 1)
	f.wantEpoch(t, "element-2", 1)
}

// networkElement reads the element as it is now.
func (f *fixture) networkElement(t *testing.T, name string) *cometv1alpha1.NetworkElement {
	t.Helper()
	var e cometv1alpha1.NetworkElement
	if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: name}, &e); err != nil {
		t.Fatal(err)
	}

	return &e
}

// testDomainSplitFailedMemberGone deletes the deployment of element-1 after it
// committed: nothing tells which revision element-1 runs.
func testDomainSplitFailedMemberGone(t *testing.T, f *fixture, _ *controllerEnv) {
	previous := f.committedPair(t)
	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1", "element-2"))
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 2)

	f.remove(t, f.deploymentOf(t, "element-1"))
	eventually(t, func() error {
		if got := f.waitDomain(t, r, cometv1alpha1.DomainPhaseInProgress); got.FailedMember != "element-1" {
			return fmt.Errorf("failed member = %q, want element-1", got.FailedMember)
		}

		return nil
	})
	f.report(t, "element-2", applied)
	f.waitReturn(t, r, "element-2", previous["element-2"])
	f.report(t, "element-2", applied)
	got := f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainSplit)
	wantSplit(t, got, pairDomain)
	if domain := domainByName(got, pairDomain); domain.FailedMember != "element-1" {
		t.Errorf("domain = %+v, want element-1 as the failed member", domain)
	}
}

// testTargetElsewhereFails deletes the deployment of element-3, which is in no
// failure domain, while rack-1 is half done. rack-1 returns before the release
// fails.
func testTargetElsewhereFails(t *testing.T, f *fixture, _ *controllerEnv) {
	previous := f.committedPair(t)
	f.member(t, "element-3")
	e := f.networkElement(t, "element-3")
	f.patch(t, e, func() { e.Spec.FailureDomain = "" })
	eventually(t, func() error {
		if domain := failureDomain(f.networkElement(t, "element-3")); domain != (domainKey{}) {
			return fmt.Errorf("element-3 is in failure domain %s", domain)
		}

		return nil
	})
	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1", "element-2", "element-3"))
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 2)

	f.remove(t, f.deploymentOf(t, "element-3"))
	eventually(t, func() error {
		if got := f.waitDomain(t, r, cometv1alpha1.DomainPhaseInProgress); got.FailedMember != "element-3" {
			return fmt.Errorf("failed member = %q, want element-3", got.FailedMember)
		}

		return nil
	})
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonPromoting)
	f.report(t, "element-2", applied)
	f.waitReturn(t, r, "element-2", previous["element-2"])
	f.report(t, "element-2", applied)
	f.waitReturn(t, r, "element-1", previous["element-1"])
	f.report(t, "element-1", applied)
	got := f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonTargetFailed)
	if domain := domainByName(got, pairDomain); domain.Phase != cometv1alpha1.DomainPhaseRolledBack {
		t.Errorf("domain = %+v, want RolledBack", domain)
	}
	if meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionDomainSplit) != nil {
		t.Error("the domain is split, though every member returned")
	}
}

// testMemberLeftToWithdrawal has a withdrawal take element-2 over while the
// release is in element-4's domain, before rack-1 starts.
func testMemberLeftToWithdrawal(t *testing.T, f *fixture, _ *controllerEnv) {
	n := f.network(t, "element-2")
	f.pair(t)
	f.member(t, "element-4")
	base := f.authorize(t, f.releaseOf(t, "release-0", 1, "element-1", "element-2", "element-4"))
	for _, element := range []string{"element-4", "element-1", "element-2"} {
		f.waitEpoch(t, element, 1)
		f.report(t, element, applied)
	}
	f.waitRelease(t, base, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.newCandidate(t, "element-4", func() { f.vlan(t, "element-4") })

	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1", "element-2", "element-4"))
	f.waitEpoch(t, "element-4", 2)
	w := f.authorize(t, f.withdrawPrefix(t, n, "withdrawal-1", 3))
	f.waitRelease(t, w, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForActivation)
	f.report(t, "element-4", applied)
	f.waitEpoch(t, "element-2", 2)
	f.report(t, "element-2", applied)
	f.waitRelease(t, w, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	got := f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonSuperseded)
	message := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing).Message
	if want := "element-2 committed the revision of emergency withdrawal withdrawal-1"; !strings.Contains(message, want) {
		t.Errorf("message = %q, want it to contain %q", message, want)
	}
	if domain := domainByName(got, pairDomain); domain.Phase == cometv1alpha1.DomainPhaseComplete {
		t.Errorf("domain = %+v, want it not Complete", domain)
	}
	f.wantEpoch(t, "element-1", 1)
}

// testDecommissioningElement takes element-2 out of rack-1: it no longer
// holds up a release of element-1, and a release that targets it fails.
func testDecommissioningElement(t *testing.T, f *fixture, _ *controllerEnv) {
	f.pair(t)
	e := f.networkElement(t, "element-2")
	f.patch(t, e, func() { e.Spec.Lifecycle = cometv1alpha1.LifecycleDecommissioning })
	r := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1"))
	if got := f.waitDomain(t, r, cometv1alpha1.DomainPhaseInProgress); !slices.Equal(got.Members, []string{"element-1"}) {
		t.Errorf("members = %v, want element-1 alone", got.Members)
	}
	f.waitEpoch(t, "element-1", 1)
	f.report(t, "element-1", applied)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	f.waitRelease(t, f.authorize(t, f.releaseOf(t, "release-2", 2, "element-2")), cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonElementNotActive)
	f.wantEpoch(t, "element-2", 0)
}

// testWithdrawalAfterDomainReturns starts a withdrawal at element-1 and
// element-4 while element-1 has committed under a release, whose domain then
// returns element-1. The withdrawal leaves element-1 alone and withdraws the
// prefix at element-4.
func testWithdrawalAfterDomainReturns(t *testing.T, f *fixture, _ *controllerEnv) {
	networks := map[string]*cometv1alpha1.BGPNetwork{}
	for _, element := range []string{"element-1", "element-4"} {
		networks[element] = f.network(t, element)
	}
	previous := f.committedPair(t)
	f.member(t, "element-4")
	base := f.authorize(t, f.releaseOf(t, "release-0b", 2, "element-4"))
	f.waitEpoch(t, "element-4", 1)
	f.report(t, "element-4", applied)
	f.waitRelease(t, base, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	r := f.authorize(t, f.releaseOf(t, "release-1", 3, "element-1", "element-2"))
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 2)

	for _, n := range networks {
		element := n.Spec.NetworkElementRef.Name
		f.newCandidate(t, element, func() { f.patch(t, n, func() { n.Spec.Prefixes = []cometv1alpha1.IPPrefix{keptPrefix} }) })
	}
	w := f.authorize(t, f.withdrawalOf(t, "withdrawal-1", 4, "element-1", "element-4"))
	f.waitRelease(t, w, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForActivation)

	f.report(t, "element-2", func(d *cometv1alpha1.ConfigDeployment) {
		reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
	})
	f.waitReturn(t, r, "element-1", previous["element-1"])
	f.report(t, "element-1", applied)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainRolledBack)

	f.waitEpoch(t, "element-4", 2)
	f.report(t, "element-4", applied)
	got := f.waitRelease(t, w, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonNotOnlyWithdrawal)
	f.wantEpoch(t, "element-1", 3)
	if !got.Status.RecoveryVerified {
		t.Error("recovery is not verified, though the withdrawal touched only element-4")
	}
	cond := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionOvertaken)
	if cond == nil || cond.Status != metav1.ConditionTrue || !strings.Contains(cond.Message, "element-1") || !strings.Contains(cond.Message, "cut a new withdrawal") {
		t.Errorf("Overtaken = %+v, want True naming element-1", cond)
	}
}

// testReturnRevokesRestoredPrefix restores a withdrawn prefix at both members
// of rack-1. element-1 commits, element-2 is refused, and element-1's return
// revokes the prefix there again.
func testReturnRevokesRestoredPrefix(t *testing.T, f *fixture, _ *controllerEnv) {
	elements := []string{"element-1", "element-2"}
	networks := map[string]*cometv1alpha1.BGPNetwork{}
	for _, element := range elements {
		networks[element] = f.network(t, element)
	}
	f.pair(t)
	base := f.authorize(t, f.releaseOf(t, "release-0", 1, elements...))
	first := map[string]string{}
	for _, element := range elements {
		first[element] = activeRevision(f.waitEpoch(t, element, 1))
		f.report(t, element, applied)
	}
	f.waitRelease(t, base, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	for _, element := range elements {
		n := networks[element]
		f.newCandidate(t, element, func() { f.patch(t, n, func() { n.Spec.Prefixes = []cometv1alpha1.IPPrefix{keptPrefix} }) })
	}
	w := f.authorize(t, f.withdrawalOf(t, "withdrawal-1", 2, elements...))
	withdrawn := map[string]string{}
	for _, element := range elements {
		withdrawn[element] = activeRevision(f.waitEpoch(t, element, 2))
		f.report(t, element, applied)
	}
	f.waitRelease(t, w, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	for _, element := range elements {
		n := networks[element]
		f.patch(t, n, func() { n.Spec.Prefixes = []cometv1alpha1.IPPrefix{withdrawnPrefix, keptPrefix} })
		f.waitDeploymentOf(t, element, "the first candidate again", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) == first[element] })
		f.stageOn(t, element, first[element], cometv1alpha1.ChangeClassNonDisruptive)
	}
	restoring := f.releaseOf(t, "release-3", 3, elements...)
	restoring.Spec.RestoredPrefixes = []string{withdrawnPrefix}
	r := f.authorize(t, restoring)
	wantNothingRevoked(t, f.waitEpoch(t, "element-1", 3))
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 3)
	f.report(t, "element-2", func(d *cometv1alpha1.ConfigDeployment) {
		reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
	})

	f.waitReturn(t, r, "element-1", withdrawn["element-1"])
	d := f.deploymentOf(t, "element-1")
	if rec := d.Spec.Recovery; rec == nil || !slices.Equal(rec.RevokedPrefixes, []string{withdrawnPrefix}) ||
		!slices.Equal(rec.Revocations, []cometv1alpha1.Revocation{{Prefix: withdrawnPrefix, Epoch: 4}}) {
		t.Errorf("recovery = %+v, want %s revoked again at epoch 4", rec, withdrawnPrefix)
	}
	f.report(t, "element-1", applied)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainRolledBack)
}

// setMaxUnavailable sets the default rollout policy's maxUnavailable.
func (f *fixture) setMaxUnavailable(t *testing.T, n int32) {
	t.Helper()
	var p cometv1alpha1.RolloutPolicy
	if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: "default"}, &p); err != nil {
		t.Fatal(err)
	}
	f.patch(t, &p, func() { p.Spec.MaxUnavailable = n })
}

// inProgress names the release's domains in progress, as name@site.
func inProgress(release *cometv1alpha1.ReleaseAuthorization) []string {
	var names []string
	for _, d := range release.Status.Domains {
		if d.Phase == cometv1alpha1.DomainPhaseInProgress {
			names = append(names, d.Name+"@"+d.Site)
		}
	}

	return names
}

// waitActivating waits until the release reports the element as activating,
// and returns the release as it was then.
func (f *fixture) waitActivating(t *testing.T, r *cometv1alpha1.ReleaseAuthorization, element string) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	var got *cometv1alpha1.ReleaseAuthorization
	eventually(t, func() error {
		got = &cometv1alpha1.ReleaseAuthorization{}
		if err := f.Get(t.Context(), client.ObjectKeyFromObject(r), got); err != nil {
			return err
		}
		c := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing)
		if c == nil || !strings.HasSuffix(c.Message, element+" is activating") {
			return fmt.Errorf("release %s: progressing = %+v, want %s activating", r.Name, c, element)
		}

		return nil
	})

	return got
}

// domainAt returns the release's domain of this name at this site, or nil.
func domainAt(release *cometv1alpha1.ReleaseAuthorization, name, site string) *cometv1alpha1.DomainStatus {
	for i := range release.Status.Domains {
		if d := &release.Status.Domains[i]; d.Name == name && d.Site == site {
			return d
		}
	}

	return nil
}

// waitDomainAt waits until the release records the domain in this phase.
func (f *fixture) waitDomainAt(t *testing.T, r *cometv1alpha1.ReleaseAuthorization, name, site string, phase cometv1alpha1.DomainPhase) {
	t.Helper()
	eventually(t, func() error {
		var release cometv1alpha1.ReleaseAuthorization
		if err := f.Get(t.Context(), client.ObjectKeyFromObject(r), &release); err != nil {
			return err
		}
		if d := domainAt(&release, name, site); d == nil || d.Phase != phase {
			return fmt.Errorf("release %s: domains = %+v, want %s at %s %s", r.Name, release.Status.Domains, name, site, phase)
		}

		return nil
	})
}

// threeDomains takes element-1 at site-a, element-2 at site-b and element-3
// at site-a, each a failure domain of its own, to Managed, and authorizes a
// release of all three.
func (f *fixture) threeDomains(t *testing.T, siteOf map[string]string) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	for _, element := range []string{"element-1", "element-2", "element-3"} {
		f.memberAt(t, cmp.Or(siteOf[element], "site-a"), element, element)
	}

	return f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1", "element-2", "element-3"))
}

func testBudgetOne(t *testing.T, f *fixture, _ *controllerEnv) {
	r := f.threeDomains(t, nil)
	elements := []string{"element-1", "element-2", "element-3"}
	for i, element := range elements {
		f.waitEpoch(t, element, 1)
		if got := inProgress(f.waitActivating(t, r, element)); !slices.Equal(got, []string{element + "@site-a"}) {
			t.Errorf("in progress while %s activates = %v, want only its own domain", element, got)
		}
		for _, later := range elements[i+1:] {
			f.wantEpoch(t, later, 0)
		}
		f.report(t, element, applied)
	}
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
}

func testBudgetTwo(t *testing.T, f *fixture, _ *controllerEnv) {
	f.setMaxUnavailable(t, 2)
	r := f.threeDomains(t, nil)
	f.waitEpoch(t, "element-1", 1)
	f.waitEpoch(t, "element-2", 1)
	if got := inProgress(f.waitActivating(t, r, "element-2")); !slices.Equal(got, []string{"element-1@site-a", "element-2@site-a"}) {
		t.Errorf("in progress = %v, want element-1 and element-2", got)
	}
	f.wantEpoch(t, "element-3", 0)

	// element-3 starts when element-2's domain is complete, while element-1
	// is still activating.
	f.report(t, "element-2", applied)
	f.waitEpoch(t, "element-3", 1)
	if got := inProgress(f.waitActivating(t, r, "element-3")); !slices.Equal(got, []string{"element-1@site-a", "element-3@site-a"}) {
		t.Errorf("in progress = %v, want element-1 and element-3", got)
	}
	f.report(t, "element-1", applied)
	f.report(t, "element-3", applied)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
}

func testBudgetPerSite(t *testing.T, f *fixture, _ *controllerEnv) {
	r := f.threeDomains(t, map[string]string{"element-2": "site-b"})
	// One domain at each site, at once.
	f.waitEpoch(t, "element-1", 1)
	f.waitEpoch(t, "element-2", 1)
	f.wantEpoch(t, "element-3", 0)
	f.report(t, "element-2", applied)
	f.waitDomainAt(t, r, "element-2", "site-b", cometv1alpha1.DomainPhaseComplete)
	// element-2's domain was at the other site, so element-3 still waits.
	if got := inProgress(f.waitActivating(t, r, "element-1")); !slices.Equal(got, []string{"element-1@site-a"}) {
		t.Errorf("in progress = %v, want element-1 only", got)
	}
	f.wantEpoch(t, "element-3", 0)
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-3", 1)
	f.report(t, "element-3", applied)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
}

// committedOne takes element-1, with a VLAN, to Managed, commits its first
// revision and renames the VLAN. It returns the VLAN.
func (f *fixture) committedOne(t *testing.T) *cometv1alpha1.VLAN {
	t.Helper()
	v := f.vlan(t, "element-1")
	f.member(t, "element-1")
	base := f.authorize(t, f.releaseOf(t, "release-0", 1, "element-1"))
	f.waitEpoch(t, "element-1", 1)
	f.report(t, "element-1", applied)
	f.waitRelease(t, base, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	return v
}

// testDomainNamed runs a Disruptive change on an element whose platform has
// no commit-confirmed, which the default policy needs named.
func testDomainNamed(t *testing.T, f *fixture, _ *controllerEnv) {
	v := f.committedOne(t)
	f.newCandidate(t, "element-1", func() { f.patch(t, v, func() { v.Spec.Name = "new" }) })
	f.stageOn(t, "element-1", candidateName(f.deploymentOf(t, "element-1")), cometv1alpha1.ChangeClassDisruptive)

	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1"))
	got := f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonFailureDomainNotNamed)
	if c := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing); !strings.Contains(c.Message, "failure domain element-1 at site site-a is not named") {
		t.Errorf("message = %q, want it to name the domain", c.Message)
	}
	f.wantEpoch(t, "element-1", 1)

	named := f.releaseOf(t, "release-2", 3, "element-1")
	named.Spec.FailureDomains = []string{"element-1"}
	f.authorize(t, named)
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", applied)
	f.waitRelease(t, named, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
}

// testDomainNamedAfterStart has the agent stage the Disruptive change only
// after the release started: it fails before its promotion.
func testDomainNamedAfterStart(t *testing.T, f *fixture, _ *controllerEnv) {
	v := f.committedOne(t)
	before := candidateName(f.deploymentOf(t, "element-1"))
	f.patch(t, v, func() { v.Spec.Name = "new" })
	d := f.waitDeploymentOf(t, "element-1", "a new candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != before })

	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1"))
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForStaging)
	f.stageOn(t, "element-1", candidateName(d), cometv1alpha1.ChangeClassDisruptive)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonFailureDomainNotNamed)
	f.wantEpoch(t, "element-1", 1)
}

// placement is where an element is: its site and failure domain.
type placement struct{ site, domain, name string }

// committedAt takes each element, with a VLAN, to Managed in its domain at its
// site, and commits its first revision. It then renames each VLAN and has the
// agent stage the change. It returns the first revisions.
func (f *fixture) committedAt(t *testing.T, members ...placement) map[string]string {
	t.Helper()
	vlans := map[string]*cometv1alpha1.VLAN{}
	var names []string
	for _, m := range members {
		vlans[m.name] = f.vlan(t, m.name)
		f.memberAt(t, m.site, m.domain, m.name)
		names = append(names, m.name)
	}
	first := f.authorize(t, f.releaseOf(t, "release-0", 1, names...))
	committed := map[string]string{}
	for _, name := range names {
		committed[name] = activeRevision(f.waitEpoch(t, name, 1))
		f.report(t, name, applied)
	}
	f.waitRelease(t, first, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	for _, name := range names {
		v := vlans[name]
		f.newCandidate(t, name, func() { f.patch(t, v, func() { v.Spec.Name = "new" }) })
	}

	return committed
}

// failMember has the agent fail the member's epoch and recover it.
func (f *fixture) failMember(t *testing.T, element string) {
	t.Helper()
	f.report(t, element, func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageApplyFailed) })
	f.report(t, element, reportRecovered)
}

// testSameNameTwoSites is the envtest for #137: rack-1 at two sites is two
// domains, and a failure at one site returns only that site's members.
func testSameNameTwoSites(t *testing.T, f *fixture, _ *controllerEnv) {
	previous := f.committedAt(t,
		placement{"site-a", "rack-1", "element-1"}, placement{"site-a", "rack-1", "element-2"},
		placement{"site-b", "rack-1", "element-3"}, placement{"site-b", "rack-1", "element-4"})
	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1", "element-2", "element-3", "element-4"))
	f.waitEpoch(t, "element-1", 2)
	f.waitEpoch(t, "element-3", 2)
	var got cometv1alpha1.ReleaseAuthorization
	if err := f.Get(t.Context(), client.ObjectKeyFromObject(r), &got); err != nil {
		t.Fatal(err)
	}
	a, b := domainAt(&got, "rack-1", "site-a"), domainAt(&got, "rack-1", "site-b")
	if len(got.Status.Domains) != 2 || a == nil || b == nil ||
		!slices.Equal(a.Members, []string{"element-1", "element-2"}) || !slices.Equal(b.Members, []string{"element-3", "element-4"}) {
		t.Fatalf("domains = %+v, want rack-1 at site-a with element-1 and element-2, and at site-b with element-3 and element-4", got.Status.Domains)
	}

	f.report(t, "element-3", applied)
	f.waitEpoch(t, "element-4", 2)
	f.report(t, "element-4", applied)
	f.waitDomainAt(t, r, "rack-1", "site-b", cometv1alpha1.DomainPhaseComplete)

	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 2)
	f.failMember(t, "element-2")
	f.waitReturn(t, r, "element-1", previous["element-1"])
	f.report(t, "element-1", applied)
	final := f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainRolledBack)
	if d := domainAt(final, "rack-1", "site-b"); d.Phase != cometv1alpha1.DomainPhaseComplete || d.FailedMember != "" {
		t.Errorf("site-b domain = %+v, want Complete and untouched", d)
	}
	for _, element := range []string{"element-3", "element-4"} {
		f.wantEpoch(t, element, 2)
	}
}

// testFailureReturnsEveryDomain runs two domains at one site at once. A
// failure in one returns the members that committed in both before the
// release fails, and the failed domain names the reason even if the other is
// over first.
func testFailureReturnsEveryDomain(t *testing.T, f *fixture, _ *controllerEnv) {
	previous := f.committedAt(t,
		placement{"site-a", "rack-1", "element-1"}, placement{"site-a", "rack-1", "element-2"},
		placement{"site-a", "rack-2", "element-3"}, placement{"site-a", "rack-2", "element-4"})
	f.setMaxUnavailable(t, 2)
	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1", "element-2", "element-3", "element-4"))
	f.waitEpoch(t, "element-1", 2)
	f.waitEpoch(t, "element-3", 2)
	f.report(t, "element-1", applied)
	f.report(t, "element-3", applied)
	f.waitEpoch(t, "element-2", 2)
	f.waitEpoch(t, "element-4", 2)

	// element-2 fails while element-4 is still activating. rack-2 returns
	// too, and is over first; the release still fails with rack-1's reason.
	f.failMember(t, "element-2")
	f.report(t, "element-4", applied)
	f.waitReturn(t, r, "element-4", previous["element-4"])
	f.report(t, "element-4", applied)
	f.waitReturn(t, r, "element-3", previous["element-3"])
	f.report(t, "element-3", applied)
	f.waitDomainAt(t, r, "rack-2", "site-a", cometv1alpha1.DomainPhaseRolledBack)
	var got cometv1alpha1.ReleaseAuthorization
	if err := f.Get(t.Context(), client.ObjectKeyFromObject(r), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status.Phase != cometv1alpha1.ReleasePhaseStarted || meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionFailing) == nil {
		t.Errorf("status = %+v, want Started and Failing while rack-1 is in progress", got.Status)
	}
	f.waitReturn(t, r, "element-1", previous["element-1"])
	f.report(t, "element-1", applied)
	final := f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainRolledBack)
	if c := meta.FindStatusCondition(final.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing); !strings.Contains(c.Message, "failure domain rack-1 at site site-a rolled back after element-2 failed") {
		t.Errorf("message = %q, want rack-1's failure", c.Message)
	}
	if d := domainAt(final, "rack-1", "site-a"); d.Phase != cometv1alpha1.DomainPhaseRolledBack || !final.Status.RecoveryVerified {
		t.Errorf("rack-1 = %+v, recovery verified %t, want RolledBack and verified", d, final.Status.RecoveryVerified)
	}
}

// testSecondFailure has element-4 end Degraded after rack-1's failure made
// rack-2 return: rack-2 names element-4, rolls back and leaves it to a repair,
// and the release keeps rack-1's failure.
func testSecondFailure(t *testing.T, f *fixture, _ *controllerEnv) {
	previous := f.committedAt(t,
		placement{"site-a", "rack-1", "element-1"}, placement{"site-a", "rack-1", "element-2"},
		placement{"site-a", "rack-2", "element-3"}, placement{"site-a", "rack-2", "element-4"})
	f.setMaxUnavailable(t, 2)
	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1", "element-2", "element-3", "element-4"))
	f.waitEpoch(t, "element-1", 2)
	f.waitEpoch(t, "element-3", 2)
	f.report(t, "element-1", applied)
	f.report(t, "element-3", applied)
	f.waitEpoch(t, "element-2", 2)
	f.waitEpoch(t, "element-4", 2)

	f.failMember(t, "element-2")
	f.report(t, "element-4", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageDegraded) })
	f.waitReturn(t, r, "element-3", previous["element-3"])
	f.report(t, "element-3", applied)
	f.waitReturn(t, r, "element-1", previous["element-1"])
	f.report(t, "element-1", applied)
	final := f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainRolledBack)
	if c := meta.FindStatusCondition(final.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing); !strings.Contains(c.Message, "failure domain rack-1 at site site-a rolled back after element-2 failed") {
		t.Errorf("message = %q, want rack-1's failure", c.Message)
	}
	if d := domainAt(final, "rack-2", "site-a"); d.Phase != cometv1alpha1.DomainPhaseRolledBack || d.FailedMember != "element-4" {
		t.Errorf("rack-2 = %+v, want RolledBack after element-4 failed", d)
	}
	if got := entryOf(final, "element-4"); got == nil || got.Cause != cometv1alpha1.LeftBehindDegraded {
		t.Errorf("element-4 left behind = %+v, want Degraded", got)
	}
}

// testWaitingDomainHoldsNothing has the first domain wait for a member that
// is not Ready: the next one at the site starts in its place.
func testWaitingDomainHoldsNothing(t *testing.T, f *fixture, _ *controllerEnv) {
	f.member(t, "element-1")
	f.member(t, "element-2")
	f.setOutOfBandOf(t, "element-1", metav1.ConditionFalse, cometv1alpha1.ReasonManagementAddressNotFound, "no interface holds the address")
	r := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1", "element-2"))
	f.waitEpoch(t, "element-2", 1)
	f.wantEpoch(t, "element-1", 0)
	f.setOutOfBandOf(t, "element-1", metav1.ConditionTrue, cometv1alpha1.ReasonManagementOutOfBand, "passed")
	// element-1's domain waits for room until element-2's is complete.
	f.report(t, "element-2", applied)
	f.waitEpoch(t, "element-1", 1)
	f.report(t, "element-1", applied)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
}

// testDomainNamedMidDomain has the agent stage element-2's change again as
// Disruptive while element-1 activates: element-2 is never promoted, and the
// domain returns element-1, whose Disruptive return needs no named domain.
func testDomainNamedMidDomain(t *testing.T, f *fixture, _ *controllerEnv) {
	previous := f.committedPair(t)
	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1", "element-2"))
	f.waitEpoch(t, "element-1", 2)
	f.stageOn(t, "element-2", candidateName(f.deploymentOf(t, "element-2")), cometv1alpha1.ChangeClassDisruptive)
	f.report(t, "element-1", applied)

	f.waitDeploymentOf(t, "element-1", "candidate "+previous["element-1"], func(d *cometv1alpha1.ConfigDeployment) bool {
		return candidateName(d) == previous["element-1"]
	})
	f.stageOn(t, "element-1", previous["element-1"], cometv1alpha1.ChangeClassDisruptive)
	f.waitEpoch(t, "element-1", 3)
	f.report(t, "element-1", applied)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainRolledBack)
	f.wantEpoch(t, "element-2", 1)
}
