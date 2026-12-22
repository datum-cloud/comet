// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"slices"
	"strings"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/pkg/gnmitest"
)

const (
	// lo0Path is a loopback that no revision here names.
	lo0Path = "/interfaces/interface[name=lo0]"
	// trunkPath is the leaf-list of VLANs that trunkIntent sets on eth2.
	trunkPath = "/interfaces/interface[name=eth2]/ethernet/switched-vlan/config/trunk-vlans"
)

// trunkIntent makes eth2 a trunk that carries VLANs 10 and 20.
func trunkIntent() cometv1alpha1.RevisionResource {
	r := interfaceIntent("eth2", cometv1alpha1.InterfaceTypeEthernet, 0)
	r.Spec.Raw = []byte(`{"networkElementRef":{"name":"leaf1"},"name":"eth2","type":"Ethernet","switchport":{"mode":"Trunk","trunkVLANs":[10,20]}}`)

	return r
}

// waitDrifted waits until the Drifted condition has the status and reason for
// the deployment's generation.
func (f *stagingFixture) waitDrifted(t *testing.T, status metav1.ConditionStatus, reason string) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	d := f.waitDeployment(t, cometv1alpha1.DeploymentConditionDrifted, status, reason)
	if (d.Status.Drift != nil) != (status == metav1.ConditionTrue) {
		t.Fatalf("status.drift = %+v with Drifted %s, want it set exactly while drifted", d.Status.Drift, status)
	}

	return d
}

// waitInSync waits until the agent has compared the element with its
// committed revision and found no drift.
func (f *stagingFixture) waitInSync(t *testing.T) *cometv1alpha1.ConfigDeployment {
	t.Helper()

	return f.waitDrifted(t, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonMatchesCommitted)
}

// waitDriftAt waits until the deployment is Drifted with exactly the paths.
func (f *stagingFixture) waitDriftAt(t *testing.T, paths ...string) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	var d *cometv1alpha1.ConfigDeployment
	defer func() {
		if t.Failed() && d != nil {
			t.Logf("status.drift = %+v, conditions %+v", d.Status.Drift, d.Status.Conditions)
		}
	}()
	slices.Sort(paths)
	until(t, "the deployment is Drifted at "+strings.Join(paths, ", "), func() bool {
		d = f.deployment(t)
		c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionDrifted)

		return c != nil && c.Status == metav1.ConditionTrue && c.Reason == cometv1alpha1.DeploymentReasonOutOfBandChange &&
			c.ObservedGeneration == d.Generation && d.Status.Drift != nil && slices.Equal(d.Status.Drift.Paths, paths)
	})

	return d
}

// wantNoDrift checks, for a while, that the deployment has no Drifted
// condition and no status.drift.
func (f *stagingFixture) wantNoDrift(t *testing.T) {
	t.Helper()
	stays(t, "the deployment has no Drifted condition", func() bool {
		d := f.deployment(t)

		return meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionDrifted) == nil && d.Status.Drift == nil
	})
}

// driftEvents returns the notes of the deployment's events with the reason.
func (f *stagingFixture) driftEvents(t *testing.T, eventType, reason string) []string {
	t.Helper()
	var list eventsv1.EventList
	if err := f.env.Client.List(t.Context(), &list, client.InNamespace(f.key.Namespace)); err != nil {
		t.Fatal(err)
	}
	var notes []string
	for _, e := range list.Items {
		if e.Regarding.Name != f.key.Name || e.Regarding.Kind != "ConfigDeployment" || e.Reason != reason {
			continue
		}
		if e.Type != eventType || e.Series != nil {
			t.Errorf("event %s is %s with series %+v, want one %s event", reason, e.Type, e.Series, eventType)
		}
		notes = append(notes, e.Note)
	}

	return notes
}

// wantDriftEvents waits until the deployment has the counts of Drifted and
// DriftCleared events, checks that it gets no more, and returns the notes of
// the Drifted ones.
func (f *stagingFixture) wantDriftEvents(t *testing.T, started, cleared int) []string {
	t.Helper()
	counts := func() bool {
		return len(f.driftEvents(t, corev1.EventTypeWarning, eventDrifted)) == started &&
			len(f.driftEvents(t, corev1.EventTypeNormal, eventDriftCleared)) == cleared
	}
	defer func() {
		if t.Failed() {
			t.Logf("Drifted events %q, DriftCleared events %q", f.driftEvents(t, corev1.EventTypeWarning, eventDrifted), f.driftEvents(t, corev1.EventTypeNormal, eventDriftCleared))
		}
	}()
	until(t, "the deployment has its drift events", counts)
	stays(t, "the deployment has its drift events", counts)

	return f.driftEvents(t, corev1.EventTypeWarning, eventDrifted)
}

