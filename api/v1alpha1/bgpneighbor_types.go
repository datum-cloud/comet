// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BGPNeighbor is one BGP session from a network element's default instance,
// after OpenConfig's bgp/neighbors. The deployment repo or comet-galactic
// writes it.
//
// Fields that mean the same as in Galactic's BGPPeer have its names and
// shapes (docs/api/galactic-field-mapping.md). The design models no session
// authentication, so the kind has no password or key field.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=bgpn,categories=comet
// +kubebuilder:printcolumn:name="ELEMENT",type="string",JSONPath=".spec.networkElementRef.name"
// +kubebuilder:printcolumn:name="PEER-ADDRESS",type="string",JSONPath=".spec.address"
// +kubebuilder:printcolumn:name="PEER-ASN",type="integer",JSONPath=".spec.peerASN"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
type BGPNeighbor struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec   BGPNeighborSpec   `json:"spec"`
	Status BGPNeighborStatus `json:"status,omitempty"`
}

// BGPNeighborStatus is a neighbor's observed state: the status every intent
// kind reports, and what comet-galactic reports about the node at the other
// end of a session it generated.
type BGPNeighborStatus struct {
	IntentStatus `json:",inline"`

	// Galactic is the node side of the session, as Galactic reports it. Only
	// comet-galactic writes it, and only on the neighbors it generated.
	// +optional
	Galactic *BGPNeighborGalacticStatus `json:"galactic,omitempty"`
}

// BGPNeighborGalacticStatus is the other end of a session that Galactic
// generated: the member router's node, its session state and its fabric
// revision. A field is empty while Galactic reports nothing for it.
type BGPNeighborGalacticStatus struct {
	// Node is the name of the Node the member router runs on.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Node string `json:"node,omitempty"`

	// PeerState is the node side's BGP session state, as Galactic's BGPPeer
	// reports it.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	PeerState string `json:"peerState,omitempty"`

	// FabricRevision is the fabric revision applied on the node.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	FabricRevision string `json:"fabricRevision,omitempty"`
}

// BGPNeighborSpec is a BGP session's intended configuration.
//
// +kubebuilder:validation:XValidation:rule="has(self.addressFamilies) || has(self.peerGroupRef)",message="addressFamilies is required unless peerGroupRef supplies them"
// +kubebuilder:validation:XValidation:rule="!has(self.holdTime) || !has(self.keepaliveTime) || duration(self.holdTime) == duration('0s') || duration(self.keepaliveTime) < duration(self.holdTime)",message="keepaliveTime must be less than holdTime",fieldPath=".keepaliveTime"
// +kubebuilder:validation:XValidation:rule="!has(self.addressFamilies) || !has(self.familySettings) || self.familySettings.all(f, self.addressFamilies.exists(a, a.afi == f.afi && a.safi == f.safi))",message="every familySettings entry must be one of addressFamilies"
// +kubebuilder:validation:XValidation:rule="!isIP(self.address) || ip(self.address).family() != 6 || !ip(self.address).isLinkLocalUnicast() || has(self.interface)",message="a link-local IPv6 address needs an interface",fieldPath=".interface"
// +kubebuilder:validation:XValidation:rule="!has(self.interface) || (isIP(self.address) && ip(self.address).family() == 6 && ip(self.address).isLinkLocalUnicast())",message="interface is allowed only with a link-local IPv6 address",fieldPath=".interface"
type BGPNeighborSpec struct {
	// NetworkElementRef names the element the session is on. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkElementRef is immutable"
	NetworkElementRef NetworkElementRef `json:"networkElementRef"`

	// PeerASN is the remote autonomous system number.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4294967295
	PeerASN int64 `json:"peerASN"`

	// Address is the remote peer's IPv4 or IPv6 address, without a zone. A
	// link-local IPv6 address needs interface.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="address must be a valid IPv4 or IPv6 address"
	Address string `json:"address"`

	// Interface is the element's name for the interface a link-local
	// address is reached through, for an unnumbered session. It is
	// required with, and allowed only with, a link-local IPv6 address.
	// +optional
	Interface *InterfaceName `json:"interface,omitempty"`

	// Description is a one-line note configured on the session.
	// +optional
	// +kubebuilder:validation:MaxLength=80
	// +kubebuilder:validation:Pattern=`^[^\r\n]*$`
	Description string `json:"description,omitempty"`

	// PeerGroupRef names the BGPPeerGroup whose settings the session
	// inherits. A field set here overrides the group's.
	// +optional
	PeerGroupRef *LocalObjectRef `json:"peerGroupRef,omitempty"`

	// Transport holds session transport settings.
	// +optional
	Transport *BGPTransport `json:"transport,omitempty"`

	// HoldTime is the BGP hold timer: 0 (disabled) or 3s to 65535s (RFC
	// 4271). Unset leaves the platform's default.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) == duration('0s') || (duration(self) >= duration('3s') && duration(self) <= duration('65535s'))",message="holdTime must be 0 or between 3s and 65535s"
	HoldTime *metav1.Duration `json:"holdTime,omitempty"`

	// KeepaliveTime is the BGP keepalive interval: 0 (disabled) or 1s to
	// 21845s, a third of the longest hold time. It must be less than a
	// non-zero holdTime. Unset leaves the platform's default.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) == duration('0s') || (duration(self) >= duration('1s') && duration(self) <= duration('21845s'))",message="keepaliveTime must be 0 or between 1s and 21845s"
	KeepaliveTime *metav1.Duration `json:"keepaliveTime,omitempty"`

	// BFD runs Bidirectional Forwarding Detection on the session.
	// +optional
	BFD *BGPBFD `json:"bfd,omitempty"`

	// AddressFamilies are the families negotiated on the session. Required
	// unless peerGroupRef is set.
	// +optional
	// +listType=map
	// +listMapKey=afi
	// +listMapKey=safi
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	AddressFamilies []AddressFamily `json:"addressFamilies,omitempty"`

	// FamilySettings are per-family settings and policy. A field set here
	// overrides the group's for the same family.
	// +optional
	// +listType=map
	// +listMapKey=afi
	// +listMapKey=safi
	// +kubebuilder:validation:MaxItems=8
	FamilySettings []BGPFamilySettings `json:"familySettings,omitempty"`
}

