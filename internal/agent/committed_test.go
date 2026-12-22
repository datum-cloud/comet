// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"strings"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/event"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/pkg/gnmitest"
)

const (
	committedPeer = "192.0.2.1"
	// laterPeer is required by the activation and first Established after
	// the commit.
	laterPeer = "192.0.2.2"
)

// commitWithPeers commits the first epoch of the deployment, which requires
// every peer, with only the first one Established in the window. It waits
// until the watch after the commit reports it healthy.
func commitWithPeers(t *testing.T, env *applyEnv, f *stagingFixture, peers ...string) int64 {
	t.Helper()
	revision, rendered := managedWith(t, f, 1500, peers...)
	settings := healthSettings
	settings.RequiredPeers = peers
	epoch := f.releaseWith(t, f.key.Name, revision, rendered, settings)
	env.waitWindow(t, f, epoch)
	f.setLeaf(t, peerState(peers[0]), "ESTABLISHED")
	env.waitJudged(t, f, peerState(peers[0]), "ESTABLISHED")
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)

	return epoch
}

// wantNotUnhealthy checks, for a while, that the deployment never reports
// Unhealthy.
func wantNotUnhealthy(t *testing.T, f *stagingFixture) {
	t.Helper()
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		d := f.deployment(t)
		if c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionReady); c != nil && c.Reason == cometv1alpha1.DeploymentReasonUnhealthy {
			t.Fatalf("Ready = %+v, want no Unhealthy", c)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitUnhealthy waits until the deployment reports Unhealthy for its
// generation, with a message that holds text.
func waitUnhealthy(t *testing.T, f *stagingFixture, text string) {
	t.Helper()
	d := f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonUnhealthy)
	if c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionReady); !strings.Contains(c.Message, text) {
		t.Errorf("Ready message = %q, want %q", c.Message, text)
	}
}

