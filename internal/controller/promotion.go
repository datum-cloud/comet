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

// The schema's bounds on activation.requiredPeers and recovery.revokedPrefixes.
const (
	maxRequiredPeers   = 128
	maxRevokedPrefixes = 64
)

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

// revokedPrefixes returns the deployment's revoked prefixes once the
// authorization has promoted it: a withdrawal adds the ones it withdraws, and a
// release drops the entries it restores.
func revokedPrefixes(d *cometv1alpha1.ConfigDeployment, release *cometv1alpha1.ReleaseAuthorization) []string {
	revoked := keptRevoked(d, release)
	for _, prefix := range release.Spec.WithdrawnPrefixes {
		if !slices.Contains(revoked, prefix) {
			revoked = append(revoked, prefix)
		}
	}

	return revoked
}

// revocations returns the records of revokedPrefixes(d, release) once the
// authorization has promoted the deployment at epoch: a kept entry keeps its
// record, and a withdrawn prefix is recorded at epoch, even if it was revoked
// before, since that withdrawal is the newer decision.
func revocations(d *cometv1alpha1.ConfigDeployment, release *cometv1alpha1.ReleaseAuthorization, epoch int64) []cometv1alpha1.Revocation {
	var before []cometv1alpha1.Revocation
	if d.Spec.Recovery != nil {
		before = d.Spec.Recovery.Revocations
	}
	var records []cometv1alpha1.Revocation
	for _, prefix := range revokedPrefixes(d, release) {
		r := cometv1alpha1.Revocation{Prefix: prefix, Epoch: epoch}
		if !slices.Contains(release.Spec.WithdrawnPrefixes, prefix) {
			// An entry without a record keeps none, and the API server refuses
			// the promotion.
			i := slices.IndexFunc(before, func(r cometv1alpha1.Revocation) bool { return r.Prefix == prefix })
			if i < 0 {
				continue
			}
			r = before[i]
		}
		records = append(records, r)
	}

	return records
}

// keptRevoked returns the deployment's revoked prefixes without the entries the
// release restores.
func keptRevoked(d *cometv1alpha1.ConfigDeployment, release *cometv1alpha1.ReleaseAuthorization) []string {
	if d.Spec.Recovery == nil {
		return nil
	}

	return slices.DeleteFunc(slices.Clone(d.Spec.Recovery.RevokedPrefixes), func(entry string) bool {
		return slices.ContainsFunc(release.Spec.RestoredPrefixes, func(restored string) bool { return samePrefix(entry, restored) })
	})
}

// samePrefix reports whether two strings are the same prefix, so that a
// restore written with host bits set, or in another IPv6 spelling, still lifts
// the entry.
func samePrefix(a, b string) bool {
	if a == b {
		return true
	}
	pa, errA := netip.ParsePrefix(a)
	pb, errB := netip.ParsePrefix(b)

	return errA == nil && errB == nil && pa.Masked() == pb.Masked()
}

// recoveryTarget returns the commit the agent may restore if the target's
// activation fails, or nil if there is none.
func recoveryTarget(release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget, objects *targetObjects) (*commit, error) {
	c, previous := committed(objects.deployment), objects.previous
	if c == nil || previous == nil || target.Retire || c.revision == target.Revision {
		return nil, nil
	}
	// It was made for hardware that has been replaced since.
	if previous.Spec.Target != objects.revision.Spec.Target {
		return nil, nil
	}
	if prefix, err := originatedWithin(previous, revokedPrefixes(objects.deployment, release)); err != nil || prefix != "" {
		return nil, err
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
	// A DriftRestore (#62) orders nothing, so its promotions leave the
	// sequence as it is; checkSequence does not look at one either.
	if release.Spec.Type != cometv1alpha1.ReleaseTypeDriftRestore {
		spec.ReleaseSequence = max(d.Spec.ReleaseSequence, release.Spec.Sequence)
	}
	spec.Activation = settings

	recovery := &cometv1alpha1.Recovery{
		Retired: target.Retire, RevokedPrefixes: revokedPrefixes(d, release), Revocations: revocations(d, release, spec.ActivationEpoch),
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
	if class := d.Status.Staged.Class; committed(d) == nil && class != cometv1alpha1.ChangeClassNoChange {
		return &targetError{cometv1alpha1.ReleaseReasonFirstPromotionChanges,
			fmt.Sprintf("deployment %s: revision %s is staged as %s; the first promotion on Managed has no recovery target, so it must be NoChange", d.Name, target.Revision, class)}
	}
	restore, err := recoveryTarget(release, target, objects)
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
