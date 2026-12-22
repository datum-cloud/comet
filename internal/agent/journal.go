// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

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

// errStage means the journal no longer holds the epoch at the stage a write
// moves it on from: another writer recorded something else.
var errStage = errors.New("the journal does not hold the epoch at the expected stage")

// advanced is the journal with an epoch moved from one stage to the next,
// with why as its detail.
func advanced(j *cometv1alpha1.ActivationJournal, epoch int64, from, to cometv1alpha1.ActivationStage, why string, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
	out := j.DeepCopy()
	entry := journalEpoch(out, epoch)
	if entry == nil || entry.Stage != from {
		return nil, errStage
	}
	entry.Stage, entry.Detail, entry.UpdatedAt = to, detail(why), now

	return out, nil
}

// applyFailed is the journal with an Accepted epoch ApplyFailed: the element
// may or may not hold it.
func applyFailed(j *cometv1alpha1.ActivationJournal, epoch int64, why string, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
	return advanced(j, epoch, cometv1alpha1.ActivationStageAccepted, cometv1alpha1.ActivationStageApplyFailed, why, now)
}

// notSentJournal is applyFailed for an epoch that ended before its Set, and
// records that it was not sent. It is the only write that sets notSent, and
// runs only once the agent has decided not to send the Set, so an epoch that
// reached its Set never has it.
func notSentJournal(j *cometv1alpha1.ActivationJournal, epoch int64, why string, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
	out, err := applyFailed(j, epoch, why, now)
	if err != nil {
		return nil, err
	}
	journalEpoch(out, epoch).NotSent = true

	return out, nil
}

// committedJournal is the journal with an Applied epoch Committed, the commit
// recorded under the bound deployment UID and the established peers.
func committedJournal(j *cometv1alpha1.ActivationJournal, epoch int64, peers []cometv1alpha1.EstablishedPeer, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
	out, err := advanced(j, epoch, cometv1alpha1.ActivationStageApplied, cometv1alpha1.ActivationStageCommitted, "", now)
	if err != nil {
		return nil, err
	}
	entry := journalEpoch(out, epoch)
	out.Spec.Committed = &cometv1alpha1.JournalCommit{
		DeploymentUID: out.Spec.DeploymentUID, Epoch: epoch, Revision: entry.Revision,
		ActivationDependencyDigest: entry.ActivationDependencyDigest, RenderedDigest: entry.RenderedDigest, CommittedAt: now,
	}
	out.Spec.EstablishedPeers = peers

	return out, nil
}

// unhealthyJournal is the journal with an Applied epoch left Applied, its
// detail saying why health failed, and the established peers. Recovery takes
// it from there.
func unhealthyJournal(j *cometv1alpha1.ActivationJournal, epoch int64, why string, peers []cometv1alpha1.EstablishedPeer, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
	out, err := advanced(j, epoch, cometv1alpha1.ActivationStageApplied, cometv1alpha1.ActivationStageApplied, why, now)
	if err != nil {
		return nil, err
	}
	out.Spec.EstablishedPeers = peers

	return out, nil
}

// settled is the journal with a pending epoch, Applied or ApplyFailed,
// moved to its outcome: Recovered or Degraded. A Recovered epoch keeps the
// detail of its failure, and a Degraded one gets why.
func settled(j *cometv1alpha1.ActivationJournal, epoch int64, to cometv1alpha1.ActivationStage, why string, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
	out := j.DeepCopy()
	entry := journalEpoch(out, epoch)
	if entry == nil || (entry.Stage != cometv1alpha1.ActivationStageApplied && entry.Stage != cometv1alpha1.ActivationStageApplyFailed) {
		return nil, errStage
	}
	entry.Stage, entry.UpdatedAt = to, now
	if why != "" {
		entry.Detail = detail(why)
	}

	return out, nil
}

// A Degraded epoch's detail starts with the phrase of its reason, which is
// how the agent reports the reason again after a restart.
var degradedPhrases = []struct{ reason, phrase string }{
	{cometv1alpha1.DeploymentReasonNoEligibleRecovery, "no eligible recovery target: "},
	{cometv1alpha1.DeploymentReasonRecoveryUnverified, "recovery not verified: "},
}

// degradedDetail is the detail of an epoch that recovery left Degraded for
// the reason.
func degradedDetail(reason, why string) string {
	for _, p := range degradedPhrases {
		if p.reason == reason {
			return p.phrase + why
		}
	}

	return why
}

