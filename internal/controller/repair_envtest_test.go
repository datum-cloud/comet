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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// TestRepairs runs the whole controller, with the test as the deployment repo
// and the agent, on repairs of what failed releases and withdrawals left
// behind.
func TestRepairs(t *testing.T) {
	env := startController(t)

	for name, test := range map[string]func(*testing.T, *fixture){
		"split pair":                    testRepairSplitPair,
		"refused":                       testRepairRefused,
		"one of two left behind":        testRepairOneOfTwo,
		"degraded reactivates":          testRepairDegraded,
		"disruptive, no domain named":   testRepairDisruptive,
		"after a failed withdrawal":     testRepairAfterWithdrawal,
		"committed at managedFromEpoch": testRepairManagedFrom,
		"target not ready, unreachable": func(t *testing.T, f *fixture) {
			testRepairNotReady(t, f, cometv1alpha1.NetworkElementReachable, "network element element-2 is not Reachable")
		},
		"target not ready, identity not verified": func(t *testing.T, f *fixture) {
			testRepairNotReady(t, f, cometv1alpha1.NetworkElementIdentityVerified, "network element element-2 has no verified identity")
		},
		"target not ready, managed in band": func(t *testing.T, f *fixture) {
			testRepairNotReady(t, f, cometv1alpha1.NetworkElementOutOfBandManagement, "network element element-2 is not managed out of band")
		},
		"target not ready, paused": testRepairPaused,
		"first target fails":       testRepairFirstFails,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, env)
			f.platform(t, "router-os-1")
			f.declare(t, "router-os-1", testDeclaration("BGPNetwork.spec", "VLAN.spec"))
			f.policy(t)
			test(t, f)
		})
	}
}

// mend is one target of a repair.
type mend struct {
	element, revision string
	reactivate        bool
}

// repairOf returns a repair of the targets.
func (f *fixture) repairOf(t *testing.T, name string, sequence int64, targets ...mend) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	r := &cometv1alpha1.ReleaseAuthorization{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: name},
		Spec:       cometv1alpha1.ReleaseAuthorizationSpec{Type: cometv1alpha1.ReleaseTypeRelease, ReleaseID: name, Sequence: sequence, Repair: true},
	}
	for _, m := range targets {
		var rev cometv1alpha1.ConfigRevision
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: m.revision}, &rev); err != nil {
			t.Fatal(err)
		}
		r.Spec.Deployments = append(r.Spec.Deployments, cometv1alpha1.ReleaseTarget{
			Deployment: m.element, DeploymentUID: string(f.deploymentOf(t, m.element).UID),
			Revision: rev.Name, ActivationDependencyDigest: rev.Spec.ActivationDependencyDigest, Reactivate: m.reactivate,
		})
	}

	return r
}

// setConditionOf writes a condition of the element as the agent does.
func (f *fixture) setConditionOf(t *testing.T, element, condition string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	eventually(t, func() error {
		var e cometv1alpha1.NetworkElement
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: element}, &e); err != nil {
			return err
		}
		before := e.DeepCopy()
		meta.SetStatusCondition(&e.Status.Conditions, metav1.Condition{
			Type: condition, Status: status, Reason: reason, Message: reason, ObservedGeneration: e.Generation,
		})

		return f.agent.Status().Patch(t.Context(), &e, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	})
}

// reachable has the agent report the elements Reachable, with their identity
// verified, which a repair needs of a member it changes.
func (f *fixture) reachable(t *testing.T, elements ...string) {
	t.Helper()
	for _, element := range elements {
		f.setConditionOf(t, element, cometv1alpha1.NetworkElementReachable, metav1.ConditionTrue, "SessionEstablished")
		f.setConditionOf(t, element, cometv1alpha1.NetworkElementIdentityVerified, metav1.ConditionTrue, "SerialMatches")
	}
}

