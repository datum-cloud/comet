// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// VLAN is one VLAN on a network element, after OpenConfig's vlans model. Two
// VLAN objects for the same element and vlanID are a conflict that admission
// does not catch, since CEL sees one object at a time.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=cvlan,categories=comet
// +kubebuilder:printcolumn:name="ELEMENT",type="string",JSONPath=".spec.networkElementRef.name"
// +kubebuilder:printcolumn:name="VLAN-ID",type="integer",JSONPath=".spec.vlanID"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
type VLAN struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec   VLANSpec     `json:"spec"`
	Status IntentStatus `json:"status,omitempty"`
}

// VLANSpec is a VLAN's intended configuration.
type VLANSpec struct {
	// NetworkElementRef names the element the VLAN is on. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkElementRef is immutable"
	NetworkElementRef NetworkElementRef `json:"networkElementRef"`

	// VLANID is the 802.1Q VLAN identifier, 1 to 4094.
	VLANID VLANID `json:"vlanID"`

	// Name is the VLAN's name on the element.
	// +optional
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9_.-]*$`
	Name string `json:"name,omitempty"`

	// SVIInterfaceRef names the Interface object that routes for this VLAN,
	// its switched virtual interface.
	// +optional
	SVIInterfaceRef *LocalObjectRef `json:"sviInterfaceRef,omitempty"`
}

// VLANList is a list of VLAN objects.
//
// +kubebuilder:object:root=true
type VLANList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []VLAN `json:"items"`
}