// degradedReason is the reason of a Degraded epoch, from its detail.
func degradedReason(detail string) string {
	for _, p := range degradedPhrases {
		if strings.HasPrefix(detail, p.phrase) {
			return p.reason
		}
	}

	return cometv1alpha1.DeploymentReasonRecoveryUnverified
}

// adopted is the journal of a promoted deployment whose journal was lost: the
// high-water mark at the active epoch, so no spent epoch runs again, and the
// commit, if the agent may compare with it, or none.
func adopted(d *cometv1alpha1.ConfigDeployment, cluster string, commit *cometv1alpha1.JournalCommit) *cometv1alpha1.ActivationJournal {
	j := newJournal(d, cluster)
	j.Spec.HighWater = d.Spec.ActivationEpoch
	j.Spec.Committed = commit

	return j
}

// adoptable returns the commit a lost journal can be adopted from: the one
// the deployment's status reports, which is recorded under its own UID, if it
// is above spec.managedFromEpoch. ignored reports that a commit exists that
// the agent may not compare with: one at or below spec.managedFromEpoch, or
// one a rebind carried over, which status never reports.
func adoptable(d *cometv1alpha1.ConfigDeployment, now metav1.Time) (commit *cometv1alpha1.JournalCommit, ignored bool) {
	s := &d.Status
	switch {
	case s.AppliedEpoch > d.Spec.ManagedFromEpoch && s.AppliedRevision != "" && s.AppliedDigest != "" && s.AppliedRenderedDigest != "":
		return &cometv1alpha1.JournalCommit{
			DeploymentUID: string(d.UID), Epoch: s.AppliedEpoch, Revision: s.AppliedRevision,
			ActivationDependencyDigest: s.AppliedDigest, RenderedDigest: s.AppliedRenderedDigest, CommittedAt: now,
		}, false
	case s.AppliedEpoch > 0:
		return nil, true
	}

	return nil, d.Spec.Rebind != nil
}

// usableCommit is the journal's commit if the agent may compare the element
// with it: committed under the deployment's UID, above spec.managedFromEpoch.
func usableCommit(j *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment) *cometv1alpha1.JournalCommit {
	c := j.Spec.Committed
	if c == nil || c.DeploymentUID != string(d.UID) || j.Spec.DeploymentUID != string(d.UID) || c.Epoch <= d.Spec.ManagedFromEpoch {
		return nil
	}

	return c
}

// latestEpoch is the journal's newest epoch, or nil.
func latestEpoch(j *cometv1alpha1.ActivationJournal) *cometv1alpha1.JournalEpoch {
	var latest *cometv1alpha1.JournalEpoch
	for i := range j.Spec.Epochs {
		if latest == nil || j.Spec.Epochs[i].Epoch > latest.Epoch {
			latest = &j.Spec.Epochs[i]
		}
	}

	return latest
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
// status. The journal is nil while there is none; status then keeps what it
// last reported, because its applied fields are what adoption starts from.
// The applied fields come only from a commit under the deployment's own UID,
// so a commit carried over by a rebind is not reported as this deployment's.
func reportJournal(status *cometv1alpha1.ConfigDeploymentStatus, d *cometv1alpha1.ConfigDeployment, j *cometv1alpha1.ActivationJournal) {
	if j == nil {
		return
	}
	status.BoundDeploymentUID, status.ClusterID = "", ""
	status.JournalHighWater, status.Epochs = 0, nil
	status.AppliedEpoch, status.AppliedRevision, status.AppliedDigest, status.AppliedRenderedDigest = 0, "", "", ""
	status.BoundDeploymentUID, status.ClusterID = j.Spec.DeploymentUID, j.Spec.ClusterID
	if j.Spec.DeploymentUID != string(d.UID) {
		return
	}
	status.JournalHighWater = j.Spec.HighWater
	epochs := slices.SortedFunc(slices.Values(j.Spec.Epochs), func(a, b cometv1alpha1.JournalEpoch) int { return cmp.Compare(b.Epoch, a.Epoch) })
	for i := range min(len(epochs), maxStatusEpochs) {
		e := &epochs[i]
		status.Epochs = append(status.Epochs, cometv1alpha1.EpochStatus{
			Epoch: e.Epoch, Revision: e.Revision, Stage: e.Stage, RecoveryTarget: e.RecoveryTarget, Detail: e.Detail, NotSent: e.NotSent,
		})
	}
	if c := j.Spec.Committed; c != nil && c.DeploymentUID == string(d.UID) {
		status.AppliedEpoch, status.AppliedRevision = c.Epoch, c.Revision
		status.AppliedDigest, status.AppliedRenderedDigest = c.ActivationDependencyDigest, c.RenderedDigest
	}
}