// neverDrifted watches the deployment. The function it returns checks that no
// version stored since was Drifted or held status.drift.
func (f *stagingFixture) neverDrifted(t *testing.T) (check func()) {
	t.Helper()
	w, err := f.env.watcher.Watch(t.Context(), &cometv1alpha1.ConfigDeploymentList{},
		client.InNamespace(f.key.Namespace), client.MatchingFields{"metadata.name": f.key.Name})
	if err != nil {
		t.Fatal(err)
	}

	return func() {
		t.Helper()
		defer w.Stop()
		last := f.deployment(t).ResourceVersion
		for event := range w.ResultChan() {
			d, ok := event.Object.(*cometv1alpha1.ConfigDeployment)
			if !ok || event.Type == watch.Deleted {
				t.Fatalf("event = %+v, want a deployment", event)
			}
			if isDrifted(d) || d.Status.Drift != nil {
				t.Errorf("version %s at epoch %d is Drifted with %+v, want no drift from the agent's own change", d.ResourceVersion, d.Spec.ActivationEpoch, d.Status.Drift)
			}
			if d.ResourceVersion == last {
				return
			}
		}
	}
}

// deleteOutOfBand removes a leaf as something other than the agent would.
func (f *stagingFixture) deleteOutOfBand(t *testing.T, path string) {
	t.Helper()
	if err := f.target.ChangeOutOfBand(&gpb.SetRequest{Delete: []*gpb.Path{gnmitest.MustParsePath(path)}}); err != nil {
		t.Fatal(err)
	}
}

// TestDrift runs an agent that applies against one API server, fake targets
// and the reference provider. Each case has its own element.
func TestDrift(t *testing.T) {
	env := newRecoverEnv(t, false)
	env.start(t)
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *applyEnv, *stagingFixture)
	}{
		{"description-changes-and-back", testDriftDescription},
		{"loopback-added", testDriftLoopback},
		{"activation-is-no-drift", testDriftActivation},
		{"change-outside-owned-paths", testDriftNotOwned},
		{"reordering-normalized-away", testDriftReordered},
		{"paused-still-reports", testDriftPaused},
		{"shadow-reports-none", testDriftShadow},
		{"nothing-committed-reports-none", testDriftNothingCommitted},
		{"second-change-keeps-detected-at", testDriftSecondChange},
		{"leaves-managed", testDriftLeavesManaged},
		{"undone-after-new-session", testDriftUndoneAfterSession},
		{"undone-keeps-other-degraded", testDriftUndoneKeepsDegraded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, env, recoverElement(t, env, tc.name))
		})
	}
}

// testDriftDescription changes a leaf of an owned interface that the
// committed revision does not set, and removes it again.
func testDriftDescription(t *testing.T, env *applyEnv, f *stagingFixture) {
	revA, _ := commitFirst(t, env, f)
	d := f.waitInSync(t)
	if c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionDrifted); !strings.Contains(c.Message, revA) {
		t.Errorf("Drifted message = %q, want the committed revision", c.Message)
	}
	f.wantDriftEvents(t, 0, 0)

	const secret = "changed by hand"
	f.setLeaf(t, descriptionPath, secret)
	d = f.waitDriftAt(t, descriptionPath)
	drift := d.Status.Drift
	if want := "- " + descriptionPath + ": (value withheld)\n"; drift.Diff != want || drift.DiffTruncated || drift.DetectedAt.IsZero() {
		t.Errorf("status.drift = %+v, want the diff %q, whole, with a time", drift, want)
	}
	c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionDrifted)
	if !strings.Contains(c.Message, revA) || strings.Contains(c.Message, secret) {
		t.Errorf("Drifted message = %q, want the committed revision and no value", c.Message)
	}
	notes := f.wantDriftEvents(t, 1, 0)
	if !strings.Contains(notes[0], descriptionPath) || strings.Contains(notes[0], secret) {
		t.Errorf("Drifted event = %q, want the path and no value", notes[0])
	}

	f.deleteOutOfBand(t, descriptionPath)
	f.waitInSync(t)
	f.wantDriftEvents(t, 1, 1)
	// Drift is not a loss of health, and the agent restores nothing.
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	f.wantNotDegraded(t)
	wantSets(t, f, 1)
}

