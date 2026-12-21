// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// StaticRouteAction is what a static route does with matching traffic.
//
// +kubebuilder:validation:Enum=Discard;NextHop
type StaticRouteAction string

// The static route actions.
const (
	// StaticRouteDiscard drops matching traffic.
	StaticRouteDiscard StaticRouteAction = "Discard"

	// StaticRouteNextHop forwards matching traffic to nextHop.
	StaticRouteNextHop StaticRouteAction = "NextHop"
)

// StaticRoute is one static route in a network element's default instance,
// after OpenConfig's protocols/static-routes. Its addressFamily, destination,
// action and nextHop have the names and shapes of Galactic's
// BGPStaticRoute. Equal-cost next hops are one StaticRoute each.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=sroute,categories=comet
// +kubebuilder:printcolumn:name="ELEMENT",type="string",JSONPath=".spec.networkElementRef.name"
// +kubebuilder:printcolumn:name="DESTINATION",type="string",JSONPath=".spec.destination"
// +kubebuilder:printcolumn:name="ACTION",type="string",JSONPath=".spec.action"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
type StaticRoute struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec   StaticRouteSpec `json:"spec"`
	Status IntentStatus    `json:"status,omitempty"`
}

// StaticRouteSpec is a static route's intended configuration.
//
// +kubebuilder:validation:XValidation:rule="!isCIDR(self.destination) || cidr(self.destination).ip().family() == (self.addressFamily == 'ipv4' ? 4 : 6)",message="destination must be in addressFamily"
// +kubebuilder:validation:XValidation:rule="(self.action == 'NextHop') == has(self.nextHop)",message="nextHop is required with, and only with, action NextHop"
// +kubebuilder:validation:XValidation:rule="!has(self.nextHop) || !isIP(self.nextHop) || ip(self.nextHop).family() == (self.addressFamily == 'ipv4' ? 4 : 6)",message="nextHop must be in addressFamily"
// +kubebuilder:validation:XValidation:rule="!has(self.interface) || self.action == 'NextHop'",message="interface is allowed only with action NextHop"
// +kubebuilder:validation:XValidation:rule="!has(self.nextHop) || !isIP(self.nextHop) || !ip(self.nextHop).isLinkLocalUnicast() || has(self.interface)",message="a link-local nextHop needs an interface"
type StaticRouteSpec struct {
	// NetworkElementRef names the element. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkElementRef is immutable"
	NetworkElementRef NetworkElementRef `json:"networkElementRef"`

	// AddressFamily is the route's family.
	AddressFamily UnicastFamily `json:"addressFamily"`

	// Destination is the route's network prefix.
	// +kubebuilder:validation:XValidation:rule="!isCIDR(self) || cidr(self) == cidr(self).masked()",message="destination must have no host bits set"
	Destination IPPrefix `json:"destination"`

	// Action is what the route does with matching traffic.
	Action StaticRouteAction `json:"action"`

	// NextHop is the gateway address for action NextHop.
	// +optional
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="nextHop must be a valid IP address"
	NextHop *string `json:"nextHop,omitempty"`

	// Interface is the element's name for the interface the next hop is
	// reached through. A link-local next hop requires it.
	// +optional
	Interface *InterfaceName `json:"interface,omitempty"`

	// Preference is the route's administrative distance. Unset leaves the
	// platform's default.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=255
	Preference *int32 `json:"preference,omitempty"`
}

// StaticRouteList is a list of StaticRoute objects.
//
// +kubebuilder:object:root=true
type StaticRouteList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []StaticRoute `json:"items"`
}
