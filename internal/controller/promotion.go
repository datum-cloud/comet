// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"fmt"
	"net/netip"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// maxRequiredPeers is the schema's bound on activation.requiredPeers.
const maxRequiredPeers = 128

// activationSettings returns the settings an activation of the revision runs
// with. It returns a targetError if they do not fit the schema.
func activationSettings(policy *cometv1alpha1.RolloutPolicy, revision *cometv1alpha1.ConfigRevision) (*cometv1alpha1.ActivationSettings, error) {
	settings := &cometv1alpha1.ActivationSettings{ApplyTimeoutSeconds: policy.Spec.ApplyTimeoutSeconds}
	if s := policy.Spec.StabilizationSeconds; s != nil {
		settings.StabilizationSeconds = *s
	}

	neighbors, err := revisionSpecs[cometv1alpha1.BGPNeighborSpec](revision, "BGPNeighbor")
	if err != nil {
		return nil, err
	}
	notRequired := slices.Concat(policy.Spec.OptionalPeers, policy.Spec.MaintenancePeers)
	for _, neighbor := range neighbors {
		if slices.Contains(notRequired, cometv1alpha1.RolloutObjectReference{Name: neighbor.name}) {
			continue
		}
		address, err := netip.ParseAddr(neighbor.spec.Address)
		if err != nil {
			return nil, fmt.Errorf("parse the address of BGPNeighbor %s: %w", neighbor.name, err)
		}
		settings.RequiredPeers = append(settings.RequiredPeers, address.String())
	}
	settings.RequiredPeers = sortedSet(settings.RequiredPeers)
	if n := len(settings.RequiredPeers); n > maxRequiredPeers {
		return nil, &targetError{cometv1alpha1.ReleaseReasonTooManyRequiredPeers,
			fmt.Sprintf("revision %s has %d peers that rollout policy %s requires, and the limit is %d", revision.Name, n, policy.Name, maxRequiredPeers)}
	}

	// The revision holds this element's interfaces only.
	interfaces, err := revisionSpecs[cometv1alpha1.InterfaceSpec](revision, "Interface")
	if err != nil {
		return nil, err
	}
	for _, i := range interfaces {
		if slices.Contains(policy.Spec.RequiredInterfaces, i.name) {
			settings.RequiredInterfaces = append(settings.RequiredInterfaces, string(i.spec.Name))
		}
	}
	settings.RequiredInterfaces = sortedSet(settings.RequiredInterfaces)

	return settings, nil
}

func sortedSet(values []string) []string {
	slices.Sort(values)

	return slices.Compact(values)
}

// recoveryTarget returns the commit the agent may restore if the target's
// activation fails, or nil if there is none. previous is the revision of the
// deployment's last commit, nil if it does not exist, and promoted the one to
// activate.
func recoveryTarget(d *cometv1alpha1.ConfigDeployment, target *cometv1alpha1.ReleaseTarget, promoted, previous *cometv1alpha1.ConfigRevision) (*commit, error) {
	c := committed(d)
	if c == nil || previous == nil || target.Retire || c.revision == target.Revision {
		return nil, nil
	}
	// It was made for hardware that has been replaced since.
	if previous.Spec.Target != promoted.Spec.Target {
		return nil, nil
	}
	if d.Spec.Recovery != nil {
		if prefix, err := originatedWithin(previous, d.Spec.Recovery.RevokedPrefixes); err != nil || prefix != "" {
			return nil, err
		}
	}

	return c, nil
}

// stagedNow reports whether status.staged is for the deployment and its element
// as they are now. The result must be for the deployment's current generation.
// The element can also change under it, and the agent then keeps the result and
// takes back its Staged condition. refusal is why the agent did, or "".
func stagedNow(d *cometv1alpha1.ConfigDeployment) (now bool, refusal string) {
	cond := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionStaged)
	if cond == nil || cond.ObservedGeneration != d.Generation {
		return false, ""
	}
	if cond.Status != metav1.ConditionTrue {
		// The agent's message can fill a condition, and this goes into another.
		return false, fmt.Sprintf("%s: %.4096s", cond.Reason, cond.Message)
	}

	return d.Status.ObservedGeneration == d.Generation, ""
}