// wantReadyFor checks, for a while, that the deployment's Ready condition
// keeps status and reason.
func wantReadyFor(t *testing.T, f *stagingFixture, status metav1.ConditionStatus, reason string) {
	t.Helper()
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		c := meta.FindStatusCondition(f.deployment(t).Status.Conditions, cometv1alpha1.DeploymentConditionReady)
		if c == nil || c.Status != status || c.Reason != reason {
			t.Fatalf("Ready = %+v, want %s %s", c, status, reason)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitHoldDown waits until a hold-down of the element's committed epoch
// starts that the test has not waited for yet.
func (e *applyEnv) waitHoldDown(t *testing.T, f *stagingFixture) {
	t.Helper()
	until(t, "a hold-down starts", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.holdDowns[f.key] <= e.seenHoldDowns[f.key] {
			return false
		}
		e.seenHoldDowns[f.key] = e.holdDowns[f.key]

		return true
	})
}

// waitJudging waits until the deployment reports SubscriptionPending with a
// message that names the element, the failure in why, and the time the
// hold-down that has just started ends: one hold-down from now on the fake
// clock.
func (e *applyEnv) waitJudging(t *testing.T, f *stagingFixture, why string) {
	t.Helper()
	end := e.clock.Now().Add(defaultHoldDown).UTC().Format(time.RFC3339)
	want := "the agent is judging the health of committed epoch 1 on element " + f.key.Name + ": " + why +
		"; it reports Unhealthy at " + end + " unless health holds again"
	until(t, "Ready says the agent is judging", func() bool {
		c := meta.FindStatusCondition(f.deployment(t).Status.Conditions, cometv1alpha1.DeploymentConditionReady)

		return c != nil && c.Status == metav1.ConditionFalse && c.Reason == cometv1alpha1.DeploymentReasonSubscriptionPending && c.Message == want
	})
}

// waitHeldUnhealthy waits until a hold-down starts, steps the fake clock
// through it and waits until the deployment reports Unhealthy with text.
func (e *applyEnv) waitHeldUnhealthy(t *testing.T, f *stagingFixture, text string) {
	t.Helper()
	e.waitHoldDown(t, f)
	e.clock.Step(defaultHoldDown)
	waitUnhealthy(t, f, text)
}

// waitJudgedMore waits until the element's judges have taken more than n
// health leaves, and so have judged the next one.
func (e *applyEnv) waitJudgedMore(t *testing.T, f *stagingFixture, n int) {
	t.Helper()
	until(t, "the judge takes the next leaf", func() bool { return e.judgedCount(f) > n })
}

// removeOutOfBand deletes a leaf on the element as something other than the
// agent would.
func (f *stagingFixture) removeOutOfBand(t *testing.T, path string) {
	t.Helper()
	if err := f.target.ChangeOutOfBand(&gpb.SetRequest{Delete: []*gpb.Path{gnmitest.MustParsePath(path)}}); err != nil {
		t.Fatal(err)
	}
}

// judgedCount is how many health leaves the element's judges have taken.
func (e *applyEnv) judgedCount(f *stagingFixture) int {
	e.mu.Lock()
	defer e.mu.Unlock()

	return len(e.judged[f.key])
}

// TestCommittedHealth watches the health of committed epochs after their
// stabilization window, on one fake clock.
func TestCommittedHealth(t *testing.T) {
	env := newApplyEnv(t)
	env.start(t)
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *applyEnv, *stagingFixture)
	}{
		{"neighbor-drops-and-returns", testCommittedNeighborDrops},
		{"hold-down", testCommittedHoldDown},
		{"failure-changes-during-hold-down", testCommittedHoldDownChanges},
		{"session-lost-during-hold-down", testCommittedHoldDownLost},
		{"neighbor-entry-deleted", testCommittedEntryDeleted},
		{"subscription-and-session-lost", testCommittedLost},
		{"subscription-ends", testCommittedSubscriptionEnds},
		{"health-unjudgeable", testCommittedUnjudgeable},
		{"owned-config-changes", testCommittedDrift},
		{"rebind", testCommittedRebind},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, env, activationElement(t, env.stagingEnv, "committed-"+tc.name))
		})
	}
}

func testCommittedNeighborDrops(t *testing.T, env *applyEnv, f *stagingFixture) {
	epoch := commitWithPeers(t, env, f, committedPeer)

	// Past the window, the neighbor drops.
	env.clock.Step(time.Hour)
	f.setLeaf(t, peerState(committedPeer), "ACTIVE")
	env.waitHeldUnhealthy(t, f, "required peer "+committedPeer+" is not Established")
	// The epoch stays committed, and nothing recovers it.
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	wantSets(t, f, 1)

	f.setLeaf(t, peerState(committedPeer), "ESTABLISHED")
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	wantSets(t, f, 1)

	// A neighbor missing from operational state is not up either.
	f.removeOutOfBand(t, peerState(committedPeer))
	env.waitHeldUnhealthy(t, f, "required peer "+committedPeer+" is not Established")
	wantSets(t, f, 1)
}

