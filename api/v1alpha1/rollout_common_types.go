// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// ObjectIdentity names an object by name and UID, so a recreated object
// never inherits a reference to the one it replaced.
type ObjectIdentity struct {
	// Name is the object's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// UID is the object's UID.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	UID string `json:"uid"`
}

// RolloutObjectReference names a rollout object in the same namespace.
type RolloutObjectReference struct {
	// Name is the object's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// ConfigSource names which writer owns an element's owned paths.
//
// +kubebuilder:validation:Enum=Baseline;Shadow;Managed
type ConfigSource string

const (
	// ConfigSourceBaseline leaves the element on its baseline config. The
	// agent only reads: it verifies identity and out-of-band management,
	// records capabilities and subscribes to owned paths.
	ConfigSourceBaseline ConfigSource = "Baseline"

	// ConfigSourceShadow stages candidate revisions and reports their diff
	// while applying nothing.
	ConfigSourceShadow ConfigSource = "Shadow"

	// ConfigSourceManaged applies promoted revisions.
	ConfigSourceManaged ConfigSource = "Managed"
)

// SourceHandoff names the baseline an element returns to when it leaves
// the Managed source.
type SourceHandoff struct {
	// BaselineTag names the baseline config that becomes the source again
	// the next time it is loaded.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	BaselineTag string `json:"baselineTag"`
}

// Rebind approves accepting a deployment although the agent's journal is
// bound to another deployment UID.
type Rebind struct {
	// FromDeploymentUID is the deployment UID the agent's journal is bound
	// to. The agent rebinds only when it matches.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	FromDeploymentUID string `json:"fromDeploymentUID"`

	// ApprovedBy is who confirmed the old deployment is gone for good.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	ApprovedBy string `json:"approvedBy"`

	// ApprovedAt is when.
	ApprovedAt metav1.Time `json:"approvedAt"`
}

// ChangeClass classifies what applying a staged revision would disturb,
// from the least to the most disruptive.
//
// +kubebuilder:validation:Enum=NoChange;NonDisruptive;SessionReset;InterfaceFlap;Disruptive
type ChangeClass string

const (
	// ChangeClassNoChange changes nothing on the element.
	ChangeClassNoChange ChangeClass = "NoChange"

	// ChangeClassNonDisruptive changes descriptions or policies that
	// soft-reconfigure.
	ChangeClassNonDisruptive ChangeClass = "NonDisruptive"

	// ChangeClassSessionReset resets BGP sessions: a peer ASN, address or
	// transport change.
	ChangeClassSessionReset ChangeClass = "SessionReset"

	// ChangeClassInterfaceFlap flaps interfaces: an MTU, LAG membership or
	// address change.
	ChangeClassInterfaceFlap ChangeClass = "InterfaceFlap"

	// ChangeClassDisruptive is anything else the provider declares
	// disruptive.
	ChangeClassDisruptive ChangeClass = "Disruptive"
)

// changeClasses are the change classes from the least to the most
// disruptive. Rank is the only place that order is kept.
var changeClasses = []ChangeClass{
	ChangeClassNoChange,
	ChangeClassNonDisruptive,
	ChangeClassSessionReset,
	ChangeClassInterfaceFlap,
	ChangeClassDisruptive,
}

// Rank orders change classes by disruption, from NoChange at 0 to
// Disruptive. A class it does not know ranks above Disruptive, so it is
// taken as the most disruptive.
func (c ChangeClass) Rank() int {
	for i, class := range changeClasses {
		if class == c {
			return i
		}
	}

	return len(changeClasses)
}

// AtLeast reports whether c is as disruptive as other, or more.
func (c ChangeClass) AtLeast(other ChangeClass) bool {
	return c.Rank() >= other.Rank()
}

// ActivationStage is the last journaled stage of an epoch.
//
// +kubebuilder:validation:Enum=Accepted;Applied;ApplyFailed;Committed;Recovered;Degraded
type ActivationStage string

const (
	// ActivationStageAccepted means the agent took the epoch and will send
	// its Set.
	ActivationStageAccepted ActivationStage = "Accepted"

	// ActivationStageApplied means the element took the Set.
	ActivationStageApplied ActivationStage = "Applied"

	// ActivationStageApplyFailed means the element refused the Set or it
	// timed out, or the agent sent no Set: the session the epoch was checked
	// on ended before it, the health subscription did not sync, or the
	// journal could not record the established peers.
	ActivationStageApplyFailed ActivationStage = "ApplyFailed"

	// ActivationStageCommitted means the revision held its health for the
	// stabilization window and is committed.
	ActivationStageCommitted ActivationStage = "Committed"

	// ActivationStageRecovered means a read confirmed the element is back
	// on the recovery target, or, for an epoch with notSent, that the epoch
	// had no eligible recovery target and the agent sent the element
	// nothing, so it runs what it ran before the epoch.
	ActivationStageRecovered ActivationStage = "Recovered"

	// ActivationStageDegraded means the epoch failed and recovery could not
	// be verified.
	ActivationStageDegraded ActivationStage = "Degraded"
)

// RevisionInput is one source object of a revision.
type RevisionInput struct {
	// Kind is the object's kind.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Kind string `json:"kind"`

	// Name is the object's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// UID is the object's UID.
	// +kubebuilder:validation:MaxLength=36
	UID string `json:"uid"`

	// Generation is the object's metadata.generation when it was read.
	Generation int64 `json:"generation"`

	// Digest is the SHA-256, in hex, of the object's spec in canonical
	// JSON.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	Digest string `json:"digest"`
}
