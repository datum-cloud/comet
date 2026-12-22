// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/internal/render"
)

// Drift is a change on an owned path that the agent did not make, as
// [Drift](docs/design.md#drift) says. The agent compares the element with its
// committed revision when the subscription to the owned config reports a
// change, and when an epoch ends. It reads nothing on a timer.

// Event reasons of drift. Each regards the deployment, and its note holds
// paths and never a value.
const (
	eventDrifted      = "Drifted"
	eventDriftCleared = "DriftCleared"
)

// maxDriftPaths and maxDriftPath are the schema's bounds on status.drift.
const (
	maxDriftPaths = 512
	maxDriftPath  = 1024
)

// driftState is the last drift comparison of an element with its committed
// revision.
type driftState struct {
	uid types.UID
	// session is the session the comparison ran on.
	session *gnmi.Session
	// watch is the subscription whose changes the comparison follows.
	watch *configWatch
	// seen is the count of changes of the owned config that the comparison
	// covers.
	seen uint64
	// latest is the journal's newest epoch at the comparison, or 0. A newer
	// one that has ended is compared once more.
	latest int64
	// committed is the epoch of the commit compared with.
	committed int64
	// known is whether the comparison decided. While it is not, the Drifted
	// condition and status.drift stay as they are.
	known bool
	// found is the drift, or nil when the element matches.
	found *driftFinding
}

// driftFinding is how an element differs from its committed revision.
type driftFinding struct {
	revision string
	// report is status.drift but for detectedAt.
	report cometv1alpha1.DriftReport
}

// driftSource gives the reconciler's queue to the changes of owned config.
func (r *activationReconciler) driftSource() source.Source {
	return source.Func(func(_ context.Context, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.driftQueue = queue

		return nil
	})
}

// enqueueDrift queues a deployment whose element's owned config changed.
func (r *activationReconciler) enqueueDrift(key types.NamespacedName, after time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.driftQueue != nil {
		r.driftQueue.AddAfter(reconcile.Request{NamespacedName: key}, after)
	}
}

func (r *activationReconciler) driftOf(key types.NamespacedName) *driftState {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.drifts[key]
}

func (r *activationReconciler) setDrift(key types.NamespacedName, s *driftState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s == nil {
		delete(r.drifts, key)

		return
	}
	if r.drifts == nil {
		r.drifts = map[types.NamespacedName]*driftState{}
	}
	r.drifts[key] = s
}

