// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/revisions"
)

// commit is an epoch the agent committed.
type commit struct {
	epoch            int64
	revision, digest string
}

// committed returns the last epoch committed since the deployment last moved
// to Managed, or nil. The baseline can have changed the element after an
// earlier one. The agent reports no commit of an earlier deployment, whose
// epochs were counted apart, so one above the deployment's own is not trusted.
func committed(d *cometv1alpha1.ConfigDeployment) *commit {
	s := &d.Status
	if s.AppliedEpoch <= d.Spec.ManagedFromEpoch || s.AppliedEpoch > d.Spec.ActivationEpoch {
		return nil
	}

	return &commit{epoch: s.AppliedEpoch, revision: s.AppliedRevision, digest: s.AppliedDigest}
}

// epochOutcome is what became of a deployment's active epoch.
type epochOutcome int

const (
	// epochActivating has no outcome yet. It includes an epoch the agent has
	// not accepted for a reason that can pass, such as a pause.
	epochActivating epochOutcome = iota

	epochCommitted

	// epochRefused will never be accepted, so nothing was applied. It also
	// covers an epoch the agent accepted and recovered without ever sending
	// it (status.epochs[].notSent).
	epochRefused

	// epochRecovering failed, and the agent is still restoring the element.
	epochRecovering

	// epochRecovered failed, and the element is back on the recovery target.
	epochRecovered

	// epochDegraded failed, and the element is on no confirmed revision.
	epochDegraded

	// epochAbandoned was activating when the element left Managed.
	epochAbandoned
)

// inFlight reports whether the element can still change under the epoch.
func (o epochOutcome) inFlight() bool { return o == epochActivating || o == epochRecovering }

// safe reports whether the epoch left nothing that a repair has to deal with.
func (o epochOutcome) safe() bool { return !o.inFlight() && o != epochDegraded }

// activeOutcome reads the outcome of the active epoch, which is above zero,
// from the epochs the agent reports. It never looks at a Ready condition, which
// a lost session clears.
func activeOutcome(d *cometv1alpha1.ConfigDeployment) epochOutcome {
	spec, status := &d.Spec, &d.Status
	if status.AppliedEpoch == spec.ActivationEpoch && status.AppliedRevision == activeRevision(d) && status.AppliedDigest == spec.ActivationDependencyDigest {
		return epochCommitted
	}
	if spec.ActivationEpoch <= spec.ManagedFromEpoch || handedBack(d) {
		return epochAbandoned
	}
	i := slices.IndexFunc(status.Epochs, func(e cometv1alpha1.EpochStatus) bool { return e.Epoch == spec.ActivationEpoch })
	if i < 0 {
		if refused(d) {
			return epochRefused
		}

		return epochActivating
	}
	switch status.Epochs[i].Stage {
	case cometv1alpha1.ActivationStageApplyFailed:
		return epochRecovering
	case cometv1alpha1.ActivationStageRecovered:
		if status.Epochs[i].NotSent {
			// The agent never sent the epoch, and recovery sent nothing for
			// it, so it changed nothing on the element, as a refused one does.
			return epochRefused
		}
		if r := spec.Recovery; r != nil && r.TargetRevisionRef != nil && r.TargetRevisionRef.Name == status.AppliedRevision {
			return epochRecovered
		}

		return epochDegraded
	case cometv1alpha1.ActivationStageDegraded:
		return epochDegraded
	default:
		return epochActivating
	}
}

// notSent reports whether the agent recovered the active epoch without ever
// sending it.
func notSent(d *cometv1alpha1.ConfigDeployment) bool {
	i := slices.IndexFunc(d.Status.Epochs, func(e cometv1alpha1.EpochStatus) bool { return e.Epoch == d.Spec.ActivationEpoch })

	return i >= 0 && d.Status.Epochs[i].NotSent && d.Status.Epochs[i].Stage == cometv1alpha1.ActivationStageRecovered
}

