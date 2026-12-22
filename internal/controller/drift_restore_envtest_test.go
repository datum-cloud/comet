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

// TestDriftRestores runs standing DriftRestore authorizations against a fake
// agent: docs/design.md#drift.
func TestDriftRestores(t *testing.T) {
	env := startController(t)

	for name, test := range map[string]func(*testing.T, *fixture, *controllerEnv){
		"selected by name":                         testRestoreByName,
		"selected by a label of the enrollment":    testRestoreByLabel,
		"not authorized":                           testRestoreNotAuthorized,
		"paused, then unpaused":                    testRestorePaused,
		"rebound":                                  testRestoreRebound,
		"through the baseline":                     testRestoreThroughBaseline,
		"a pair and the budget":                    testRestorePair,
		"partner Degraded":                         testRestorePartnerDegraded,
		"target of a started release":              testRestoreReleaseTarget,
		"a release waits for a restore":            testReleaseWaitsForRestore,
		"failed and refused restores":              testRestoreNotRetried,
		"a repair after a failed restore":          testRepairAfterRestore,
		"a release waits for that repair":          testReleaseWaitsForRestoreRepair,
		"a repair no failed restore allows":        testRepairNotAfterRestore,
		"sequence is ignored":                      testRestoreSequenceIgnored,
		"controller restarted after the promotion": testRestoreRestart,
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

// restoreTimes are the times a case gives the agent's records. A restore
// depends on their order, and the API keeps whole seconds.
type restoreTimes struct{ committed, drifted, restored time.Time }

func newRestoreTimes() restoreTimes {
	now := time.Now().Truncate(time.Second)

	return restoreTimes{committed: now.Add(-time.Hour), drifted: now.Add(-30 * time.Minute), restored: now}
}

func byNames(names ...string) *cometv1alpha1.DeploymentSelector {
	return &cometv1alpha1.DeploymentSelector{Names: names}
}

// standing authorizes a DriftRestore named restore and waits until the
// controller has started it.
func (f *fixture) standing(t *testing.T, sequence int64, selector *cometv1alpha1.DeploymentSelector) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	const name = "restore"
	a := f.authorize(t, &cometv1alpha1.ReleaseAuthorization{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: name},
		Spec:       cometv1alpha1.ReleaseAuthorizationSpec{Type: cometv1alpha1.ReleaseTypeDriftRestore, ReleaseID: name, Sequence: sequence, DeploymentSelector: selector},
	})

	return f.waitRelease(t, a, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonStanding)
}

// restoreUnder has the default rollout policy restore drift under the named
// authorization, or only report it if the name is empty.
func (f *fixture) restoreUnder(t *testing.T, authorization string) {
	t.Helper()
	var p cometv1alpha1.RolloutPolicy
	if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: "default"}, &p); err != nil {
		t.Fatal(err)
	}
	f.patch(t, &p, func() {
		p.Spec.DriftAction, p.Spec.DriftRestoreAuthorizationRef = cometv1alpha1.DriftActionReport, nil
		if authorization != "" {
			p.Spec.DriftAction, p.Spec.DriftRestoreAuthorizationRef = cometv1alpha1.DriftActionRestore, &cometv1alpha1.RolloutObjectReference{Name: authorization}
		}
	})
}

// journalAt writes the element's journal from what its deployment reports,
// with its commit at this time.
func (f *fixture) journalAt(t *testing.T, element string, at time.Time) {
	t.Helper()
	f.journalFrom(t, element, func(s *cometv1alpha1.ActivationJournalSpec) {
		if s.Committed != nil {
			s.Committed.CommittedAt = metav1.NewTime(at)
		}
	})
}

// committedMembers takes each element to Managed with one committed
// revision, which its journal records, and a newer candidate that the agent
// has staged. It returns the committed revisions.
func (f *fixture) committedMembers(t *testing.T, times restoreTimes, members ...placement) map[string]string {
	t.Helper()
	committed := f.committedAt(t, members...)
	for _, m := range members {
		f.journalAt(t, m.name, times.committed)
	}

	return committed
}

// drift has the agent report the deployment Drifted since this time.
func (f *fixture) drift(t *testing.T, element string, at time.Time) {
	t.Helper()
	f.report(t, element, func(d *cometv1alpha1.ConfigDeployment) {
		meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{
			Type: cometv1alpha1.DeploymentConditionDrifted, Status: metav1.ConditionTrue, Reason: "Drifted", ObservedGeneration: d.Generation,
		})
		d.Status.Drift = &cometv1alpha1.DriftReport{DetectedAt: metav1.NewTime(at), Paths: []string{"/interfaces/interface[name=lo0]"}}
	})
}