// compareDrift compares the element with its committed revision if its owned
// config changed, or an epoch ended, since the last comparison. It runs after
// compareBaseline, and only while the deployment is on Managed, has a commit
// to compare with and no epoch pending: the agent's own Set arrives then, and
// the epoch's window fails on anyone else's change. A pause does not stop it.
//
// It returns how long to wait before it compares again, when the element's
// config changed during the comparison, or 0. The error is for a comparison
// that could not be made, which is tried again with backoff.
func (r *activationReconciler) compareDrift(ctx context.Context, d *cometv1alpha1.ConfigDeployment, j *cometv1alpha1.ActivationJournal) (time.Duration, error) {
	key := client.ObjectKeyFromObject(d)
	if r.watches == nil {
		return 0, nil
	}
	if j == nil || j.Spec.DeploymentUID != string(d.UID) || d.Spec.Source != cometv1alpha1.ConfigSourceManaged || usableCommit(j, d) == nil {
		// Nothing is compared, and the next comparison starts afresh.
		r.setDrift(key, nil)

		return 0, nil
	}
	if pendingEpoch(j) != nil || r.config.applier.Applying(key, d.Spec.ActivationEpoch) {
		// The write that ends the epoch queues the deployment.
		return 0, nil
	}
	st, _, ok := r.elements.sessions.verified(key)
	if !ok {
		return 0, nil
	}
	watch := r.watches.on(key, st.session)
	if watch == nil {
		return 0, nil
	}
	if synced, _ := watch.state(); !synced {
		// A change could go unseen. The subscription queues the deployment
		// once it is in place.
		return 0, nil
	}
	// The session's own comparison comes first: what it finds is Degraded,
	// not drift.
	b := r.baselineOf(key)
	if b == nil || b.uid != d.UID || b.session != st.session || b.recovered != recoveredEpoch(j) {
		return 0, nil
	}
	c := usableCommit(j, d)
	var latest cometv1alpha1.JournalEpoch
	if e := latestEpoch(j); e != nil {
		latest = *e
	}
	prev := r.driftOf(key)
	seen := watch.begin()
	first := !prev.follows(d.UID, st.session, watch)
	ended := !first && prev.latest != latest.Epoch
	if !first && !ended && prev.seen == seen && prev.committed == c.Epoch {
		// Nothing to compare. The subscription may still wait for this
		// comparison, after it was put in place again with no change.
		_, wait := watch.settleDrift(seen)

		return wait, nil
	}
	next := &driftState{uid: d.UID, session: st.session, watch: watch, seen: seen, latest: latest.Epoch, committed: c.Epoch}
	drift := othersChange(first, ended, b.degraded != nil, &latest)
	if first && !drift && !b.mismatched(c) {
		// The element differed when the session was established, and still
		// does unless a change arrives.
		return r.settleDrift(key, watch, next)
	}

	// As in compareBaseline: the cache can hold the deployment from before a
	// change, and the session reaches whatever has the element's name now.
	live := &cometv1alpha1.ConfigDeployment{}
	if err := r.live.Get(ctx, key, live); err != nil {
		return 0, client.IgnoreNotFound(err)
	}
	if live.UID != d.UID || live.Spec.Source != cometv1alpha1.ConfigSourceManaged || r.config.applier.Applying(key, live.Spec.ActivationEpoch) ||
		live.Spec.ActivationEpoch != d.Spec.ActivationEpoch || live.Spec.ManagedFromEpoch != d.Spec.ManagedFromEpoch {
		// The change queues the deployment.
		return 0, nil
	}
	element := &cometv1alpha1.NetworkElement{}
	if err := r.live.Get(ctx, key, element); err != nil {
		return 0, client.IgnoreNotFound(err)
	}
	if why := replaced(key, j.Spec.NetworkElementRef.UID, element.UID); why != "" {
		log.FromContext(ctx).Info("the element is not compared with its committed revision for drift", "reason", why)

		return 0, nil
	}
	v, ok, err := r.view(ctx, element)
	if err != nil || !ok || v.st.session != st.session {
		return 0, err
	}
	difference, incomparable, err := r.committedDifference(ctx, d, v, c)
	if err != nil {
		return 0, err
	}
	switch {
	case incomparable != "":
		// The session's comparison reports it as Degraded.
		log.FromContext(ctx).Info("the element cannot be compared with its committed revision for drift", "reason", incomparable)
	case difference.Class == cometv1alpha1.ChangeClassNoChange:
		next.known = true
	case drift:
		next.known = true
		next.found = &driftFinding{revision: c.Revision, report: driftReport(difference)}
		log.FromContext(ctx).Info("the element drifted from its committed revision", "revision", c.Revision, "paths", len(next.found.report.Paths))
	}

	wait, err := r.settleDrift(key, watch, next)
	if err == nil && next.known && next.found == nil && r.driftOf(key) == next && b.mismatched(c) {
		// The comparison stands, and the element matches its committed
		// revision again: the mismatch that the session's comparison found is
		// over. A Degraded epoch in the journal is not, and stays.
		r.setBaseline(key, &baseline{uid: b.uid, session: b.session, committed: b.committed, recovered: b.recovered})
		log.FromContext(ctx).Info("the element matches its committed revision again", "revision", c.Revision)
	}

	return wait, err
}

// mismatched reports whether the session's comparison found the element off
// the commit, which a drift comparison that matches clears. The baseline
// holds no other reason while there is a commit to compare with.
func (b *baseline) mismatched(c *cometv1alpha1.JournalCommit) bool {
	return b.degraded != nil && b.degraded.reason == cometv1alpha1.DeploymentReasonCommittedMismatch && b.committed == c.Epoch
}

// follows reports whether the comparison was of the deployment on the session
// and through the subscription. One that was not says nothing of what changed
// since: a subscription that replaced another, as for a Platform created
// anew, counts its changes from zero and saw none of the ones between.
func (s *driftState) follows(uid types.UID, session *gnmi.Session, watch *configWatch) bool {
	return s != nil && s.uid == uid && s.session == session && s.watch == watch
}

// othersChange reports whether a difference that a comparison finds is
// drift: a change that someone else made while the session was up. first is
// for the first comparison on a session or subscription, whose own comparison
// differed or not, and ended for the first since the journal's latest epoch
// ended.
func othersChange(first, ended, differed bool, latest *cometv1alpha1.JournalEpoch) bool {
	switch {
	case first:
		// If the session's comparison matched, a difference came since.
		return !differed
	case ended:
		// A failed epoch and its recovery are the agent's own changes, unless
		// the epoch was never sent: the agent then changed nothing.
		return latest.Stage == cometv1alpha1.ActivationStageCommitted || latest.NotSent
	default:
		return true
	}
}

// settleDrift records a comparison if the element's owned config did not
// change while it ran. Otherwise it returns how long to wait before the next.
func (r *activationReconciler) settleDrift(key types.NamespacedName, watch *configWatch, next *driftState) (time.Duration, error) {
	if unchanged, wait := watch.settleDrift(next.seen); !unchanged {
		return wait, nil
	}
	r.setDrift(key, next)

	return 0, nil
}

