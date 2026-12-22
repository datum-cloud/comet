// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"fmt"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/revisions"
)

// recoveryEligibility says whether the active epoch may fall back to its
// recovery target. Activation asks it before it adds the commit-confirmed
// extension, because the element's own rollback restores whatever it ran
// before, and recovery asks it before it restores the target.
//
// target is the recovery target as read from the API server, or nil when no
// revision has its name. revoked are the prefixes no recovery may originate:
// the promotion's revokedPrefixes, and for a recovery after a later promotion
// the current spec's too. The caller reads them from the API server, never
// from what it remembers.
//
// It returns "" for an eligible target, and otherwise why there is none, as a
// message for an operator. The error is for a revision whose configuration or
// a prefix does not parse.
func recoveryEligibility(d *cometv1alpha1.ConfigDeployment, target *cometv1alpha1.ConfigRevision, revoked []string) (string, error) {
	recovery := d.Spec.Recovery
	switch {
	case recovery == nil || recovery.TargetRevisionRef == nil:
		return fmt.Sprintf("epoch %d of deployment %s names no recovery target", d.Spec.ActivationEpoch, d.Name), nil
	case recovery.Retired:
		return fmt.Sprintf("epoch %d of deployment %s retires the element, so no revision may be restored", d.Spec.ActivationEpoch, d.Name), nil
	case target == nil:
		return fmt.Sprintf("the recovery target, ConfigRevision %s, does not exist", recovery.TargetRevisionRef.Name), nil
	case target.Spec.ActivationDependencyDigest != recovery.TargetDependencyDigest:
		return fmt.Sprintf("the recovery target, ConfigRevision %s, has digest %s, and the promotion names %s",
			target.Name, target.Spec.ActivationDependencyDigest, recovery.TargetDependencyDigest), nil
	case target.Spec.Target.UID != d.Spec.NetworkElementRef.UID:
		return fmt.Sprintf("the recovery target, ConfigRevision %s, was made for element UID %s, and deployment %s is for UID %s",
			target.Name, target.Spec.Target.UID, d.Name, d.Spec.NetworkElementRef.UID), nil
	}
	prefix, err := revisions.OriginatedWithin(target, revoked)
	if err != nil {
		return "", fmt.Errorf("check the recovery target %s: %w", target.Name, err)
	}
	if prefix != "" {
		return fmt.Sprintf("the recovery target, ConfigRevision %s, originates %s, which is revoked", target.Name, prefix), nil
	}

	return "", nil
}

// revokedPrefixes are the prefixes the deployment's promotion revokes.
func revokedPrefixes(d *cometv1alpha1.ConfigDeployment) []string {
	if d.Spec.Recovery == nil {
		return nil
	}

	return d.Spec.Recovery.RevokedPrefixes
}