// clearDrift reports that element-1 matches its committed revision again.
func (f *fixture) clearDrift(t *testing.T) {
	t.Helper()
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) {
		meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{
			Type: cometv1alpha1.DeploymentConditionDrifted, Status: metav1.ConditionFalse, Reason: "InSync", ObservedGeneration: d.Generation,
		})
		d.Status.Drift = nil
	})
}

// waitRestoreCandidate waits until the committed revision is the candidate,
// and has the agent stage it against the drifted element.
func (f *fixture) waitRestoreCandidate(t *testing.T, element, revision string) {
	t.Helper()
	f.waitDeploymentOf(t, element, "candidate "+revision, func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) == revision })
	f.stageOn(t, element, revision, cometv1alpha1.ChangeClassNonDisruptive)
}

// waitRestore waits for the restore of the committed revision as this epoch
// under the authorization, and checks what was promoted.
func (f *fixture) waitRestore(t *testing.T, a *cometv1alpha1.ReleaseAuthorization, element, revision string, epoch int64) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	before := f.deploymentOf(t, element)
	// Nothing is promoted before the agent has staged the committed revision
	// against the element as it is now.
	f.wantEpoch(t, element, epoch-1)
	f.waitRestoreCandidate(t, element, revision)
	d := f.waitEpoch(t, element, epoch)
	spec := &d.Spec
	switch {
	case activeRevision(d) != revision || spec.ActivationDependencyDigest != d.Status.AppliedDigest:
		t.Errorf("%s: promoted %s with digest %s, want the committed revision %s with digest %s", element, activeRevision(d), spec.ActivationDependencyDigest, revision, d.Status.AppliedDigest)
	case spec.RenderedDigest != renderedDigest(revision):
		t.Errorf("%s: rendered digest = %s, want the staged one", element, spec.RenderedDigest)
	case spec.AuthorizationRef == nil || spec.AuthorizationRef.UID != string(a.UID):
		t.Errorf("%s: authorizationRef = %+v, want %s", element, spec.AuthorizationRef, a.Name)
	case spec.Recovery != nil && spec.Recovery.TargetRevisionRef != nil:
		t.Errorf("%s: recovery target = %+v, want none", element, spec.Recovery.TargetRevisionRef)
	case spec.ReleaseSequence != before.Spec.ReleaseSequence:
		t.Errorf("%s: release sequence = %d, want it left at %d", element, spec.ReleaseSequence, before.Spec.ReleaseSequence)
	case spec.Activation == nil:
		t.Errorf("%s: no activation settings", element)
	}

	return d
}

// commitRestore has the agent commit the active epoch and record it in the
// journal. The deployment still reports the drift, as it does until the agent
// has compared the element again.
func (f *fixture) commitRestore(t *testing.T, element string, at time.Time) {
	t.Helper()
	f.report(t, element, applied)
	f.journalAt(t, element, at)
}

// staysAt fails if the deployment leaves this epoch within a second.
func (f *fixture) staysAt(t *testing.T, epoch int64, elements ...string) {
	t.Helper()
	consistently(t, time.Second, func() error {
		for _, element := range elements {
			if got := f.deploymentOf(t, element).Spec.ActivationEpoch; got != epoch {
				return fmt.Errorf("epoch of %s = %d, want it to stay %d", element, got, epoch)
			}
		}

		return nil
	})
}

// restoreEvents returns the notes of the restore events about the deployment,
// by reason. None may be a repeat that the recorder folded into a series.
func (f *fixture) restoreEvents(t *testing.T, element string) (map[string][]string, error) {
	t.Helper()
	uid := f.deploymentOf(t, element).UID
	var list eventsv1.EventList
	if err := f.List(t.Context(), &list, client.InNamespace(f.ns)); err != nil {
		return nil, err
	}
	notes := map[string][]string{}
	for _, e := range list.Items {
		if e.Regarding.UID != uid || !strings.HasPrefix(e.Reason, "Restore") {
			continue
		}
		if e.Series != nil {
			return nil, fmt.Errorf("event %s %s repeated %d times", e.Reason, e.Note, e.Series.Count)
		}
		notes[e.Reason] = append(notes[e.Reason], e.Note)
	}

	return notes, nil
}

// waitRestoreEvents waits for exactly these counts of restore events about
// the deployment, each naming every word given for its reason.
func (f *fixture) waitRestoreEvents(t *testing.T, element string, want map[string]int, words map[string][]string) {
	t.Helper()
	eventually(t, func() error {
		notes, err := f.restoreEvents(t, element)
		if err != nil {
			return err
		}
		got := map[string]int{}
		for reason, list := range notes {
			got[reason] = len(list)
		}
		if !maps.Equal(got, want) {
			return fmt.Errorf("restore events about %s = %v, want %v", element, notes, want)
		}
		for reason, list := range words {
			for _, word := range list {
				if !strings.Contains(strings.Join(notes[reason], "\n"), word) {
					return fmt.Errorf("%s events about %s = %q, want one that says %q", reason, element, notes[reason], word)
				}
			}
		}

		return nil
	})
}

