// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// waitApplyFailedEvent waits until the agent has recorded a Warning
// ApplyFailed event on the deployment whose note holds text.
func waitApplyFailedEvent(t *testing.T, f *stagingFixture, text string) {
	t.Helper()
	until(t, "a Warning ApplyFailed event holding "+text, func() bool {
		var list eventsv1.EventList
		if err := f.env.Client.List(t.Context(), &list, client.InNamespace(f.key.Namespace)); err != nil {
			return false
		}
		for _, e := range list.Items {
			if e.Regarding.Name == f.key.Name && e.Reason == eventApplyFailed && e.Type == corev1.EventTypeWarning && strings.Contains(e.Note, text) {
				return true
			}
		}

		return false
	})
}

// seededPeer is Established on the element before the first Set, and
// removedPeer before a Set that removes it from the config.
const (
	seededPeer  = "192.0.2.1"
	removedPeer = "192.0.2.2"
)

// releaseHeld releases the revision under a new Release, waits until its Set
// has arrived and is held, runs during, then lets the element apply the Set.
// The agent has read the Established peers by then, since it reads them
// before the Set.
func releaseHeld(t *testing.T, f *stagingFixture, name, revision, rendered string, settings cometv1alpha1.ActivationSettings, during func()) int64 {
	t.Helper()
	sets := len(f.target.SetRequests())
	release := f.target.HoldNextSet()
	defer release()
	epoch := f.releaseWith(t, name, revision, rendered, settings)
	until(t, "the Set arrives", func() bool { return len(f.target.SetRequests()) == sets+1 })
	during()

	return epoch
}

// TestApplySeed applies epochs to elements whose peers are Established before
// the Set, on one fake clock.
func TestApplySeed(t *testing.T) {
	env := newApplyEnv(t)
	env.start(t)
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *applyEnv, *stagingFixture)
	}{
		{"set-breaks-a-seeded-peer", testSeedBroken},
		{"seeded-peer-resets-and-returns", testSeedReturns},
		{"seeded-peer-flaps-after-the-set", testSeedFlaps},
		{"revision-removes-a-peer", testSeedRemoved},
		{"health-never-syncs", testSeedNeverSyncs},
		{"health-subscription-ends", testSeedResubscribes},
		{"session-ends-before-the-set", testSeedSessionEnds},
		{"health-never-syncs-after-the-set", testHealthNeverSyncsAfterSet},
		{"health-syncs-late-after-the-set", testHealthSyncsLate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, env, activationElement(t, env.stagingEnv, "seed-"+tc.name))
		})
	}
}

// breakSeeded releases the revision with seededPeer Established before the
// Set and down from the Set on, as a Set that resets its session leaves it,
// and waits for the window.
func breakSeeded(t *testing.T, env *applyEnv, f *stagingFixture) int64 {
	t.Helper()
	revision, rendered := managedWith(t, f, 1500, seededPeer)
	f.target.ReportState(peerState(seededPeer), "ESTABLISHED")
	epoch := releaseHeld(t, f, f.key.Name, revision, rendered, healthSettings, func() {
		f.target.ReportState(peerState(seededPeer), "ACTIVE")
	})
	env.waitWindow(t, f, epoch)

	return epoch
}

// testSeedBroken breaks, with the first managed epoch's Set, a peer that was
// Established before it, and the peer never comes back. The window waits for
// it past its timer, and fails once the stabilization window and one apply
// timeout have passed since the Set.
func testSeedBroken(t *testing.T, env *applyEnv, f *stagingFixture) {
	epoch := breakSeeded(t, env, f)
	env.clock.Step(stabilization * time.Second)
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageApplied)

	env.clock.Step(time.Duration(healthSettings.ApplyTimeoutSeconds) * time.Second)
	f.waitHealthCheckFailed(t, epoch, fmt.Sprintf("required peer %s was Established before the Set of epoch %d and is not Established 1m30s after applying it", seededPeer, epoch))
	if c := f.journal(t).Spec.Committed; c != nil {
		t.Errorf("committed = %+v, want nothing committed", c)
	}
	if peers := f.journal(t).Spec.EstablishedPeers; len(peers) != 1 || peers[0] != (cometv1alpha1.EstablishedPeer{Address: seededPeer}) {
		t.Errorf("established peers = %v, want the seeded peer", peers)
	}
	wantSets(t, f, 1)
}

