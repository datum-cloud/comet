// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// CommunitySetType is the community format of a set's entries.
//
// +kubebuilder:validation:Enum=standard;large
type CommunitySetType string

// The community set types.
const (
	// CommunitySetTypeStandard holds ASN:NN, IP:NN and the well-known
	// names a policy's standardCommunities action accepts, so a policy can
	// match or delete any community it sets.
	CommunitySetTypeStandard CommunitySetType = "standard"

	// CommunitySetTypeLarge holds ASN:NN:NN large communities.
	CommunitySetTypeLarge CommunitySetType = "large"
)

// CommunitySet is a named set of BGP communities on a network element, after
// OpenConfig's bgp-defined-sets/community-sets. It has the shape of
// Galactic's BGPCommunitySet.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=commset,categories=comet
// +kubebuilder:printcolumn:name="ELEMENT",type="string",JSONPath=".spec.networkElementRef.name"
// +kubebuilder:printcolumn:name="TYPE",type="string",JSONPath=".spec.type"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
type CommunitySet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec   CommunitySetSpec `json:"spec"`
	Status IntentStatus     `json:"status,omitempty"`
}

// CommunitySetSpec is a community set's intended configuration.
//
// +kubebuilder:validation:XValidation:rule="self.type == 'standard' ? self.entries.all(e, (e.matches('^[0-9]{1,5}:[0-9]{1,5}$') && int(e.split(':')[0]) <= 65535 && int(e.split(':')[1]) <= 65535) || (e.matches('^[0-9]{1,3}[.][0-9]{1,3}[.][0-9]{1,3}[.][0-9]{1,3}:[0-9]{1,5}$') && isIP(e.split(':')[0]) && int(e.split(':')[1]) <= 65535) || e in ['graceful-shutdown', 'no-export', 'no-advertise', 'blackhole', 'local-AS', 'internet', 'no-llgr', 'llgr-stale', 'accept-own']) : true",message="standard entries must be ASN:NN or IP:NN with each number at most 65535, or a well-known name a set action accepts"
// +kubebuilder:validation:XValidation:rule="self.type == 'large' ? self.entries.all(e, e.matches('^[0-9]{1,10}:[0-9]{1,10}:[0-9]{1,10}$') && e.split(':').all(n, int(n) <= 4294967295)) : true",message="large entries must be ASN:NN:NN with each number at most 4294967295"
type CommunitySetSpec struct {
	// NetworkElementRef names the element the set is on. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkElementRef is immutable"
	NetworkElementRef NetworkElementRef `json:"networkElementRef"`

	// Type is the format of every entry.
	Type CommunitySetType `json:"type"`

	// Entries are the set's communities.
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=32
	Entries []string `json:"entries"`
}

// CommunitySetList is a list of CommunitySet objects.
//
// +kubebuilder:object:root=true
type CommunitySetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []CommunitySet `json:"items"`
}