func own(name string) placement { return placement{site: "site-a", domain: name, name: name} }

// testRestoreByName restores a deployment that the authorization names: one
// promotion of the committed revision, and the candidate returns after it.
func testRestoreByName(t *testing.T, f *fixture, _ *controllerEnv) {
	times := newRestoreTimes()
	committed := f.committedMembers(t, times, own("element-1"))["element-1"]
	current := candidateName(f.deploymentOf(t, "element-1"))
	if current == committed {
		t.Fatal("the candidate is the committed revision, want a newer one")
	}
	a := f.standing(t, 1, byNames("element-1"))
	f.restoreUnder(t, a.Name)
	f.staysAt(t, 1, "element-1")

	f.drift(t, "element-1", times.drifted)
	f.waitRestore(t, a, "element-1", committed, 2)
	f.commitRestore(t, "element-1", times.restored)
	f.waitDeploymentOf(t, "element-1", "candidate "+current, func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) == current })
	// The agent has not compared the element again, and one drift is restored
	// once.
	f.stageOn(t, "element-1", committed, cometv1alpha1.ChangeClassNonDisruptive)
	f.staysAt(t, 2, "element-1")
	f.clearDrift(t)
	f.waitRestoreEvents(t, "element-1", map[string]int{eventRestoreStarted: 1, eventRestoreCommitted: 1}, map[string][]string{
		eventRestoreStarted:   {"DriftRestore restore ", "epoch 2", committed},
		eventRestoreCommitted: {"DriftRestore restore ", "epoch 2"},
	})
	f.waitRelease(t, a, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonStanding)
}

// testRestoreByLabel selects by a label that the controller copies from the
// enrollment and keeps in step.
func testRestoreByLabel(t *testing.T, f *fixture, _ *controllerEnv) {
	times := newRestoreTimes()
	committed := f.committedMembers(t, times, own("element-1"), own("element-2"))
	selector := &cometv1alpha1.DeploymentSelector{LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "leaf"}}}
	a := f.standing(t, 1, selector)
	f.restoreUnder(t, a.Name)

	var one cometv1alpha1.Enrollment
	if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: "element-1"}, &one); err != nil {
		t.Fatal(err)
	}
	// The enrollment has a managed-by label of its own, under comet's prefix.
	f.patch(t, &one, func() { one.Labels["role"], one.Labels["tier"] = "leaf", "edge" })
	labelled := func(want map[string]string) func(*cometv1alpha1.ConfigDeployment) bool {
		return func(d *cometv1alpha1.ConfigDeployment) bool { return maps.Equal(d.Labels, want) }
	}
	// A key under comet's prefix is not copied, and the deployment keeps its
	// own.
	own := map[string]string{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByCometController}
	f.waitDeploymentOf(t, "element-1", "the enrollment's labels", labelled(map[string]string{
		"role": "leaf", "tier": "edge", cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByCometController,
	}))
	f.patch(t, &one, func() { delete(one.Labels, "tier") })
	f.waitDeploymentOf(t, "element-1", "the label removed", labelled(map[string]string{
		"role": "leaf", cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByCometController,
	}))
	f.waitDeploymentOf(t, "element-2", "its own labels only", labelled(own))

	f.drift(t, "element-1", times.drifted)
	f.drift(t, "element-2", times.drifted)
	f.waitRestore(t, a, "element-1", committed["element-1"], 2)
	f.commitRestore(t, "element-1", times.restored)
	f.clearDrift(t)
	// The selector does not match element-2, whose enrollment has no label.
	f.stageOn(t, "element-2", committed["element-2"], cometv1alpha1.ChangeClassNonDisruptive)
	f.staysAt(t, 1, "element-2")
	f.waitRestoreEvents(t, "element-2", map[string]int{eventRestoreNotAuthorized: 1}, map[string][]string{eventRestoreNotAuthorized: {"does not select deployment element-2"}})
}

