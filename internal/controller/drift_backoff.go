// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// This file spaces out the drift restores of one deployment, as
// docs/design.md#drift says. Another writer that puts its change back after
// each restore would otherwise be restored after every commit, and each
// restore is a change on the element.
//
// The controller counts the restores it promoted in a row in the deployment's
// status.driftRestore, the one status field it writes there. The delays and
// the reset window are fixed here and in the design, and no policy sets them.

// +kubebuilder:rbac:groups=comet.datumapis.com,resources=configdeployments/status,verbs=patch

const (
	// restoreFirstDelay is the wait after the first restore in a row. Each
	// further restore doubles it, up to restoreMaxDelay.
	restoreFirstDelay = 5 * time.Minute
	restoreMaxDelay   = time.Hour

	// restoreResetWindow is how long a deployment must stay free of drift
	// for its count to return to 0.
	restoreResetWindow = 24 * time.Hour

	eventRestoreDelayed = "RestoreDelayed"
)

// restoreDelay returns how long after the last of count restores in a row the
// next one may start: nothing before the first restore, then 5, 10, 20 and 40
// minutes, and an hour once five are counted.
func restoreDelay(count int32) time.Duration {
	if count <= 0 {
		return 0
	}
	delay := restoreFirstDelay
	for i := int32(1); i < count && delay < restoreMaxDelay; i++ {
		delay *= 2
	}

	return min(delay, restoreMaxDelay)
}

// restoreWait returns how long the next restore of the deployment still
// waits, or 0.
func restoreWait(d *cometv1alpha1.ConfigDeployment, now time.Time) time.Duration {
	record := d.Status.DriftRestore
	if record == nil {
		return 0
	}

	return max(0, record.LastPromotedAt.Add(restoreDelay(record.Count)).Sub(now))
}

// countRestore returns the deployment's record of drift restores as it should
// be now, and how long until the reset window ends if one runs. restored says
// that a DriftRestore promoted the deployment's active epoch.
//
// A restore counts once, when the controller first sees its epoch. The count
// returns to 0 when an epoch after the last restore has committed, which only
// a release promotes, or when the deployment has been free of drift for the
// reset window. The record keeps its epoch then, so that the restore it names
// is not counted again.
func countRestore(d *cometv1alpha1.ConfigDeployment, restored bool, now time.Time) (*cometv1alpha1.DriftRestoreRecord, time.Duration) {
	record := d.Status.DriftRestore
	if epoch := d.Spec.ActivationEpoch; restored && epoch > 0 && (record == nil || epoch > record.Epoch) {
		next := &cometv1alpha1.DriftRestoreRecord{Count: 1, Epoch: epoch, LastPromotedAt: metav1.NewTime(now.Truncate(time.Second))}
		// A release that committed between the last restore counted and this
		// one has reset the count, also if the controller did not see it then.
		if c := committed(d); record != nil && (c == nil || c.epoch <= record.Epoch || c.epoch >= epoch) {
			// More restores than reach the ceiling all wait the same.
			next.Count = min(record.Count, 1<<20) + 1
		}

		return next, 0
	}
	if record == nil || record.Count == 0 {
		return record, 0
	}
	reset := *record
	reset.Count = 0
	if c := committed(d); c != nil && c.epoch > record.Epoch {
		return &reset, 0
	}
	// Without the condition the deployment is off Managed, and no restore
	// runs until a release commits there, which resets the count itself.
	if drift := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionDrifted); drift != nil && drift.Status == metav1.ConditionFalse {
		left := drift.LastTransitionTime.Add(restoreResetWindow).Sub(now)
		if left <= 0 {
			return &reset, 0
		}

		return record, left
	}

	return record, 0
}

// countRestores brings every deployment's status.driftRestore up to date, and
// returns how long until the first reset window ends, or 0. A deployment it
// writes is left as the API server returned it, so the run goes on with it.
// One that changed since it was read is left as it was read: nothing is
// promoted there from a stale read, and its change runs the authorization
// again.
func (r *releaseReconciler) countRestores(ctx context.Context, authorizations []cometv1alpha1.ReleaseAuthorization,
	deployments map[string]*cometv1alpha1.ConfigDeployment) (time.Duration, error) {
	var wait time.Duration
	now := r.clock.Now()
	for _, d := range deployments {
		restored := slices.ContainsFunc(authorizations, func(a cometv1alpha1.ReleaseAuthorization) bool { return restores(&a) && promotedUnder(d, &a) })
		record, left := countRestore(d, restored, now)
		wait = sooner(wait, left)
		if equality.Semantic.DeepEqual(record, d.Status.DriftRestore) {
			continue
		}
		before := d.DeepCopy()
		d.Status.DriftRestore = record
		err := patchStatus(ctx, r.client, before, d)
		if apierrors.IsConflict(err) {
			d.Status.DriftRestore = before.Status.DriftRestore

			continue
		}
		if err != nil {
			return 0, err
		}
	}

	return wait, nil
}

// reportRestoreDelayed emits one Warning event for a restore that waits for
// its delay, once per wait while the controller runs.
func (r *releaseReconciler) reportRestoreDelayed(a *cometv1alpha1.ReleaseAuthorization, d *cometv1alpha1.ConfigDeployment, now time.Time) {
	record := d.Status.DriftRestore
	if r.restoreDelays == nil {
		r.restoreDelays = map[types.UID]int64{}
	}
	if r.restoreDelays[d.UID] == record.Epoch {
		return
	}
	r.restoreDelays[d.UID] = record.Epoch
	if r.events == nil {
		return
	}
	until := now.Add(restoreWait(d, now)).UTC().Format(time.RFC3339)
	r.events.Eventf(d, a, corev1.EventTypeWarning, eventRestoreDelayed, "RestoreDrift", "%s",
		capNote(fmt.Sprintf("%s: the restore of deployment %s waits until %s, and its drift is still reported. "+
			"It is restore number %d in a row there: the last was epoch %d, and this one starts no sooner than %s after it. "+
			"The count returns to 0 when a release commits at the deployment, or after %s without drift",
			describeRelease(a), d.Name, until, record.Count+1, record.Epoch, restoreDelay(record.Count), restoreResetWindow)))
}