// awaitingStaging returns why the target's staged revision cannot be promoted
// yet, or "" if it can.
func awaitingStaging(d *cometv1alpha1.ConfigDeployment, target *cometv1alpha1.ReleaseTarget) string {
	now, refusal := stagedNow(d)
	if refusal != "" {
		return fmt.Sprintf("the agent reports %s as not staged: %s", d.Name, refusal)
	}
	if s := d.Status.Staged; !now || s == nil || s.Revision != target.Revision || s.Digest != target.ActivationDependencyDigest {
		return fmt.Sprintf("the agent has not staged revision %s for %s as it is now", target.Revision, d.Name)
	}

	return ""
}

// promotionSpec returns the deployment's spec with the target, which is staged,
// promoted as the next epoch.
func promotionSpec(d *cometv1alpha1.ConfigDeployment, release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget,
	settings *cometv1alpha1.ActivationSettings, restore *commit) *cometv1alpha1.ConfigDeploymentSpec {
	spec := d.Spec.DeepCopy()
	spec.ActivationEpoch++
	spec.ActiveRevisionRef = &cometv1alpha1.RolloutObjectReference{Name: target.Revision}
	spec.ActivationDependencyDigest = target.ActivationDependencyDigest
	spec.RenderedDigest = d.Status.Staged.RenderedDigest
	spec.AuthorizationRef = &cometv1alpha1.ObjectIdentity{Name: release.Name, UID: string(release.UID)}
	spec.Activation = settings

	recovery := &cometv1alpha1.Recovery{Retired: target.Retire}
	if d.Spec.Recovery != nil {
		recovery.RevokedPrefixes = slices.Clone(d.Spec.Recovery.RevokedPrefixes)
	}
	if restore != nil {
		recovery.TargetRevisionRef = &cometv1alpha1.RolloutObjectReference{Name: restore.revision}
		recovery.TargetDependencyDigest = restore.digest
	}
	spec.Recovery = recovery
	if equality.Semantic.DeepEqual(recovery, &cometv1alpha1.Recovery{}) {
		spec.Recovery = nil
	}

	return spec
}

// promote activates a target that checkTarget accepts and that is staged. It
// returns a targetError if the target can never be promoted as it is. The lock
// makes the write fail if the deployment has changed since it was read, for
// example because it was paused.
func (r *releaseReconciler) promote(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget,
	objects *targetObjects, settings *cometv1alpha1.ActivationSettings) error {
	d := objects.deployment
	last := committed(d)
	if class := d.Status.Staged.Class; last == nil && class != cometv1alpha1.ChangeClassNoChange {
		return &targetError{cometv1alpha1.ReleaseReasonFirstPromotionChanges,
			fmt.Sprintf("deployment %s: revision %s is staged as %s; the first promotion on Managed has no recovery target, so it must be NoChange", d.Name, target.Revision, class)}
	}
	var previous *cometv1alpha1.ConfigRevision
	if last != nil {
		var err error
		if previous, err = find[cometv1alpha1.ConfigRevision](ctx, r.live, client.ObjectKey{Namespace: d.Namespace, Name: last.revision}); err != nil {
			return err
		}
	}
	restore, err := recoveryTarget(d, target, objects.revision, previous)
	if err != nil {
		return err
	}

	promoted := d.DeepCopy()
	promoted.Spec = *promotionSpec(d, release, target, settings, restore)
	err = r.client.Patch(ctx, promoted, client.MergeFromWithOptions(d, client.MergeFromWithOptimisticLock{}))
	if apierrors.IsInvalid(err) {
		// It would be refused again each time.
		return &targetError{cometv1alpha1.ReleaseReasonPromotionInvalid, fmt.Sprintf("deployment %s: the API server refuses the promotion: %v", d.Name, err)}
	}
	if err != nil {
		return fmt.Errorf("promote deployment %s: %w", d.Name, err)
	}

	return nil
}