// testRestoreNotAuthorized has the policy only report, then name an
// authorization that is missing, that is a Release, and that does not select
// the deployment. Nothing is promoted, and the last three warn.
func testRestoreNotAuthorized(t *testing.T, f *fixture, _ *controllerEnv) {
	times := newRestoreTimes()
	committed := f.committedMembers(t, times, own("element-1"))["element-1"]
	current := candidateName(f.deploymentOf(t, "element-1"))
	f.drift(t, "element-1", times.drifted)
	f.stageOn(t, "element-1", committed, cometv1alpha1.ChangeClassNonDisruptive)
	f.staysAt(t, 1, "element-1")
	f.waitRestoreEvents(t, "element-1", map[string]int{}, nil)

	f.restoreUnder(t, "missing")
	f.waitRestoreEvents(t, "element-1", map[string]int{eventRestoreNotAuthorized: 1}, map[string][]string{eventRestoreNotAuthorized: {"ReleaseAuthorization missing, which does not exist"}})
	f.restoreUnder(t, "release-0")
	f.waitRestoreEvents(t, "element-1", map[string]int{eventRestoreNotAuthorized: 2}, map[string][]string{eventRestoreNotAuthorized: {"release-0, which is a Release and not a DriftRestore"}})
	a := f.standing(t, 1, byNames("element-9"))
	f.restoreUnder(t, a.Name)
	f.waitRestoreEvents(t, "element-1", map[string]int{eventRestoreNotAuthorized: 3}, map[string][]string{eventRestoreNotAuthorized: {"does not select deployment element-1"}})

	f.staysAt(t, 1, "element-1")
	if got := candidateName(f.deploymentOf(t, "element-1")); got != current {
		t.Errorf("candidate = %s, want it left at %s", got, current)
	}
	f.waitRestoreEvents(t, "element-1", map[string]int{eventRestoreNotAuthorized: 3}, nil)
}

func testRestorePaused(t *testing.T, f *fixture, _ *controllerEnv) {
	times := newRestoreTimes()
	committed := f.committedMembers(t, times, own("element-1"))["element-1"]
	a := f.standing(t, 1, byNames("element-1"))
	f.restoreUnder(t, a.Name)
	var e cometv1alpha1.Enrollment
	if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: "element-1"}, &e); err != nil {
		t.Fatal(err)
	}
	f.patch(t, &e, func() { e.Spec.Paused = true })
	f.waitDeploymentOf(t, "element-1", "paused", func(d *cometv1alpha1.ConfigDeployment) bool { return d.Spec.Paused })

	f.drift(t, "element-1", times.drifted)
	f.stageOn(t, "element-1", committed, cometv1alpha1.ChangeClassNonDisruptive)
	f.staysAt(t, 1, "element-1")
	f.patch(t, &e, func() { e.Spec.Paused = false })
	f.waitRestore(t, a, "element-1", committed, 2)
}

// nextRelease commits a release of the element's candidate as the next
// epoch, and records it in the journal.
func (f *fixture) nextRelease(t *testing.T, name string, sequence int64, element string, at time.Time) string {
	t.Helper()
	epoch := f.deploymentOf(t, element).Spec.ActivationEpoch + 1
	r := f.authorize(t, f.releaseOf(t, name, sequence, element))
	revision := activeRevision(f.waitEpoch(t, element, epoch))
	f.report(t, element, applied)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.journalAt(t, element, at)

	return revision
}

// testRestoreRebound has the journal's commit under an earlier deployment
// UID, as after a rebind. The drift is only reported until the next release
// commits.
func testRestoreRebound(t *testing.T, f *fixture, _ *controllerEnv) {
	times := newRestoreTimes()
	committed := f.committedAt(t, own("element-1"))["element-1"]
	// The journal of an earlier deployment, which the agent then binds to
	// this one. Its commit is carried over unchanged.
	for _, bound := range []bool{false, true} {
		f.journalFrom(t, "element-1", func(s *cometv1alpha1.ActivationJournalSpec) {
			s.Committed.DeploymentUID, s.Committed.CommittedAt = "earlier-uid", metav1.NewTime(times.committed)
			if !bound {
				s.DeploymentUID = "earlier-uid"

				return
			}
			s.Epochs = nil
		})
	}
	a := f.standing(t, 1, byNames("element-1"))
	f.restoreUnder(t, a.Name)
	f.drift(t, "element-1", times.drifted)
	f.stageOn(t, "element-1", committed, cometv1alpha1.ChangeClassNonDisruptive)
	f.staysAt(t, 1, "element-1")

	// The release overwrites the drift, and the agent finds a new one later.
	f.stageOn(t, "element-1", candidateName(f.deploymentOf(t, "element-1")), cometv1alpha1.ChangeClassNonDisruptive)
	second := f.nextRelease(t, "release-1", 2, "element-1", times.drifted.Add(time.Minute))
	f.clearDrift(t)
	f.staysAt(t, 2, "element-1")
	f.drift(t, "element-1", times.drifted.Add(2*time.Minute))
	f.waitRestore(t, a, "element-1", second, 3)
}