// testSeedReturns resets a seeded peer's session with the Set. It comes back
// in the window, and the epoch commits with the peer recorded.
func testSeedReturns(t *testing.T, env *applyEnv, f *stagingFixture) {
	epoch := breakSeeded(t, env, f)
	f.target.ReportState(peerState(seededPeer), "ESTABLISHED")
	env.waitJudged(t, f, peerState(seededPeer), "ESTABLISHED")
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	if peers := f.journal(t).Spec.EstablishedPeers; len(peers) != 1 || peers[0] != (cometv1alpha1.EstablishedPeer{Address: seededPeer}) {
		t.Errorf("established peers = %v, want the seeded peer", peers)
	}
	wantSets(t, f, 1)
}

// reportSeeded reports the seeded peer's state and waits until the window's
// judge has taken it, so the test steps the clock only after.
func reportSeeded(t *testing.T, env *applyEnv, f *stagingFixture, state string) {
	t.Helper()
	n := env.judgedCount(f)
	f.target.ReportState(peerState(seededPeer), state)
	env.waitJudgedMore(t, f, n)
}

// testSeedFlaps resets a seeded peer's session with the Set, and BGP resets
// it once more after it came back: it is down when the window's timer ends.
// The window does not fail on the drop, and ends healthy once the peer is
// Established again.
func testSeedFlaps(t *testing.T, env *applyEnv, f *stagingFixture) {
	epoch := breakSeeded(t, env, f)
	reportSeeded(t, env, f, "ESTABLISHED")
	reportSeeded(t, env, f, "ACTIVE")
	env.clock.Step(stabilization * time.Second)
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageApplied)

	f.target.ReportState(peerState(seededPeer), "ESTABLISHED")
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	if peers := f.journal(t).Spec.EstablishedPeers; len(peers) != 1 || peers[0] != (cometv1alpha1.EstablishedPeer{Address: seededPeer}) {
		t.Errorf("established peers = %v, want the seeded peer", peers)
	}
	wantSets(t, f, 1)
}

// newOSVersion is the OS version an element comes back on after a reload.
const newOSVersion = "2.0.0"

// testSeedSessionEnds drops the session while the agent reads the peers before
// the Set, and the element comes back on another OS version. The epoch was
// checked and rendered on the session that ended, so it fails without its Set.
func testSeedSessionEnds(t *testing.T, env *applyEnv, f *stagingFixture) {
	revision, rendered := managedWith(t, f, 1500, seededPeer)
	f.target.ReportState(peerState(seededPeer), "ESTABLISHED")
	subscriptions := f.target.Subscriptions()
	f.target.StallSubscriptions()
	defer f.target.ReleaseSubscriptions()
	epoch := f.releaseWith(t, f.key.Name, revision, rendered, healthSettings)
	until(t, "the agent subscribes to the health table", func() bool { return f.target.Subscriptions() > subscriptions })
	f.target.ReportState("/system/state/software-version", newOSVersion)
	f.target.DropConnections()

	entry := f.waitStage(t, epoch, cometv1alpha1.ActivationStageApplyFailed)
	for _, want := range []string{
		"the session to element " + f.key.Name + " that epoch " + fmt.Sprint(epoch) + " was checked on ended before its Set",
		"so the agent sent nothing to the element",
	} {
		if !strings.Contains(entry.Detail, want) {
			t.Errorf("detail = %q, want %q", entry.Detail, want)
		}
	}
	waitApplyFailedEvent(t, f, "was checked on ended before its Set")
	until(t, "the element is back on "+newOSVersion, func() bool {
		o := f.element(t).Status.Observed

		return o != nil && o.OSVersion == newOSVersion
	})
	f.target.ReleaseSubscriptions()
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageApplyFailed)
	wantSets(t, f, 0)
}

