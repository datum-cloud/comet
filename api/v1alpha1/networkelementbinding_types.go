// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// NetworkElementBindingSpec selects network elements and supplies the reach
// fields and failure domain Fleet does not hold for them.
//
// +kubebuilder:validation:XValidation:rule="has(self.role) || has(self.platformRef) || has(self.gnmi) || has(self.credentialsRef) || has(self.failureDomain)",message="a binding must supply at least one of role, platformRef, gnmi, credentialsRef or failureDomain"
type NetworkElementBindingSpec struct {
	// Selector picks the elements, in the binding's namespace, that the
	// binding supplies values for.
	//
	// +required
	Selector NetworkElementSelector `json:"selector"`

	ElementReach `json:",inline"`

	// FailureDomain is the set of elements that back each other up, for
	// selected elements where the rack is not the right set.
	//
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	FailureDomain string `json:"failureDomain,omitempty"`
}

// NetworkElementSelector picks network elements by name or by label.
//
// +kubebuilder:validation:XValidation:rule="has(self.name) != has(self.labelSelector)",message="set exactly one of name or labelSelector"
type NetworkElementSelector struct {
	// Name selects the one element with this name.
	//
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name,omitempty"`

	// LabelSelector selects every element whose labels match. An empty
	// selector selects every element in the namespace.
	//
	// +optional
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`
}

// NetworkElementBindingStatus is the controller's view of a binding.
type NetworkElementBindingStatus struct {
	// ObservedGeneration is the spec generation the status describes.
	//
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions describe the binding's state.
	//
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// NetworkElementBinding supplies the reach fields, and where needed the
// failure domain, for the network elements it selects. A value in an
// element's own spec.reach wins over a binding, and two bindings supplying
// one field for one element conflict.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=nebind,categories=comet
// +kubebuilder:printcolumn:name="Element",type=string,JSONPath=`.spec.selector.name`
// +kubebuilder:printcolumn:name="Platform",type=string,JSONPath=`.spec.platformRef.name`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type NetworkElementBinding struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec NetworkElementBindingSpec `json:"spec"`

	// +optional
	Status NetworkElementBindingStatus `json:"status,omitempty"`
}

// NetworkElementBindingList is a list of NetworkElementBindings.
//
// +kubebuilder:object:root=true
type NetworkElementBindingList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []NetworkElementBinding `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &NetworkElementBinding{}, &NetworkElementBindingList{})

		return nil
	})
}
