// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"fmt"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/revisions"
)

// verdict is why the agent does not accept a deployment's active epoch.
type verdict struct {
	outcome
	// final means the epoch can never be accepted. The agent records it in
	// the journal, with the high-water mark at the epoch, before it reports
	// it. Only PromotionRefused and DigestMismatch are final.
	final bool
	// recorded means the journal already holds this refusal.
	recorded bool
}

// waiting is a verdict that can pass.
func waiting(reason, format string, args ...any) *verdict {
	return &verdict{outcome: outcome{metav1.ConditionFalse, reason, fmt.Sprintf(format, args...)}}
}

// refusedFor is a final verdict.
func refusedFor(reason, format string, args ...any) *verdict {
	return &verdict{outcome: outcome{metav1.ConditionFalse, reason, fmt.Sprintf(format, args...)}, final: true}
}

// pendingStage reports whether an epoch at this stage has no outcome yet.
func pendingStage(stage cometv1alpha1.ActivationStage) bool {
	switch stage {
	case cometv1alpha1.ActivationStageAccepted, cometv1alpha1.ActivationStageApplied, cometv1alpha1.ActivationStageApplyFailed:
		return true
	default:
		return false
	}
}

// journalEpoch returns the journal's entry for an epoch, or nil.
func journalEpoch(j *cometv1alpha1.ActivationJournal, epoch int64) *cometv1alpha1.JournalEpoch {
	i := slices.IndexFunc(j.Spec.Epochs, func(e cometv1alpha1.JournalEpoch) bool { return e.Epoch == epoch })
	if i < 0 {
		return nil
	}

	return &j.Spec.Epochs[i]
}

// journalVerdict decides what the journal and the deployment's spec alone
// say about the active epoch. The journal is bound to the deployment. It
// returns the journal's entry for an epoch the agent accepted before, a
// verdict for one it does not accept, or neither for one it has still to
// check.
//
// It reads nothing else, so an epoch the agent accepted, committed or
// recovered before a restart reads the same after it.
func journalVerdict(j *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment) (*cometv1alpha1.JournalEpoch, *verdict) {
	epoch := d.Spec.ActivationEpoch
	if epoch == 0 {
		return nil, waiting(cometv1alpha1.DeploymentReasonWaitingForPromotion,
			"deployment %s has not been promoted: a release promotes a revision to it", d.Name)
	}
	if entry := journalEpoch(j, epoch); entry != nil {
		return entry, nil
	}
	if r := j.Spec.Refused; r != nil && r.Epoch == epoch {
		v := refusedFor(r.Reason, "%s", r.Detail)
		v.recorded = true

		return nil, v
	}
	if epoch <= j.Spec.HighWater {
		return nil, waiting(cometv1alpha1.DeploymentReasonEpochSpent,
			"epoch %d of deployment %s is at or below the high-water mark %d of ActivationJournal %s, which holds no record of it: the agent never accepts it. A new promotion is needed",
			epoch, d.Name, j.Spec.HighWater, j.Name)
	}
	if i := slices.IndexFunc(j.Spec.Epochs, func(e cometv1alpha1.JournalEpoch) bool { return pendingStage(e.Stage) }); i >= 0 {
		return nil, waiting(cometv1alpha1.DeploymentReasonEpochPending,
			"epoch %d of deployment %s is still %s in ActivationJournal %s: the agent accepts epoch %d once it has an outcome",
			j.Spec.Epochs[i].Epoch, d.Name, j.Spec.Epochs[i].Stage, j.Name, epoch)
	}
	if d.Spec.Source != cometv1alpha1.ConfigSourceManaged {
		return nil, waiting(cometv1alpha1.DeploymentReasonNotManaged,
			"spec.source of deployment %s is %s, under which the agent accepts no epoch: move the element's Enrollment to Managed", d.Name, d.Spec.Source)
	}
	if d.Spec.Paused {
		return nil, waiting(cometv1alpha1.DeploymentReasonPaused,
			"spec.paused of deployment %s is true, so the agent accepts no new epoch: unpause the element's Enrollment", d.Name)
	}
	if epoch <= d.Spec.ManagedFromEpoch {
		return nil, refusedFor(cometv1alpha1.DeploymentReasonPromotionRefused,
			"epoch %d of deployment %s is at or below spec.managedFromEpoch %d, so it was promoted before the element was last managed: the agent never applies it",
			epoch, d.Name, d.Spec.ManagedFromEpoch)
	}

	return nil, nil
}