// testCommittedHoldDown drops the neighbor twice after the commit. A flap
// shorter than the hold-down reports nothing, and Ready keeps saying
// Committed. A failure that lasts is Unhealthy once the hold-down ends, and
// not before.
func testCommittedHoldDown(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitWithPeers(t, env, f, committedPeer)

	f.setLeaf(t, peerState(committedPeer), "ACTIVE")
	env.waitHoldDown(t, f)
	env.clock.Step(defaultHoldDown - time.Second)
	wantReadyFor(t, f, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	judged := env.judgedCount(f)
	f.setLeaf(t, peerState(committedPeer), "ESTABLISHED")
	env.waitJudgedMore(t, f, judged)
	// Past where the hold-down would have ended, nothing is reported.
	env.clock.Step(defaultHoldDown)
	wantReadyFor(t, f, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)

	// The neighbor drops again and stays down.
	f.setLeaf(t, peerState(committedPeer), "ACTIVE")
	env.waitHoldDown(t, f)
	env.clock.Step(defaultHoldDown - time.Second)
	wantReadyFor(t, f, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	env.clock.Step(time.Second)
	waitUnhealthy(t, f, "required peer "+committedPeer+" is not Established")
	wantSets(t, f, 1)
}

// testCommittedHoldDownChanges commits with two required peers, both
// Established in the window. A second peer going down during a hold-down
// keeps its end. Once Unhealthy is written, a change in what fails is written
// at once.
func testCommittedHoldDownChanges(t *testing.T, env *applyEnv, f *stagingFixture) {
	peers := []string{committedPeer, laterPeer}
	revision, rendered := managedWith(t, f, 1500, peers...)
	settings := healthSettings
	settings.RequiredPeers = peers
	epoch := f.releaseWith(t, f.key.Name, revision, rendered, settings)
	env.waitWindow(t, f, epoch)
	for _, p := range peers {
		f.setLeaf(t, peerState(p), "ESTABLISHED")
		env.waitJudged(t, f, peerState(p), "ESTABLISHED")
	}
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)

	f.setLeaf(t, peerState(committedPeer), "ACTIVE")
	env.waitHoldDown(t, f)
	env.clock.Step(defaultHoldDown - 10*time.Second)
	judged := env.judgedCount(f)
	f.setLeaf(t, peerState(laterPeer), "ACTIVE")
	env.waitJudgedMore(t, f, judged)
	env.clock.Step(10*time.Second - time.Second)
	wantReadyFor(t, f, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	env.clock.Step(time.Second)
	waitUnhealthy(t, f, "required peer "+committedPeer+" is not Established")

	// The first peer returns and the second is still down: no clock step.
	f.setLeaf(t, peerState(committedPeer), "ESTABLISHED")
	until(t, "Unhealthy names the second peer", func() bool {
		c := meta.FindStatusCondition(f.deployment(t).Status.Conditions, cometv1alpha1.DeploymentConditionReady)

		return c != nil && c.Reason == cometv1alpha1.DeploymentReasonUnhealthy && strings.Contains(c.Message, "required peer "+laterPeer+" is not Established")
	})
	env.mu.Lock()
	started, seen := env.holdDowns[f.key], env.seenHoldDowns[f.key]
	env.mu.Unlock()
	if started != seen {
		t.Errorf("%d hold-downs started after Unhealthy, want none", started-seen)
	}
	wantSets(t, f, 1)
}

// testCommittedHoldDownLost loses the session during a hold-down. The
// hold-down ends with it, and the next session's subscription, which has not
// synced, says SubscriptionPending however long the neighbor stays down.
// Once it syncs, a full hold-down of its own runs before Unhealthy.
func testCommittedHoldDownLost(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitWithPeers(t, env, f, committedPeer)

	f.setLeaf(t, peerState(committedPeer), "ACTIVE")
	env.waitHoldDown(t, f)
	f.target.StallSubscriptions()
	f.target.DropConnections()
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonSubscriptionPending)
	env.clock.Step(2 * defaultHoldDown)
	wantReadyFor(t, f, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonSubscriptionPending)

	f.target.ReleaseSubscriptions()
	env.waitHoldDown(t, f)
	env.waitJudging(t, f, "required peer "+committedPeer+" is not Established")
	env.clock.Step(defaultHoldDown - time.Second)
	wantNotUnhealthy(t, f)
	env.clock.Step(time.Second)
	waitUnhealthy(t, f, "required peer "+committedPeer+" is not Established")
	wantSets(t, f, 1)
}

// neighborEntry is the list entry above a peer's session-state leaf.
func neighborEntry(address string) string {
	return strings.TrimSuffix(peerState(address), "/state/session-state")
}

func testCommittedEntryDeleted(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitWithPeers(t, env, f, committedPeer)

	// The element removes the whole neighbor entry and reports one delete of
	// it, not of each leaf.
	if err := f.target.DeleteSubtreeOutOfBand(gnmitest.MustParsePath(neighborEntry(committedPeer))); err != nil {
		t.Fatal(err)
	}
	env.waitHeldUnhealthy(t, f, "required peer "+committedPeer+" is not Established")
	f.setLeaf(t, peerState(committedPeer), "ESTABLISHED")
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	wantSets(t, f, 1)
}

func testCommittedLost(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitWithPeers(t, env, f, committedPeer)

	// The next session's subscriptions never sync.
	f.target.StallSubscriptions()
	f.target.DropConnections()
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonSubscriptionPending)
	f.setLeaf(t, peerState(committedPeer), "ACTIVE")
	wantNotUnhealthy(t, f)
	f.setLeaf(t, peerState(committedPeer), "ESTABLISHED")
	f.target.ReleaseSubscriptions()
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)

	// The element goes away for good.
	f.target.Close()
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonNoSession)
	wantNotUnhealthy(t, f)
	wantSets(t, f, 1)
}