// journalFrom writes the element's ActivationJournal as the agent keeps it,
// from the epochs its deployment reports, changed by mutate.
func (f *fixture) journalFrom(t *testing.T, element string, mutate func(*cometv1alpha1.ActivationJournalSpec)) *cometv1alpha1.ActivationJournal {
	t.Helper()
	d := f.deploymentOf(t, element)
	digest := func(revision string) string {
		var rev cometv1alpha1.ConfigRevision
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: revision}, &rev); err != nil {
			t.Fatal(err)
		}

		return rev.Spec.ActivationDependencyDigest
	}
	spec := cometv1alpha1.ActivationJournalSpec{
		NetworkElementRef: cometv1alpha1.ObjectIdentity{Name: element, UID: string(f.networkElement(t, element).UID)},
		DeploymentUID:     string(d.UID), ClusterID: "cluster-1", HighWater: d.Spec.ActivationEpoch,
	}
	for _, e := range d.Status.Epochs {
		spec.Epochs = append(spec.Epochs, cometv1alpha1.JournalEpoch{
			Epoch: e.Epoch, Revision: e.Revision, ActivationDependencyDigest: digest(e.Revision), Stage: e.Stage, UpdatedAt: metav1.Now(),
		})
	}
	if s := d.Status; s.AppliedEpoch > 0 {
		spec.Committed = &cometv1alpha1.JournalCommit{
			DeploymentUID: string(d.UID), Epoch: s.AppliedEpoch, Revision: s.AppliedRevision, ActivationDependencyDigest: s.AppliedDigest,
			RenderedDigest: renderedDigest(s.AppliedRevision), CommittedAt: metav1.Now(),
		}
	}
	if mutate != nil {
		mutate(&spec)
	}
	j := &cometv1alpha1.ActivationJournal{}
	err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: element}, j)
	switch {
	case apierrors.IsNotFound(err):
		j = &cometv1alpha1.ActivationJournal{ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: element}, Spec: spec}
		f.createAs(t, cometAgent, j)
	case err != nil:
		t.Fatal(err)
	default:
		j.Spec = spec
		if err := f.writer(j).Update(t.Context(), j); err != nil {
			t.Fatal(err)
		}
	}

	return j
}

// stageRepair waits until the repair makes the revision the element's
// candidate, and has the agent stage it.
func (f *fixture) stageRepair(t *testing.T, element, revision string) {
	t.Helper()
	f.stageRepairAs(t, element, revision, cometv1alpha1.ChangeClassNonDisruptive)
}

// stageRepairAs stages the repair's revision with a change of the class.
func (f *fixture) stageRepairAs(t *testing.T, element, revision string, class cometv1alpha1.ChangeClass) {
	t.Helper()
	f.waitDeploymentOf(t, element, "candidate "+revision, func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) == revision })
	f.stageOn(t, element, revision, class)
}

// waitVerified waits until the failed release has recoveryVerified.
func (f *fixture) waitVerified(t *testing.T, r *cometv1alpha1.ReleaseAuthorization) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	got := &cometv1alpha1.ReleaseAuthorization{}
	eventually(t, func() error {
		if err := f.Get(t.Context(), client.ObjectKeyFromObject(r), got); err != nil {
			return err
		}
		if !got.Status.RecoveryVerified {
			return fmt.Errorf("release %s: recovery is not verified, left behind %+v", r.Name, got.Status.LeftBehind)
		}

		return nil
	})

	return got
}

// consistently fails if check fails within the duration.
func consistently(t *testing.T, d time.Duration, check func() error) {
	t.Helper()
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if err := check(); err != nil {
			t.Fatal(err)
		}
	}
}

// staysUnverified fails if the release gets recoveryVerified within a second.
func (f *fixture) staysUnverified(t *testing.T, r *cometv1alpha1.ReleaseAuthorization) {
	t.Helper()
	consistently(t, time.Second, func() error {
		var got cometv1alpha1.ReleaseAuthorization
		if err := f.Get(t.Context(), client.ObjectKeyFromObject(r), &got); err != nil {
			return err
		}
		if got.Status.RecoveryVerified {
			return errors.New("recovery is verified on release " + r.Name)
		}

		return nil
	})
}