// testSeedRemoved commits an epoch with two peers Established, then one whose
// revision removes the second. That peer was Established before the Set and is
// in the journal, but the revision has no session to it: it is not required,
// and leaves the journal.
func testSeedRemoved(t *testing.T, env *applyEnv, f *stagingFixture) {
	settings := healthSettings
	settings.RequiredPeers = []string{seededPeer, removedPeer}
	revision, rendered := managedWith(t, f, 1500, seededPeer, removedPeer)
	f.target.ReportState(peerState(seededPeer), "ESTABLISHED")
	f.target.ReportState(peerState(removedPeer), "ESTABLISHED")
	first := f.releaseWith(t, f.key.Name+"-1", revision, rendered, settings)
	env.waitWindow(t, f, first)
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, first, cometv1alpha1.ActivationStageCommitted)
	if peers := f.journal(t).Spec.EstablishedPeers; len(peers) != 2 {
		t.Fatalf("established peers = %v, want both", peers)
	}

	next := f.applyRevision(t, 9000, bgpIntent(seededPeer)...)
	rendered = f.stage(t, next)
	second := releaseHeld(t, f, f.key.Name+"-2", next, rendered, settings, func() {
		// The Set removes the neighbor, and its state with it.
		f.target.ReportState(peerState(removedPeer), "")
	})
	env.waitWindow(t, f, second)
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, second, cometv1alpha1.ActivationStageCommitted)
	if peers := f.journal(t).Spec.EstablishedPeers; len(peers) != 1 || peers[0] != (cometv1alpha1.EstablishedPeer{Address: seededPeer}) {
		t.Errorf("established peers = %v, want only %s", peers, seededPeer)
	}
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	wantNotUnhealthy(t, f)
	wantSets(t, f, 2)
}

// testSeedNeverSyncs stalls the health subscription the agent opens before the
// Set. Once the apply timeout has passed, the epoch fails without its Set.
func testSeedNeverSyncs(t *testing.T, env *applyEnv, f *stagingFixture) {
	revision, rendered := managedWith(t, f, 1500, seededPeer)
	f.target.StallSubscriptions()
	defer f.target.ReleaseSubscriptions()
	epoch := f.releaseWith(t, f.key.Name, revision, rendered, healthSettings)

	var entry *cometv1alpha1.JournalEpoch
	until(t, "the epoch fails before its Set", func() bool {
		env.clock.Step(time.Duration(healthSettings.ApplyTimeoutSeconds) * time.Second)
		entry = journalEpoch(f.journal(t), epoch)

		return entry != nil && entry.Stage == cometv1alpha1.ActivationStageApplyFailed
	})
	// The detail and the condition both say what failed, and that nothing
	// reached the element.
	wants := []string{
		"the health subscription to element " + f.key.Name + " did not sync within the apply timeout of 30s",
		"so the agent sent nothing to the element",
	}
	d := f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonFailedEpoch)
	message := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionProgrammed).Message
	for _, want := range wants {
		if !strings.Contains(entry.Detail, want) {
			t.Errorf("detail = %q, want %q", entry.Detail, want)
		}
		if !strings.Contains(message, want) {
			t.Errorf("Programmed message = %q, want %q", message, want)
		}
	}
	waitApplyFailedEvent(t, f, wants[0])
	f.target.ReleaseSubscriptions()
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageApplyFailed)
	wantSets(t, f, 0)
}