// testDriftLoopback adds a loopback by hand. The committed revision is
// rendered for the interfaces the element has now, so it deletes the loopback,
// and the diff shows it.
func testDriftLoopback(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitFirst(t, env, f)
	f.waitInSync(t)
	f.changeOutOfBand(t, lo0Path, `{"name": "lo0", "config": {"name": "lo0", "type": "iana-if-type:softwareLoopback", "description": "added by hand"}}`)
	d := f.waitDrifted(t, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonOutOfBandChange)
	drift := d.Status.Drift
	if !slices.Contains(drift.Paths, lo0Path) || !strings.Contains(drift.Diff, "- "+lo0Path+"\n") || strings.Contains(drift.Diff, "added by hand") {
		t.Errorf("status.drift = %+v, want the loopback's path and no value of it", drift)
	}
	f.wantDriftEvents(t, 1, 0)
	wantSets(t, f, 1)
}

// testDriftActivation promotes a revision that changes several owned paths:
// eth1's MTU, the unused port eth2 and a new loopback. The agent made the
// change, so no version of the deployment is Drifted, during the epoch or
// after its commit.
func testDriftActivation(t *testing.T, env *applyEnv, f *stagingFixture) {
	revA, _ := commitFirst(t, env, f)
	f.waitInSync(t)
	check := f.neverDrifted(t)

	revB := f.applyRevision(t, 9100, append(bgpIntent(),
		interfaceIntent("eth2", cometv1alpha1.InterfaceTypeEthernet, 9000), interfaceIntent("lo0", cometv1alpha1.InterfaceTypeLoopback, 0))...)
	epoch, _ := promoteNext(t, env, f, revB, recoveryTo(revA))
	if tree := string(f.target.TreeJSON()); !strings.Contains(tree, `"lo0"`) || !strings.Contains(tree, `"mtu":9100`) {
		t.Fatalf("the element does not hold epoch %d: %s", epoch, tree)
	}
	// The epoch is pending: nothing is compared.
	stays(t, "the deployment is not Drifted during the epoch", func() bool { return !isDrifted(f.deployment(t)) })
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)

	// The comparison at the end of the epoch is with the new commit.
	until(t, "the element is compared with "+revB, func() bool {
		c := meta.FindStatusCondition(f.deployment(t).Status.Conditions, cometv1alpha1.DeploymentConditionDrifted)

		return c != nil && c.Status == metav1.ConditionFalse && strings.Contains(c.Message, revB)
	})
	stays(t, "the deployment is not Drifted after the commit", func() bool { return !isDrifted(f.deployment(t)) })
	check()
	f.wantDriftEvents(t, 0, 0)
}

// testDriftNotOwned changes config outside the owned paths: under no owned
// path, and on the never-owned management interface.
func testDriftNotOwned(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitFirst(t, env, f)
	f.waitInSync(t)
	check := f.neverDrifted(t)
	f.changeOutOfBand(t, "/system/config/hostname", `"renamed-by-hand"`)
	f.changeOutOfBand(t, "/interfaces/interface[name=mgmt0]/config/description", `"changed by hand"`)
	stays(t, "the deployment is not Drifted", func() bool { return !isDrifted(f.deployment(t)) })
	check()
	f.waitInSync(t)
	f.wantDriftEvents(t, 0, 0)
}

// testDriftReordered reorders a leaf-list the committed revision sets. The
// element reports the change, and the provider's canonical form has no order,
// so it is no drift. A changed member of the list then is.
func testDriftReordered(t *testing.T, env *applyEnv, f *stagingFixture) {
	revA, _ := commitFirst(t, env, f)
	revB := f.applyRevision(t, 1500, append(bgpIntent(), trunkIntent())...)
	epoch, _ := promoteNext(t, env, f, revB, recoveryTo(revA))
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	until(t, "the element is compared with "+revB, func() bool {
		c := meta.FindStatusCondition(f.deployment(t).Status.Conditions, cometv1alpha1.DeploymentConditionDrifted)

		return c != nil && c.Status == metav1.ConditionFalse && strings.Contains(c.Message, revB)
	})
	if tree := string(f.target.TreeJSON()); !strings.Contains(tree, `"trunk-vlans":[10,20]`) {
		t.Fatalf("the element does not hold the trunk of epoch %d: %s", epoch, tree)
	}

	check := f.neverDrifted(t)
	f.changeOutOfBand(t, trunkPath, `[20, 10]`)
	if tree := string(f.target.TreeJSON()); !strings.Contains(tree, `"trunk-vlans":[20,10]`) {
		t.Fatalf("the element does not hold the reordered list: %s", tree)
	}
	stays(t, "the deployment is not Drifted", func() bool { return !isDrifted(f.deployment(t)) })
	check()
	f.wantDriftEvents(t, 0, 0)

	// The same leaf with another member is drift, so the leaf is compared.
	f.changeOutOfBand(t, trunkPath, `[20, 30]`)
	d := f.waitDriftAt(t, trunkPath)
	if want := "~ " + trunkPath + ": [20,30] -> [10,20]\n"; d.Status.Drift.Diff != want {
		t.Errorf("diff = %q, want %q", d.Status.Drift.Diff, want)
	}
}

