// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// InterfaceType is the kind of an interface, after OpenConfig's interface
// types.
//
// +kubebuilder:validation:Enum=Ethernet;Aggregate;Loopback;Subinterface
type InterfaceType string

// The interface types.
const (
	InterfaceTypeEthernet     InterfaceType = "Ethernet"
	InterfaceTypeAggregate    InterfaceType = "Aggregate"
	InterfaceTypeLoopback     InterfaceType = "Loopback"
	InterfaceTypeSubinterface InterfaceType = "Subinterface"
)

// InterfaceFleetPort is a condition on an Ethernet Interface whose element
// records the network ports of its Fleet device (status.networkPorts). It is
// true while spec.name is one of them, and false while it is not. Other
// interfaces, and those of an element that records no ports, have none.
const InterfaceFleetPort = "FleetPort"

// Reasons of the FleetPort condition.
const (
	// ReasonFleetPortFound means the interface's name is one of the element's
	// Fleet network ports.
	ReasonFleetPortFound = "FleetPortFound"

	// ReasonFleetPortNotFound means the interface's name is none of the
	// element's Fleet network ports. The message names the port.
	ReasonFleetPortNotFound = "FleetPortNotFound"
)

// AdminState is whether an interface is administratively up.
//
// +kubebuilder:validation:Enum=Up;Down
type AdminState string

// The administrative states.
const (
	AdminStateUp   AdminState = "Up"
	AdminStateDown AdminState = "Down"
)

// LACPMode is how an aggregate's members negotiate LACP. Static runs no LACP.
//
// +kubebuilder:validation:Enum=Active;Passive;Static
type LACPMode string

// The LACP modes.
const (
	LACPModeActive  LACPMode = "Active"
	LACPModePassive LACPMode = "Passive"
	LACPModeStatic  LACPMode = "Static"
)

// LACPRate is the LACP PDU rate an aggregate asks its partner for.
//
// +kubebuilder:validation:Enum=Fast;Slow
type LACPRate string

// The LACP rates.
const (
	LACPRateFast LACPRate = "Fast"
	LACPRateSlow LACPRate = "Slow"
)

// SwitchportMode is whether a layer 2 port carries one VLAN or several.
//
// +kubebuilder:validation:Enum=Access;Trunk
type SwitchportMode string

// The switchport modes.
const (
	SwitchportModeAccess SwitchportMode = "Access"
	SwitchportModeTrunk  SwitchportMode = "Trunk"
)

// VLANID is an IEEE 802.1Q VLAN identifier. 0 and 4095 are reserved.
//
// +kubebuilder:validation:Minimum=1
// +kubebuilder:validation:Maximum=4094
type VLANID int32

// InterfaceName is an element's own name for an interface, such as eth1/1.
// For a port, it equals the Fleet component ID, so that Fleet's cable records
// match.
//
// +kubebuilder:validation:MinLength=1
// +kubebuilder:validation:MaxLength=64
// +kubebuilder:validation:Pattern=`^[A-Za-z0-9][A-Za-z0-9_./:-]*$`
type InterfaceName string

// Interface is one interface on a network element: a port, an aggregate, a
// loopback or a subinterface, after OpenConfig's interfaces model.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=cif,categories=comet
// +kubebuilder:printcolumn:name="ELEMENT",type="string",JSONPath=".spec.networkElementRef.name"
// +kubebuilder:printcolumn:name="INTERFACE",type="string",JSONPath=".spec.name"
// +kubebuilder:printcolumn:name="TYPE",type="string",JSONPath=".spec.type"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
type Interface struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec   InterfaceSpec `json:"spec"`
	Status IntentStatus  `json:"status,omitempty"`
}