// testSeedResubscribes ends the health subscription the agent opens before
// the Set on a live session, before it syncs. The agent subscribes again once
// its backoff on the fake clock has passed, reads the peer from the new
// subscription and waits for it: the Set breaks it for good, and the epoch
// fails.
func testSeedResubscribes(t *testing.T, env *applyEnv, f *stagingFixture) {
	revision, rendered := managedWith(t, f, 1500, seededPeer)
	f.target.ReportState(peerState(seededPeer), "ESTABLISHED")
	settings := healthSettings
	// The test steps the clock until the Set arrives, which must not end
	// the apply timeout: the most the schema allows leaves 900 steps.
	settings.ApplyTimeoutSeconds = 900
	subscriptions := f.target.Subscriptions()
	f.target.StallSubscriptions()
	release := f.target.HoldNextSet()
	defer release()
	epoch := f.releaseWith(t, f.key.Name, revision, rendered, settings)
	until(t, "the agent subscribes to the health table", func() bool { return f.target.Subscriptions() > subscriptions })
	f.target.EndSubscriptions()
	f.target.ReleaseSubscriptions()
	until(t, "the Set arrives after a new subscription", func() bool {
		env.clock.Step(resubscribeMin)

		return len(f.target.SetRequests()) == 1
	})

	f.target.ReportState(peerState(seededPeer), "ACTIVE")
	release()
	env.waitWindow(t, f, epoch)
	env.clock.Step(stabilization * time.Second)
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageApplied)
	env.clock.Step(time.Duration(settings.ApplyTimeoutSeconds) * time.Second)
	f.waitHealthCheckFailed(t, epoch, fmt.Sprintf("required peer %s was Established before the Set of epoch %d", seededPeer, epoch))
	wantSets(t, f, 1)
}

// stallHealthAfterSet releases the revision, without commit-confirmed, and
// stalls the health subscription of its window, but not the one the agent
// reads the peers on before the Set. It returns once the window has opened.
func stallHealthAfterSet(t *testing.T, env *applyEnv, f *stagingFixture) int64 {
	t.Helper()
	revision, rendered := managedWith(t, f, 1500, seededPeer)
	opened := make(chan struct{})
	epoch := releaseHeld(t, f, f.key.Name, revision, rendered, healthSettings, func() {
		f.target.StallSubscriptionsAt(peerState(seededPeer))
		env.once(env.onOpened, f, func() { close(opened) })
	})
	select {
	case <-opened:
	case <-time.After(waitTimeout):
		t.Fatal("no window opened after the Set")
	}
	// The owned config's subscription syncs, and the window compares it.
	env.waitCompared(t, f, 1)

	return epoch
}

// testHealthNeverSyncsAfterSet stalls the window's health subscription for
// good. Once the stabilization window and two apply timeouts have passed
// since the Set, the window fails, so the epoch does not stay Applied.
func testHealthNeverSyncsAfterSet(t *testing.T, env *applyEnv, f *stagingFixture) {
	defer f.target.ReleaseSubscriptions()
	epoch := stallHealthAfterSet(t, env, f)
	env.clock.Step((stabilization + 2*time.Duration(healthSettings.ApplyTimeoutSeconds) - 1) * time.Second)
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageApplied)
	env.clock.Step(time.Second)
	f.waitHealthCheckFailed(t, epoch, fmt.Sprintf("the health subscription to element %s did not sync within 2m0s after the Set of epoch %d", f.key.Name, epoch))
	wantSets(t, f, 1)
}

// testHealthSyncsLate releases the window's health subscription just before
// its bound. The window then runs, and the epoch commits.
func testHealthSyncsLate(t *testing.T, env *applyEnv, f *stagingFixture) {
	epoch := stallHealthAfterSet(t, env, f)
	env.clock.Step((stabilization + 2*time.Duration(healthSettings.ApplyTimeoutSeconds) - 1) * time.Second)
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageApplied)
	f.target.ReleaseSubscriptions()
	env.waitWindow(t, f, epoch)
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	wantSets(t, f, 1)
}

