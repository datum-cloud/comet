// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// The intent kinds describe what an element should be configured as, in
// vendor-neutral terms shaped after OpenConfig (docs/design.md#intent). Each
// names its element with spec.networkElementRef. Where a BGP field means the
// same as a field of Galactic's BGP kinds, its name and shape match, so that
// comet-galactic copies it unchanged; docs/api/galactic-field-mapping.md
// lists every such pair. No intent field carries secret material.

// intentObjects returns one empty object and list of every intent kind. The
// kinds' init functions register them, and TestIntentTypesCarryNoSecrets
// walks them.
func intentObjects() []runtime.Object {
	return []runtime.Object{
		&Interface{}, &InterfaceList{},
		&VLAN{}, &VLANList{},
		&BGPInstance{}, &BGPInstanceList{},
		&BGPNeighbor{}, &BGPNeighborList{},
		&BGPPeerGroup{}, &BGPPeerGroupList{},
		&PolicyDefinition{}, &PolicyDefinitionList{},
		&PrefixSet{}, &PrefixSetList{},
		&CommunitySet{}, &CommunitySetList{},
		&BGPNetwork{}, &BGPNetworkList{},
		&StaticRoute{}, &StaticRouteList{},
	}
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, intentObjects()...)

		return nil
	})
}

// NetworkElementRef names the NetworkElement an intent object configures, in
// the same namespace.
type NetworkElementRef struct {
	// Name is the NetworkElement's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// LocalObjectRef names an object of the kind the field names, in the
// referrer's namespace.
type LocalObjectRef struct {
	// Name is the referenced object's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// AFI is the address family indicator of a BGP address family.
//
// +kubebuilder:validation:Enum=ipv4;ipv6;l2vpn
type AFI string

// The address family indicators.
const (
	AFIIPv4  AFI = "ipv4"
	AFIIPv6  AFI = "ipv6"
	AFIL2VPN AFI = "l2vpn"
)

// SAFI is the subsequent address family indicator of a BGP address family.
//
// +kubebuilder:validation:Enum=unicast;evpn
type SAFI string

// The subsequent address family indicators.
const (
	SAFIUnicast SAFI = "unicast"
	SAFIEVPN    SAFI = "evpn"
)

// AddressFamily is a BGP address family as an AFI/SAFI pair: ipv4/unicast,
// ipv6/unicast or l2vpn/evpn.
//
// +kubebuilder:validation:XValidation:rule="self.afi == 'ipv4' ? self.safi == 'unicast' : true",message="IPv4 only supports unicast SAFI"
// +kubebuilder:validation:XValidation:rule="self.afi == 'ipv6' ? self.safi == 'unicast' : true",message="IPv6 only supports unicast SAFI"
// +kubebuilder:validation:XValidation:rule="self.afi == 'l2vpn' ? self.safi == 'evpn' : true",message="L2VPN only supports evpn SAFI"
type AddressFamily struct {
	// AFI is the address family indicator.
	AFI AFI `json:"afi"`

	// SAFI is the subsequent address family indicator.
	SAFI SAFI `json:"safi"`
}

// UnicastFamily is an IP address family of a route: ipv4 or ipv6.
//
// +kubebuilder:validation:Enum=ipv4;ipv6
type UnicastFamily string

// The unicast families.
const (
	UnicastFamilyIPv4 UnicastFamily = "ipv4"
	UnicastFamilyIPv6 UnicastFamily = "ipv6"
)

// IPPrefix is an IPv4 or IPv6 address with a prefix length, such as
// 192.0.2.1/31 or 2001:db8::1/64. Host bits may be set; a field that needs a
// network prefix says so.
//
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=43
// +kubebuilder:validation:XValidation:rule="isCIDR(self)",message="must be an IPv4 or IPv6 address with a prefix length"
type IPPrefix string

// IntentStatus is the observed state every intent kind reports.
type IntentStatus struct {
	// ObservedGeneration is the metadata.generation this status describes.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions are the object's conditions.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=16
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}