func activeRevision(d *cometv1alpha1.ConfigDeployment) string {
	if d.Spec.ActiveRevisionRef == nil {
		return ""
	}

	return d.Spec.ActiveRevisionRef.Name
}

// handedBack reports whether the agent has stopped writing the element because
// the deployment left Managed.
func handedBack(d *cometv1alpha1.ConfigDeployment) bool {
	effective := d.Status.EffectiveSource

	return d.Spec.Source != cometv1alpha1.ConfigSourceManaged && effective != "" && effective != cometv1alpha1.ConfigSourceManaged
}

// refused reports whether the agent refused the active epoch for good. The
// agent accepts no epoch after it reports one of these reasons for it. Every
// other reason, such as a pause, can pass.
func refused(d *cometv1alpha1.ConfigDeployment) bool {
	accepted := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionAccepted)
	if accepted == nil || accepted.Status != metav1.ConditionFalse || accepted.ObservedGeneration != d.Generation {
		return false
	}

	return d.Status.AppliedEpoch != d.Spec.ActivationEpoch &&
		(accepted.Reason == cometv1alpha1.DeploymentReasonPromotionRefused || accepted.Reason == cometv1alpha1.DeploymentReasonDigestMismatch)
}

// targetState is where one target of a release stands.
type targetState int

const (
	// targetWaiting has not been promoted under the release.
	targetWaiting targetState = iota
	targetActivating
	targetCommitted

	// targetSuperseded committed the revision of an emergency withdrawal that
	// started after the release, which leaves it alone.
	targetSuperseded

	targetFailed
)

// stateOf reads a target's state from its deployment, which is nil if there is
// none, and from the installation's authorizations.
func stateOf(d *cometv1alpha1.ConfigDeployment, release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget,
	authorizations []cometv1alpha1.ReleaseAuthorization) targetState {
	if d == nil || string(d.UID) != target.DeploymentUID {
		return targetFailed
	}
	if promotedUnder(d, release) {
		switch activeOutcome(d) {
		case epochCommitted:
			return targetCommitted
		case epochActivating:
			return targetActivating
		default:
			return targetFailed
		}
	}
	if supersededTarget(d, release, authorizations) {
		return targetSuperseded
	}
	// A repair leaves a member alone that runs the revision it names.
	if repairs(release) && keeps(d, target) {
		return targetCommitted
	}
	// A target that asks for a new epoch gets one on the revision it has. So
	// does a withdrawal's, because its promotion also revokes the prefixes, and
	// a restoring release's, because its promotion lifts them.
	if !target.Reactivate && !target.Retire && !withdraws(release) && len(release.Spec.RestoredPrefixes) == 0 {
		if c := committed(d); c != nil && c.epoch == d.Spec.ActivationEpoch && c.revision == target.Revision && c.digest == target.ActivationDependencyDigest {
			return targetCommitted
		}
	}

	return targetWaiting
}

func promotedUnder(d *cometv1alpha1.ConfigDeployment, release *cometv1alpha1.ReleaseAuthorization) bool {
	return d.Spec.AuthorizationRef != nil && d.Spec.AuthorizationRef.UID == string(release.UID)
}

// orphaned reports whether the deployment's active epoch was promoted under an
// authorization that is no longer in authorizations, such as a DriftRestore an
// operator deleted. The deployment still names it by UID.
func orphaned(d *cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization) bool {
	return d.Spec.AuthorizationRef != nil && d.Spec.AuthorizationRef.UID != "" &&
		!slices.ContainsFunc(authorizations, func(a cometv1alpha1.ReleaseAuthorization) bool { return promotedUnder(d, &a) })
}

// supersededTarget reports whether the deployment is on the revision of an
// emergency withdrawal that started after the release. If the withdrawal's
// epoch did not commit, the release still has the target to deal with.
func supersededTarget(d *cometv1alpha1.ConfigDeployment, release *cometv1alpha1.ReleaseAuthorization, authorizations []cometv1alpha1.ReleaseAuthorization) bool {
	return promotedByLaterWithdrawal(d, release, authorizations) && activeOutcome(d) == epochCommitted
}