// testRestoreThroughBaseline takes the element to Baseline and back to
// Managed, which leaves its commit at managedFromEpoch.
func testRestoreThroughBaseline(t *testing.T, f *fixture, _ *controllerEnv) {
	times := newRestoreTimes()
	committed := f.committedMembers(t, times, own("element-1"))["element-1"]
	a := f.standing(t, 1, byNames("element-1"))
	f.restoreUnder(t, a.Name)
	var e cometv1alpha1.Enrollment
	if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: "element-1"}, &e); err != nil {
		t.Fatal(err)
	}
	f.patch(t, &e, func() { e.Spec.Source, e.Spec.SourceHandoff = baseline, handoff })
	f.waitDeploymentOf(t, "element-1", "Baseline", func(d *cometv1alpha1.ConfigDeployment) bool { return d.Spec.Source == baseline })
	f.patch(t, &e, func() { e.Spec.Source, e.Spec.SourceHandoff = shadow, nil })
	f.toManaged(t, &e)
	if got := f.deploymentOf(t, "element-1").Spec.ManagedFromEpoch; got != 1 {
		t.Fatalf("managedFromEpoch = %d, want 1", got)
	}

	f.drift(t, "element-1", times.drifted)
	f.stageOn(t, "element-1", committed, cometv1alpha1.ChangeClassNonDisruptive)
	f.staysAt(t, 1, "element-1")
	if got := candidateName(f.deploymentOf(t, "element-1")); got == committed {
		t.Errorf("candidate = %s, the revision committed before the baseline", got)
	}

	// The first promotion after the baseline changes nothing.
	f.stageOn(t, "element-1", candidateName(f.deploymentOf(t, "element-1")), cometv1alpha1.ChangeClassNoChange)
	second := f.nextRelease(t, "release-1", 2, "element-1", times.drifted.Add(time.Minute))
	f.clearDrift(t)
	f.drift(t, "element-1", times.drifted.Add(2*time.Minute))
	f.waitRestore(t, a, "element-1", second, 3)
}

// testRestorePair has both members of rack-1 and element-3, in a domain of
// its own at the same site, drifted. The policy's maxUnavailable is 1, so one
// restore runs at a time, in name order.
func testRestorePair(t *testing.T, f *fixture, _ *controllerEnv) {
	times := newRestoreTimes()
	elements := []string{"element-1", "element-2", "element-3"}
	committed := f.committedMembers(t, times, placement{"site-a", pairDomain, "element-1"}, placement{"site-a", pairDomain, "element-2"}, placement{"site-a", "rack-2", "element-3"})
	a := f.standing(t, 1, byNames(elements...))
	f.restoreUnder(t, a.Name)
	for _, element := range elements {
		f.drift(t, element, times.drifted)
	}
	// element-2 is staged first, and still waits for element-1.
	f.waitRestoreCandidate(t, "element-2", committed["element-2"])
	f.staysAt(t, 1, elements...)

	f.waitRestore(t, a, "element-1", committed["element-1"], 2)
	f.waitRestoreCandidate(t, "element-3", committed["element-3"])
	f.staysAt(t, 1, "element-2", "element-3")
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageApplied) })
	f.staysAt(t, 1, "element-2", "element-3")

	f.commitRestore(t, "element-1", times.restored)
	f.waitEpoch(t, "element-2", 2)
	f.staysAt(t, 1, "element-3")
	f.commitRestore(t, "element-2", times.restored)
	f.waitEpoch(t, "element-3", 2)
	f.commitRestore(t, "element-3", times.restored)
	f.staysAt(t, 2, elements...)
}

func testRestorePartnerDegraded(t *testing.T, f *fixture, _ *controllerEnv) {
	times := newRestoreTimes()
	committed := f.committedMembers(t, times, placement{"site-a", pairDomain, "element-1"}, placement{"site-a", pairDomain, "element-2"})
	a := f.standing(t, 1, byNames("element-1", "element-2"))
	f.restoreUnder(t, a.Name)
	degraded := func(status metav1.ConditionStatus) {
		f.report(t, "element-2", func(d *cometv1alpha1.ConfigDeployment) {
			meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{
				Type: cometv1alpha1.DeploymentConditionDegraded, Status: status, Reason: "CommittedMismatch", ObservedGeneration: d.Generation,
			})
		})
	}
	degraded(metav1.ConditionTrue)
	f.drift(t, "element-1", times.drifted)
	f.waitRestoreCandidate(t, "element-1", committed["element-1"])
	f.staysAt(t, 1, "element-1", "element-2")

	degraded(metav1.ConditionFalse)
	f.waitRestore(t, a, "element-1", committed["element-1"], 2)
}

