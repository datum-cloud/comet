// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"cmp"
	"fmt"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

const (
	// maxJournalEpochs and maxStatusEpochs are the schema's bounds on the
	// epochs in a journal and in a deployment's status.
	maxJournalEpochs = 64
	maxStatusEpochs  = 16

	// maxDetail is the schema's bound on an epoch's or a refusal's detail.
	maxDetail = 1024
)

// newJournal is the journal of a deployment that has never been promoted.
func newJournal(d *cometv1alpha1.ConfigDeployment, cluster string) *cometv1alpha1.ActivationJournal {
	return &cometv1alpha1.ActivationJournal{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: d.Namespace, Name: d.Name,
			Labels: map[string]string{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByCometAgent},
		},
		Spec: cometv1alpha1.ActivationJournalSpec{
			NetworkElementRef: d.Spec.NetworkElementRef,
			DeploymentUID:     string(d.UID),
			ClusterID:         cluster,
		},
	}
}

// pendingEpoch returns an epoch of the journal that has no outcome yet, or
// nil.
func pendingEpoch(j *cometv1alpha1.ActivationJournal) *cometv1alpha1.JournalEpoch {
	i := slices.IndexFunc(j.Spec.Epochs, func(e cometv1alpha1.JournalEpoch) bool { return pendingStage(e.Stage) })
	if i < 0 {
		return nil
	}

	return &j.Spec.Epochs[i]
}

// rebound is the journal bound to a recreated deployment: the high-water mark
// reset, the epochs and the refusal dropped, the commit carried over as it is.
// The caller has checked that no epoch is pending and that spec.rebind names
// the journal's deployment UID.
func rebound(j *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment) *cometv1alpha1.ActivationJournal {
	out := j.DeepCopy()
	out.Spec.NetworkElementRef = d.Spec.NetworkElementRef
	out.Spec.DeploymentUID = string(d.UID)
	out.Spec.HighWater = 0
	out.Spec.Epochs = nil
	out.Spec.Refused = nil

	return out
}

// accepted is the journal with the deployment's active epoch Accepted at
// renderedDigest, and the high-water mark at it. It keeps the newest epochs
// that fit, and every pending one.
func accepted(j *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, renderedDigest string, now metav1.Time) *cometv1alpha1.ActivationJournal {
	out := j.DeepCopy()
	spec := &d.Spec
	entry := cometv1alpha1.JournalEpoch{
		Epoch:                      spec.ActivationEpoch,
		Revision:                   spec.ActiveRevisionRef.Name,
		ActivationDependencyDigest: spec.ActivationDependencyDigest,
		RenderedDigest:             renderedDigest,
		AuthorizationRef:           spec.AuthorizationRef.DeepCopy(),
		Stage:                      cometv1alpha1.ActivationStageAccepted,
		UpdatedAt:                  now,
	}
	if r := spec.Recovery; r != nil {
		// The promotion's own list: a later promotion can name fewer.
		entry.RevokedPrefixes = slices.Clone(r.RevokedPrefixes)
		if r.TargetRevisionRef != nil {
			entry.RecoveryTarget = r.TargetRevisionRef.Name
		}
	}
	out.Spec.Epochs = append(out.Spec.Epochs, entry)
	slices.SortFunc(out.Spec.Epochs, func(a, b cometv1alpha1.JournalEpoch) int { return cmp.Compare(a.Epoch, b.Epoch) })
	for i := 0; len(out.Spec.Epochs) > maxJournalEpochs && i < len(out.Spec.Epochs); {
		if pendingStage(out.Spec.Epochs[i].Stage) {
			i++

			continue
		}
		out.Spec.Epochs = slices.Delete(out.Spec.Epochs, i, i+1)
	}
	out.Spec.HighWater = max(out.Spec.HighWater, spec.ActivationEpoch)

	return out
}

// refused is the journal with the active epoch refused for good: the
// high-water mark at it, and the refusal recorded, in one write.
func refused(j *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, v *verdict, now metav1.Time) *cometv1alpha1.ActivationJournal {
	out := j.DeepCopy()
	out.Spec.HighWater = max(out.Spec.HighWater, d.Spec.ActivationEpoch)
	out.Spec.Refused = &cometv1alpha1.JournalRefusal{
		Epoch: d.Spec.ActivationEpoch, Reason: v.reason, Detail: detail(v.message), RefusedAt: now,
	}

	return out
}

// detail bounds a message to the schema's limit for a detail.
func detail(message string) string {
	return fmt.Sprintf("%.*s", maxDetail, message)
}

// reportJournal writes what the journal says about the deployment to its
// status. The journal is nil while there is none. The applied fields come
// only from a commit under the deployment's own UID, so a commit carried over
// by a rebind is not reported as this deployment's.
func reportJournal(status *cometv1alpha1.ConfigDeploymentStatus, d *cometv1alpha1.ConfigDeployment, j *cometv1alpha1.ActivationJournal) {
	status.BoundDeploymentUID, status.ClusterID = "", ""
	status.JournalHighWater, status.Epochs = 0, nil
	status.AppliedEpoch, status.AppliedRevision, status.AppliedDigest, status.AppliedRenderedDigest = 0, "", "", ""
	if j == nil {
		return
	}
	status.BoundDeploymentUID, status.ClusterID = j.Spec.DeploymentUID, j.Spec.ClusterID
	if j.Spec.DeploymentUID != string(d.UID) {
		return
	}
	status.JournalHighWater = j.Spec.HighWater
	epochs := slices.SortedFunc(slices.Values(j.Spec.Epochs), func(a, b cometv1alpha1.JournalEpoch) int { return cmp.Compare(b.Epoch, a.Epoch) })
	for i := range min(len(epochs), maxStatusEpochs) {
		e := &epochs[i]
		status.Epochs = append(status.Epochs, cometv1alpha1.EpochStatus{
			Epoch: e.Epoch, Revision: e.Revision, Stage: e.Stage, RecoveryTarget: e.RecoveryTarget, Detail: e.Detail,
		})
	}
	if c := j.Spec.Committed; c != nil && c.DeploymentUID == string(d.UID) {
		status.AppliedEpoch, status.AppliedRevision = c.Epoch, c.Revision
		status.AppliedDigest, status.AppliedRenderedDigest = c.ActivationDependencyDigest, c.RenderedDigest
	}
}