// wantLeftBehind fails unless the release records exactly these members.
func wantLeftBehind(t *testing.T, r *cometv1alpha1.ReleaseAuthorization, want ...cometv1alpha1.LeftBehindMember) {
	t.Helper()
	got := slices.Clone(r.Status.LeftBehind)
	for i := range got {
		got[i].DeploymentUID, got[i].Epoch, got[i].ActivationDependencyDigest = "", 0, ""
	}
	slices.SortFunc(got, func(a, b cometv1alpha1.LeftBehindMember) int { return strings.Compare(a.Deployment, b.Deployment) })
	if !slices.Equal(got, want) {
		t.Errorf("left behind = %+v, want %+v", got, want)
	}
}

// splitPair splits rack-1: element-1 commits the release, element-2 is
// refused, and element-1's return does not commit. It returns the members'
// first revisions and the failed release.
func (f *fixture) splitPair(t *testing.T) (map[string]string, *cometv1alpha1.ReleaseAuthorization) {
	t.Helper()
	previous := f.committedPair(t)
	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1", "element-2"))
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 2)
	f.report(t, "element-2", func(d *cometv1alpha1.ConfigDeployment) {
		reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
	})
	f.waitReturn(t, r, "element-1", previous["element-1"])
	f.report(t, "element-1", reportRecovered)
	got := f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainSplit)
	if domain := domainByName(got, pairDomain); domain == nil || domain.Phase != cometv1alpha1.DomainPhaseSplit {
		t.Errorf("domain = %+v, want it Split", domain)
	}
	wantLeftBehind(t, got, cometv1alpha1.LeftBehindMember{Deployment: "element-1", Cause: cometv1alpha1.LeftBehindSplit, Revision: previous["element-1"]})

	return previous, got
}

func testRepairSplitPair(t *testing.T, f *fixture) {
	previous, r := f.splitPair(t)
	// An ordinary release waits for the failed one.
	ordinary := f.authorize(t, f.releaseOf(t, "release-9", 9, "element-1", "element-2"))
	f.waitRelease(t, ordinary, cometv1alpha1.ReleasePhasePending, cometv1alpha1.ReleaseReasonWaitingForRelease)

	f.reachable(t, "element-1", "element-2")
	f.journalFrom(t, "element-1", nil)
	repair := f.authorize(t, f.repairOf(t, "repair-1", 3, mend{element: "element-1", revision: previous["element-1"]}, mend{element: "element-2", revision: previous["element-2"]}))
	f.stageRepair(t, "element-1", previous["element-1"])
	d := f.waitEpoch(t, "element-1", 4)
	if activeRevision(d) != previous["element-1"] || d.Spec.AuthorizationRef.UID != string(repair.UID) {
		t.Errorf("spec = %+v, want %s under the repair", d.Spec, previous["element-1"])
	}
	f.wantEpoch(t, "element-2", 2)
	f.report(t, "element-1", applied)
	f.waitRelease(t, repair, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.waitDomain(t, repair, cometv1alpha1.DomainPhaseComplete)
	f.wantEpoch(t, "element-2", 2)

	got := f.waitVerified(t, r)
	if cond := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionDomainSplit); cond == nil ||
		cond.Status != metav1.ConditionFalse || cond.Reason != cometv1alpha1.ReleaseReasonRepaired {
		t.Errorf("DomainSplit = %+v, want False with reason Repaired", cond)
	}
	if domain := domainByName(got, pairDomain); domain.Phase != cometv1alpha1.DomainPhaseSplit {
		t.Errorf("domain = %+v, want it Split still", domain)
	}
	// The ordinary release starts now.
	eventually(t, func() error {
		var o cometv1alpha1.ReleaseAuthorization
		if err := f.Get(t.Context(), client.ObjectKeyFromObject(ordinary), &o); err != nil {
			return err
		}
		if o.Status.Phase != cometv1alpha1.ReleasePhaseStarted {
			return fmt.Errorf("release-9 is %s, want Started", o.Status.Phase)
		}

		return nil
	})
}

