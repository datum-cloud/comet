// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// A repair is a Release with spec.repair. It starts while failed releases and
// withdrawals are outstanding, and changes only the members they left behind,
// which each records in status.leftBehind, and the members that a drift
// restore left Degraded, which nothing records (restoreEntry).

// repairs reports whether the authorization is a repair.
func repairs(release *cometv1alpha1.ReleaseAuthorization) bool {
	return release.Spec.Type == cometv1alpha1.ReleaseTypeRelease && release.Spec.Repair
}

// keeps reports whether a repair leaves the target as it is: its element runs
// the target's revision, which it committed, and the target does not ask to
// reactivate it. An epoch after the commit that the agent refused, or that
// recovered to it, changed nothing.
func keeps(d *cometv1alpha1.ConfigDeployment, target *cometv1alpha1.ReleaseTarget) bool {
	c := committed(d)
	if target.Reactivate || c == nil || c.revision != target.Revision || c.digest != target.ActivationDependencyDigest {
		return false
	}
	switch activeOutcome(d) {
	case epochCommitted, epochRefused, epochRecovered:
		return true
	default:
		return false
	}
}

// failedOutstanding reports whether a Release or EmergencyWithdrawal failed and
// still holds back ordinary releases.
func failedOutstanding(a *cometv1alpha1.ReleaseAuthorization) bool {
	return a.Spec.Type != cometv1alpha1.ReleaseTypeDriftRestore && a.Status.Phase == cometv1alpha1.ReleasePhaseFailed && a.Outstanding()
}

// leftBehind is a member a failed authorization left behind.
type leftBehind struct {
	cometv1alpha1.LeftBehindMember

	by *cometv1alpha1.ReleaseAuthorization
}

// leftBehindEntries returns, by deployment, the members that the failed and
// outstanding authorizations left behind. A Split entry goes before a Degraded
// one, since only its revision makes the domain whole again.
func leftBehindEntries(authorizations []cometv1alpha1.ReleaseAuthorization) map[string]leftBehind {
	entries := map[string]leftBehind{}
	for i := range authorizations {
		a := &authorizations[i]
		if !failedOutstanding(a) {
			continue
		}
		for _, m := range a.Status.LeftBehind {
			if old, ok := entries[m.Deployment]; ok && old.Cause == cometv1alpha1.LeftBehindSplit {
				continue
			}
			entries[m.Deployment] = leftBehind{m, a}
		}
	}

	return entries
}

// restoreEntry returns the entry of a member that a drift restore left
// Degraded: its last epoch was promoted under a DriftRestore and ended
// Degraded. A standing authorization does not fail and records nothing, so the
// entry is read from the deployment each time. It lasts until the next
// promotion there, whatever that epoch's outcome, and until the authorization
// is deleted, since only the authorization tells its type.
func restoreEntry(d *cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization) (leftBehind, bool) {
	if d == nil || d.Spec.ActivationEpoch == 0 || activeOutcome(d) != epochDegraded {
		return leftBehind{}, false
	}
	i := slices.IndexFunc(authorizations, func(a cometv1alpha1.ReleaseAuthorization) bool { return restores(&a) && promotedUnder(d, &a) })
	if i < 0 {
		return leftBehind{}, false
	}

	return leftBehind{cometv1alpha1.LeftBehindMember{
		Deployment: d.Name, DeploymentUID: string(d.UID), Cause: cometv1alpha1.LeftBehindDegraded, Epoch: d.Spec.ActivationEpoch,
	}, &authorizations[i]}, true
}

// repairEntries returns the members left behind that a repair of the
// deployment reads: the ones failed authorizations recorded, and the
// deployment itself if none recorded it and a drift restore left it Degraded.
func repairEntries(d *cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization) map[string]leftBehind {
	entries := leftBehindEntries(authorizations)
	if d == nil {
		return entries
	}
	if _, ok := entries[d.Name]; !ok {
		if e, ok := restoreEntry(d, authorizations); ok {
			entries[d.Name] = e
		}
	}

	return entries
}

func entryOf(release *cometv1alpha1.ReleaseAuthorization, deployment string) *cometv1alpha1.LeftBehindMember {
	i := slices.IndexFunc(release.Status.LeftBehind, func(m cometv1alpha1.LeftBehindMember) bool { return m.Deployment == deployment })
	if i < 0 {
		return nil
	}

	return &release.Status.LeftBehind[i]
}