// InterfaceSpec is an interface's intended configuration.
//
// +kubebuilder:validation:XValidation:rule="self.type == 'Aggregate' ? has(self.aggregate) : !has(self.aggregate)",message="aggregate is required with, and only with, type Aggregate"
// +kubebuilder:validation:XValidation:rule="self.type == 'Subinterface' ? has(self.subinterface) : !has(self.subinterface)",message="subinterface is required with, and only with, type Subinterface"
// +kubebuilder:validation:XValidation:rule="!(self.type in ['Loopback', 'Subinterface']) || !has(self.switchport)",message="switchport is not allowed on a Loopback or Subinterface"
// +kubebuilder:validation:XValidation:rule="!has(self.switchport) || !has(self.addresses) || size(self.addresses) == 0",message="a switchport has no addresses"
// +kubebuilder:validation:XValidation:rule="!has(self.ipv6LinkLocalOnly) || !self.ipv6LinkLocalOnly || !has(self.addresses) || self.addresses.all(a, !isCIDR(a) || cidr(a).ip().family() == 4)",message="ipv6LinkLocalOnly excludes IPv6 addresses"
type InterfaceSpec struct {
	// NetworkElementRef names the element the interface is on. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkElementRef is immutable"
	NetworkElementRef NetworkElementRef `json:"networkElementRef"`

	// Name is the element's name for the interface. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="name is immutable"
	Name InterfaceName `json:"name"`

	// Type is the kind of interface. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="type is immutable"
	Type InterfaceType `json:"type"`

	// AdminState is whether the interface is administratively up.
	// +optional
	// +kubebuilder:default=Up
	AdminState AdminState `json:"adminState,omitempty"`

	// Description is a one-line note configured on the interface.
	// +optional
	// +kubebuilder:validation:MaxLength=240
	// +kubebuilder:validation:Pattern=`^[^\r\n]*$`
	Description string `json:"description,omitempty"`

	// MTU is the interface's layer 3 MTU in bytes. Unset leaves the
	// platform's default.
	// +optional
	// +kubebuilder:validation:Minimum=68
	// +kubebuilder:validation:Maximum=65535
	MTU *int32 `json:"mtu,omitempty"`

	// Addresses are the interface's IPv4 and IPv6 addresses, each with its
	// prefix length, such as 192.0.2.1/31.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	Addresses []IPPrefix `json:"addresses,omitempty"`

	// IPv6LinkLocalOnly enables IPv6 with only a link-local address, for
	// unnumbered sessions. It excludes IPv6 entries in addresses.
	// +optional
	IPv6LinkLocalOnly *bool `json:"ipv6LinkLocalOnly,omitempty"`

	// Aggregate holds a link aggregation's members and LACP settings.
	// Required with type Aggregate.
	// +optional
	Aggregate *InterfaceAggregate `json:"aggregate,omitempty"`

	// Switchport makes the interface a layer 2 port.
	// +optional
	Switchport *InterfaceSwitchport `json:"switchport,omitempty"`

	// Subinterface holds a subinterface's parent and encapsulation.
	// Required with type Subinterface.
	// +optional
	Subinterface *InterfaceSubinterface `json:"subinterface,omitempty"`
}

// InterfaceAggregate is a link aggregation group.
//
// +kubebuilder:validation:XValidation:rule="!has(self.minLinks) || self.minLinks <= size(self.members)",message="minLinks must not exceed the number of members"
type InterfaceAggregate struct {
	// Members are the element's names for the member ports.
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	Members []InterfaceName `json:"members"`

	// LACPMode is how the members negotiate LACP.
	// +optional
	// +kubebuilder:default=Active
	LACPMode LACPMode `json:"lacpMode,omitempty"`

	// LACPRate is the PDU rate asked of the partner. Unset leaves the
	// platform's default.
	// +optional
	LACPRate *LACPRate `json:"lacpRate,omitempty"`

	// MinLinks is how many members must be up for the aggregate to be up.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=64
	MinLinks *int32 `json:"minLinks,omitempty"`
}

// InterfaceSwitchport is a layer 2 port's VLAN membership.
//
// +kubebuilder:validation:XValidation:rule="self.mode == 'Access' ? has(self.accessVLAN) && !has(self.trunkVLANs) && !has(self.nativeVLAN) : !has(self.accessVLAN)",message="an Access port sets accessVLAN only, and a Trunk port sets no accessVLAN"
type InterfaceSwitchport struct {
	// Mode is Access or Trunk.
	Mode SwitchportMode `json:"mode"`

	// AccessVLAN is an Access port's VLAN.
	// +optional
	AccessVLAN *VLANID `json:"accessVLAN,omitempty"`

	// NativeVLAN is the VLAN a Trunk port carries untagged.
	// +optional
	NativeVLAN *VLANID `json:"nativeVLAN,omitempty"`

	// TrunkVLANs are the VLANs a Trunk port carries tagged.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=4094
	TrunkVLANs []VLANID `json:"trunkVLANs,omitempty"`
}

// InterfaceSubinterface is a subinterface's parent and VLAN encapsulation.
type InterfaceSubinterface struct {
	// Parent is the element's name for the parent interface.
	Parent InterfaceName `json:"parent"`

	// Index is the subinterface's index on the parent.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4294967295
	Index int64 `json:"index"`

	// VLANID is the 802.1Q tag the subinterface matches. Unset matches
	// untagged traffic.
	// +optional
	VLANID *VLANID `json:"vlanID,omitempty"`
}

// InterfaceList is a list of Interface objects.
//
// +kubebuilder:object:root=true
type InterfaceList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Interface `json:"items"`
}