// testDriftPaused pauses the deployment, which stops staging, promotion and
// restore. Drift is still reported.
func testDriftPaused(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitFirst(t, env, f)
	f.waitInSync(t)
	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) { s.Paused = true })
	f.waitReason(t, cometv1alpha1.DeploymentReasonPaused)
	f.waitInSync(t)

	f.setLeaf(t, descriptionPath, "changed by hand")
	d := f.waitDriftAt(t, descriptionPath)
	if !d.Spec.Paused {
		t.Fatal("the deployment is no longer paused")
	}
	f.wantDriftEvents(t, 1, 0)
	f.deleteOutOfBand(t, descriptionPath)
	f.waitInSync(t)
	f.wantDriftEvents(t, 1, 1)
	wantSets(t, f, 1)
}

// testDriftShadow changes an owned path under Shadow. Staging sees the
// change, and nothing is committed to drift from.
func testDriftShadow(t *testing.T, _ *applyEnv, f *stagingFixture) {
	f.deploy(t, cometv1alpha1.ConfigSourceShadow, f.applyRevision(t, 1500))
	f.waitStaged(t, cometv1alpha1.ChangeClassNoChange, "")
	f.changeOutOfBand(t, mtuPath, "9000")
	f.waitStaged(t, cometv1alpha1.ChangeClassInterfaceFlap, "~ "+mtuPath+": 9000 -> 1500\n")
	f.wantNoDrift(t)
	f.wantDriftEvents(t, 0, 0)
}

// testDriftNothingCommitted changes an owned path on Managed before the
// first commit.
func testDriftNothingCommitted(t *testing.T, _ *applyEnv, f *stagingFixture) {
	f.managed(t, f.applyRevision(t, 1500))
	f.waitJournal(t)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionAccepted, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonWaitingForPromotion)
	f.changeOutOfBand(t, mtuPath, "9000")
	f.waitStaged(t, cometv1alpha1.ChangeClassInterfaceFlap, "~ "+mtuPath+": 9000 -> 1500\n")
	f.wantNoDrift(t)
	f.wantDriftEvents(t, 0, 0)
}

// testDriftSecondChange changes a second owned path while drifted. The report
// names both, shows the value of the leaf the committed revision sets, and
// keeps the time of the first.
func testDriftSecondChange(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitFirst(t, env, f)
	f.waitInSync(t)
	f.setLeaf(t, descriptionPath, "changed by hand")
	first := f.waitDriftAt(t, descriptionPath).Status.Drift

	// The API keeps whole seconds: a time taken anew would differ.
	time.Sleep(1100 * time.Millisecond)
	f.changeOutOfBand(t, mtuPath, "9000")
	second := f.waitDriftAt(t, descriptionPath, mtuPath).Status.Drift
	if !second.DetectedAt.Equal(&first.DetectedAt) {
		t.Errorf("detectedAt = %s after the second change, want it kept at %s", second.DetectedAt, first.DetectedAt)
	}
	if want := "- " + descriptionPath + ": (value withheld)\n~ " + mtuPath + ": 9000 -> 1500\n"; second.Diff != want {
		t.Errorf("diff = %q, want %q", second.Diff, want)
	}
	// One start, whatever the changes since.
	f.wantDriftEvents(t, 1, 0)

	// Undoing one of the two keeps the drift, and its time.
	f.changeOutOfBand(t, mtuPath, "1500")
	third := f.waitDriftAt(t, descriptionPath).Status.Drift
	if !third.DetectedAt.Equal(&first.DetectedAt) {
		t.Errorf("detectedAt = %s after one change was undone, want it kept at %s", third.DetectedAt, first.DetectedAt)
	}
	f.wantDriftEvents(t, 1, 0)
}