// unrecorded returns a failed and outstanding authorization that has not yet
// recorded every member it left behind, because a target's epoch under it is
// still in flight or is Degraded without an entry. A repair waits for it, so
// that it does not miss a member, and so that the authorization does not count
// the repair's promotion as a recovery.
func unrecorded(authorizations []cometv1alpha1.ReleaseAuthorization, deployments map[string]*cometv1alpha1.ConfigDeployment) *cometv1alpha1.ReleaseAuthorization {
	for i := range authorizations {
		a := &authorizations[i]
		if !failedOutstanding(a) {
			continue
		}
		for _, target := range a.Spec.Deployments {
			d := deployments[target.Deployment]
			if d == nil || string(d.UID) != target.DeploymentUID || !promotedUnder(d, a) {
				continue
			}
			if o := activeOutcome(d); o.inFlight() || o == epochDegraded && entryOf(a, target.Deployment) == nil {
				return a
			}
		}
	}

	return nil
}

// recordDegraded records each target whose epoch under the failed release left
// it Degraded.
func recordDegraded(release *cometv1alpha1.ReleaseAuthorization, deployments map[string]*cometv1alpha1.ConfigDeployment) {
	for _, target := range sortedTargets(release) {
		d := deployments[target.Deployment]
		if d == nil || string(d.UID) != target.DeploymentUID || !promotedUnder(d, release) || activeOutcome(d) != epochDegraded || entryOf(release, target.Deployment) != nil {
			continue
		}
		release.Status.LeftBehind = append(release.Status.LeftBehind, cometv1alpha1.LeftBehindMember{
			Deployment: target.Deployment, DeploymentUID: target.DeploymentUID, Cause: cometv1alpha1.LeftBehindDegraded, Epoch: d.Spec.ActivationEpoch,
		})
	}
}

// recordSplit records each member of a Split domain that is not on the
// revision it ran before the release: one whose return did not commit, with
// that return's revision; one that committed and was not returned, or that
// failed and is Degraded, with the recovery target of its epoch under the
// release; and one whose revision is not known, with none.
func recordSplit(release *cometv1alpha1.ReleaseAuthorization, domain *cometv1alpha1.DomainStatus, deployments map[string]*cometv1alpha1.ConfigDeployment) {
	targets := targetsByName(release)
	for _, member := range domain.Members {
		target := targets[member]
		if target == nil || entryOf(release, member) != nil {
			continue
		}
		entry := cometv1alpha1.LeftBehindMember{Deployment: member, DeploymentUID: target.DeploymentUID, Cause: cometv1alpha1.LeftBehindSplit}
		d := deployments[member]
		switch {
		case d == nil || string(d.UID) != target.DeploymentUID:
		case handedBack(d):
			entry.Epoch = d.Spec.ActivationEpoch
		case !promotedUnder(d, release):
			continue
		default:
			entry.Epoch = d.Spec.ActivationEpoch
			outcome := activeOutcome(d)
			if activeRevision(d) == target.Revision && d.Spec.ActivationDependencyDigest == target.ActivationDependencyDigest {
				if outcome == epochRecovered || outcome == epochRefused {
					continue
				}
				if r := d.Spec.Recovery; r != nil && r.TargetRevisionRef != nil {
					entry.Revision, entry.ActivationDependencyDigest = r.TargetRevisionRef.Name, r.TargetDependencyDigest
				}
			} else {
				if outcome == epochCommitted {
					continue
				}
				entry.Revision, entry.ActivationDependencyDigest = activeRevision(d), d.Spec.ActivationDependencyDigest
			}
		}
		release.Status.LeftBehind = append(release.Status.LeftBehind, entry)
	}
}

// dealtWith reports whether a member left behind needs a repair no more. The
// element is nil if it is gone, and elementKnown is false if it was not read.
func dealtWith(entry *cometv1alpha1.LeftBehindMember, d *cometv1alpha1.ConfigDeployment, element *cometv1alpha1.NetworkElement, elementKnown bool) bool {
	sameUID := d != nil && string(d.UID) == entry.DeploymentUID
	c := (*commit)(nil)
	if sameUID {
		c = committed(d)
	}
	if entry.Cause == cometv1alpha1.LeftBehindDegraded {
		// As for any failed target: its element reaches Managed again only
		// through a NoChange diff.
		return !sameUID || handedBack(d) || c != nil && c.epoch > entry.Epoch
	}
	if elementKnown && (element == nil || cmp.Or(element.Spec.Lifecycle, cometv1alpha1.LifecycleActive) != cometv1alpha1.LifecycleActive) {
		return true
	}
	if entry.Revision != "" && c != nil && c.epoch > entry.Epoch && c.revision == entry.Revision && c.digest == entry.ActivationDependencyDigest {
		return true
	}
	// Back on Managed since the split, through a NoChange diff against its
	// intent. The deployment was promoted on Managed at Epoch, so it moved
	// there before; a move since sets managedFromEpoch to Epoch or above.
	if d == nil || d.Spec.Source != cometv1alpha1.ConfigSourceManaged || cmp.Or(d.Status.EffectiveSource, cometv1alpha1.ConfigSourceManaged) != cometv1alpha1.ConfigSourceManaged {
		return false
	}

	return !sameUID || entry.Epoch > 0 && d.Spec.ManagedFromEpoch >= entry.Epoch
}

