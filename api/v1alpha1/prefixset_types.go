// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PrefixSetMode is the address family of a prefix set's entries.
//
// +kubebuilder:validation:Enum=IPv4;IPv6;Mixed
type PrefixSetMode string

// The prefix set modes.
const (
	PrefixSetModeIPv4  PrefixSetMode = "IPv4"
	PrefixSetModeIPv6  PrefixSetMode = "IPv6"
	PrefixSetModeMixed PrefixSetMode = "Mixed"
)

// PrefixSet is a named set of prefixes on a network element, after
// OpenConfig's defined-sets/prefix-sets. A PolicyDefinition term matches it
// with prefixSetRef.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=pfxset,categories=comet
// +kubebuilder:printcolumn:name="ELEMENT",type="string",JSONPath=".spec.networkElementRef.name"
// +kubebuilder:printcolumn:name="MODE",type="string",JSONPath=".spec.mode"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
type PrefixSet struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec   PrefixSetSpec `json:"spec"`
	Status IntentStatus  `json:"status,omitempty"`
}

// PrefixSetSpec is a prefix set's intended configuration.
//
// +kubebuilder:validation:XValidation:rule="self.mode == 'Mixed' || self.prefixes.all(p, !isCIDR(p.prefix) || cidr(p.prefix).ip().family() == (self.mode == 'IPv4' ? 4 : 6))",message="every prefix must be in the set's mode"
type PrefixSetSpec struct {
	// NetworkElementRef names the element the set is on. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkElementRef is immutable"
	NetworkElementRef NetworkElementRef `json:"networkElementRef"`

	// Mode is the family of the set's prefixes.
	Mode PrefixSetMode `json:"mode"`

	// Prefixes are the set's entries.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1024
	Prefixes []PrefixSetEntry `json:"prefixes"`
}

// PrefixSetEntry is one prefix and the range of lengths it matches. With
// neither ge nor le, it matches the prefix exactly. The bounds follow
// Galactic's BGPPrefixListEntry: the prefix length <= ge <= le <= the
// family's maximum.
//
// +kubebuilder:validation:XValidation:rule="!isCIDR(self.prefix) || cidr(self.prefix) == cidr(self.prefix).masked()",message="prefix must have no host bits set"
// +kubebuilder:validation:XValidation:rule="!isCIDR(self.prefix) || !has(self.ge) || self.ge <= (cidr(self.prefix).ip().family() == 4 ? 32 : 128)",message="ge must not exceed 32 for IPv4 or 128 for IPv6"
// +kubebuilder:validation:XValidation:rule="!isCIDR(self.prefix) || !has(self.le) || self.le <= (cidr(self.prefix).ip().family() == 4 ? 32 : 128)",message="le must not exceed 32 for IPv4 or 128 for IPv6"
// +kubebuilder:validation:XValidation:rule="!isCIDR(self.prefix) || !has(self.ge) || self.ge >= cidr(self.prefix).prefixLength()",message="ge must be at least the prefix length"
// +kubebuilder:validation:XValidation:rule="!isCIDR(self.prefix) || !has(self.le) || self.le >= (has(self.ge) ? self.ge : cidr(self.prefix).prefixLength())",message="le must be at least ge, or the prefix length when ge is unset"
type PrefixSetEntry struct {
	// Prefix is an IPv4 or IPv6 network prefix.
	Prefix IPPrefix `json:"prefix"`

	// GE is the shortest prefix length matched.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=128
	GE *int32 `json:"ge,omitempty"`

	// LE is the longest prefix length matched.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=128
	LE *int32 `json:"le,omitempty"`
}

// PrefixSetList is a list of PrefixSet objects.
//
// +kubebuilder:object:root=true
type PrefixSetList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PrefixSet `json:"items"`
}