// testRepairRefused refuses a repair to a revision element-1 never committed,
// one that also changes element-2, which is healthy, and one whose revision
// element-1 committed only under an earlier deployment UID.
func testRepairRefused(t *testing.T, f *fixture) {
	previous, r := f.splitPair(t)
	f.reachable(t, "element-1", "element-2")
	journal := f.journalFrom(t, "element-1", nil)

	v := &cometv1alpha1.VLAN{}
	if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: "element-1-vlan"}, v); err != nil {
		t.Fatal(err)
	}
	never := f.newRevision(t, "element-1", func() { f.patch(t, v, func() { v.Spec.Name = "third" }) })
	refused := f.authorize(t, f.repairOf(t, "repair-1", 3, mend{element: "element-1", revision: never.Name}, mend{element: "element-2", revision: previous["element-2"]}))
	f.waitRelease(t, refused, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonNotCommitted)

	changes := f.authorize(t, f.repairOf(t, "repair-2", 4, mend{element: "element-1", revision: previous["element-1"]},
		mend{element: "element-2", revision: r.Spec.Deployments[1].Revision}))
	f.waitRelease(t, changes, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonNotLeftBehind)

	// A rebind drops the journal's epochs, so a journal bound to another UID
	// is a new one.
	f.remove(t, journal)
	f.journalFrom(t, "element-1", func(j *cometv1alpha1.ActivationJournalSpec) {
		j.DeploymentUID = "earlier-uid"
		j.Committed.DeploymentUID = "earlier-uid"
	})
	earlier := f.authorize(t, f.repairOf(t, "repair-3", 5, mend{element: "element-1", revision: previous["element-1"]}, mend{element: "element-2", revision: previous["element-2"]}))
	f.waitRelease(t, earlier, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonNotCommitted)
	f.wantEpoch(t, "element-1", 3)
	f.wantEpoch(t, "element-2", 2)
}