// recoveredAll reports whether a failed release left nothing to repair: every
// member it left behind is dealt with, and every other target recovered. An
// element map that is nil was not read.
func recoveredAll(release *cometv1alpha1.ReleaseAuthorization, deployments map[string]*cometv1alpha1.ConfigDeployment, elements map[string]*cometv1alpha1.NetworkElement) bool {
	for i := range release.Spec.Deployments {
		target := &release.Spec.Deployments[i]
		d := deployments[target.Deployment]
		if entry := entryOf(release, target.Deployment); entry != nil {
			if !dealtWith(entry, d, elements[target.Deployment], elements != nil) {
				return false
			}

			continue
		}
		if !recovered(d, release, target) {
			return false
		}
	}
	// A domain that split before members were recorded waits for a person.
	if split(release) && !slices.ContainsFunc(release.Status.LeftBehind, func(m cometv1alpha1.LeftBehindMember) bool { return m.Cause == cometv1alpha1.LeftBehindSplit }) {
		return false
	}

	return true
}

// committedBefore reports whether the element committed the revision under the
// deployment's current UID, at an epoch above managedFromEpoch. It reads the
// committed entry and the epochs of the element's ActivationJournal, which
// keeps the latest 64.
func committedBefore(journal *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, revision, digest string) bool {
	if journal == nil || journal.Spec.DeploymentUID != string(d.UID) {
		return false
	}
	floor := d.Spec.ManagedFromEpoch
	if c := journal.Spec.Committed; c != nil && c.DeploymentUID == string(d.UID) && c.Epoch > floor && c.Revision == revision && c.ActivationDependencyDigest == digest {
		return true
	}

	return slices.ContainsFunc(journal.Spec.Epochs, func(e cometv1alpha1.JournalEpoch) bool {
		return e.Stage == cometv1alpha1.ActivationStageCommitted && e.Epoch > floor && e.Revision == revision && e.ActivationDependencyDigest == digest
	})
}

// checkRepairTarget returns a targetError if a repair cannot promote the
// target, and whether the repair changes it. A target that keeps the revision
// committed at its current epoch is not changed. Every other target is a
// member that a failed authorization left behind, or that a drift restore left
// Degraded, taken to the revision that repairs it.
func checkRepairTarget(target *cometv1alpha1.ReleaseTarget, objects *targetObjects, journal *cometv1alpha1.ActivationJournal,
	entries map[string]leftBehind) (bool, error) {
	refuse := func(reason, format string, args ...any) error {
		return &targetError{reason, fmt.Sprintf("deployment %s: ", target.Deployment) + fmt.Sprintf(format, args...)}
	}
	d := objects.deployment
	c := committed(d)
	if keeps(d, target) {
		return false, nil
	}
	e, ok := entries[target.Deployment]
	if !ok || e.DeploymentUID != target.DeploymentUID {
		return true, refuse(cometv1alpha1.ReleaseReasonNotLeftBehind,
			"no failed release or withdrawal left it Degraded or split, no drift restore left it Degraded at its last epoch, and the repair would change it; "+
				"name it with its committed revision, or leave it out")
	}
	if e.Cause == cometv1alpha1.LeftBehindSplit {
		switch {
		case e.Revision == "":
			return true, refuse(cometv1alpha1.ReleaseReasonNotRepairable,
				"%s left it in a split failure domain on no revision that a release can take it to; bring its element back to Managed through Baseline, which deals with it", e.by.Name)
		case !committedBefore(journal, d, target.Revision, target.ActivationDependencyDigest):
			return true, notCommittedBefore(refuse, d, target)
		case target.Revision != e.Revision || target.ActivationDependencyDigest != e.ActivationDependencyDigest:
			return true, refuse(cometv1alpha1.ReleaseReasonRepairMismatch,
				"%s left it in a split failure domain, which revision %s makes whole again", e.by.Name, e.Revision)
		}

		return true, nil
	}
	// After a failed withdrawal the committed revision originates the
	// withdrawn prefix, so the repair may drop it instead.
	if withdraws(e.by) && c != nil && target.Revision != c.revision {
		return true, onlyDrops(d, objects, refuse)
	}
	switch {
	case !committedBefore(journal, d, target.Revision, target.ActivationDependencyDigest):
		return true, notCommittedBefore(refuse, d, target)
	case c == nil || c.revision != target.Revision || c.digest != target.ActivationDependencyDigest:
		return true, refuse(cometv1alpha1.ReleaseReasonRepairMismatch, "%s left it Degraded, and a repair takes it to the revision it has committed", e.by.Name)
	case !target.Reactivate:
		return true, refuse(cometv1alpha1.ReleaseReasonRepairMismatch,
			"%s left it Degraded, and a repair of its committed revision %s sets reactivate to promote it as a new epoch", e.by.Name, c.revision)
	}

	return true, nil
}

