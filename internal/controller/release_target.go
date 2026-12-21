// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// commit is an epoch the agent committed.
type commit struct {
	epoch            int64
	revision, digest string
}

// committed returns the last epoch committed since the deployment last moved
// to Managed, or nil. The baseline can have changed the element after an
// earlier one. An epoch above the deployment's own was counted under another
// deployment.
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

	// epochRefused will never be accepted, so nothing was applied.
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

// activating reports whether the deployment has an epoch in flight, under any
// authorization.
func activating(d *cometv1alpha1.ConfigDeployment) bool {
	return d.Spec.ActivationEpoch > 0 && activeOutcome(d).inFlight()
}

// targetState is where one target of a release stands.
type targetState int

const (
	// targetWaiting has not been promoted under the release.
	targetWaiting targetState = iota
	targetActivating
	targetCommitted
	targetFailed
)

// stateOf reads a target's state from its deployment, which is nil if there is
// none.
func stateOf(d *cometv1alpha1.ConfigDeployment, release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget) targetState {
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
	// A target that asks for a new epoch gets one on the revision it has.
	if !target.Reactivate && !target.Retire {
		if c := committed(d); c != nil && c.epoch == d.Spec.ActivationEpoch && c.revision == target.Revision && c.digest == target.ActivationDependencyDigest {
			return targetCommitted
		}
	}

	return targetWaiting
}

func promotedUnder(d *cometv1alpha1.ConfigDeployment, release *cometv1alpha1.ReleaseAuthorization) bool {
	return d.Spec.AuthorizationRef != nil && d.Spec.AuthorizationRef.UID == string(release.UID)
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

// running reports whether a release may promote its targets.
func running(release *cometv1alpha1.ReleaseAuthorization) bool {
	return release.Spec.Type == cometv1alpha1.ReleaseTypeRelease &&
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
// deployment, or returns "". It holds a failed target's too, until the release
// records the failure: another candidate is a new generation of the deployment,
// for which the agent has not reported its refusal.
func heldRevision(d *cometv1alpha1.ConfigDeployment, releases []cometv1alpha1.ReleaseAuthorization) string {
	for i := range releases {
		release := &releases[i]
		if !running(release) {
			continue
		}
		for j := range release.Spec.Deployments {
			target := &release.Spec.Deployments[j]
			if target.Deployment != d.Name || target.DeploymentUID != string(d.UID) {
				continue
			}
			if stateOf(d, release, target) != targetCommitted {
				return target.Revision
			}
		}
	}

	return ""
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
	revision   *cometv1alpha1.ConfigRevision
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
	case element == nil:
		return refuse(cometv1alpha1.ReleaseReasonElementNotActive, "its network element does not exist")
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
	if d.Spec.Recovery != nil {
		prefix, err := originatedWithin(revision, d.Spec.Recovery.RevokedPrefixes)
		if err != nil {
			return err
		}
		if prefix != "" {
			return refuse(cometv1alpha1.ReleaseReasonRevokedPrefix, "revision %s originates %s, which is revoked there", revision.Name, prefix)
		}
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

	return nil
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
	if len(prefixes) == 0 {
		return "", nil
	}
	var covers []netip.Prefix
	for _, p := range prefixes {
		cover, err := netip.ParsePrefix(p)
		if err != nil {
			return "", fmt.Errorf("parse revoked prefix: %w", err)
		}
		covers = append(covers, cover.Masked())
	}
	networks, err := revisionSpecs[cometv1alpha1.BGPNetworkSpec](revision, "BGPNetwork")
	if err != nil {
		return "", err
	}
	for _, network := range networks {
		for _, originated := range network.spec.Prefixes {
			p, err := netip.ParsePrefix(string(originated))
			if err != nil {
				return "", fmt.Errorf("parse a prefix of BGPNetwork %s: %w", network.name, err)
			}
			if slices.ContainsFunc(covers, func(cover netip.Prefix) bool { return cover.Bits() <= p.Bits() && cover.Contains(p.Addr()) }) {
				return string(originated), nil
			}
		}
	}

	return "", nil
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