// testRestoreReleaseTarget has element-2 drift while a started release still
// has it to promote. The release goes first, and overwrites the drift.
func testRestoreReleaseTarget(t *testing.T, f *fixture, _ *controllerEnv) {
	times := newRestoreTimes()
	f.committedMembers(t, times, placement{"site-a", pairDomain, "element-1"}, placement{"site-a", pairDomain, "element-2"})
	a := f.standing(t, 1, byNames("element-1", "element-2"))
	f.restoreUnder(t, a.Name)
	next := candidateName(f.deploymentOf(t, "element-2"))
	r := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1", "element-2"))
	f.waitEpoch(t, "element-1", 2)

	f.drift(t, "element-2", times.drifted)
	f.staysAt(t, 1, "element-2")
	if got := candidateName(f.deploymentOf(t, "element-2")); got != next {
		t.Errorf("candidate of element-2 = %s, want the release's revision %s", got, next)
	}
	f.report(t, "element-1", applied)
	d := f.waitEpoch(t, "element-2", 2)
	if activeRevision(d) != next || d.Spec.AuthorizationRef.UID != string(r.UID) {
		t.Errorf("spec = %+v, want %s promoted under %s", d.Spec, next, r.Name)
	}
	f.report(t, "element-2", applied)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.waitRestoreEvents(t, "element-2", map[string]int{}, nil)
}

// testReleaseWaitsForRestore authorizes a release of rack-1 while element-1's
// restore is in flight. The release starts the domain only after it.
func testReleaseWaitsForRestore(t *testing.T, f *fixture, _ *controllerEnv) {
	times := newRestoreTimes()
	committed := f.committedMembers(t, times, placement{"site-a", pairDomain, "element-1"}, placement{"site-a", pairDomain, "element-2"})
	a := f.standing(t, 1, byNames("element-1", "element-2"))
	f.restoreUnder(t, a.Name)
	release := f.releaseOf(t, "release-1", 2, "element-1", "element-2")
	next := release.Spec.Deployments[0].Revision

	f.drift(t, "element-1", times.drifted)
	f.waitRestore(t, a, "element-1", committed["element-1"], 2)
	r := f.authorize(t, release)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForActivation)
	f.staysAt(t, 2, "element-1")
	f.staysAt(t, 1, "element-2")
	if d := f.deploymentOf(t, "element-1"); d.Spec.AuthorizationRef.UID != string(a.UID) {
		t.Errorf("authorizationRef of element-1 = %+v, want the restore's", d.Spec.AuthorizationRef)
	}

	f.commitRestore(t, "element-1", times.restored)
	f.waitDeploymentOf(t, "element-1", "candidate "+next, func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) == next })
	f.stageOn(t, "element-1", next, cometv1alpha1.ChangeClassNonDisruptive)
	d := f.waitEpoch(t, "element-1", 3)
	if activeRevision(d) != next || d.Spec.AuthorizationRef.UID != string(r.UID) {
		t.Errorf("spec = %+v, want %s promoted under %s", d.Spec, next, r.Name)
	}
}

// testRestoreNotRetried has element-1's restore end Degraded and the agent
// refuse element-2's. Neither is promoted again, and element-3's restore runs.
func testRestoreNotRetried(t *testing.T, f *fixture, _ *controllerEnv) {
	times := newRestoreTimes()
	elements := []string{"element-1", "element-2", "element-3"}
	committed := f.committedMembers(t, times, own("element-1"), own("element-2"), own("element-3"))
	a := f.standing(t, 1, byNames(elements...))
	f.restoreUnder(t, a.Name)
	for _, element := range elements {
		f.drift(t, element, times.drifted)
	}

	f.waitRestore(t, a, "element-1", committed["element-1"], 2)
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageDegraded) })
	f.waitRestore(t, a, "element-2", committed["element-2"], 2)
	f.report(t, "element-2", func(d *cometv1alpha1.ConfigDeployment) {
		reportRefusal(d, cometv1alpha1.DeploymentReasonDigestMismatch)
	})
	f.waitRestore(t, a, "element-3", committed["element-3"], 2)
	f.commitRestore(t, "element-3", times.restored)

	f.waitRestoreEvents(t, "element-1", map[string]int{eventRestoreStarted: 1, eventRestoreFailed: 1}, map[string][]string{eventRestoreFailed: {"DriftRestore restore ", "epoch 2", "not retried", "left Degraded", "spec.repair", "revision " + committed["element-1"] + " and reactivate"}})
	f.waitRestoreEvents(t, "element-2", map[string]int{eventRestoreStarted: 1, eventRestoreRefused: 1}, map[string][]string{eventRestoreRefused: {"DriftRestore restore ", "epoch 2", "refused by the agent"}})
	f.waitRestoreEvents(t, "element-3", map[string]int{eventRestoreStarted: 1, eventRestoreCommitted: 1}, nil)
	for _, element := range elements[:2] {
		f.stageOn(t, element, committed[element], cometv1alpha1.ChangeClassNonDisruptive)
	}
	f.staysAt(t, 2, elements...)
	// The refused epoch keeps its candidate, so that the deployment gets no
	// new generation, for which the agent's refusal would not count.
	if got := candidateName(f.deploymentOf(t, "element-2")); got != committed["element-2"] {
		t.Errorf("candidate of element-2 = %s, want the refused restore's %s", got, committed["element-2"])
	}
}