func notCommittedBefore(refuse func(reason, format string, args ...any) error, d *cometv1alpha1.ConfigDeployment, target *cometv1alpha1.ReleaseTarget) error {
	return refuse(cometv1alpha1.ReleaseReasonNotCommitted,
		"its journal records no commit of revision %s under deployment UID %s above epoch %d, when it last moved to Managed, so a repair cannot take it there",
		target.Revision, d.UID, d.Spec.ManagedFromEpoch)
}

// onlyDrops returns a targetError unless the target's revision differs from the
// committed one only by originating none of the deployment's revoked prefixes.
func onlyDrops(d *cometv1alpha1.ConfigDeployment, objects *targetObjects, refuse func(reason, format string, args ...any) error) error {
	revision, previous := objects.revision, objects.previous
	var revoked []string
	if d.Spec.Recovery != nil {
		revoked = d.Spec.Recovery.RevokedPrefixes
	}
	switch {
	case previous == nil:
		return refuse(cometv1alpha1.ReleaseReasonRevisionNotFound, "its committed revision %s does not exist", committed(d).revision)
	case previous.Spec.Target != revision.Spec.Target:
		return refuse(cometv1alpha1.ReleaseReasonNotOnlyWithdrawal, "its hardware was replaced since it committed revision %s", previous.Name)
	case previous.Spec.Platform != revision.Spec.Platform:
		return refuse(cometv1alpha1.ReleaseReasonNotOnlyWithdrawal, "revision %s is for platform %s with semantics version %s, and committed revision %s for %s with %s",
			revision.Name, revision.Spec.Platform.Name, revision.Spec.Platform.SemanticsVersion, previous.Name, previous.Spec.Platform.Name, previous.Spec.Platform.SemanticsVersion)
	}
	prefix, err := originatedWithin(revision, revoked)
	if err != nil {
		return err
	}
	if prefix != "" {
		return refuse(cometv1alpha1.ReleaseReasonRevokedPrefix, "revision %s originates %s, which is revoked there", revision.Name, prefix)
	}
	changed, err := changedBeside(previous, revision, revoked)
	if err != nil {
		return err
	}
	if changed != "" {
		return refuse(cometv1alpha1.ReleaseReasonNotOnlyWithdrawal,
			"revision %s changes %s, compared with committed revision %s, in more than the revoked prefixes; a repair after a failed withdrawal only stops originating them",
			revision.Name, changed, previous.Name)
	}

	return nil
}

// repairNotReady returns why the element of a member that a repair changes
// cannot take it yet, or "".
func repairNotReady(name string, element *cometv1alpha1.NetworkElement) string {
	for _, need := range []struct{ condition, what string }{
		{cometv1alpha1.NetworkElementReachable, "is not Reachable"},
		{cometv1alpha1.NetworkElementIdentityVerified, "has no verified identity (IdentityVerified)"},
		{cometv1alpha1.NetworkElementOutOfBandManagement, "is not managed out of band (OutOfBandManagement)"},
	} {
		if element == nil || !meta.IsStatusConditionTrue(element.Status.Conditions, need.condition) {
			return fmt.Sprintf("network element %s %s, and a repair changes only an element that is Reachable, IdentityVerified and managed out of band", name, need.what)
		}
	}

	return ""
}

// repairAuthorization returns the repair as it promotes a member that a Split
// left behind: like the return it replaces, it revokes again the prefixes the
// failed release restored.
func repairAuthorization(release *cometv1alpha1.ReleaseAuthorization, entry leftBehind) *cometv1alpha1.ReleaseAuthorization {
	if entry.Cause != cometv1alpha1.LeftBehindSplit || len(entry.by.Spec.RestoredPrefixes) == 0 {
		return release
	}
	repairing := release.DeepCopy()
	repairing.Spec.WithdrawnPrefixes = slices.Clone(entry.by.Spec.RestoredPrefixes)

	return repairing
}

