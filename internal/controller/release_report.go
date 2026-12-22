// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// This file tells operators where a release stands: the events of a release
// and of its failure domains, and a target that waits too long for the agent.
// The release reconciler calls it at three points only (trackWait before the
// status patch, reportEvents after it, and reportPromotion after a promotion),
// so changes to how a release runs do not touch it.
//
// Events are derived from the status before and after a reconcile, and only a
// patch that succeeded reports them. A second reconcile, or a new leader,
// reads the same status and reports nothing, without holding anything in
// memory.

// eventNoteMax keeps a note under the 1 KiB that events.k8s.io allows.
const eventNoteMax = 1000

// releaseEvent is one event about a release.
type releaseEvent struct {
	eventType, reason, action, note string
}

// Event reasons. Each regards the authorization.
const (
	eventReleaseStarted   = "ReleaseStarted"
	eventReleaseCompleted = "ReleaseCompleted"
	eventReleaseFailed    = "ReleaseFailed"
	eventReleaseCancelled = "ReleaseCancelled"
	eventRecoveryVerified = "RecoveryVerified"
	eventDomainStarted    = "DomainStarted"
	eventDomainReturning  = "DomainReturning"
	eventDomainRolledBack = "DomainRolledBack"
	eventDomainSplit      = "DomainSplit"
	eventDomainStopped    = "DomainStopped"
	eventPromoted         = "Promoted"
	eventTargetStuck      = "TargetStuck"
)

// releaseEvents returns the events for the change from before to after, in a
// fixed order. Equal statuses give none.
func releaseEvents(before, after *cometv1alpha1.ReleaseAuthorization) []releaseEvent {
	var out []releaseEvent
	add := func(eventType, reason, action, format string, args ...any) {
		out = append(out, releaseEvent{eventType, reason, action, describeRelease(after) + ": " + fmt.Sprintf(format, args...)})
	}
	was, is := before.Status, after.Status
	progress := meta.FindStatusCondition(is.Conditions, cometv1alpha1.ReleaseConditionProgressing)
	why := func() (string, string) {
		if progress == nil {
			return "", ""
		}

		return progress.Reason, progress.Message
	}

	if was.Phase == cometv1alpha1.ReleasePhasePending && is.Phase == cometv1alpha1.ReleasePhaseStarted {
		add(corev1.EventTypeNormal, eventReleaseStarted, "Start", "started with %d targets", len(after.Spec.Deployments))
	}
	for i := range is.Domains {
		domain := &is.Domains[i]
		var old cometv1alpha1.DomainStatus
		// An entry recorded before sites has none until the controller backfills it.
		if j := slices.IndexFunc(was.Domains, func(d cometv1alpha1.DomainStatus) bool {
			return d.Name == domain.Name && (d.Site == domain.Site || d.Site == "")
		}); j >= 0 {
			old = was.Domains[j]
		}
		if old.Phase == cometv1alpha1.DomainPhasePending && domain.Phase == cometv1alpha1.DomainPhaseInProgress {
			add(corev1.EventTypeNormal, eventDomainStarted, "StartDomain", "failure domain %s started, members %s", keyOf(domain), joinCapped(domain.Members))
		}
		// A repair that stops returns nothing.
		if old.FailedMember == "" && domain.FailedMember != "" && domain.Phase != cometv1alpha1.DomainPhaseStopped {
			add(corev1.EventTypeWarning, eventDomainReturning, "ReturnDomain",
				"failure domain %s returns the members that committed, because %s failed", keyOf(domain), domain.FailedMember)
		}
		if old.Phase != domain.Phase {
			switch domain.Phase {
			case cometv1alpha1.DomainPhaseRolledBack:
				add(corev1.EventTypeWarning, eventDomainRolledBack, "ReturnDomain", "failure domain %s rolled back after %s failed", keyOf(domain), domain.FailedMember)
			case cometv1alpha1.DomainPhaseSplit:
				message := ""
				if split := meta.FindStatusCondition(is.Conditions, cometv1alpha1.ReleaseConditionDomainSplit); split != nil {
					message = ": " + split.Message
				}
				add(corev1.EventTypeWarning, eventDomainSplit, "ReturnDomain", "failure domain %s is split%s", keyOf(domain), message)
			case cometv1alpha1.DomainPhaseStopped:
				if domain.FailedMember == "" {
					add(corev1.EventTypeWarning, eventDomainStopped, "Repair",
						"the repair stopped in failure domain %s because another domain failed; it returns nothing and is not retried", keyOf(domain))

					break
				}
				add(corev1.EventTypeWarning, eventDomainStopped, "Repair",
					"the repair stopped in failure domain %s at %s, which failed; it returns nothing and is not retried", keyOf(domain), domain.FailedMember)
			}
		}
	}
	if stuck := meta.FindStatusCondition(is.Conditions, cometv1alpha1.ReleaseConditionTargetStuck); stuck != nil && stuck.Status == metav1.ConditionTrue &&
		!meta.IsStatusConditionTrue(was.Conditions, cometv1alpha1.ReleaseConditionTargetStuck) {
		add(corev1.EventTypeWarning, eventTargetStuck, "WaitForAgent", "%s", stuck.Message)
	}
	if was.Phase != is.Phase {
		reason, message := why()
		switch is.Phase {
		case cometv1alpha1.ReleasePhaseCompleted:
			add(corev1.EventTypeNormal, eventReleaseCompleted, "Complete", "completed: %s", message)
		case cometv1alpha1.ReleasePhaseFailed:
			add(corev1.EventTypeWarning, eventReleaseFailed, "Fail", "failed with reason %s, recovery verified %t: %s", reason, is.RecoveryVerified, message)
		case cometv1alpha1.ReleasePhaseCancelled:
			add(corev1.EventTypeNormal, eventReleaseCancelled, "Cancel", "cancelled with reason %s: %s", reason, message)
		}
	}
	if was.Phase == cometv1alpha1.ReleasePhaseFailed && is.Phase == cometv1alpha1.ReleasePhaseFailed && !was.RecoveryVerified && is.RecoveryVerified {
		repaired := ""
		if split := meta.FindStatusCondition(is.Conditions, cometv1alpha1.ReleaseConditionDomainSplit); split != nil && split.Status == metav1.ConditionFalse &&
			meta.IsStatusConditionTrue(was.Conditions, cometv1alpha1.ReleaseConditionDomainSplit) {
			repaired = "; " + split.Message
		}
		add(corev1.EventTypeNormal, eventRecoveryVerified, "VerifyRecovery", "recovery is verified, so the release holds back no other%s", repaired)
	}

	return out
}