// BGPTransport holds session transport settings shared by a neighbor and its
// peer group. The first four fields have the names and shapes of Galactic's
// BGPPeerTransport.
type BGPTransport struct {
	// EBGPMultihopTTL allows an eBGP session over up to this many hops.
	// Unset allows one.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=255
	EBGPMultihopTTL *int32 `json:"ebgpMultihopTTL,omitempty"`

	// AdvertisementIntervalSeconds is the minimum interval between UPDATE
	// messages. Unset leaves the platform's default.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=600
	AdvertisementIntervalSeconds *int32 `json:"advertisementIntervalSeconds,omitempty"`

	// ConnectRetrySeconds is the wait between attempts to open the session
	// while it is down. Unset leaves the platform's default.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	ConnectRetrySeconds *int32 `json:"connectRetrySeconds,omitempty"`

	// ExtendedNextHop advertises the extended next hop capability (RFC
	// 8950), so a session over IPv6 can carry IPv4 unicast routes with IPv6
	// next hops.
	// +optional
	ExtendedNextHop *bool `json:"extendedNextHop,omitempty"`

	// LocalAddress is the local IP address the session is sourced from, or
	// the name of the local interface whose address is used. Unset leaves
	// the source to the route toward the peer.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:XValidation:rule="isIP(self) || self.matches('^[A-Za-z0-9][A-Za-z0-9_./:-]*$')",message="localAddress must be an IP address or an interface name"
	LocalAddress *string `json:"localAddress,omitempty"`
}

// BGPBFD is a session's BFD settings. The timer fields have the names, units
// and ranges of Galactic's FRRBFDProfile.
type BGPBFD struct {
	// Enabled runs BFD on the session.
	Enabled bool `json:"enabled"`

	// DetectMultiplier is how many intervals may pass without a packet
	// before the session is declared down. Unset leaves the platform's
	// default.
	// +optional
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=255
	DetectMultiplier *int32 `json:"detectMultiplier,omitempty"`

	// ReceiveIntervalMilliseconds is the minimum interval between control
	// packets the element is willing to receive.
	// +optional
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=60000
	ReceiveIntervalMilliseconds *int32 `json:"receiveIntervalMilliseconds,omitempty"`

	// TransmitIntervalMilliseconds is the minimum interval between control
	// packets the element sends.
	// +optional
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=60000
	TransmitIntervalMilliseconds *int32 `json:"transmitIntervalMilliseconds,omitempty"`
}

// SendCommunityType restricts which community attributes are sent to a peer.
//
// +kubebuilder:validation:Enum=standard;extended;large;both
type SendCommunityType string

// The send-community types.
const (
	SendCommunityStandard SendCommunityType = "standard"
	SendCommunityExtended SendCommunityType = "extended"
	SendCommunityLarge    SendCommunityType = "large"
	SendCommunityBoth     SendCommunityType = "both"
)