// degradedRestore has the restore of element-1, in a pair with element-2, end
// Degraded at epoch 2. It returns the pair's committed revisions and a
// release of their newer candidates, which is not authorized yet.
func (f *fixture) degradedRestore(t *testing.T, times restoreTimes) (map[string]string, *cometv1alpha1.ReleaseAuthorization) {
	t.Helper()
	committed := f.committedMembers(t, times, placement{"site-a", pairDomain, "element-1"}, placement{"site-a", pairDomain, "element-2"})
	a := f.standing(t, 1, byNames("element-1", "element-2"))
	f.restoreUnder(t, a.Name)
	release := f.releaseOf(t, "release-3", 3, "element-1", "element-2")
	next := release.Spec.Deployments[0].Revision

	f.drift(t, "element-1", times.drifted)
	f.waitRestore(t, a, "element-1", committed["element-1"], 2)
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageDegraded) })
	f.journalAt(t, "element-1", times.committed)
	// The candidate follows the element's intent again, so a repair's
	// candidate is a new generation of the deployment.
	f.waitDeploymentOf(t, "element-1", "candidate "+next, func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) == next })
	if d := f.deploymentOf(t, "element-1"); healthy(d) {
		t.Errorf("element-1 is healthy after its restore ended Degraded: %+v", d.Status.Epochs)
	}
	f.reachable(t, "element-1", "element-2")

	return committed, release
}

// repairRestore authorizes a repair of the pair that takes element-1 back to
// its committed revision, and waits for its promotion at epoch 3.
func (f *fixture) repairRestore(t *testing.T, committed map[string]string) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	repair := f.authorize(t, f.repairOf(t, "repair-2", 2, mend{element: "element-1", revision: committed["element-1"], reactivate: true},
		mend{element: "element-2", revision: committed["element-2"]}))
	f.stageRepair(t, "element-1", committed["element-1"])
	d := f.waitEpoch(t, "element-1", 3)
	if activeRevision(d) != committed["element-1"] || d.Spec.AuthorizationRef.UID != string(repair.UID) {
		t.Errorf("spec = %+v, want %s again under the repair", d.Spec, committed["element-1"])
	}
	f.wantEpoch(t, "element-2", 1)

	return repair
}

// testRepairAfterRestore has element-1's restore end Degraded. A repair that
// names the pair is accepted and promotes element-1's committed revision
// again. Once that commits the domain is healthy, and a release takes both
// members.
func testRepairAfterRestore(t *testing.T, f *fixture, _ *controllerEnv) {
	times := newRestoreTimes()
	committed, release := f.degradedRestore(t, times)
	f.waitRestoreEvents(t, "element-1", map[string]int{eventRestoreStarted: 1, eventRestoreFailed: 1}, map[string][]string{eventRestoreFailed: {"spec.repair", "reactivate"}})

	repair := f.repairRestore(t, committed)
	f.commitRestore(t, "element-1", times.restored)
	got := f.waitRelease(t, repair, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	if domain := domainByName(got, pairDomain); domain == nil || domain.Phase != cometv1alpha1.DomainPhaseComplete {
		t.Errorf("domain = %+v, want it Complete", domain)
	}
	for _, element := range []string{"element-1", "element-2"} {
		if d := f.deploymentOf(t, element); !healthy(d) {
			t.Errorf("%s is not healthy after the repair committed: %+v", element, d.Status.Epochs)
		}
	}

	// The domain starts again: the release promotes both members.
	r := f.authorize(t, release)
	f.stageRepair(t, "element-1", release.Spec.Deployments[0].Revision)
	f.waitEpoch(t, "element-1", 4)
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 2)
	f.report(t, "element-2", applied)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
}