// describeRelease names the authorization, its type and its sequence.
func describeRelease(release *cometv1alpha1.ReleaseAuthorization) string {
	return fmt.Sprintf("%s %s (sequence %d)", release.Spec.Type, release.Name, release.Spec.Sequence)
}

// reportEvents emits the events for a status change that has been written.
func (r *releaseReconciler) reportEvents(before, after *cometv1alpha1.ReleaseAuthorization) {
	if r.events == nil {
		return
	}
	for _, e := range releaseEvents(before, after) {
		r.events.Eventf(after, nil, e.eventType, e.reason, e.action, "%s", capNote(e.note))
	}
}

// reportPromotion emits the event for a promotion that has been written. The
// write raised the epoch, so the next reconcile sees it in flight and does not
// promote, or report, again.
func (r *releaseReconciler) reportPromotion(release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget, d *cometv1alpha1.ConfigDeployment) {
	if r.events == nil {
		return
	}
	epoch := d.Spec.ActivationEpoch + 1
	note := fmt.Sprintf("%s: promoted deployment %s to revision %s at epoch %d", describeRelease(release), d.Name, target.Revision, epoch)
	if !slices.ContainsFunc(release.Spec.Deployments, func(t cometv1alpha1.ReleaseTarget) bool {
		return t.Deployment == target.Deployment && t.Revision == target.Revision
	}) {
		note = fmt.Sprintf("%s: returned deployment %s to its previous revision %s at epoch %d", describeRelease(release), d.Name, target.Revision, epoch)
	}
	r.events.Eventf(release, d, corev1.EventTypeNormal, eventPromoted, "Promote", "%s", capNote(note))
}

func capNote(note string) string {
	if len(note) <= eventNoteMax {
		return note
	}

	return strings.ToValidUTF8(note[:eventNoteMax-3], "") + "..."
}

// agentWait is a target whose epoch the agent has not accepted, for a
// reason that can pass.
type agentWait struct {
	deployment      *cometv1alpha1.ConfigDeployment
	reason, message string
}

// waitingTarget returns the target the release promoted whose epoch waits for
// the agent, or nil. A release has one epoch in flight at a time. An epoch
// the journal holds was accepted: its outcome comes through the agent's
// health checks and apply timeout. A final refusal fails the target instead.
func waitingTarget(release *cometv1alpha1.ReleaseAuthorization, deployments map[string]*cometv1alpha1.ConfigDeployment) *agentWait {
	for _, target := range sortedTargets(release) {
		d := deployments[target.Deployment]
		if d == nil || string(d.UID) != target.DeploymentUID || !promotedUnder(d, release) || activeOutcome(d) != epochActivating {
			continue
		}
		if slices.ContainsFunc(d.Status.Epochs, func(e cometv1alpha1.EpochStatus) bool { return e.Epoch == d.Spec.ActivationEpoch }) {
			continue
		}
		accepted := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionAccepted)
		conflict := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionRecoveryConflict)
		switch {
		case conflict != nil && conflict.Status == metav1.ConditionTrue:
			return &agentWait{d, cometv1alpha1.DeploymentReasonRecoveryConflict, conflict.Message}
		case accepted == nil || accepted.ObservedGeneration != d.Generation:
			return &agentWait{d, cometv1alpha1.ReleaseReasonNotReported, "the agent has reported no Accepted condition for generation " + fmt.Sprint(d.Generation)}
		case accepted.Status == metav1.ConditionTrue || refused(d):
			continue
		default:
			return &agentWait{d, accepted.Reason, accepted.Message}
		}
	}

	return nil
}