// blockingWithdrawal returns an emergency withdrawal that the release waits for
// before it promotes, or nil. A repair waits only for one that is running: it
// repairs what failed ones left behind.
func blockingWithdrawal(release *cometv1alpha1.ReleaseAuthorization, authorizations []cometv1alpha1.ReleaseAuthorization) *cometv1alpha1.ReleaseAuthorization {
	if !repairs(release) {
		return outstandingWithdrawal(authorizations)
	}
	for i := range authorizations {
		if a := &authorizations[i]; withdraws(a) && running(a) {
			return a
		}
	}

	return nil
}

// stopOthers stops a repair's domains in progress where they are. A repair
// returns nothing, and a release never ends with a domain in progress.
func stopOthers(release *cometv1alpha1.ReleaseAuthorization) {
	for i := range release.Status.Domains {
		if d := &release.Status.Domains[i]; d.Phase == cometv1alpha1.DomainPhaseInProgress {
			d.Phase = cometv1alpha1.DomainPhaseStopped
		}
	}
}

// stopRepair ends a repair at the member of a domain that failed. A repair
// returns nothing and is not retried.
func stopRepair(release *cometv1alpha1.ReleaseAuthorization, domain *cometv1alpha1.DomainStatus, member, why string, now time.Time,
	deployments map[string]*cometv1alpha1.ConfigDeployment) {
	domain.FailedMember = member
	domain.Phase = cometv1alpha1.DomainPhaseStopped
	stopOthers(release)
	fail(release, now, deployments, cometv1alpha1.ReleaseReasonRepairFailed,
		fmt.Sprintf("failure domain %s: %s; the repair stops there, returns nothing and is not retried", keyOf(domain), why))
}

// checkRepair returns a targetError if a repair that is to start cannot repair
// its targets, or changes none.
func (r *releaseReconciler) checkRepair(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization, authorizations []cometv1alpha1.ReleaseAuthorization) error {
	changes := 0
	for _, target := range sortedTargets(release) {
		objects, err := r.targetObjects(ctx, release.Namespace, target)
		if err != nil {
			return err
		}
		journal, err := r.journal(ctx, release.Namespace, target.Deployment)
		if err != nil {
			return err
		}
		changed, err := checkRepairTarget(target, objects, journal, repairEntries(objects.deployment, authorizations))
		if err != nil {
			return err
		}
		if changed {
			changes++
		}
	}
	if changes == 0 {
		return &targetError{cometv1alpha1.ReleaseReasonNothingToRepair,
			"the repair changes no member that a failed release or withdrawal left behind, or that a drift restore left Degraded"}
	}

	return nil
}

// repairStep checks a repair's target again before its promotion. It returns
// the authorization to promote it under, or why it waits.
func (r *releaseReconciler) repairStep(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget,
	objects *targetObjects, authorizations []cometv1alpha1.ReleaseAuthorization) (*cometv1alpha1.ReleaseAuthorization, string, error) {
	entries := repairEntries(objects.deployment, authorizations)
	journal, err := r.journal(ctx, release.Namespace, target.Deployment)
	if err != nil {
		return nil, "", err
	}
	if _, err := checkRepairTarget(target, objects, journal, entries); err != nil {
		return nil, "", err
	}
	if why := repairNotReady(target.Deployment, objects.element); why != "" {
		return nil, why, nil
	}
	entry := entries[target.Deployment]
	if entry.Cause == cometv1alpha1.LeftBehindSplit {
		if err := originatesRestored(entry.by, target, objects, "the repair"); err != nil {
			return nil, "", err
		}
	}

	return repairAuthorization(release, entry), "", nil
}

func (r *releaseReconciler) journal(ctx context.Context, namespace, element string) (*cometv1alpha1.ActivationJournal, error) {
	return find[cometv1alpha1.ActivationJournal](ctx, r.live, client.ObjectKey{Namespace: namespace, Name: element})
}

// elements returns the namespace's network elements by name.
func (r *releaseReconciler) elements(ctx context.Context, namespace string) (map[string]*cometv1alpha1.NetworkElement, error) {
	var list cometv1alpha1.NetworkElementList
	if err := r.live.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list network elements: %w", err)
	}
	elements := make(map[string]*cometv1alpha1.NetworkElement, len(list.Items))
	for i := range list.Items {
		elements[list.Items[i].Name] = &list.Items[i]
	}

	return elements, nil
}