// testReleaseWaitsForRestoreRepair authorizes an ordinary release of the pair
// while the repair of element-1's failed restore runs. It promotes nothing
// until the repair has committed.
func testReleaseWaitsForRestoreRepair(t *testing.T, f *fixture, _ *controllerEnv) {
	times := newRestoreTimes()
	committed, release := f.degradedRestore(t, times)
	repair := f.repairRestore(t, committed)

	r := f.authorize(t, release)
	f.waitRelease(t, r, cometv1alpha1.ReleasePhasePending, cometv1alpha1.ReleaseReasonWaitingForRelease)
	f.staysAt(t, 3, "element-1")
	f.staysAt(t, 1, "element-2")
	if d := f.deploymentOf(t, "element-1"); d.Spec.AuthorizationRef.UID != string(repair.UID) {
		t.Errorf("authorizationRef of element-1 = %+v, want the repair's", d.Spec.AuthorizationRef)
	}

	f.commitRestore(t, "element-1", times.restored)
	f.waitRelease(t, repair, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	next := release.Spec.Deployments[0].Revision
	f.stageRepair(t, "element-1", next)
	d := f.waitEpoch(t, "element-1", 4)
	if activeRevision(d) != next || d.Spec.AuthorizationRef.UID != string(r.UID) {
		t.Errorf("spec = %+v, want %s promoted under %s", d.Spec, next, r.Name)
	}
}

// testRepairNotAfterRestore has element-1's restore commit, and no restore of
// element-2. A repair that would change either is cancelled.
func testRepairNotAfterRestore(t *testing.T, f *fixture, _ *controllerEnv) {
	times := newRestoreTimes()
	committed := f.committedMembers(t, times, placement{"site-a", pairDomain, "element-1"}, placement{"site-a", pairDomain, "element-2"})
	a := f.standing(t, 1, byNames("element-1", "element-2"))
	f.restoreUnder(t, a.Name)
	f.drift(t, "element-1", times.drifted)
	f.waitRestore(t, a, "element-1", committed["element-1"], 2)
	// A restore in flight has left nothing behind.
	f.reachable(t, "element-1", "element-2")
	inFlight := f.authorize(t, f.repairOf(t, "repair-2", 2, mend{element: "element-1", revision: committed["element-1"], reactivate: true},
		mend{element: "element-2", revision: committed["element-2"]}))
	f.waitRelease(t, inFlight, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonNotLeftBehind)

	f.commitRestore(t, "element-1", times.restored)
	f.waitRestoreEvents(t, "element-1", map[string]int{eventRestoreStarted: 1, eventRestoreCommitted: 1}, nil)
	restored := f.authorize(t, f.repairOf(t, "repair-3", 3, mend{element: "element-1", revision: committed["element-1"], reactivate: true},
		mend{element: "element-2", revision: committed["element-2"]}))
	got := f.waitRelease(t, restored, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonNotLeftBehind)
	if cond := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing); !strings.Contains(cond.Message, "no drift restore left it Degraded") {
		t.Errorf("message = %q, want it to name the drift restore", cond.Message)
	}
	never := f.authorize(t, f.repairOf(t, "repair-4", 4, mend{element: "element-1", revision: committed["element-1"]},
		mend{element: "element-2", revision: committed["element-2"], reactivate: true}))
	f.waitRelease(t, never, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonNotLeftBehind)
	f.staysAt(t, 2, "element-1")
	f.staysAt(t, 1, "element-2")
}

// testRestoreSequenceIgnored has a DriftRestore with a higher sequence than
// the releases around it. They complete, and it stays Started.
func testRestoreSequenceIgnored(t *testing.T, f *fixture, _ *controllerEnv) {
	times := newRestoreTimes()
	a := f.standing(t, 9, byNames("element-1"))
	f.restoreUnder(t, a.Name)
	// release-0 has sequence 1.
	committed := f.committedMembers(t, times, own("element-1"))["element-1"]
	f.drift(t, "element-1", times.drifted)
	if d := f.waitRestore(t, a, "element-1", committed, 2); d.Spec.ReleaseSequence != 1 {
		t.Errorf("release sequence = %d, want 1", d.Spec.ReleaseSequence)
	}
	f.commitRestore(t, "element-1", times.restored)
	f.clearDrift(t)
	f.waitRelease(t, a, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonStanding)

	current := f.waitDeploymentOf(t, "element-1", "a newer candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != committed })
	f.stageOn(t, "element-1", candidateName(current), cometv1alpha1.ChangeClassNonDisruptive)
	f.nextRelease(t, "release-1", 2, "element-1", times.restored)
	f.wantSequence(t, "element-1", 2)
	f.waitRelease(t, a, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonStanding)
}

func testRestoreRestart(t *testing.T, f *fixture, env *controllerEnv) {
	times := newRestoreTimes()
	committed := f.committedMembers(t, times, own("element-1"))["element-1"]
	a := f.standing(t, 1, byNames("element-1"))
	f.restoreUnder(t, a.Name)
	f.drift(t, "element-1", times.drifted)
	f.waitRestore(t, a, "element-1", committed, 2)
	// A controller that stops can lose an event it has not sent yet.
	f.waitRestoreEvents(t, "element-1", map[string]int{eventRestoreStarted: 1}, nil)

	env.restart(t)
	f.cached = env.cached
	f.staysAt(t, 2, "element-1")
	f.commitRestore(t, "element-1", times.restored)
	f.stageOn(t, "element-1", committed, cometv1alpha1.ChangeClassNonDisruptive)
	f.staysAt(t, 2, "element-1")
	f.waitRestoreEvents(t, "element-1", map[string]int{eventRestoreStarted: 1, eventRestoreCommitted: 1}, nil)
}