// promotedByLaterWithdrawal reports whether the deployment's last promotion was
// under an emergency withdrawal that started after the release, whatever its
// outcome. It cannot tell once that withdrawal is deleted.
func promotedByLaterWithdrawal(d *cometv1alpha1.ConfigDeployment, release *cometv1alpha1.ReleaseAuthorization, authorizations []cometv1alpha1.ReleaseAuthorization) bool {
	if withdraws(release) || release.Status.StartedAt == nil {
		return false
	}

	return slices.ContainsFunc(authorizations, func(other cometv1alpha1.ReleaseAuthorization) bool {
		return withdraws(&other) && promotedUnder(d, &other) && release.Status.StartedAt.Before(other.Status.StartedAt)
	})
}

// checkSequence returns a targetError if the deployment has a release sequence
// at or above the Release's own, so that an older release cannot run after a
// newer one, even once the newer one is deleted. It passes when:
//
//   - the authorization is an EmergencyWithdrawal, whose sequence cancels
//     nothing, or a DriftRestore;
//   - the release made the deployment's last promotion, so it can return a
//     member to its previous revision;
//   - the release has started and an emergency withdrawal that started after
//     it made that promotion. A Release starts only while every target is
//     below its sequence and no other Release can start beside it, so only a
//     withdrawal can have raised the sequence since.
//
// Call it before every promotion under a Release, and before one starts.
func checkSequence(d *cometv1alpha1.ConfigDeployment, release *cometv1alpha1.ReleaseAuthorization, authorizations []cometv1alpha1.ReleaseAuthorization) error {
	switch {
	case release.Spec.Type != cometv1alpha1.ReleaseTypeRelease,
		d.Spec.ReleaseSequence < release.Spec.Sequence,
		promotedUnder(d, release),
		promotedByLaterWithdrawal(d, release, authorizations):
		return nil
	}

	return &targetError{cometv1alpha1.ReleaseReasonSuperseded, fmt.Sprintf(
		"deployment %s: it was promoted under release sequence %d, at or above this release's %d, and sequences only rise",
		d.Name, d.Spec.ReleaseSequence, release.Spec.Sequence)}
}

// startTime returns the start time of an authorization that starts now. It is
// after that of every other one, so that start times give the order whatever
// their resolution of one second and the clocks of the replicas make of it.
func startTime(now time.Time, authorizations []cometv1alpha1.ReleaseAuthorization) metav1.Time {
	start := now.Truncate(time.Second)
	for i := range authorizations {
		if other := authorizations[i].Status.StartedAt; other != nil && !start.After(other.Time) {
			start = other.Add(time.Second)
		}
	}

	return metav1.NewTime(start)
}

func withdraws(release *cometv1alpha1.ReleaseAuthorization) bool {
	return release.Spec.Type == cometv1alpha1.ReleaseTypeEmergencyWithdrawal
}

// recovered reports whether a failed release left nothing to repair at a
// target. A deployment that is gone, recreated or handed back counts: its
// element reaches Managed again only through a NoChange diff.
func recovered(d *cometv1alpha1.ConfigDeployment, release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget) bool {
	if d == nil || string(d.UID) != target.DeploymentUID || !promotedUnder(d, release) {
		return true
	}

	return activeOutcome(d).safe()
}

// running reports whether a Release or an EmergencyWithdrawal may promote its
// targets.
func running(release *cometv1alpha1.ReleaseAuthorization) bool {
	return release.Spec.Type != cometv1alpha1.ReleaseTypeDriftRestore &&
		(release.Status.Phase == cometv1alpha1.ReleasePhaseStarted || release.Status.Phase == cometv1alpha1.ReleasePhaseUnknown)
}

// started reports whether a release has ever started.
func started(release *cometv1alpha1.ReleaseAuthorization) bool {
	switch release.Status.Phase {
	case "", cometv1alpha1.ReleasePhasePending, cometv1alpha1.ReleasePhaseCancelled:
		return false
	default:
		return true
	}
}