// TestApplySeedRestart commits an epoch whose peer was Established before the
// Set, then drops the peer. It is required after the commit, before and after
// an agent restart.
func TestApplySeedRestart(t *testing.T) {
	env := newApplyEnv(t)
	stop := env.start(t)
	f := activationElement(t, env.stagingEnv, "seed-restart")
	revision, rendered := managedWith(t, f, 1500, seededPeer)
	f.target.ReportState(peerState(seededPeer), "ESTABLISHED")
	epoch := f.releaseWith(t, f.key.Name, revision, rendered, healthSettings)
	env.waitWindow(t, f, epoch)
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	if peers := f.journal(t).Spec.EstablishedPeers; len(peers) != 1 || peers[0] != (cometv1alpha1.EstablishedPeer{Address: seededPeer}) {
		t.Fatalf("established peers = %v, want the seeded peer", peers)
	}

	f.target.ReportState(peerState(seededPeer), "ACTIVE")
	env.waitHeldUnhealthy(t, f, "required peer "+seededPeer+" is not Established")
	f.target.ReportState(peerState(seededPeer), "ESTABLISHED")
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	stop()

	// The peer drops while no agent runs.
	f.target.ReportState(peerState(seededPeer), "ACTIVE")
	env.start(t)
	env.waitHeldUnhealthy(t, f, "required peer "+seededPeer+" is not Established")
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	wantSets(t, f, 1)
}

// TestApplySeedRecovery fails epochs before their Set, with recovery on.
// Each is journaled notSent, so recovery records Recovered at once, and sends
// the element nothing: not the target, nor, with commit-confirmed, a cancel.
// Without an eligible target it still records Recovered, rather than Degraded
// NoEligibleRecovery. The epoch with
// too many peers fails on the same path, but needs more required peers than
// the schema allows, so TestTooManyPeers covers its reason instead.
func TestApplySeedRecovery(t *testing.T) {
	t.Run("without-commit-confirmed", func(t *testing.T) {
		env := newRecoverEnv(t, false)
		env.start(t)
		for _, tc := range []struct {
			name string
			fail func(*testing.T, *applyEnv, *stagingFixture, func() int64) int64
			why  string
		}{
			{"health-never-syncs", unsyncedBeforeSet, "did not sync within the apply timeout of 30s"},
			{"session-ends", sessionEndsBeforeSet, "was checked on ended before its Set"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := recoverElement(t, env, "unsent-"+tc.name)
				epoch := failUnsent(t, env, f, tc.fail)
				entry := f.waitStage(t, epoch, cometv1alpha1.ActivationStageRecovered)
				if !entry.NotSent {
					t.Errorf("epoch %d = %+v, want it journaled as not sent", epoch, entry)
				}
				for _, want := range []string{tc.why, "so the agent sent nothing to the element"} {
					if !strings.Contains(entry.Detail, want) {
						t.Errorf("detail = %q, want %q", entry.Detail, want)
					}
				}
				f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonRecovered)
				// Only epoch 1's Set: neither epoch 2 nor the target.
				wantSets(t, f, 1)
			})
		}
	})
	t.Run("commit-confirmed", func(t *testing.T) {
		env := newRecoverEnv(t, true)
		env.start(t)
		f := recoverElement(t, env, "unsent-commit-confirmed")
		epoch := failUnsent(t, env, f, sessionEndsBeforeSet)
		if entry := f.waitStage(t, epoch, cometv1alpha1.ActivationStageRecovered); !entry.NotSent {
			t.Errorf("epoch %d = %+v, want it journaled as not sent", epoch, entry)
		}
		// The epoch sent no commit, so recovery cancels none: the read finds
		// the element on the target, and nothing follows epoch 1.
		wantSets(t, f, 1)
	})
	t.Run("no-eligible-target", func(t *testing.T) {
		env := newRecoverEnv(t, false)
		env.start(t)
		f := recoverElement(t, env, "unsent-no-target")
		epoch := failUnsentWith(t, env, f, sessionEndsBeforeSet, nil)
		entry := f.waitStage(t, epoch, cometv1alpha1.ActivationStageRecovered)
		if !entry.NotSent {
			t.Errorf("epoch %d = %+v, want it journaled as not sent", epoch, entry)
		}
		for _, want := range []string{"so the agent sent nothing to the element", "Recovery sent element unsent-no-target nothing for it"} {
			if !strings.Contains(entry.Detail, want) {
				t.Errorf("detail = %q, want %q", entry.Detail, want)
			}
		}
		d := f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonRecovered)
		if i := slices.IndexFunc(d.Status.Epochs, func(e cometv1alpha1.EpochStatus) bool { return e.Epoch == epoch }); i < 0 || !d.Status.Epochs[i].NotSent {
			t.Errorf("status.epochs = %+v, want epoch %d reported as not sent", d.Status.Epochs, epoch)
		}
		f.wantNotDegraded(t)
		// Only epoch 1's Set: neither epoch 2 nor anything from recovery.
		wantSets(t, f, 1)
	})
	t.Run("eligible-target-differs", func(t *testing.T) {
		// The element leaves its committed revision, which is also the
		// eligible recovery target, while the never-sent epoch waits for
		// recovery. Recovery leaves the element as it is, and once the epoch
		// is no longer pending the comparison with the committed revision
		// reports the drift.
		env := newRecoverEnv(t, false)
		env.start(t)
		f := recoverElement(t, env, "unsent-drifted")
		release := env.holdRecovery(f)
		defer release()
		epoch := failUnsent(t, env, f, sessionEndsBeforeSet)
		// A change out of band, then a new session, which the agent compares.
		f.changeOutOfBand(t, mtuPath, "9000")
		f.target.DropConnections()

		release()
		if entry := f.waitStage(t, epoch, cometv1alpha1.ActivationStageRecovered); !entry.NotSent {
			t.Errorf("epoch %d = %+v, want it journaled as not sent", epoch, entry)
		}
		f.waitDegraded(t, cometv1alpha1.DeploymentReasonCommittedMismatch)
		// Only epoch 1's Set: recovery did not send the target.
		wantSets(t, f, 1)
		if !strings.Contains(string(f.target.TreeJSON()), `"mtu":9000`) {
			t.Error("recovery changed the element, want it left as it is")
		}
		stays(t, "the deployment stays Degraded CommittedMismatch", func() bool {
			c := meta.FindStatusCondition(f.deployment(t).Status.Conditions, cometv1alpha1.DeploymentConditionDegraded)

			return c != nil && c.Status == metav1.ConditionTrue && c.Reason == cometv1alpha1.DeploymentReasonCommittedMismatch
		})
	})
}