// testRepairOneOfTwo splits rack-1 of three: element-1 and element-2 commit,
// element-3 is refused, and element-2's return does not commit, so element-1
// and element-2 are left behind.
func testRepairOneOfTwo(t *testing.T, f *fixture) {
	elements := []string{"element-1", "element-2", "element-3"}
	vlans := map[string]*cometv1alpha1.VLAN{}
	for _, element := range elements {
		vlans[element] = f.vlan(t, element)
		f.memberOf(t, pairDomain, element)
	}
	base := f.authorize(t, f.releaseOf(t, "release-0", 1, elements...))
	previous := map[string]string{}
	for _, element := range elements {
		previous[element] = activeRevision(f.waitEpoch(t, element, 1))
		f.report(t, element, applied)
	}
	f.waitRelease(t, base, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	for element, v := range vlans {
		f.newCandidate(t, element, func() { f.patch(t, v, func() { v.Spec.Name = "new" }) })
	}

	r := f.authorize(t, f.releaseOf(t, "release-1", 2, elements...))
	released := activeRevision(f.waitEpoch(t, "element-1", 2))
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 2)
	f.report(t, "element-2", applied)
	f.waitEpoch(t, "element-3", 2)
	f.report(t, "element-3", func(d *cometv1alpha1.ConfigDeployment) {
		reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
	})
	f.waitReturn(t, r, "element-2", previous["element-2"])
	f.report(t, "element-2", reportRecovered)
	got := f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainSplit)
	wantLeftBehind(t, got,
		cometv1alpha1.LeftBehindMember{Deployment: "element-1", Cause: cometv1alpha1.LeftBehindSplit, Revision: previous["element-1"]},
		cometv1alpha1.LeftBehindMember{Deployment: "element-2", Cause: cometv1alpha1.LeftBehindSplit, Revision: previous["element-2"]})

	// The first repair takes element-2 back and names the others with what
	// they run.
	f.reachable(t, elements...)
	f.journalFrom(t, "element-2", nil)
	first := f.authorize(t, f.repairOf(t, "repair-1", 3, mend{element: "element-1", revision: released},
		mend{element: "element-2", revision: previous["element-2"]}, mend{element: "element-3", revision: previous["element-3"]}))
	f.stageRepair(t, "element-2", previous["element-2"])
	f.waitEpoch(t, "element-2", 4)
	f.report(t, "element-2", applied)
	f.waitRelease(t, first, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.wantEpoch(t, "element-1", 2)
	f.wantEpoch(t, "element-3", 2)
	f.staysUnverified(t, r)

	f.journalFrom(t, "element-1", nil)
	second := f.authorize(t, f.repairOf(t, "repair-2", 4, mend{element: "element-1", revision: previous["element-1"]},
		mend{element: "element-2", revision: previous["element-2"]}, mend{element: "element-3", revision: previous["element-3"]}))
	f.stageRepair(t, "element-1", previous["element-1"])
	f.waitEpoch(t, "element-1", 3)
	f.report(t, "element-1", applied)
	f.waitRelease(t, second, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.waitVerified(t, r)
}

// degradedPair rolls rack-1 back with element-2 Degraded. It returns the
// members' first revisions and the failed release.
func (f *fixture) degradedPair(t *testing.T) (map[string]string, *cometv1alpha1.ReleaseAuthorization) {
	t.Helper()
	previous := f.committedPair(t)
	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1", "element-2"))
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 2)
	f.report(t, "element-2", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageDegraded) })
	f.waitReturn(t, r, "element-1", previous["element-1"])
	f.report(t, "element-1", applied)
	got := f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainRolledBack)
	if got.Status.RecoveryVerified {
		t.Error("recovery is verified with element-2 Degraded")
	}
	eventually(t, func() error {
		if err := f.Get(t.Context(), client.ObjectKeyFromObject(r), got); err != nil {
			return err
		}
		if len(got.Status.LeftBehind) == 0 {
			return errors.New("nothing is left behind yet")
		}

		return nil
	})
	wantLeftBehind(t, got, cometv1alpha1.LeftBehindMember{Deployment: "element-2", Cause: cometv1alpha1.LeftBehindDegraded})

	return previous, got
}

