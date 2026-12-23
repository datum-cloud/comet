// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"fmt"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	testingclock "k8s.io/utils/clock/testing"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// clearDriftAt reports that the element matches its committed revision again
// since this time.
func (f *fixture) clearDriftAt(t *testing.T, element string, at time.Time) {
	t.Helper()
	f.report(t, element, func(d *cometv1alpha1.ConfigDeployment) {
		meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{
			Type: cometv1alpha1.DeploymentConditionDrifted, Status: metav1.ConditionFalse, Reason: "MatchesCommitted", ObservedGeneration: d.Generation,
			LastTransitionTime: metav1.NewTime(at),
		})
		d.Status.Drift = nil
	})
}

// heartbeat has element-1's agent report at this time. The controller's own
// timer runs on the real clock, so after a step of the fake one this report
// is what runs the authorization again.
func (f *fixture) heartbeat(t *testing.T, at time.Time) {
	t.Helper()
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { d.Status.HeartbeatTime = &metav1.Time{Time: at} })
}

// waitRecord waits until the controller's record of the deployment's drift
// restores has this count and epoch, and returns it.
func (f *fixture) waitRecord(t *testing.T, element string, count int32, epoch int64) *cometv1alpha1.DriftRestoreRecord {
	t.Helper()
	d := f.waitDeploymentOf(t, element, fmt.Sprintf("%d restores in a row, the last at epoch %d", count, epoch), func(d *cometv1alpha1.ConfigDeployment) bool {
		record := d.Status.DriftRestore

		return record != nil && record.Count == count && record.Epoch == epoch
	})

	return d.Status.DriftRestore
}

// TestDriftRestoreBackoff runs a standing DriftRestore against a fake agent on
// a fake clock, at a deployment that drifts again after each restore:
// docs/design.md#drift.
func TestDriftRestoreBackoff(t *testing.T) {
	clk := testingclock.NewFakeClock(time.Now().Truncate(time.Second))
	env := startControllerOn(t, clk)
	f := newFixture(t, env)
	f.platform(t, "router-os-1")
	f.declare(t, "router-os-1", testDeclaration("BGPNetwork.spec", "VLAN.spec"))
	f.policy(t)

	// The agent's records only need their order: each commit and each drift
	// is a minute after the one before.
	times := newRestoreTimes()
	at := times.drifted
	next := func() time.Time {
		at = at.Add(time.Minute)

		return at
	}
	// Each element is a failure domain of its own, at one site.
	committed := f.committedMembers(t, times, own("element-1"), own("element-2"))
	a := f.standing(t, 1, byNames("element-1", "element-2"))
	f.restoreUnder(t, a.Name)

	// returns has the restore commit, the agent find the element as
	// committed, and the other writer put its change back.
	returns := func() {
		f.commitRestore(t, "element-1", next())
		f.waitDeploymentOf(t, "element-1", "the candidate back on the element's intent", func(d *cometv1alpha1.ConfigDeployment) bool {
			return candidateName(d) != committed["element-1"]
		})
		f.clearDriftAt(t, "element-1", clk.Now())
		f.drift(t, "element-1", next())
	}
	wantRecordedNow := func(record *cometv1alpha1.DriftRestoreRecord) {
		t.Helper()
		if !record.LastPromotedAt.Time.Equal(clk.Now()) {
			t.Errorf("lastPromotedAt = %s, want the controller's time %s", record.LastPromotedAt.UTC(), clk.Now().UTC())
		}
	}

	// The first restore runs at once.
	f.drift(t, "element-1", at)
	epoch := int64(2)
	f.waitRestore(t, a, "element-1", committed["element-1"], epoch)
	wantRecordedNow(f.waitRecord(t, "element-1", 1, epoch))

	// Each further restore waits longer after the one before, up to an hour.
	for i, delay := range []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, time.Hour} {
		returns()
		// The restore is staged, and a second short of its delay it has not
		// started.
		f.waitRestoreCandidate(t, "element-1", committed["element-1"])
		clk.Step(delay - time.Second)
		f.heartbeat(t, clk.Now())
		f.staysAt(t, epoch, "element-1")
		if d := f.deploymentOf(t, "element-1"); !drifted(d) || d.Status.Drift == nil || !d.Status.Drift.DetectedAt.Time.Equal(at) {
			t.Errorf("wait %d: Drifted = %t with report %+v, want the drift still reported since %s", i+1, drifted(d), d.Status.Drift, at.UTC())
		}
		if i == 0 {
			until := clk.Now().Add(time.Second).UTC().Format(time.RFC3339)
			f.waitRestoreEvents(t, "element-1", map[string]int{eventRestoreStarted: 1, eventRestoreCommitted: 1, eventRestoreDelayed: 1}, map[string][]string{
				eventRestoreDelayed: {"DriftRestore restore ", "waits until " + until, "restore number 2 in a row", "epoch 2", "5m0s", "still reported"},
			})
			// Another failure domain is restored meanwhile, and at once.
			f.drift(t, "element-2", times.drifted)
			f.waitRestore(t, a, "element-2", committed["element-2"], 2)
			f.commitRestore(t, "element-2", times.restored)
			f.clearDriftAt(t, "element-2", clk.Now())
			wantRecordedNow(f.waitRecord(t, "element-2", 1, 2))
			f.staysAt(t, epoch, "element-1")
		}

		clk.Step(time.Second)
		f.heartbeat(t, clk.Now())
		epoch++
		f.waitRestore(t, a, "element-1", committed["element-1"], epoch)
		wantRecordedNow(f.waitRecord(t, "element-1", int32(i+2), epoch))
	}

	// A release that commits at the deployment resets the count. The clock
	// has not moved since the seventh restore, which the next one would
	// follow an hour later, and it runs at once.
	f.commitRestore(t, "element-1", next())
	f.clearDriftAt(t, "element-1", clk.Now())
	current := f.waitDeploymentOf(t, "element-1", "a newer candidate", func(d *cometv1alpha1.ConfigDeployment) bool {
		return candidateName(d) != committed["element-1"]
	})
	f.stageOn(t, "element-1", candidateName(current), cometv1alpha1.ChangeClassNonDisruptive)
	release := f.authorize(t, f.releaseOf(t, "release-1", 2, "element-1"))
	released := activeRevision(f.waitEpoch(t, "element-1", epoch+1))
	f.report(t, "element-1", applied)
	f.waitRelease(t, release, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.journalAt(t, "element-1", next())
	f.waitRecord(t, "element-1", 0, epoch)
	epoch += 2
	f.drift(t, "element-1", next())
	f.waitRestore(t, a, "element-1", released, epoch)
	wantRecordedNow(f.waitRecord(t, "element-1", 1, epoch))

	// So does a reset window without drift, and not a second less. The next
	// restore is then the first in a row again.
	f.commitRestore(t, "element-1", next())
	f.clearDriftAt(t, "element-1", clk.Now())
	clk.Step(restoreResetWindow - time.Second)
	f.heartbeat(t, clk.Now())
	consistently(t, func() error {
		if record := f.deploymentOf(t, "element-1").Status.DriftRestore; record == nil || record.Count != 1 {
			return fmt.Errorf("record = %+v, want the count left at 1", record)
		}

		return nil
	})
	clk.Step(time.Second)
	f.heartbeat(t, clk.Now())
	f.waitRecord(t, "element-1", 0, epoch)
	f.drift(t, "element-1", next())
	f.waitRestore(t, a, "element-1", released, epoch+1)
	wantRecordedNow(f.waitRecord(t, "element-1", 1, epoch+1))
}
