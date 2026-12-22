// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Enrollment condition types the controller reports.
const (
	// EnrollmentConditionAccepted is True when the controller copied the
	// enrollment into the element's ConfigDeployment.
	EnrollmentConditionAccepted = "Accepted"

	// EnrollmentConditionReady is False when the element cannot take part
	// in a rollout, for example because of a PolicyConflict.
	EnrollmentConditionReady = "Ready"
)

// Enrollment condition reasons the controller reports.
const (
	// EnrollmentReasonAccepted means the enrollment is copied into the
	// element's deployment.
	EnrollmentReasonAccepted = "Accepted"

	// EnrollmentReasonAwaitingNoChange means the element stays on Shadow
	// until the agent has staged the deployment's candidate as NoChange.
	EnrollmentReasonAwaitingNoChange = "AwaitingNoChange"

	// EnrollmentReasonSourceConflict means the enrollment asks for a source
	// the element's deployment cannot move to from its current one, such
	// as a recreated enrollment on Baseline for a Managed deployment. The
	// deployment stays paused until the enrollment walks to its source.
	EnrollmentReasonSourceConflict = "SourceConflict"

	// EnrollmentReasonPolicyConflict means enrolled elements in this
	// element's failure domain name different RolloutPolicies. The rollout
	// manager does not start the domain until they agree.
	EnrollmentReasonPolicyConflict = "PolicyConflict"

	// EnrollmentReasonReady means nothing the controller checks keeps the
	// element out of a rollout.
	EnrollmentReasonReady = "Ready"

	// EnrollmentReasonElementNotFound means no NetworkElement has the
	// enrollment's name.
	EnrollmentReasonElementNotFound = "ElementNotFound"

	// EnrollmentReasonElementRecreated means the element's deployment
	// belongs to an earlier NetworkElement of the same name. The deployment
	// stays paused until an admin deletes it.
	EnrollmentReasonElementRecreated = "ElementRecreated"
)

// Enrollment is the operator's intent for one network element: whether
// comet manages it, and how. The deployment repo writes it, one per element
// and named after the element, and the controller writes its status.
//
// The controller creates the element's ConfigDeployment only when an
// Enrollment exists, and copies source, sourceHandoff, paused and rebind
// into it. It moves the deployment from Shadow to Managed only once the
// agent has staged a NoChange revision. Deleting an Enrollment pauses the
// deployment; it never deletes it.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=enroll,categories=comet
// +kubebuilder:printcolumn:name="SOURCE",type="string",JSONPath=".spec.source"
// +kubebuilder:printcolumn:name="PAUSED",type="boolean",JSONPath=".spec.paused"
// +kubebuilder:printcolumn:name="EFFECTIVE",type="string",JSONPath=".status.effectiveSource"
// +kubebuilder:printcolumn:name="POLICY",type="string",JSONPath=".spec.rolloutPolicyRef.name",priority=1
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
type Enrollment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   EnrollmentSpec   `json:"spec"`
	Status EnrollmentStatus `json:"status,omitempty"`
}

// EnrollmentSpec is the operator's intent for one element.
//
// +kubebuilder:validation:XValidation:rule="!has(self.sourceHandoff) || self.source == 'Baseline'",message="sourceHandoff applies only to the Baseline source"
// +kubebuilder:validation:XValidation:rule="oldSelf.hasValue() || self.source != 'Managed'",message="an enrollment is created on Baseline or Shadow; an element reaches Managed only through Shadow",optionalOldSelf=true
// +kubebuilder:validation:XValidation:rule="oldSelf.source != 'Baseline' || self.source != 'Managed'",message="an element reaches Managed only through Shadow"
// +kubebuilder:validation:XValidation:rule="oldSelf.source != 'Managed' || self.source == 'Managed' || (self.source == 'Baseline' && has(self.sourceHandoff))",message="an element leaves Managed only for Baseline, naming the baseline in sourceHandoff"
type EnrollmentSpec struct {
	// Source is Baseline, Shadow or Managed. An element moves from
	// Baseline through Shadow to Managed, and leaves Managed only for
	// Baseline with sourceHandoff.
	// +kubebuilder:default=Baseline
	Source ConfigSource `json:"source,omitempty"`

	// SourceHandoff names the baseline the element returns to when it
	// leaves Managed.
	// +optional
	SourceHandoff *SourceHandoff `json:"sourceHandoff,omitempty"`

	// Paused stops staging, new promotions and drift restore for the
	// element. An epoch the agent already accepted runs to commit, or rolls
	// back, through the normal health checks; nothing is aborted mid-Set.
	// +optional
	Paused bool `json:"paused,omitempty"`

	// Rebind lets the agent accept a recreated deployment although its
	// journal is bound to the old deployment's UID.
	// +optional
	Rebind *Rebind `json:"rebind,omitempty"`

	// RolloutPolicyRef names the RolloutPolicy the rollout manager applies
	// to this element. Every enrolled element in one failure domain must
	// name the same policy. Otherwise the controller sets Ready=False with
	// reason PolicyConflict on the domain's Enrollments and the rollout
	// manager does not start the domain. The controller enforces this, not
	// the schema, since it spans objects.
	RolloutPolicyRef RolloutObjectReference `json:"rolloutPolicyRef"`
}

// EnrollmentStatus is what the controller did with the enrollment.
type EnrollmentStatus struct {
	// ObservedGeneration is the spec generation the controller acted on.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// EffectiveSource is the source the controller has set on the
	// element's ConfigDeployment.
	// +optional
	EffectiveSource ConfigSource `json:"effectiveSource,omitempty"`

	// DeploymentRef is the element's ConfigDeployment, by name and UID.
	// +optional
	DeploymentRef *ObjectIdentity `json:"deploymentRef,omitempty"`

	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// EnrollmentList is a list of Enrollment resources.
//
// +kubebuilder:object:root=true
type EnrollmentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Enrollment `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &Enrollment{}, &EnrollmentList{})

		return nil
	})
}