// testCommittedSubscriptionEnds ends the subscriptions on a live session. The
// agent reports SubscriptionFailed, not Unhealthy, and subscribes again once
// its backoff on the fake clock has passed.
func testCommittedSubscriptionEnds(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitWithPeers(t, env, f, committedPeer)
	connections := f.target.Connections()

	f.setLeaf(t, peerState(committedPeer), "ACTIVE")
	env.waitHeldUnhealthy(t, f, committedPeer)
	f.target.EndSubscriptions()
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonSubscriptionFailed)
	f.setLeaf(t, peerState(committedPeer), "ESTABLISHED")
	wantNotUnhealthy(t, f)
	if n := f.target.Connections(); n != connections {
		t.Fatalf("the target has %d connections, want %d: the session must stay up", n, connections)
	}

	// The wait before the next subscription runs on the fake clock only.
	until(t, "the agent subscribes again and health holds", func() bool {
		env.clock.Step(resubscribeMin)
		c := meta.FindStatusCondition(f.deployment(t).Status.Conditions, cometv1alpha1.DeploymentConditionReady)

		return c != nil && c.Reason == cometv1alpha1.DeploymentReasonCommitted && c.Status == metav1.ConditionTrue
	})
	wantSets(t, f, 1)
}

// testCommittedUnjudgeable deletes the committed revision, so the agent cannot
// build the health table's watches. It reports PlatformNotSupported, a reason
// to wait, and never Unhealthy.
func testCommittedUnjudgeable(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitWithPeers(t, env, f, committedPeer)
	revision := f.deployment(t).Spec.ActiveRevisionRef.Name
	if err := f.Delete(t.Context(), &cometv1alpha1.ConfigRevision{ObjectMeta: metav1.ObjectMeta{Namespace: f.key.Namespace, Name: revision}}); err != nil {
		t.Fatal(err)
	}
	f.setLeaf(t, peerState(committedPeer), "ACTIVE")
	// The next session queues the deployment, which reads the revision again.
	f.target.DropConnections()
	d := f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonPlatformNotSupported)
	if c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionReady); !strings.Contains(c.Message, "ConfigRevision "+revision+" does not exist") {
		t.Errorf("Ready message = %q, want the missing revision", c.Message)
	}
	wantNotUnhealthy(t, f)
	wantSets(t, f, 1)
}

// testCommittedDrift changes a rendered owned leaf after the commit. Drift is
// #62's to act on: it gives no Unhealthy, and the watch goes on judging the
// neighbor.
func testCommittedDrift(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitWithPeers(t, env, f, committedPeer)
	f.changeOutOfBand(t, "/interfaces/interface[name=eth1]/config/mtu", "9000")
	wantNotUnhealthy(t, f)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	// The watch still judges the neighbor.
	f.setLeaf(t, peerState(committedPeer), "ACTIVE")
	env.waitHeldUnhealthy(t, f, committedPeer)
	wantSets(t, f, 1)
}