func testRepairDegraded(t *testing.T, f *fixture) {
	previous, r := f.degradedPair(t)
	f.reachable(t, "element-1", "element-2")
	f.journalFrom(t, "element-2", nil)
	repair := f.authorize(t, f.repairOf(t, "repair-1", 3, mend{element: "element-1", revision: previous["element-1"]},
		mend{element: "element-2", revision: previous["element-2"], reactivate: true}))
	f.stageRepair(t, "element-2", previous["element-2"])
	d := f.waitEpoch(t, "element-2", 3)
	if activeRevision(d) != previous["element-2"] || d.Spec.AuthorizationRef.UID != string(repair.UID) {
		t.Errorf("spec = %+v, want %s again under the repair", d.Spec, previous["element-2"])
	}
	f.wantEpoch(t, "element-1", 3)
	f.report(t, "element-2", applied)
	f.waitRelease(t, repair, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.waitVerified(t, r)
}

// testRepairDisruptive repairs a Degraded member with a Disruptive change and
// no failure domain named: a repair names none.
func testRepairDisruptive(t *testing.T, f *fixture) {
	previous, r := f.degradedPair(t)
	f.reachable(t, "element-1", "element-2")
	f.journalFrom(t, "element-2", nil)
	repair := f.authorize(t, f.repairOf(t, "repair-1", 3, mend{element: "element-1", revision: previous["element-1"]},
		mend{element: "element-2", revision: previous["element-2"], reactivate: true}))
	f.stageRepairAs(t, "element-2", previous["element-2"], cometv1alpha1.ChangeClassDisruptive)
	f.waitEpoch(t, "element-2", 3)
	f.report(t, "element-2", applied)
	f.waitRelease(t, repair, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.waitVerified(t, r)
}

// testRepairAfterWithdrawal has a withdrawal leave element-1 Degraded on a
// revision that originates the withdrawn prefix.
func testRepairAfterWithdrawal(t *testing.T, f *fixture) {
	n := f.network(t, "element-1")
	v := f.vlan(t, "element-1")
	f.member(t, "element-1")
	base := f.authorize(t, f.releaseOf(t, "release-0", 1, "element-1"))
	committedRevision := activeRevision(f.waitEpoch(t, "element-1", 1))
	f.report(t, "element-1", applied)
	f.waitRelease(t, base, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	w := f.authorize(t, f.withdrawPrefix(t, n, "withdrawal-1", 2))
	withdrawn := w.Spec.Deployments[0].Revision
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageDegraded) })
	f.waitRelease(t, w, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonTargetFailed)
	f.reachable(t, "element-1")
	f.journalFrom(t, "element-1", nil)

	// It changes more than the prefix.
	changed := f.newRevision(t, "element-1", func() { f.patch(t, v, func() { v.Spec.Name = "other" }) })
	more := f.authorize(t, f.repairOf(t, "repair-1", 3, mend{element: "element-1", revision: changed.Name}))
	f.waitRelease(t, more, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonNotOnlyWithdrawal)
	// It still originates the prefix.
	still := f.authorize(t, f.repairOf(t, "repair-2", 4, mend{element: "element-1", revision: committedRevision, reactivate: true}))
	f.waitRelease(t, still, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonRevokedPrefix)

	f.patch(t, v, func() { v.Spec.Name = "old" })
	repair := f.authorize(t, f.repairOf(t, "repair-3", 5, mend{element: "element-1", revision: withdrawn}))
	f.stageRepair(t, "element-1", withdrawn)
	f.waitEpoch(t, "element-1", 3)
	f.report(t, "element-1", applied)
	f.waitRelease(t, repair, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.waitVerified(t, w)
	f.waitRelease(t, f.authorize(t, f.releaseOf(t, "release-6", 6, "element-1")), cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
}

// testRepairManagedFrom takes element-1 through the baseline after it
// committed its revision, then leaves it Degraded.
func testRepairManagedFrom(t *testing.T, f *fixture) {
	e := f.member(t, "element-1")
	first := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1"))
	revision := activeRevision(f.waitEpoch(t, "element-1", 1))
	f.report(t, "element-1", applied)
	f.waitRelease(t, first, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.patch(t, e, func() { e.Spec.Source, e.Spec.SourceHandoff = baseline, handoff })
	f.waitDeploymentOf(t, "element-1", "Baseline", func(d *cometv1alpha1.ConfigDeployment) bool { return d.Spec.Source == baseline })
	f.patch(t, e, func() { e.Spec.Source, e.Spec.SourceHandoff = shadow, nil })
	f.toManaged(t, e)

	second := f.authorize(t, f.releaseOf(t, "release-2", 2, "element-1"))
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageDegraded) })
	f.waitRelease(t, second, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonTargetFailed)
	f.reachable(t, "element-1")
	f.journalFrom(t, "element-1", nil)
	repair := f.authorize(t, f.repairOf(t, "repair-1", 3, mend{element: "element-1", revision: revision, reactivate: true}))
	f.waitRelease(t, repair, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonNotCommitted)
	f.wantEpoch(t, "element-1", 2)
}

// testRepairNotReady has element-2's condition False: the repair promotes
// nothing and says why, and goes on once the condition is True again.
func testRepairNotReady(t *testing.T, f *fixture, condition, why string) {
	previous, _ := f.degradedPair(t)
	f.reachable(t, "element-1", "element-2")
	f.journalFrom(t, "element-2", nil)
	f.setConditionOf(t, "element-2", condition, metav1.ConditionFalse, "TestFailure")
	repair := f.authorize(t, f.repairOf(t, "repair-1", 3, mend{element: "element-1", revision: previous["element-1"]},
		mend{element: "element-2", revision: previous["element-2"], reactivate: true}))
	got := f.waitRelease(t, repair, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForDomain)
	if message := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing).Message; !strings.Contains(message, why) {
		t.Errorf("message = %q, want it to contain %q", message, why)
	}
	f.wantEpoch(t, "element-2", 2)
	f.wantEpoch(t, "element-1", 3)

	f.setConditionOf(t, "element-2", condition, metav1.ConditionTrue, "TestPassed")
	f.stageRepair(t, "element-2", previous["element-2"])
	f.waitEpoch(t, "element-2", 3)
}