// recordWait updates the release's targetWait and TargetStuck condition from
// the target that waits now, or nil. It keeps the time a wait started while
// the same epoch of the same deployment waits, whatever the agent's reason,
// so that a reason that changes back and forth is still reported. It returns
// when the wait passes the threshold, or zero.
func recordWait(release *cometv1alpha1.ReleaseAuthorization, waiting *agentWait, now time.Time, after time.Duration) time.Duration {
	if waiting == nil {
		release.Status.TargetWait = nil
		meta.RemoveStatusCondition(&release.Status.Conditions, cometv1alpha1.ReleaseConditionTargetStuck)

		return 0
	}
	d := waiting.deployment
	wait := release.Status.TargetWait
	if wait == nil || wait.Deployment != d.Name || wait.Epoch != d.Spec.ActivationEpoch {
		// Stored to the second, as the API server keeps it.
		wait = &cometv1alpha1.TargetWait{Deployment: d.Name, Epoch: d.Spec.ActivationEpoch, Since: metav1.NewTime(now.Truncate(time.Second))}
		release.Status.TargetWait = wait
		meta.RemoveStatusCondition(&release.Status.Conditions, cometv1alpha1.ReleaseConditionTargetStuck)
	}
	if left := wait.Since.Add(after).Sub(now); left > 0 {
		return left
	}
	message := waiting.message
	if len(message) > 512 {
		message = strings.ToValidUTF8(message[:509], "") + "..."
	}
	meta.SetStatusCondition(&release.Status.Conditions, metav1.Condition{
		Type: cometv1alpha1.ReleaseConditionTargetStuck, Status: metav1.ConditionTrue, Reason: waiting.reason, ObservedGeneration: release.Generation,
		Message: fmt.Sprintf("deployment %s has waited since %s for the agent to accept epoch %d, with reason %s: %s; "+
			"nothing more is promoted until the agent accepts or refuses the epoch, and this clears once it does",
			d.Name, wait.Since.UTC().Format(time.RFC3339), wait.Epoch, waiting.reason, message),
	})

	return 0
}

// trackWait records whether a promoted target waits for the agent, and
// returns when to look again. A release whose agent is silent keeps what it
// recorded, because the agent's conditions are stale; one that is not
// running has nothing in flight.
//
// It reads the deployments from the cache: it decides nothing about a
// promotion, and every deployment change reconciles the release again, so a
// stale read is corrected on the next one. A failed read leaves the wait as
// it was rather than holding up the status write of the reconcile.
func (r *releaseReconciler) trackWait(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization) time.Duration {
	switch release.Status.Phase {
	case cometv1alpha1.ReleasePhaseUnknown:
		return 0
	case cometv1alpha1.ReleasePhaseStarted:
	default:
		recordWait(release, nil, r.clock.Now(), r.stuckAfter)

		return 0
	}
	var list cometv1alpha1.ConfigDeploymentList
	if err := r.client.List(ctx, &list, client.InNamespace(release.Namespace)); err != nil {
		log.FromContext(ctx).Error(err, "list deployments for a stuck target", "release", release.Name)

		return 0
	}
	deployments := make(map[string]*cometv1alpha1.ConfigDeployment, len(list.Items))
	for i := range list.Items {
		deployments[list.Items[i].Name] = &list.Items[i]
	}

	return recordWait(release, waitingTarget(release, deployments), r.clock.Now(), r.stuckAfter)
}

// sooner returns the earlier of two requeue delays, where zero means none.
func sooner(a, b time.Duration) time.Duration {
	if a == 0 || (b != 0 && b < a) {
		return b
	}

	return a
}

// stuckReasons are the values of the reason label of
// comet_release_stuck_targets: the agent's reasons that can pass after a
// promotion, and NotReported. Any other counts as Other, which keeps the
// label's values fixed.
var stuckReasons = []string{
	cometv1alpha1.DeploymentReasonEpochSpent,
	cometv1alpha1.DeploymentReasonEpochPending,
	cometv1alpha1.DeploymentReasonJournalMissing,
	cometv1alpha1.DeploymentReasonRecoveryConflict,
	cometv1alpha1.DeploymentReasonNotManaged,
	cometv1alpha1.DeploymentReasonPaused,
	cometv1alpha1.DeploymentReasonAuthorizationKindUnsupported,
	cometv1alpha1.DeploymentReasonActivationNotSupported,
	cometv1alpha1.DeploymentReasonRevisionNotFound,
	cometv1alpha1.DeploymentReasonRevisionMismatch,
	cometv1alpha1.DeploymentReasonElementNotReady,
	cometv1alpha1.DeploymentReasonPlatformNotSupported,
	cometv1alpha1.DeploymentReasonNoSession,
	cometv1alpha1.DeploymentReasonProviderUnavailable,
	cometv1alpha1.DeploymentReasonInBandManagement,
	cometv1alpha1.DeploymentReasonReadFailed,
	cometv1alpha1.DeploymentReasonCompileRefused,
	cometv1alpha1.DeploymentReasonRequestRefused,
	cometv1alpha1.ReleaseReasonNotReported,
}

const stuckReasonOther = "Other"
