// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BGPNetwork is a set of prefixes a network element originates into BGP from
// its default instance. Its prefixes and policyRef mean the same as those of
// Galactic's BGPAdvertisement.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=bgpnet,categories=comet
// +kubebuilder:printcolumn:name="ELEMENT",type="string",JSONPath=".spec.networkElementRef.name"
// +kubebuilder:printcolumn:name="FAMILY",type="string",JSONPath=".spec.addressFamily"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
type BGPNetwork struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec   BGPNetworkSpec `json:"spec"`
	Status IntentStatus   `json:"status,omitempty"`
}

// BGPNetworkSpec is a set of originated prefixes.
//
// +kubebuilder:validation:XValidation:rule="self.prefixes.all(p, !isCIDR(p) || cidr(p).ip().family() == (self.addressFamily == 'ipv4' ? 4 : 6))",message="every prefix must be in addressFamily"
type BGPNetworkSpec struct {
	// NetworkElementRef names the element. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkElementRef is immutable"
	NetworkElementRef NetworkElementRef `json:"networkElementRef"`

	// AddressFamily is the unicast family of the prefixes.
	AddressFamily UnicastFamily `json:"addressFamily"`

	// Prefixes are the network prefixes originated.
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule="self.all(p, !isCIDR(p) || cidr(p) == cidr(p).masked())",message="each prefix must have no host bits set"
	Prefixes []IPPrefix `json:"prefixes"`

	// PolicyRef names a PolicyDefinition that filters and sets attributes
	// on the originated routes.
	// +optional
	PolicyRef *LocalObjectRef `json:"policyRef,omitempty"`
}

// BGPNetworkList is a list of BGPNetwork objects.
//
// +kubebuilder:object:root=true
type BGPNetworkList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BGPNetwork `json:"items"`
}