func testRepairPaused(t *testing.T, f *fixture) {
	previous, _ := f.degradedPair(t)
	f.reachable(t, "element-1", "element-2")
	f.journalFrom(t, "element-2", nil)
	two := &cometv1alpha1.Enrollment{}
	if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: "element-2"}, two); err != nil {
		t.Fatal(err)
	}
	f.patch(t, two, func() { two.Spec.Paused = true })
	f.waitDeploymentOf(t, "element-2", "paused", func(d *cometv1alpha1.ConfigDeployment) bool { return d.Spec.Paused })
	repair := f.authorize(t, f.repairOf(t, "repair-1", 3, mend{element: "element-1", revision: previous["element-1"]},
		mend{element: "element-2", revision: previous["element-2"], reactivate: true}))
	f.waitRelease(t, repair, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonDeploymentPaused)
	f.wantEpoch(t, "element-2", 2)
}

// testRepairFirstFails splits rack-1 with element-2 Degraded and element-1's
// return failed, then fails the repair at element-1.
func testRepairFirstFails(t *testing.T, f *fixture) {
	previous := f.committedPair(t)
	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1", "element-2"))
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 2)
	f.report(t, "element-2", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageDegraded) })
	f.waitReturn(t, r, "element-1", previous["element-1"])
	f.report(t, "element-1", reportRecovered)
	got := f.waitRelease(t, r, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonDomainSplit)
	wantLeftBehind(t, got,
		cometv1alpha1.LeftBehindMember{Deployment: "element-1", Cause: cometv1alpha1.LeftBehindSplit, Revision: previous["element-1"]},
		cometv1alpha1.LeftBehindMember{Deployment: "element-2", Cause: cometv1alpha1.LeftBehindSplit, Revision: previous["element-2"]})

	f.reachable(t, "element-1", "element-2")
	f.journalFrom(t, "element-1", nil)
	f.journalFrom(t, "element-2", nil)
	repair := f.authorize(t, f.repairOf(t, "repair-1", 3, mend{element: "element-1", revision: previous["element-1"]}, mend{element: "element-2", revision: previous["element-2"]}))
	// The domain starts once every member it changes is staged.
	f.stageRepair(t, "element-1", previous["element-1"])
	f.stageRepair(t, "element-2", previous["element-2"])
	f.waitEpoch(t, "element-1", 4)
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageDegraded) })
	failed := f.waitRelease(t, repair, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonRepairFailed)
	if cond := meta.FindStatusCondition(failed.Status.Conditions, cometv1alpha1.ReleaseConditionRepairFailed); cond == nil || cond.Status != metav1.ConditionTrue ||
		!strings.Contains(cond.Message, "element-1") {
		t.Errorf("RepairFailed = %+v, want True naming element-1", cond)
	}
	if domain := domainByName(failed, pairDomain); domain.Phase != cometv1alpha1.DomainPhaseStopped || domain.FailedMember != "element-1" {
		t.Errorf("domain = %+v, want Stopped at element-1", domain)
	}
	// Nothing more is promoted, and nothing is retried.
	consistently(t, time.Second, func() error {
		for element, epoch := range map[string]int64{"element-1": 4, "element-2": 2} {
			if got := f.deploymentOf(t, element).Spec.ActivationEpoch; got != epoch {
				return fmt.Errorf("epoch of %s = %d, want %d", element, got, epoch)
			}
		}

		return nil
	})
	f.staysUnverified(t, r)
}