// failUnsent commits epoch 1 as the recovery target, then promotes a revision
// that adds seededPeer at epoch 2, whose Set fail stops before it goes out.
// fail promotes with the function it is given, and returns the epoch.
func failUnsent(t *testing.T, env *applyEnv, f *stagingFixture, fail func(*testing.T, *applyEnv, *stagingFixture, func() int64) int64) int64 {
	t.Helper()

	return failUnsentWith(t, env, f, fail, func(revA string) *cometv1alpha1.Recovery { return recoveryTo(revA) })
}

// failUnsentWith is failUnsent with the recovery that recovery returns for
// epoch 1's revision, or none if recovery is nil.
func failUnsentWith(t *testing.T, env *applyEnv, f *stagingFixture, fail func(*testing.T, *applyEnv, *stagingFixture, func() int64) int64,
	recovery func(string) *cometv1alpha1.Recovery) int64 {
	t.Helper()
	revA, _ := commitFirst(t, env, f)
	var r *cometv1alpha1.Recovery
	if recovery != nil {
		r = recovery(revA)
	}
	revB := f.applyRevision(t, 1500, bgpIntent(seededPeer)...)
	// No state is reported for the peer: on a neighbor the recovery target
	// does not configure, the fake's overlay would read as config.
	rendered := f.stage(t, revB)

	return fail(t, env, f, func() int64 {
		epoch := f.deployment(t).Spec.ActivationEpoch + 1
		release := f.release(t, fmt.Sprintf("%s-%d", f.key.Name, epoch), f.releaseTarget(t, revB))
		f.promoteWith(t, revB, rendered, identity(release), healthSettings, r)

		return epoch
	})
}

