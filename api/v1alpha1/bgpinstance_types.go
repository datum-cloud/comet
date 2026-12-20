// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// NetworkInstance names an element's routing instance. Only the default
// instance is modeled.
//
// +kubebuilder:validation:Enum=default
type NetworkInstance string

// NetworkInstanceDefault is the element's global routing instance.
const NetworkInstanceDefault NetworkInstance = "default"

// BGPInstance is the BGP process of one network instance on a network
// element, after OpenConfig's network-instance/protocols/bgp/global.
//
// An element has one BGPInstance per network instance. CEL sees one object at
// a time, so a fixed name enforces it: metadata.name must be
// <spec.networkElementRef.name>-<spec.networkInstance>, such as
// leaf1-default, and a second BGPInstance for the same element and instance
// collides with the first. An element whose name is longer than 245
// characters therefore cannot have a BGPInstance, since the name would
// exceed the 253-character limit.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=bgpi,categories=comet
// +kubebuilder:printcolumn:name="ELEMENT",type="string",JSONPath=".spec.networkElementRef.name"
// +kubebuilder:printcolumn:name="LOCAL-ASN",type="integer",JSONPath=".spec.localASN"
// +kubebuilder:printcolumn:name="ROUTER-ID",type="string",JSONPath=".spec.routerID"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:validation:XValidation:rule="self.metadata.name == self.spec.networkElementRef.name + '-' + self.spec.networkInstance",message="metadata.name must be <spec.networkElementRef.name>-<spec.networkInstance>, so that an element has one BGPInstance per network instance"
type BGPInstance struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec   BGPInstanceSpec `json:"spec"`
	Status IntentStatus    `json:"status,omitempty"`
}

// BGPInstanceSpec is a BGP instance's intended configuration.
//
// +kubebuilder:validation:XValidation:rule="!has(self.familySettings) || self.familySettings.all(f, self.addressFamilies.exists(a, a.afi == f.afi && a.safi == f.safi))",message="every familySettings entry must be one of addressFamilies"
type BGPInstanceSpec struct {
	// NetworkElementRef names the element. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkElementRef is immutable"
	NetworkElementRef NetworkElementRef `json:"networkElementRef"`

	// NetworkInstance is the routing instance BGP runs in. Only default is
	// modeled. Immutable.
	// +optional
	// +kubebuilder:default=default
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkInstance is immutable"
	NetworkInstance NetworkInstance `json:"networkInstance,omitempty"`

	// LocalASN is the element's autonomous system number, 2 or 4 bytes
	// (RFC 6793).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4294967295
	LocalASN int64 `json:"localASN"`

	// RouterID is the BGP identifier in IPv4 dotted-decimal notation.
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:XValidation:rule="isIP(self) && ip(self).family() == 4",message="routerID must be an IPv4 address"
	RouterID string `json:"routerID"`

	// AddressFamilies are the families the instance activates.
	// +listType=map
	// +listMapKey=afi
	// +listMapKey=safi
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	AddressFamilies []AddressFamily `json:"addressFamilies"`

	// FamilySettings are instance-wide settings per unicast family.
	// +optional
	// +listType=map
	// +listMapKey=afi
	// +listMapKey=safi
	// +kubebuilder:validation:MaxItems=2
	FamilySettings []BGPInstanceFamilySettings `json:"familySettings,omitempty"`
}

// BGPInstanceFamilySettings are one unicast family's instance-wide settings.
//
// +kubebuilder:validation:XValidation:rule="(self.afi == 'ipv4' || self.afi == 'ipv6') && self.safi == 'unicast'",message="family settings cover ipv4 or ipv6 unicast"
type BGPInstanceFamilySettings struct {
	// AFI is the address family indicator.
	AFI AFI `json:"afi"`

	// SAFI is the subsequent address family indicator.
	SAFI SAFI `json:"safi"`

	// MaximumPaths is the most paths to one prefix the element installs as
	// equal-cost multipath. Unset leaves the platform's default.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=512
	MaximumPaths *int32 `json:"maximumPaths,omitempty"`
}

// BGPInstanceList is a list of BGPInstance objects.
//
// +kubebuilder:object:root=true
type BGPInstanceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BGPInstance `json:"items"`
}