// heldRevision names the revision a running release still wants on the
// deployment, or returns "". An emergency withdrawal goes before a release.
//
// An epoch without a commit goes before both, and a failed one keeps its
// revision until its release records the failure. Another candidate is a new
// generation of the deployment, for which the agent may report a refusal no
// more, and both authorizations would wait for that epoch forever.
func heldRevision(d *cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization) string {
	var byWithdrawal, byRelease string
	for i := range authorizations {
		release := &authorizations[i]
		if !running(release) {
			continue
		}
		// A failure domain that returns holds its members' previous
		// revisions. No withdrawal promotes them meanwhile.
		if back := returnRevision(d, release); back != "" {
			return back
		}
		for j := range release.Spec.Deployments {
			target := &release.Spec.Deployments[j]
			if target.Deployment != d.Name || target.DeploymentUID != string(d.UID) {
				continue
			}
			switch state := stateOf(d, release, target, authorizations); {
			case state == targetActivating || state == targetFailed:
				return target.Revision
			case state != targetWaiting:
			case withdraws(release):
				byWithdrawal = target.Revision
			default:
				byRelease = target.Revision
			}
		}
	}

	return cmp.Or(byWithdrawal, byRelease)
}

// targetError is why a target cannot be promoted. Its reason goes in the
// release's Progressing condition.
type targetError struct{ reason, message string }

func (e *targetError) Error() string { return e.reason + ": " + e.message }

// targetObjects are the objects a target's promotion depends on, each nil if it
// does not exist.
type targetObjects struct {
	deployment *cometv1alpha1.ConfigDeployment
	enrollment *cometv1alpha1.Enrollment
	element    *cometv1alpha1.NetworkElement
	// revision is the one to promote, and previous the one last committed.
	revision, previous *cometv1alpha1.ConfigRevision
}

