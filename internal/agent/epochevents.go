// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// The agent reports each journal write that moves an epoch on: an event on
// the deployment, and a count in comet_agent_activations_total. Both come
// from the change between the journal read and the journal written, and only
// a write that succeeded reports them, so a reconcile that finds the journal
// already moved on, or a new leader, reports nothing again.

// Event reasons. Each regards the deployment, and its note starts with the
// authorization and the epoch.
const (
	eventEpochAccepted     = "EpochAccepted"
	eventPromotionRefused  = "PromotionRefused"
	eventEpochApplied      = "EpochApplied"
	eventApplyFailed       = "ApplyFailed"
	eventEpochCommitted    = "EpochCommitted"
	eventHealthCheckFailed = "HealthCheckFailed"
	eventEpochRecovered    = "EpochRecovered"
	eventEpochDegraded     = "EpochDegraded"
)

// maxEventNote keeps a note under the 1 KiB that events.k8s.io allows.
const maxEventNote = 1000

// epochEvent is one journal change the agent reports.
type epochEvent struct {
	step, outcome           string
	eventType, reason, note string
	epoch                   int64
	authorization           string
}

// journalEvents returns what the change from before to after reports, in
// epoch order. before is nil for a journal just created. refusedBy names the
// authorization of a refusal the write records, which the journal does not
// hold.
func journalEvents(before, after *cometv1alpha1.ActivationJournal, refusedBy string) []epochEvent {
	var out []epochEvent
	for i := range after.Spec.Epochs {
		e := &after.Spec.Epochs[i]
		var prev *cometv1alpha1.JournalEpoch
		if before != nil && before.Spec.DeploymentUID == after.Spec.DeploymentUID {
			prev = journalEpoch(before, e.Epoch)
		}
		ev := epochEvent{epoch: e.Epoch, authorization: authorizationName(e.AuthorizationRef), eventType: corev1.EventTypeNormal}
		switch from := stageOf(prev); {
		case prev == nil && e.Stage == cometv1alpha1.ActivationStageAccepted:
			ev.step, ev.outcome, ev.reason, ev.note = stepAccept, outcomeAccepted, eventEpochAccepted,
				fmt.Sprintf("the agent accepted ConfigRevision %s at rendered digest %s", e.Revision, e.RenderedDigest)
		case from == cometv1alpha1.ActivationStageAccepted && e.Stage == cometv1alpha1.ActivationStageApplied:
			ev.step, ev.outcome, ev.reason, ev.note = stepApply, outcomeApplied, eventEpochApplied,
				fmt.Sprintf("the element took the Set of ConfigRevision %s, and the agent judges its health", e.Revision)
		case from == cometv1alpha1.ActivationStageAccepted && e.Stage == cometv1alpha1.ActivationStageApplyFailed:
			ev.step, ev.outcome, ev.reason, ev.eventType, ev.note = stepApply, outcomeApplyFailed, eventApplyFailed, corev1.EventTypeWarning, e.Detail
		case from == cometv1alpha1.ActivationStageApplied && e.Stage == cometv1alpha1.ActivationStageCommitted:
			ev.step, ev.outcome, ev.reason, ev.note = stepCommit, outcomeCommitted, eventEpochCommitted,
				fmt.Sprintf("the agent committed ConfigRevision %s after its health held", e.Revision)
		case from == cometv1alpha1.ActivationStageApplied && e.Stage == cometv1alpha1.ActivationStageApplied && prev.Detail == "" && e.Detail != "":
			ev.step, ev.outcome, ev.reason, ev.eventType, ev.note = stepCommit, outcomeHealthCheckFailed, eventHealthCheckFailed, corev1.EventTypeWarning, e.Detail
		case pendingFailed(from) && e.Stage == cometv1alpha1.ActivationStageRecovered && e.NotSent:
			ev.step, ev.outcome, ev.reason, ev.note = stepRecover, outcomeRecovered, eventEpochRecovered,
				fmt.Sprintf("the agent never sent ConfigRevision %s, so the element still runs what it ran before, and recovery sent it nothing", e.Revision)
		case pendingFailed(from) && e.Stage == cometv1alpha1.ActivationStageRecovered:
			ev.step, ev.outcome, ev.reason, ev.note = stepRecover, outcomeRecovered, eventEpochRecovered,
				fmt.Sprintf("a read confirmed that the element is back on ConfigRevision %s, its recovery target", e.RecoveryTarget)
		case pendingFailed(from) && e.Stage == cometv1alpha1.ActivationStageDegraded:
			ev.step, ev.outcome, ev.reason, ev.eventType, ev.note = stepRecover, outcomeDegraded, eventEpochDegraded, corev1.EventTypeWarning, e.Detail
		default:
			continue
		}
		out = append(out, ev)
	}
	if r := after.Spec.Refused; r != nil && (before == nil || before.Spec.Refused == nil || before.Spec.Refused.Epoch != r.Epoch) {
		out = append(out, epochEvent{
			step: stepAccept, outcome: outcomeRefused, eventType: corev1.EventTypeWarning, reason: eventPromotionRefused,
			epoch: r.Epoch, authorization: refusedBy, note: fmt.Sprintf("refused for good (%s): %s", r.Reason, r.Detail),
		})
	}

	return out
}

func stageOf(e *cometv1alpha1.JournalEpoch) cometv1alpha1.ActivationStage {
	if e == nil {
		return ""
	}

	return e.Stage
}

// pendingFailed reports whether an epoch at the stage waits for recovery.
func pendingFailed(s cometv1alpha1.ActivationStage) bool {
	return s == cometv1alpha1.ActivationStageApplied || s == cometv1alpha1.ActivationStageApplyFailed
}

func authorizationName(ref *cometv1alpha1.ObjectIdentity) string {
	if ref == nil || ref.Name == "" {
		return "none"
	}

	return ref.Name
}

// epochReporter reports journal writes. It is a no-op on nil, and events may
// be nil.
type epochReporter struct {
	events  events.EventRecorder
	metrics *agentMetrics
}

// written reports the write of after over before, the journal of the
// deployment at key. refusedBy is as for journalEvents.
func (r *epochReporter) written(key types.NamespacedName, before, after *cometv1alpha1.ActivationJournal, refusedBy string) {
	if r == nil || after == nil {
		return
	}
	regarding := &cometv1alpha1.ConfigDeployment{ObjectMeta: metav1.ObjectMeta{
		Namespace: key.Namespace, Name: key.Name, UID: types.UID(after.Spec.DeploymentUID),
	}}
	for _, e := range journalEvents(before, after, refusedBy) {
		r.metrics.activation(e.step, e.outcome)
		if r.events == nil {
			continue
		}
		note := fmt.Sprintf("authorization %s, epoch %d: %s", e.authorization, e.epoch, e.note)
		r.events.Eventf(regarding, nil, e.eventType, e.reason, actionOf(e.step), "%.*s", maxEventNote, note)
	}
}

func actionOf(step string) string {
	switch step {
	case stepAccept:
		return "Accept"
	case stepApply:
		return "Apply"
	case stepCommit:
		return "Commit"
	}

	return "Recover"
}