// testCommittedRebind recreates the deployment after a commit and rebinds the
// journal. The commit carried over is the old deployment's: nothing watches
// it, and its neighbor dropping gives no Unhealthy.
func testCommittedRebind(t *testing.T, env *applyEnv, f *stagingFixture) {
	commitWithPeers(t, env, f, committedPeer)
	old := f.recreate(t)
	f.change(t, rebindFrom(old))
	d := f.waitRecoveryConflict(t, metav1.ConditionFalse, "")
	if c := f.journal(t).Spec.Committed; c == nil || c.DeploymentUID != old || string(d.UID) == old {
		t.Fatalf("committed = %+v, want the old deployment's commit carried over", c)
	}

	judged := env.judgedCount(f)
	f.setLeaf(t, peerState(committedPeer), "ACTIVE")
	wantNotUnhealthy(t, f)
	if n := env.judgedCount(f); n != judged {
		t.Errorf("the judge took %d leaves after the rebind, want none: nothing watches the old commit", n-judged)
	}
	wantSets(t, f, 1)
}

// TestCommittedHealthRestart restarts the agent after a commit. A peer the
// journal records as Established is required before and after the restart. A
// peer first Established after the commit is required by neither.
func TestCommittedHealthRestart(t *testing.T) {
	env := newApplyEnv(t)
	stop := env.start(t)
	f := activationElement(t, env.stagingEnv, "committed-restart")
	epoch := commitWithPeers(t, env, f, committedPeer, laterPeer)
	if peers := f.journal(t).Spec.EstablishedPeers; len(peers) != 1 || peers[0].Address != committedPeer {
		t.Fatalf("established peers = %v, want %s only", peers, committedPeer)
	}

	// The later peer comes up after the commit and drops again.
	f.setLeaf(t, peerState(laterPeer), "ESTABLISHED")
	env.waitJudged(t, f, peerState(laterPeer), "ESTABLISHED")
	f.setLeaf(t, peerState(laterPeer), "ACTIVE")
	env.waitJudged(t, f, peerState(laterPeer), "ACTIVE")
	wantNotUnhealthy(t, f)
	// The journal's peer is required.
	f.setLeaf(t, peerState(committedPeer), "ACTIVE")
	env.waitHeldUnhealthy(t, f, "required peer "+committedPeer+" is not Established")
	f.setLeaf(t, peerState(committedPeer), "ESTABLISHED")
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	stop()

	// After the restart the later peer, still down, is not required.
	stop = env.start(t)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	wantNotUnhealthy(t, f)
	stop()

	// The journal's peer drops while no agent runs, and is required after the
	// next restart.
	f.setLeaf(t, peerState(committedPeer), "ACTIVE")
	env.start(t)
	env.waitHeldUnhealthy(t, f, "required peer "+committedPeer+" is not Established")
	d := f.deployment(t)
	if c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionReady); strings.Contains(c.Message, laterPeer) {
		t.Errorf("Ready message = %q, want only %s required", c.Message, committedPeer)
	}
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	wantSets(t, f, 1)
}