// checkTarget returns a targetError if the target cannot be promoted, whether
// or not it is staged.
func checkTarget(release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget, objects *targetObjects) error {
	refuse := func(reason, format string, args ...any) error {
		return &targetError{reason, fmt.Sprintf("deployment %s: ", target.Deployment) + fmt.Sprintf(format, args...)}
	}
	d, enrollment, element, revision := objects.deployment, objects.enrollment, objects.element, objects.revision
	switch {
	case d == nil:
		return refuse(cometv1alpha1.ReleaseReasonDeploymentNotFound, "it does not exist")
	case string(d.UID) != target.DeploymentUID:
		return refuse(cometv1alpha1.ReleaseReasonDeploymentRecreated, "its UID is %s, and the release names %s", d.UID, target.DeploymentUID)
	case d.Spec.Source != cometv1alpha1.ConfigSourceManaged:
		return refuse(cometv1alpha1.ReleaseReasonDeploymentNotManaged, "it is on %s, not Managed", d.Spec.Source)
	// The controller copies the enrollment into the deployment, which can
	// still be to come.
	case enrollment == nil || !enrollment.DeletionTimestamp.IsZero():
		return refuse(cometv1alpha1.ReleaseReasonDeploymentPaused, "its enrollment is gone, which pauses it")
	case enrollment.Spec.Source != cometv1alpha1.ConfigSourceManaged:
		return refuse(cometv1alpha1.ReleaseReasonDeploymentNotManaged, "its enrollment moves it to %s", enrollment.Spec.Source)
	case d.Spec.Paused || enrollment.Spec.Paused:
		return refuse(cometv1alpha1.ReleaseReasonDeploymentPaused, "it is paused")
	case d.Spec.Recovery != nil && d.Spec.Recovery.Retired:
		return refuse(cometv1alpha1.ReleaseReasonDeploymentRetired, "it is retired")
	case element == nil || !element.DeletionTimestamp.IsZero():
		return refuse(cometv1alpha1.ReleaseReasonElementNotActive, "its network element does not exist or is being deleted")
	case element.Spec.Lifecycle != cometv1alpha1.LifecycleActive:
		return refuse(cometv1alpha1.ReleaseReasonElementNotActive, "its network element is %s, not Active", element.Spec.Lifecycle)
	case revision == nil:
		return refuse(cometv1alpha1.ReleaseReasonRevisionNotFound, "revision %s does not exist", target.Revision)
	case revision.Spec.Target != revisionTarget(element) || revision.Spec.Target.UID != d.Spec.NetworkElementRef.UID:
		return refuse(cometv1alpha1.ReleaseReasonRevisionOfAnother, "revision %s is for element %s with UID %s and serial %s",
			revision.Name, revision.Spec.Target.Name, revision.Spec.Target.UID, revision.Spec.Target.Serial)
	case revision.Spec.ActivationDependencyDigest != target.ActivationDependencyDigest:
		return refuse(cometv1alpha1.ReleaseReasonDigestMismatch, "revision %s has digest %s, and the release names %s",
			revision.Name, revision.Spec.ActivationDependencyDigest, target.ActivationDependencyDigest)
	}
	if target.Reactivate {
		if c := committed(d); c == nil || c.revision != target.Revision || c.digest != target.ActivationDependencyDigest {
			return refuse(cometv1alpha1.ReleaseReasonNotCommitted, "it does not have revision %s committed, so it cannot reactivate it", target.Revision)
		}
	}
	if err := checkRestored(release, d, refuse); err != nil {
		return err
	}
	// A withdrawn prefix is checkWithdrawal's to report.
	prefix, err := originatedWithin(revision, keptRevoked(d, release))
	if err != nil {
		return err
	}
	if prefix != "" {
		return refuse(cometv1alpha1.ReleaseReasonRevokedPrefix, "revision %s originates %s, which is revoked there", revision.Name, prefix)
	}
	if manifest := release.Spec.InputManifest; len(manifest) > 0 {
		pinned := inputDigests(manifest)
		for _, input := range revision.Spec.Inputs {
			if digest, ok := pinned[inputKey{input.Kind, input.Name}]; !ok || digest != input.Digest {
				return refuse(cometv1alpha1.ReleaseReasonInputMismatch, "revision %s has input %s/%s with digest %s, and the input manifest does not",
					revision.Name, input.Kind, input.Name, input.Digest)
			}
		}
	}
	if withdraws(release) {
		return checkWithdrawal(release, objects, refuse)
	}

	return nil
}

// checkRestored returns a targetError unless the deployment lists every prefix
// the release restores as a revoked entry. A prefix inside an entry does not
// count, because only a whole entry is lifted.
//
// That is checked only before the release starts. After that no other Release
// runs and a withdrawal only adds entries, so a deployment that no longer lists
// a restored prefix had it lifted by this release. That holds even once another
// authorization has promoted the deployment since, which takes the target out
// of promotedUnder and lets the release promote it again. Once it has started,
// checkRevokedSince applies instead.
func checkRestored(release *cometv1alpha1.ReleaseAuthorization, d *cometv1alpha1.ConfigDeployment, refuse func(reason, format string, args ...any) error) error {
	if len(release.Spec.RestoredPrefixes) == 0 {
		return nil
	}
	if started(release) {
		return checkRevokedSince(release, d, refuse)
	}
	var revoked []string
	if d.Spec.Recovery != nil {
		revoked = d.Spec.Recovery.RevokedPrefixes
	}
	covers, err := parsePrefixes(revoked)
	if err != nil {
		return err
	}
	for _, restored := range release.Spec.RestoredPrefixes {
		if slices.ContainsFunc(revoked, func(entry string) bool { return samePrefix(entry, restored) }) {
			continue
		}
		p, err := netip.ParsePrefix(restored)
		if err != nil {
			return fmt.Errorf("parse a restored prefix: %w", err)
		}
		for i, cover := range covers {
			if within(p, []netip.Prefix{cover}) {
				return refuse(cometv1alpha1.ReleaseReasonPrefixNotRevoked,
					"it has not revoked %s, which is inside revoked %s; only a whole revoked entry can be restored", restored, revoked[i])
			}
		}

		return refuse(cometv1alpha1.ReleaseReasonPrefixNotRevoked, "it has not revoked %s, so the release cannot restore it there", restored)
	}

	return nil
}

