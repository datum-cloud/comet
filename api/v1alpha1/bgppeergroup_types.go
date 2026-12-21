// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BGPPeerGroup is a set of session settings that BGPNeighbors on one network
// element share, after OpenConfig's bgp/peer-groups. It has the shape of
// Galactic's BGPPeerProfile. A neighbor's own settings override the group's
// field by field.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=bgppg,categories=comet
// +kubebuilder:printcolumn:name="ELEMENT",type="string",JSONPath=".spec.networkElementRef.name"
// +kubebuilder:printcolumn:name="PEER-ASN",type="integer",JSONPath=".spec.peerASN"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
type BGPPeerGroup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec   BGPPeerGroupSpec `json:"spec"`
	Status IntentStatus     `json:"status,omitempty"`
}

// BGPPeerGroupSpec is a peer group's intended configuration.
//
// +kubebuilder:validation:XValidation:rule="!has(self.holdTime) || !has(self.keepaliveTime) || duration(self.holdTime) == duration('0s') || duration(self.keepaliveTime) < duration(self.holdTime)",message="keepaliveTime must be less than holdTime",fieldPath=".keepaliveTime"
type BGPPeerGroupSpec struct {
	// NetworkElementRef names the element the group is on. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkElementRef is immutable"
	NetworkElementRef NetworkElementRef `json:"networkElementRef"`

	// PeerASN, when set, is the remote ASN of every member.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4294967295
	PeerASN *int64 `json:"peerASN,omitempty"`

	// Description is a one-line note configured on the group.
	// +optional
	// +kubebuilder:validation:MaxLength=80
	// +kubebuilder:validation:Pattern=`^[^\r\n]*$`
	Description string `json:"description,omitempty"`

	// Transport holds the members' transport settings.
	// +optional
	Transport *BGPTransport `json:"transport,omitempty"`

	// HoldTime is the members' BGP hold timer: 0 (disabled) or 3s to
	// 65535s (RFC 4271).
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) == duration('0s') || (duration(self) >= duration('3s') && duration(self) <= duration('65535s'))",message="holdTime must be 0 or between 3s and 65535s"
	HoldTime *metav1.Duration `json:"holdTime,omitempty"`

	// KeepaliveTime is the members' BGP keepalive interval: 0 (disabled)
	// or 1s to 21845s. It must be less than a non-zero holdTime.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) == duration('0s') || (duration(self) >= duration('1s') && duration(self) <= duration('21845s'))",message="keepaliveTime must be 0 or between 1s and 21845s"
	KeepaliveTime *metav1.Duration `json:"keepaliveTime,omitempty"`

	// BFD runs Bidirectional Forwarding Detection on the members' sessions.
	// +optional
	BFD *BGPBFD `json:"bfd,omitempty"`

	// AddressFamilies are the families a member activates, with their
	// settings.
	// +optional
	// +listType=map
	// +listMapKey=afi
	// +listMapKey=safi
	// +kubebuilder:validation:MaxItems=8
	AddressFamilies []BGPFamilySettings `json:"addressFamilies,omitempty"`
}

// BGPPeerGroupList is a list of BGPPeerGroup objects.
//
// +kubebuilder:object:root=true
type BGPPeerGroupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []BGPPeerGroup `json:"items"`
}