// checkAuthorization returns why the authorization that the active epoch
// names does not permit it, or nil. authorization is nil when a read from the
// API server, not from a cache, found none. The journal is bound to the
// deployment.
func checkAuthorization(d *cometv1alpha1.ConfigDeployment, authorization *cometv1alpha1.ReleaseAuthorization, j *cometv1alpha1.ActivationJournal) *verdict {
	ref, promoted := d.Spec.AuthorizationRef, d.Spec.ActiveRevisionRef.Name
	refuse := func(format string, args ...any) *verdict {
		return refusedFor(cometv1alpha1.DeploymentReasonPromotionRefused, "epoch %d of deployment %s: %s: the agent never applies it",
			d.Spec.ActivationEpoch, d.Name, fmt.Sprintf(format, args...))
	}
	switch {
	case authorization == nil:
		return refuse("ReleaseAuthorization %s does not exist", ref.Name)
	case string(authorization.UID) != ref.UID:
		return refuse("ReleaseAuthorization %s has UID %s, and the promotion names UID %s", ref.Name, authorization.UID, ref.UID)
	case authorization.Spec.Type == cometv1alpha1.ReleaseTypeDriftRestore:
		if why := checkRestore(d, authorization, j); why != "" {
			return refuse("%s", why)
		}

		return nil
	case authorization.Spec.Type != cometv1alpha1.ReleaseTypeRelease && authorization.Spec.Type != cometv1alpha1.ReleaseTypeEmergencyWithdrawal:
		// Not final, so an agent that can check this kind may still accept
		// the epoch: a refusal would raise the high-water mark past it.
		return waiting(cometv1alpha1.DeploymentReasonAuthorizationKindUnsupported,
			"epoch %d of deployment %s runs under ReleaseAuthorization %s, a %s, which this agent cannot check: an agent that can accepts it",
			d.Spec.ActivationEpoch, d.Name, ref.Name, authorization.Spec.Type)
	}
	i := slices.IndexFunc(authorization.Spec.Deployments, func(t cometv1alpha1.ReleaseTarget) bool { return t.Deployment == d.Name })
	if i < 0 {
		return refuse("ReleaseAuthorization %s does not name the deployment", ref.Name)
	}
	target := &authorization.Spec.Deployments[i]
	switch {
	case target.DeploymentUID != string(d.UID):
		return refuse("ReleaseAuthorization %s names deployment UID %s, and this deployment has UID %s", ref.Name, target.DeploymentUID, d.UID)
	case target.Revision == promoted && target.ActivationDependencyDigest == d.Spec.ActivationDependencyDigest:
		return nil
	case returnsToPrevious(d, target, j):
		return nil
	}

	return refuse("ReleaseAuthorization %s names revision %s with digest %s, and the promotion is revision %s with digest %s",
		ref.Name, target.Revision, target.ActivationDependencyDigest, promoted, d.Spec.ActivationDependencyDigest)
}

// checkRestore returns why a standing DriftRestore does not permit the active
// epoch, or "". It permits one thing: the revision and dependency digest of
// the journal's committed entry, promoted again at a deployment that its
// selector matches, by name or by label. The entry must be one that still
// counts (see usableCommit), so a deployment that committed nothing since it
// last moved to Managed, or that was rebound, is never restored.
func checkRestore(d *cometv1alpha1.ConfigDeployment, authorization *cometv1alpha1.ReleaseAuthorization, j *cometv1alpha1.ActivationJournal) string {
	if !restoreSelects(authorization, d) {
		return fmt.Sprintf("the deploymentSelector of DriftRestore %s does not select the deployment", authorization.Name)
	}
	c := usableCommit(j, d)
	if c == nil {
		return fmt.Sprintf("DriftRestore %s permits only the committed revision, and ActivationJournal %s holds no commit of this deployment since it was last managed",
			authorization.Name, j.Name)
	}
	if promoted := d.Spec.ActiveRevisionRef.Name; c.Revision != promoted || c.ActivationDependencyDigest != d.Spec.ActivationDependencyDigest {
		return fmt.Sprintf("DriftRestore %s permits only the committed revision %s with digest %s, and the promotion is revision %s with digest %s",
			authorization.Name, c.Revision, c.ActivationDependencyDigest, promoted, d.Spec.ActivationDependencyDigest)
	}

	return ""
}

// restoreSelects reports whether the DriftRestore's selector matches the
// deployment. A selector that cannot be read selects nothing.
func restoreSelects(authorization *cometv1alpha1.ReleaseAuthorization, d *cometv1alpha1.ConfigDeployment) bool {
	s := authorization.Spec.DeploymentSelector
	if s == nil {
		return false
	}
	if s.LabelSelector == nil {
		return slices.Contains(s.Names, d.Name)
	}
	selector, err := metav1.LabelSelectorAsSelector(s.LabelSelector)

	return err == nil && !selector.Empty() && selector.Matches(labels.Set(d.Labels))
}