// checkRevokedSince returns a targetError if the deployment revoked a prefix the
// started release restores at an epoch after the one it had when the release
// started. The record is on the deployment, so it holds after the withdrawal
// that revoked it is deleted. A missing start epoch or record refuses too.
func checkRevokedSince(release *cometv1alpha1.ReleaseAuthorization, d *cometv1alpha1.ConfigDeployment, refuse func(reason, format string, args ...any) error) error {
	if d.Spec.Recovery == nil {
		return nil
	}
	i := slices.IndexFunc(release.Status.StartEpochs, func(e cometv1alpha1.StartEpoch) bool { return e.Deployment == d.Name })
	for _, restored := range release.Spec.RestoredPrefixes {
		j := slices.IndexFunc(d.Spec.Recovery.RevokedPrefixes, func(entry string) bool { return samePrefix(entry, restored) })
		if j < 0 {
			continue
		}
		entry := d.Spec.Recovery.RevokedPrefixes[j]
		if i < 0 {
			return refuse(cometv1alpha1.ReleaseReasonPrefixWithdrawnSince,
				"the release recorded no activation epoch for it when it started, so it cannot tell whether %s was revoked since", entry)
		}
		start := release.Status.StartEpochs[i].Epoch
		k := slices.IndexFunc(d.Spec.Recovery.Revocations, func(r cometv1alpha1.Revocation) bool { return r.Prefix == entry })
		switch {
		case k < 0:
			return refuse(cometv1alpha1.ReleaseReasonPrefixWithdrawnSince, "it records no epoch at which it revoked %s, so the release cannot tell whether that was after it started", entry)
		case d.Spec.Recovery.Revocations[k].Epoch > start:
			return refuse(cometv1alpha1.ReleaseReasonPrefixWithdrawnSince,
				"it revoked %s at epoch %d, after the release started at epoch %d; cut a new release to restore it", entry, d.Spec.Recovery.Revocations[k].Epoch, start)
		}
	}

	return nil
}

// checkWithdrawnSince returns a targetError if an EmergencyWithdrawal that
// started after the release withdraws a prefix the release restores at the
// target's deployment. Lifting it would undo the newer decision, whether or not
// that withdrawal reached the deployment.
func checkWithdrawnSince(release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget, authorizations []cometv1alpha1.ReleaseAuthorization) error {
	if len(release.Spec.RestoredPrefixes) == 0 || release.Status.StartedAt == nil {
		return nil
	}
	for i := range authorizations {
		other := &authorizations[i]
		// Start times are kept to the second. A release starts only while no
		// withdrawal is outstanding, so one that starts in the same second
		// started after it.
		if !withdraws(other) || other.Status.StartedAt == nil || other.Status.StartedAt.Before(release.Status.StartedAt) {
			continue
		}
		if !slices.ContainsFunc(other.Spec.Deployments, func(t cometv1alpha1.ReleaseTarget) bool {
			return t.Deployment == target.Deployment && t.DeploymentUID == target.DeploymentUID
		}) {
			continue
		}
		for _, restored := range release.Spec.RestoredPrefixes {
			if slices.ContainsFunc(other.Spec.WithdrawnPrefixes, func(withdrawn string) bool { return samePrefix(withdrawn, restored) }) {
				return &targetError{cometv1alpha1.ReleaseReasonPrefixWithdrawnSince,
					fmt.Sprintf("deployment %s: emergency withdrawal %s, which started after this release, withdraws %s there; cut a new release to restore it",
						target.Deployment, other.Name, restored)}
			}
		}
	}

	return nil
}