// TestCommittedHoldDownRestart restarts the agent halfway through a
// hold-down. The new agent neither loses the failure nor reports it early:
// it starts a full hold-down from the first verdict it judges.
func TestCommittedHoldDownRestart(t *testing.T) {
	env := newApplyEnv(t)
	stop := env.start(t)
	f := activationElement(t, env.stagingEnv, "committed-hold-down-restart")
	commitWithPeers(t, env, f, committedPeer)

	f.setLeaf(t, peerState(committedPeer), "ACTIVE")
	env.waitHoldDown(t, f)
	env.clock.Step(defaultHoldDown / 2)
	wantReadyFor(t, f, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	stop()

	env.start(t)
	env.waitHoldDown(t, f)
	env.waitJudging(t, f, "required peer "+committedPeer+" is not Established")
	// The first agent's hold-down would have ended here.
	env.clock.Step(defaultHoldDown / 2)
	wantNotUnhealthy(t, f)
	env.clock.Step(defaultHoldDown/2 - time.Second)
	wantNotUnhealthy(t, f)
	env.clock.Step(time.Second)
	waitUnhealthy(t, f, "required peer "+committedPeer+" is not Established")
	wantSets(t, f, 1)
}

// TestCommittedHoldDownSetting checks the applier's hold-down setting: zero
// is the default, a positive value is kept, and a negative one is refused.
func TestCommittedHoldDownSetting(t *testing.T) {
	for _, tc := range []struct {
		set, want time.Duration
		refused   bool
	}{
		{set: 0, want: defaultHoldDown},
		{set: 5 * time.Second, want: 5 * time.Second},
		{set: -time.Second, refused: true},
	} {
		c, err := newCommittedWatches(applyConfig{holdDown: tc.set})
		switch {
		case tc.refused && err == nil:
			t.Errorf("hold-down %s: no error, want it refused", tc.set)
		case !tc.refused && err != nil:
			t.Errorf("hold-down %s: %v", tc.set, err)
		case !tc.refused && c.holdDown != tc.want:
			t.Errorf("hold-down %s: got %s, want %s", tc.set, c.holdDown, tc.want)
		}
	}
	if defaultHoldDown != 30*time.Second {
		t.Errorf("default hold-down = %s, want the documented 30s", defaultHoldDown)
	}
}

func TestCommittedEpoch(t *testing.T) {
	const uid, other = "uid-a", "uid-b"
	journal := func(bound, committedUID string, epoch int64, stage cometv1alpha1.ActivationStage) *cometv1alpha1.ActivationJournal {
		return &cometv1alpha1.ActivationJournal{Spec: cometv1alpha1.ActivationJournalSpec{
			DeploymentUID: bound,
			Epochs:        []cometv1alpha1.JournalEpoch{{Epoch: epoch, Stage: stage}},
			Committed:     &cometv1alpha1.JournalCommit{DeploymentUID: committedUID, Epoch: epoch},
		}}
	}
	d := &cometv1alpha1.ConfigDeployment{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid)}, Spec: cometv1alpha1.ConfigDeploymentSpec{ActivationEpoch: 2}}
	for _, tc := range []struct {
		name    string
		journal *cometv1alpha1.ActivationJournal
		want    bool
	}{
		{"committed-active-epoch", journal(uid, uid, 2, cometv1alpha1.ActivationStageCommitted), true},
		{"no-journal", nil, false},
		{"bound-elsewhere", journal(other, uid, 2, cometv1alpha1.ActivationStageCommitted), false},
		{"carried-over-by-a-rebind", journal(uid, other, 2, cometv1alpha1.ActivationStageCommitted), false},
		{"earlier-epoch", journal(uid, uid, 1, cometv1alpha1.ActivationStageCommitted), false},
		{"entry-not-committed", journal(uid, uid, 2, cometv1alpha1.ActivationStageApplied), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := committedEpoch(d, tc.journal) != nil; got != tc.want {
				t.Errorf("committedEpoch = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestReadyChanged checks that only a change of Ready queues a deployment for
// its own status.
func TestReadyChanged(t *testing.T) {
	deployment := func(conditions ...metav1.Condition) *cometv1alpha1.ConfigDeployment {
		return &cometv1alpha1.ConfigDeployment{Status: cometv1alpha1.ConfigDeploymentStatus{Conditions: conditions}}
	}
	ready := func(status metav1.ConditionStatus, reason string) metav1.Condition {
		return metav1.Condition{Type: cometv1alpha1.DeploymentConditionReady, Status: status, Reason: reason, Message: reason, ObservedGeneration: 1}
	}
	staged := metav1.Condition{Type: cometv1alpha1.DeploymentConditionStaged, Status: metav1.ConditionTrue, Reason: "Staged"}
	healthy := ready(metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	for _, tc := range []struct {
		name          string
		before, after *cometv1alpha1.ConfigDeployment
		want          bool
	}{
		{"ready-changes", deployment(healthy), deployment(ready(metav1.ConditionFalse, cometv1alpha1.DeploymentReasonUnhealthy)), true},
		{"ready-appears", deployment(), deployment(healthy), true},
		{"other-condition-changes", deployment(healthy), deployment(healthy, staged), false},
		{"nothing-changes", deployment(healthy), deployment(healthy), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := readyChanged().Update(event.UpdateEvent{ObjectOld: tc.before, ObjectNew: tc.after}); got != tc.want {
				t.Errorf("readyChanged = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestHealthJudgeEntryDelete checks that a delete of a node above a watched
// leaf, as a target may report a removed neighbor or interface, leaves it
// missing, in the stabilization window's judge and the committed one.
func TestHealthJudgeEntryDelete(t *testing.T) {
	const bgp = "/network-instances/network-instance[name=default]/protocols/protocol[identifier=BGP][name=BGP]/bgp"
	neighbor := bgp + "/neighbors/neighbor[neighbor-address=" + committedPeer + "]"
	cases := []struct {
		name, path string
		unhealthy  bool
	}{
		{"the leaf", peerState(committedPeer), true},
		{"the neighbor entry", neighbor, true},
		{"the neighbor's state", neighbor + "/state", true},
		{"every neighbor", bgp + "/neighbors/neighbor", true},
		{"the bgp container", bgp, true},
		{"the interface entry", "/interfaces/interface[name=eth1]", true},
		{"another neighbor", bgp + "/neighbors/neighbor[neighbor-address=" + laterPeer + "]", false},
		{"another interface", "/interfaces/interface[name=eth2]", false},
		{"a leaf beside the watched one", neighbor + "/state/description", false},
		{"a node below the watched leaf", peerState(committedPeer) + "/x", false},
	}
	for _, fixed := range []bool{false, true} {
		for _, c := range cases {
			j := newHealthJudge(referenceHealth(t), []string{"eth1"}, []peer{{address: committedPeer}},
				[]cometv1alpha1.EstablishedPeer{{Address: committedPeer}})
			j.fixed = fixed
			j.observe(leafAt(t, peerState(committedPeer), "ESTABLISHED"))
			j.observe(leafAt(t, eth1OperState, "UP"))
			j.sync()
			if _, why := j.verdict(); why != "" {
				t.Fatalf("fixed=%v, %s: verdict %q before the delete, want healthy", fixed, c.name, why)
			}
			j.observe(leafAt(t, c.path, ""))
			if _, why := j.verdict(); (why != "") != c.unhealthy {
				t.Errorf("fixed=%v, delete of %s: verdict %q, want unhealthy %v", fixed, c.name, why, c.unhealthy)
			}
		}
	}
}

// TestCommittedJudgeFixed checks that a judge after the commit requires only
// the journal's peers, and the window's judge every peer it sees up.
func TestCommittedJudgeFixed(t *testing.T) {
	peers := []peer{{address: committedPeer}, {address: laterPeer}}
	table := referenceHealth(t)
	for _, fixed := range []bool{false, true} {
		j := newHealthJudge(table, nil, peers, []cometv1alpha1.EstablishedPeer{{Address: committedPeer}})
		j.fixed = fixed
		j.sync()
		j.observe(leafAt(t, peerState(committedPeer), "ESTABLISHED"))
		j.observe(leafAt(t, peerState(laterPeer), "ESTABLISHED"))
		j.observe(leafAt(t, peerState(laterPeer), "ACTIVE"))
		_, why := j.verdict()
		if want := !fixed; (why != "") != want {
			t.Errorf("fixed=%v: verdict %q, want unhealthy %v", fixed, why, want)
		}
	}
}