// driftReport is status.drift, but for detectedAt, for a difference between
// an element and its committed revision. The difference is within the bounds
// of the status already, and shows a value only of a leaf that the committed
// revision's request sets.
func driftReport(difference *render.Difference) cometv1alpha1.DriftReport {
	report := cometv1alpha1.DriftReport{Diff: difference.Text, DiffTruncated: difference.Truncated}
	for _, p := range difference.Paths {
		if len(report.Paths) == maxDriftPaths {
			report.DiffTruncated = true

			break
		}
		if len(p.Path) > maxDriftPath || slices.Contains(report.Paths, p.Path) {
			continue
		}
		report.Paths = append(report.Paths, p.Path)
	}
	// The diff names its paths in order, and so does the report.
	slices.Sort(report.Paths)

	return report
}

// reportDrift writes status.drift, and returns the Drifted condition to set,
// or nil. Off Managed, or with no commit to compare with, there is neither.
// While the agent has not compared, both stay as they are. detectedAt is kept
// from the first difference until the drift clears.
func (r *activationReconciler) reportDrift(d *cometv1alpha1.ConfigDeployment, j *cometv1alpha1.ActivationJournal) *outcome {
	if j == nil || r.watches == nil {
		return nil
	}
	var c *cometv1alpha1.JournalCommit
	if d.Spec.Source == cometv1alpha1.ConfigSourceManaged {
		c = usableCommit(j, d)
	}
	if c == nil {
		meta.RemoveStatusCondition(&d.Status.Conditions, cometv1alpha1.DeploymentConditionDrifted)
		d.Status.Drift = nil

		return nil
	}
	s := r.driftOf(client.ObjectKeyFromObject(d))
	if s == nil || s.uid != d.UID || !s.known || s.committed != c.Epoch {
		return nil
	}
	if s.found == nil {
		d.Status.Drift = nil

		return &outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonMatchesCommitted,
			fmt.Sprintf("the owned config of element %s matches ConfigRevision %s, committed at epoch %d", d.Name, c.Revision, c.Epoch)}
	}
	report := s.found.report.DeepCopy()
	report.DetectedAt = metav1.NewTime(r.clock.Now()).Rfc3339Copy()
	if d.Status.Drift != nil && isDrifted(d) {
		report.DetectedAt = d.Status.Drift.DetectedAt
	}
	d.Status.Drift = report

	return &outcome{metav1.ConditionTrue, cometv1alpha1.DeploymentReasonOutOfBandChange, fmt.Sprintf(
		"the owned config of element %s differs from ConfigRevision %s, committed at epoch %d, after a change the agent did not make: status.drift names the paths. "+
			"It clears once the element matches that revision again: undo the change on the element, or release a revision that holds it",
		d.Name, c.Revision, c.Epoch)}
}

func isDrifted(d *cometv1alpha1.ConfigDeployment) bool {
	return meta.IsStatusConditionTrue(d.Status.Conditions, cometv1alpha1.DeploymentConditionDrifted)
}

// driftEvents records an event when a status patch that succeeded starts or
// clears the deployment's drift. A patch that changes only the paths records
// none, so each transition has one event, whichever agent wrote it.
func (r *activationReconciler) driftEvents(before, after *cometv1alpha1.ConfigDeployment) {
	if r.events == nil || isDrifted(before) == isDrifted(after) {
		return
	}
	if !isDrifted(after) {
		r.events.Eventf(after, nil, corev1.EventTypeNormal, eventDriftCleared, "CompareDrift",
			"the owned config of element %s matches its committed revision again, or is no longer compared with it", after.Name)

		return
	}
	note := driftNote(after.Name, after.Status.Drift)
	r.events.Eventf(after, nil, corev1.EventTypeWarning, eventDrifted, "CompareDrift", "%s", note)
}

// driftNote is the note of the event that drift started. It names the first
// paths and counts the rest, and holds no value: the diff stays in status.
func driftNote(element string, report *cometv1alpha1.DriftReport) string {
	const shown = 3
	var paths []string
	if report != nil {
		paths = report.Paths
	}
	names := paths
	if len(names) > shown {
		names = append(slices.Clone(names[:shown]), fmt.Sprintf("and %d more", len(paths)-shown))
	}
	at := "an owned path"
	if len(names) > 0 {
		at = strings.Join(names, ", ")
	}
	note := fmt.Sprintf("the owned config of element %s differs from its committed revision after a change the agent did not make, at %s", element, at)
	if len(note) > maxEventNote {
		// Paths can be long. status.drift names them all.
		note = fmt.Sprintf("the owned config of element %s differs from its committed revision after a change the agent did not make, at %d paths that status.drift names", element, len(paths))
	}

	return note
}