// checkWithdrawal returns a targetError unless promoting the target only
// withdraws the prefixes the authorization names.
func checkWithdrawal(release *cometv1alpha1.ReleaseAuthorization, objects *targetObjects, refuse func(reason, format string, args ...any) error) error {
	d, revision, previous := objects.deployment, objects.revision, objects.previous
	switch last := committed(d); {
	case last == nil:
		return refuse(cometv1alpha1.ReleaseReasonNotCommitted, "it has no committed revision to compare the withdrawal with")
	case activeOutcome(d) == epochDegraded:
		return refuse(cometv1alpha1.ReleaseReasonDeploymentDegraded, "epoch %d left its element on no confirmed revision", d.Spec.ActivationEpoch)
	case previous == nil:
		return refuse(cometv1alpha1.ReleaseReasonRevisionNotFound, "its committed revision %s does not exist", last.revision)
	case previous.Spec.Target != revision.Spec.Target:
		return refuse(cometv1alpha1.ReleaseReasonNotOnlyWithdrawal, "its hardware was replaced since it committed revision %s", previous.Name)
	// Another platform or semantics version can render everything differently.
	case previous.Spec.Platform != revision.Spec.Platform:
		return refuse(cometv1alpha1.ReleaseReasonNotOnlyWithdrawal, "revision %s is for platform %s with semantics version %s, and committed revision %s for %s with %s",
			revision.Name, revision.Spec.Platform.Name, revision.Spec.Platform.SemanticsVersion, previous.Name, previous.Spec.Platform.Name, previous.Spec.Platform.SemanticsVersion)
	}
	if n := len(revokedPrefixes(d, release)); n > maxRevokedPrefixes {
		return refuse(cometv1alpha1.ReleaseReasonTooManyRevokedPrefixes, "it would have %d revoked prefixes, and the limit is %d", n, maxRevokedPrefixes)
	}

	withdrawn := release.Spec.WithdrawnPrefixes
	prefix, err := originatedWithin(revision, withdrawn)
	if err != nil {
		return err
	}
	if prefix != "" {
		return refuse(cometv1alpha1.ReleaseReasonPrefixNotWithdrawn, "revision %s still originates %s", revision.Name, prefix)
	}
	changed, err := changedBeside(previous, revision, withdrawn)
	if err != nil {
		return err
	}
	if changed != "" {
		return refuse(cometv1alpha1.ReleaseReasonNotOnlyWithdrawal, "revision %s changes %s, compared with committed revision %s, in more than the withdrawn prefixes; "+
			"the element's intent probably holds a change that is not committed there: put it back to that revision without the prefixes, and cut a new withdrawal",
			revision.Name, changed, previous.Name)
	}

	return nil
}

// changedBeside names an object that differs between two revisions once the
// withdrawn prefixes are taken out of both, or returns "".
func changedBeside(from, to *cometv1alpha1.ConfigRevision, withdrawn []string) (string, error) {
	before, err := configurationWithout(from, withdrawn)
	if err != nil {
		return "", err
	}
	after, err := configurationWithout(to, withdrawn)
	if err != nil {
		return "", err
	}
	var changed []string
	for name, spec := range before {
		if other, ok := after[name]; !ok || !equality.Semantic.DeepEqual(spec, other) {
			changed = append(changed, name)
		}
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			changed = append(changed, name)
		}
	}
	if len(changed) == 0 {
		return "", nil
	}

	return slices.Min(changed), nil
}