// testDriftLeavesManaged moves a drifted deployment back to Baseline, which
// removes the condition and the report.
func testDriftLeavesManaged(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitFirst(t, env, f)
	f.waitInSync(t)
	f.setLeaf(t, descriptionPath, "changed by hand")
	f.waitDriftAt(t, descriptionPath)

	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) {
		s.Source = cometv1alpha1.ConfigSourceBaseline
		s.SourceHandoff = &cometv1alpha1.SourceHandoff{BaselineTag: "baseline-1"}
		s.CandidateRevisionRef = nil
	})
	until(t, "the deployment has no Drifted condition", func() bool {
		d := f.deployment(t)

		return meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionDrifted) == nil && d.Status.Drift == nil
	})
	f.wantNoDrift(t)
	f.wantDriftEvents(t, 1, 1)
}

// testDriftUndoneAfterSession leaves a change by hand in place across a new
// session, whose comparison finds the element off its committed revision.
// Undoing the change on that session clears the drift and the mismatch, with
// no further session and no epoch.
func testDriftUndoneAfterSession(t *testing.T, env *applyEnv, f *stagingFixture) {
	revA, _ := commitFirst(t, env, f)
	f.waitInSync(t)
	f.changeOutOfBand(t, mtuPath, "9000")
	f.waitDriftAt(t, mtuPath)

	f.target.DropConnections()
	d := f.waitDegraded(t, cometv1alpha1.DeploymentReasonCommittedMismatch)
	if c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionDegraded); !strings.Contains(c.Message, revA) {
		t.Errorf("Degraded message = %q, want the committed revision", c.Message)
	}
	// The new session's comparison is no drift comparison: the report stays.
	f.waitDriftAt(t, mtuPath)
	until(t, "the agent holds one session again", func() bool { return f.target.Connections() == 1 })

	f.changeOutOfBand(t, mtuPath, "1500")
	f.waitInSync(t)
	f.wantNotDegraded(t)
	f.wantDriftEvents(t, 1, 1)
	if n := f.target.Connections(); n != 1 {
		t.Errorf("the target has %d connections, want the one session that found the mismatch", n)
	}
	if j := f.journal(t); len(j.Spec.Epochs) != 1 || j.Spec.Committed == nil || j.Spec.Committed.Epoch != 1 {
		t.Errorf("journal epochs = %+v, committed %+v, want epoch 1 alone, still committed", j.Spec.Epochs, j.Spec.Committed)
	}
	wantSets(t, f, 1)
}

// testDriftUndoneKeepsDegraded drifts an element, then fails an epoch that
// has no eligible recovery target, which leaves the element Degraded on the
// epoch's revision. A new session finds it off its committed revision too.
// Putting the committed config back by hand clears the drift, and the epoch's
// own Degraded stays: the agent never confirmed a revision for it.
func testDriftUndoneKeepsDegraded(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitFirst(t, env, f)
	f.waitInSync(t)
	// Drifted before the epoch, so that the comparison that matches at the
	// end shows as the condition's change.
	f.changeOutOfBand(t, mtuPath, "9100")
	f.waitDriftAt(t, mtuPath)
	revA := f.applyRevision(t, 1500, append(bgpIntent(), bgpNetwork("198.51.100.0/24"))...)
	revC := f.applyRevision(t, 9000, bgpIntent()...)
	epoch, _ := promoteNext(t, env, f, revC, recoveryTo(revA, "198.51.100.0/24"))
	// A change by hand fails the window, and the element is on neither
	// revision.
	f.changeOutOfBand(t, mtuPath, "9100")
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageDegraded)
	f.waitDegraded(t, cometv1alpha1.DeploymentReasonNoEligibleRecovery)
	if !isDrifted(f.deployment(t)) {
		t.Fatal("the deployment is not Drifted after the failed epoch, want the condition kept")
	}

	f.target.DropConnections()
	until(t, "the agent holds one session again", func() bool { return f.target.Connections() == 1 })
	f.changeOutOfBand(t, mtuPath, "1500")
	f.waitInSync(t)

	degraded := func() bool {
		c := meta.FindStatusCondition(f.deployment(t).Status.Conditions, cometv1alpha1.DeploymentConditionDegraded)

		return c != nil && c.Status == metav1.ConditionTrue && c.Reason == cometv1alpha1.DeploymentReasonNoEligibleRecovery
	}
	stays(t, "the deployment stays Degraded NoEligibleRecovery", degraded)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonNoEligibleRecovery)
	// Epochs 1 and 2 only: nothing was sent since.
	wantSets(t, f, 2)
}
