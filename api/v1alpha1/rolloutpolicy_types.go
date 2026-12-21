// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// DriftAction is what the agent does when an owned path changes without
// it.
//
// +kubebuilder:validation:Enum=Report;Restore
type DriftAction string

const (
	// DriftActionReport only reports and alerts.
	DriftActionReport DriftAction = "Report"

	// DriftActionRestore re-applies the committed revision as a new epoch
	// under the standing DriftRestore authorization the policy names.
	DriftActionRestore DriftAction = "Restore"
)

// RolloutPolicy sets how the rollout manager promotes and observes the
// elements whose Enrollment names it. maxUnavailable and the health
// settings act per site and per failure domain, so every enrolled element
// in one failure domain must name the same policy; a domain whose elements
// disagree reports PolicyConflict on their Enrollments and does not start.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=rpol,categories=comet
// +kubebuilder:printcolumn:name="MAX-UNAVAILABLE",type="integer",JSONPath=".spec.maxUnavailable"
// +kubebuilder:printcolumn:name="DRIFT",type="string",JSONPath=".spec.driftAction"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
type RolloutPolicy struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec RolloutPolicySpec `json:"spec"`
}

// RolloutPolicySpec are the rollout settings. The rollout manager copies
// the ones the agent needs into each promotion's activation settings.
//
// +kubebuilder:validation:XValidation:rule="!has(self.optionalPeers) || !has(self.maintenancePeers) || self.optionalPeers.all(o, !self.maintenancePeers.exists(m, m.name == o.name))",message="a peer is optional or in maintenance, not both"
// +kubebuilder:validation:XValidation:rule="(has(self.driftAction) && self.driftAction == 'Restore') == has(self.driftRestoreAuthorizationRef)",message="driftRestoreAuthorizationRef is set exactly when driftAction is Restore"
type RolloutPolicySpec struct {
	// MaxUnavailable is how many failure domains at one site may be in
	// progress at once.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	MaxUnavailable int32 `json:"maxUnavailable,omitempty"`

	// StabilizationSeconds is how long an applied revision must stay
	// healthy before the agent commits it.
	// +kubebuilder:default=60
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=3600
	StabilizationSeconds *int32 `json:"stabilizationSeconds,omitempty"`

	// ApplyTimeoutSeconds bounds one Set.
	// +kubebuilder:default=60
	// +kubebuilder:validation:Minimum=5
	// +kubebuilder:validation:Maximum=900
	ApplyTimeoutSeconds int32 `json:"applyTimeoutSeconds,omitempty"`

	// HeartbeatTimeoutSeconds is how long an agent's silence leaves its
	// elements healthy before readiness becomes Unknown.
	// +kubebuilder:default=60
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=3600
	HeartbeatTimeoutSeconds int32 `json:"heartbeatTimeoutSeconds,omitempty"`

	// RequiredInterfaces names the Interfaces, in the policy's namespace,
	// that must be oper-up for an activation to count as healthy.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	RequiredInterfaces []string `json:"requiredInterfaces,omitempty"`

	// OptionalPeers names BGPNeighbors, in the policy's namespace, that need
	// not reach Established for an element to be healthy.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	OptionalPeers []RolloutObjectReference `json:"optionalPeers,omitempty"`

	// MaintenancePeers names BGPNeighbors, in the policy's namespace, that
	// are administratively down and excluded from health.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	MaintenancePeers []RolloutObjectReference `json:"maintenancePeers,omitempty"`

	// ExplicitFailureDomainsFrom is the least disruptive change class for
	// which a release must name each failure domain it touches.
	// +kubebuilder:default=Disruptive
	ExplicitFailureDomainsFrom ChangeClass `json:"explicitFailureDomainsFrom,omitempty"`

	// DriftAction is Report, which only alerts, or Restore, which
	// re-applies the committed revision under driftRestoreAuthorizationRef.
	// +kubebuilder:default=Report
	DriftAction DriftAction `json:"driftAction,omitempty"`

	// DriftRestoreAuthorizationRef names the standing ReleaseAuthorization
	// of type DriftRestore that a Restore runs under.
	// +optional
	DriftRestoreAuthorizationRef *RolloutObjectReference `json:"driftRestoreAuthorizationRef,omitempty"`
}

// RolloutPolicyList is a list of RolloutPolicy resources.
//
// +kubebuilder:object:root=true
type RolloutPolicyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RolloutPolicy `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &RolloutPolicy{}, &RolloutPolicyList{})

		return nil
	})
}