// configurationWithout returns the specs of the revision's objects by kind and
// name, without the prefixes within withdrawn. A BGPNetwork that originated
// nothing else is left out, since the schema allows none without a prefix.
func configurationWithout(revision *cometv1alpha1.ConfigRevision, withdrawn []string) (map[string]any, error) {
	covers, err := parsePrefixes(withdrawn)
	if err != nil {
		return nil, err
	}
	var config cometv1alpha1.RevisionConfiguration
	if err := json.Unmarshal(revision.Spec.Configuration.Raw, &config); err != nil {
		return nil, fmt.Errorf("decode configuration of revision %s: %w", revision.Name, err)
	}
	specs := map[string]any{}
	for _, resource := range config.Resources {
		name := resource.Kind + " " + resource.Name
		if resource.Kind != "BGPNetwork" {
			var spec any
			if err := json.Unmarshal(resource.Spec.Raw, &spec); err != nil {
				return nil, fmt.Errorf("decode %s of revision %s: %w", name, revision.Name, err)
			}
			specs[name] = spec

			continue
		}
		var network cometv1alpha1.BGPNetworkSpec
		if err := json.Unmarshal(resource.Spec.Raw, &network); err != nil {
			return nil, fmt.Errorf("decode %s of revision %s: %w", name, revision.Name, err)
		}
		kept := network.Prefixes[:0]
		for _, prefix := range network.Prefixes {
			p, err := netip.ParsePrefix(string(prefix))
			if err != nil {
				return nil, fmt.Errorf("parse a prefix of %s of revision %s: %w", name, revision.Name, err)
			}
			if !within(p, covers) {
				kept = append(kept, prefix)
			}
		}
		if len(kept) == 0 {
			continue
		}
		slices.Sort(kept)
		network.Prefixes = kept
		specs[name] = network
	}

	return specs, nil
}

// checkManifest returns a targetError if the release's input manifest lists an
// input that no target's revision has. checkTarget looks the other way.
func checkManifest(release *cometv1alpha1.ReleaseAuthorization, revisions []*cometv1alpha1.ConfigRevision) error {
	used := map[inputKey]string{}
	for _, revision := range revisions {
		for _, input := range revision.Spec.Inputs {
			used[inputKey{input.Kind, input.Name}] = input.Digest
		}
	}
	for _, input := range release.Spec.InputManifest {
		if digest, ok := used[inputKey{input.Kind, input.Name}]; !ok || digest != input.Digest {
			return &targetError{cometv1alpha1.ReleaseReasonInputMismatch,
				fmt.Sprintf("the input manifest lists %s/%s with digest %s, which no target's revision has", input.Kind, input.Name, input.Digest)}
		}
	}

	return nil
}

type inputKey struct{ kind, name string }

func inputDigests(inputs []cometv1alpha1.RevisionInput) map[inputKey]string {
	digests := make(map[inputKey]string, len(inputs))
	for _, input := range inputs {
		digests[inputKey{input.Kind, input.Name}] = input.Digest
	}

	return digests
}

// originatedWithin returns the first prefix the revision originates that is one
// of prefixes or inside one, or "".
func originatedWithin(revision *cometv1alpha1.ConfigRevision, prefixes []string) (string, error) {
	// The agent checks a return to a previous revision with the same code.
	return revisions.OriginatedWithin(revision, prefixes)
}

func parsePrefixes(prefixes []string) ([]netip.Prefix, error) {
	var parsed []netip.Prefix
	for _, s := range prefixes {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("parse a revoked or withdrawn prefix: %w", err)
		}
		parsed = append(parsed, p.Masked())
	}

	return parsed, nil
}

// within reports whether p is one of covers or inside one.
func within(p netip.Prefix, covers []netip.Prefix) bool {
	return slices.ContainsFunc(covers, func(cover netip.Prefix) bool { return cover.Bits() <= p.Bits() && cover.Contains(p.Addr()) })
}

type namedSpec[S any] struct {
	name string
	spec S
}

// revisionSpecs decodes the revision's objects of one kind, in the revision's
// order.
func revisionSpecs[S any](revision *cometv1alpha1.ConfigRevision, kind string) ([]namedSpec[S], error) {
	var config cometv1alpha1.RevisionConfiguration
	if err := json.Unmarshal(revision.Spec.Configuration.Raw, &config); err != nil {
		return nil, fmt.Errorf("decode configuration of revision %s: %w", revision.Name, err)
	}
	var specs []namedSpec[S]
	for _, resource := range config.Resources {
		if resource.Kind != kind {
			continue
		}
		s := namedSpec[S]{name: resource.Name}
		if err := json.Unmarshal(resource.Spec.Raw, &s.spec); err != nil {
			return nil, fmt.Errorf("decode %s %s of revision %s: %w", kind, resource.Name, revision.Name, err)
		}
		specs = append(specs, s)
	}

	return specs, nil
}