// returnsToPrevious reports whether the active epoch returns the element to
// the revision it ran before the target's revision, under the release that
// replaced it. A failure domain that rolls back needs that. It holds only for
// the journal's committed entry: an epoch of the deployment, committed since
// the deployment last moved to Managed, under the same authorization, with
// the promoted revision as its recovery target.
func returnsToPrevious(d *cometv1alpha1.ConfigDeployment, target *cometv1alpha1.ReleaseTarget, j *cometv1alpha1.ActivationJournal) bool {
	c := j.Spec.Committed
	if c == nil || c.DeploymentUID != string(d.UID) || c.Epoch <= d.Spec.ManagedFromEpoch ||
		c.Revision != target.Revision || c.ActivationDependencyDigest != target.ActivationDependencyDigest {
		return false
	}
	entry := journalEpoch(j, c.Epoch)

	return entry != nil && entry.Stage == cometv1alpha1.ActivationStageCommitted &&
		entry.AuthorizationRef != nil && *entry.AuthorizationRef == *d.Spec.AuthorizationRef &&
		entry.RecoveryTarget == d.Spec.ActiveRevisionRef.Name
}

// checkReturn returns why a return to the previous revision (see
// returnsToPrevious), or a drift restore of the committed one, cannot be
// applied, or nil. A withdrawal can revoke a
// prefix after that revision was committed, and the release that replaced it
// checked only its own revision. So the agent refuses a return whose revision
// originates a prefix that the promotion revokes. The deployment is the one
// the pass read from the API server, and the authorization permits it.
func checkReturn(d *cometv1alpha1.ConfigDeployment, authorization *cometv1alpha1.ReleaseAuthorization, revision *cometv1alpha1.ConfigRevision) (*verdict, error) {
	restore := authorization.Spec.Type == cometv1alpha1.ReleaseTypeDriftRestore
	i := slices.IndexFunc(authorization.Spec.Deployments, func(t cometv1alpha1.ReleaseTarget) bool { return t.Deployment == d.Name })
	if i < 0 && !restore {
		return nil, nil
	}
	if i >= 0 && authorization.Spec.Deployments[i].Revision == d.Spec.ActiveRevisionRef.Name &&
		authorization.Spec.Deployments[i].ActivationDependencyDigest == d.Spec.ActivationDependencyDigest {
		// The release's own revision, which the controller checked.
		return nil, nil
	}
	// A drift restore promotes a revision that was committed before, like a
	// return, and no release checked it against what is revoked now.
	prefix, err := revisions.OriginatedWithin(revision, revokedPrefixes(d))
	if err != nil {
		return nil, fmt.Errorf("check the revoked prefixes of %s: %w", revision.Name, err)
	}
	if prefix == "" {
		return nil, nil
	}

	return refusedFor(cometv1alpha1.DeploymentReasonPromotionRefused,
		"epoch %d of deployment %s returns the element to ConfigRevision %s, which originates %s, and the promotion revokes it: the agent never applies it. A Release that restores the prefix can promote the revision again",
		d.Spec.ActivationEpoch, d.Name, revision.Name, prefix), nil
}

// checkRevision returns why the active revision cannot be applied to the
// element on its platform, or nil.
func checkRevision(d *cometv1alpha1.ConfigDeployment, revision *cometv1alpha1.ConfigRevision, element *cometv1alpha1.NetworkElement, platform *cometv1alpha1.Platform) *verdict {
	if revision.Spec.ActivationDependencyDigest != d.Spec.ActivationDependencyDigest {
		return refusedFor(cometv1alpha1.DeploymentReasonDigestMismatch,
			"epoch %d of deployment %s promotes ConfigRevision %s with digest %s, and the revision has digest %s: the agent never applies it",
			d.Spec.ActivationEpoch, d.Name, revision.Name, d.Spec.ActivationDependencyDigest, revision.Spec.ActivationDependencyDigest)
	}
	for _, pair := range []struct{ what, has, wants string }{
		{"element", revision.Spec.Target.Name, element.Name},
		{"element UID", revision.Spec.Target.UID, string(element.UID)},
		{"serial", revision.Spec.Target.Serial, element.Spec.Serial},
	} {
		if pair.has != pair.wants {
			return refusedFor(cometv1alpha1.DeploymentReasonPromotionRefused,
				"epoch %d of deployment %s promotes ConfigRevision %s, which was made for %s %.128q, and element %s has %.128q: the agent never applies it",
				d.Spec.ActivationEpoch, d.Name, revision.Name, pair.what, pair.has, element.Name, pair.wants)
		}
	}
	for _, pair := range []struct{ what, has, wants string }{
		{"Platform", revision.Spec.Platform.Name, platform.Name},
		{"Platform UID", revision.Spec.Platform.UID, string(platform.UID)},
		{"semantics version", revision.Spec.Platform.SemanticsVersion, platform.Spec.SemanticsVersion},
	} {
		if pair.has != pair.wants {
			return waiting(cometv1alpha1.DeploymentReasonRevisionMismatch,
				"ConfigRevision %s was made for %s %.128q, and element %s now has %.128q: the agent accepts epoch %d once the element is back on that platform",
				revision.Name, pair.what, pair.has, element.Name, pair.wants, d.Spec.ActivationEpoch)
		}
	}

	return nil
}