// unsyncedBeforeSet stalls the health subscription the agent opens before
// the Set, and steps the clock until the epoch fails.
func unsyncedBeforeSet(t *testing.T, env *applyEnv, f *stagingFixture, promote func() int64) int64 {
	t.Helper()
	f.target.StallSubscriptions()
	t.Cleanup(f.target.ReleaseSubscriptions)
	epoch := promote()
	until(t, "the epoch fails before its Set", func() bool {
		env.clock.Step(time.Duration(healthSettings.ApplyTimeoutSeconds) * time.Second)
		entry := journalEpoch(f.journal(t), epoch)

		return entry != nil && entry.Stage != cometv1alpha1.ActivationStageAccepted
	})
	f.target.ReleaseSubscriptions()

	return epoch
}

// sessionEndsBeforeSet drops the session while the agent reads the peers
// before the Set.
func sessionEndsBeforeSet(t *testing.T, _ *applyEnv, f *stagingFixture, promote func() int64) int64 {
	t.Helper()
	subscriptions := f.target.Subscriptions()
	f.target.StallSubscriptions()
	t.Cleanup(f.target.ReleaseSubscriptions)
	epoch := promote()
	until(t, "the agent subscribes to the health table", func() bool { return f.target.Subscriptions() > subscriptions })
	f.target.DropConnections()
	until(t, "the epoch fails before its Set", func() bool {
		entry := journalEpoch(f.journal(t), epoch)

		return entry != nil && entry.Stage != cometv1alpha1.ActivationStageAccepted
	})
	f.target.ReleaseSubscriptions()

	return epoch
}

// TestTooManyPeersReported records an epoch with too many peers before its
// Set as ApplyFailed, the way run does, and wants the Warning event and the
// count every ApplyFailed gets. An envtest cannot reach the cap: activation
// requires 128 peers at most.
func TestTooManyPeersReported(t *testing.T) {
	r := newEpochRig(t)
	r.accept(t, r.deployment(t, 1, "release-1"))
	why := tooManyPeers(maxEstablishedPeers+1, "leaf1", 1)
	r.write(t, func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
		return notSentJournal(j, 1, notSent(why, 1), now)
	})
	wantEvents(t, r.events(),
		"Normal EpochAccepted authorization release-1, epoch 1: ",
		"Warning ApplyFailed authorization release-1, epoch 1: "+why+", so the agent sent nothing to the element",
	)
	if got := r.count(stepApply, outcomeApplyFailed); got != 1 {
		t.Errorf("apply step counted %v ApplyFailed, want 1", got)
	}
}

// TestNotSentRecoveredReported recovers an epoch that was never sent, the way
// recovery does, and wants the event to say that the agent sent nothing,
// rather than that a read found the element on a recovery target.
func TestNotSentRecoveredReported(t *testing.T) {
	r := newEpochRig(t)
	r.accept(t, r.deployment(t, 1, "release-1"))
	why := notSent("the session to element leaf1 that epoch 1 was checked on ended before its Set", 1)
	r.write(t, func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
		return notSentJournal(j, 1, why, now)
	})
	r.write(t, func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
		return settled(j, 1, cometv1alpha1.ActivationStageRecovered, "", now)
	})
	wantEvents(t, r.events(),
		"Normal EpochAccepted authorization release-1, epoch 1: ",
		"Warning ApplyFailed authorization release-1, epoch 1: "+why,
		"Normal EpochRecovered authorization release-1, epoch 1: the agent never sent ConfigRevision",
	)
	if got := r.count(stepRecover, outcomeRecovered); got != 1 {
		t.Errorf("recover step counted %v Recovered, want 1", got)
	}
}