// BGPPrefixLimitAction is what a session does once a family's received
// prefixes exceed the limit.
//
// +kubebuilder:validation:Enum=WarnOnly;Restart;Shutdown
type BGPPrefixLimitAction string

// The prefix-limit actions.
const (
	BGPPrefixLimitWarnOnly BGPPrefixLimitAction = "WarnOnly"
	BGPPrefixLimitRestart  BGPPrefixLimitAction = "Restart"
	BGPPrefixLimitShutdown BGPPrefixLimitAction = "Shutdown"
)

// BGPPrefixLimit bounds the prefixes a peer may send in one family.
//
// +kubebuilder:validation:XValidation:rule="(self.action == 'Restart') == has(self.restartMinutes)",message="restartMinutes is required with, and only with, action Restart"
type BGPPrefixLimit struct {
	// Maximum is the number of prefixes accepted before the action applies.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4294967295
	Maximum int64 `json:"maximum"`

	// WarningThresholdPercent logs a warning once received prefixes reach
	// this share of maximum.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	WarningThresholdPercent *int32 `json:"warningThresholdPercent,omitempty"`

	// Action is what happens once maximum is exceeded.
	Action BGPPrefixLimitAction `json:"action"`

	// RestartMinutes is the delay before a Restart action re-establishes
	// the session.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	RestartMinutes *int32 `json:"restartMinutes,omitempty"`
}

// BGPNextHopMode controls the next hop a peer family advertises.
//
// +kubebuilder:validation:Enum=Unchanged;Self;SelfForce
type BGPNextHopMode string

// The next-hop modes.
const (
	BGPNextHopUnchanged BGPNextHopMode = "Unchanged"
	BGPNextHopSelf      BGPNextHopMode = "Self"
	BGPNextHopSelfForce BGPNextHopMode = "SelfForce"
)

// BGPFamilySettings are one address family's settings for a neighbor or a
// peer group. They have the names and shapes of Galactic's
// BGPPeerFamilySettings, less its FRR-only block. On a neighbor, an unset
// field falls through to the group's setting for the same family.
//
// +kubebuilder:validation:XValidation:rule="self.afi == 'ipv4' ? self.safi == 'unicast' : true",message="IPv4 only supports unicast SAFI"
// +kubebuilder:validation:XValidation:rule="self.afi == 'ipv6' ? self.safi == 'unicast' : true",message="IPv6 only supports unicast SAFI"
// +kubebuilder:validation:XValidation:rule="self.afi == 'l2vpn' ? self.safi == 'evpn' : true",message="L2VPN only supports evpn SAFI"
type BGPFamilySettings struct {
	// AFI is the address family indicator.
	AFI AFI `json:"afi"`

	// SAFI is the subsequent address family indicator.
	SAFI SAFI `json:"safi"`

	// SoftReconfigurationInbound keeps a copy of the routes received from
	// the peer, so an import policy change applies without a refresh.
	// +optional
	SoftReconfigurationInbound *bool `json:"softReconfigurationInbound,omitempty"`

	// PrefixLimit bounds the prefixes the peer may send in this family.
	// +optional
	PrefixLimit *BGPPrefixLimit `json:"prefixLimit,omitempty"`

	// SendCommunity restricts the community attributes sent to the peer.
	// Unset leaves the platform's default.
	// +optional
	SendCommunity *SendCommunityType `json:"sendCommunity,omitempty"`

	// AllowASIn accepts routes whose AS path holds the local ASN up to this
	// many times.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	AllowASIn *int32 `json:"allowASIn,omitempty"`

	// ImportPolicyRef names the PolicyDefinition applied to routes received
	// from the peer in this family.
	// +optional
	ImportPolicyRef *LocalObjectRef `json:"importPolicyRef,omitempty"`

	// ExportPolicyRef names the PolicyDefinition applied to routes sent to
	// the peer in this family.
	// +optional
	ExportPolicyRef *LocalObjectRef `json:"exportPolicyRef,omitempty"`

	// NextHopMode controls the advertised next hop.
	// +optional
	NextHopMode *BGPNextHopMode `json:"nextHopMode,omitempty"`

	// RouteReflectorClient treats the peer as a route-reflector client in
	// this family.
	// +optional
	RouteReflectorClient *bool `json:"routeReflectorClient,omitempty"`
}

// BGPNeighborList is a list of BGPNeighbor objects.
//
// +kubebuilder:object:root=true
type BGPNeighborList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BGPNeighbor `json:"items"`
}
