// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PolicyAction is the disposition of a route a policy term matches.
//
// +kubebuilder:validation:Enum=permit;deny
type PolicyAction string

// The policy actions.
const (
	PolicyActionPermit PolicyAction = "permit"
	PolicyActionDeny   PolicyAction = "deny"
)

// BGPOrigin is the BGP origin attribute (RFC 4271).
//
// +kubebuilder:validation:Enum=igp;egp;incomplete
type BGPOrigin string

// The origin values.
const (
	BGPOriginIGP        BGPOrigin = "igp"
	BGPOriginEGP        BGPOrigin = "egp"
	BGPOriginIncomplete BGPOrigin = "incomplete"
)

// CommunityOperation is how a community action combines with a route's
// existing communities.
//
// +kubebuilder:validation:Enum=Add;Replace
type CommunityOperation string

// The community operations.
const (
	CommunityOperationAdd     CommunityOperation = "Add"
	CommunityOperationReplace CommunityOperation = "Replace"
)

// PolicyDefinition is an ordered routing policy on a network element, after
// OpenConfig's routing-policy/policy-definitions. Its terms have the names
// and shapes of Galactic's BGPPolicy terms, less the EVPN, SRv6 and FRR-only
// matches and actions. BGPNeighbor and BGPPeerGroup family settings, and
// BGPNetwork, reference it by name.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=poldef,categories=comet
// +kubebuilder:printcolumn:name="ELEMENT",type="string",JSONPath=".spec.networkElementRef.name"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
type PolicyDefinition struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec   PolicyDefinitionSpec `json:"spec"`
	Status IntentStatus         `json:"status,omitempty"`
}

// PolicyDefinitionSpec is a policy's intended configuration.
type PolicyDefinitionSpec struct {
	// NetworkElementRef names the element the policy is on. Immutable.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="networkElementRef is immutable"
	NetworkElementRef NetworkElementRef `json:"networkElementRef"`

	// Terms are the policy's statements, evaluated from the lowest sequence
	// to the highest.
	// +listType=map
	// +listMapKey=sequence
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	Terms []PolicyTerm `json:"terms"`
}

// PolicyTerm is one ordered statement of a policy.
//
// +kubebuilder:validation:XValidation:rule="self.action == 'deny' ? !has(self.set) : true",message="set actions are not permitted on deny terms"
type PolicyTerm struct {
	// Sequence is the evaluation order. Lower values are evaluated first.
	// Unique within the policy.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Sequence int32 `json:"sequence"`

	// Description is a one-line note on the term.
	// +optional
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^[^\r\n]*$`
	Description string `json:"description,omitempty"`

	// Match is the conditions under which the term applies. Every condition
	// set must hold.
	Match PolicyMatch `json:"match"`

	// Action is the disposition of a matching route.
	Action PolicyAction `json:"action"`

	// Set is the changes made to a permitted route.
	// +optional
	Set *PolicySetActions `json:"set,omitempty"`
}

// PolicyMatch is a term's match conditions.
//
// +kubebuilder:validation:XValidation:rule="!has(self.any) || !self.any || (!has(self.addressFamilies) && !has(self.prefixSetRef) && !has(self.communitySetRef) && !has(self.largeCommunitySetRef) && !has(self.localPreference) && !has(self.med))",message="any excludes every other match condition"
type PolicyMatch struct {
	// Any matches every route.
	// +optional
	Any *bool `json:"any,omitempty"`

	// AddressFamilies limits the match to these families.
	// +optional
	// +kubebuilder:validation:MaxItems=8
	AddressFamilies []AddressFamily `json:"addressFamilies,omitempty"`

	// PrefixSetRef matches routes whose prefix is in the named PrefixSet.
	// +optional
	PrefixSetRef *LocalObjectRef `json:"prefixSetRef,omitempty"`

	// CommunitySetRef matches routes carrying a community in the named
	// standard CommunitySet.
	// +optional
	CommunitySetRef *LocalObjectRef `json:"communitySetRef,omitempty"`

	// LargeCommunitySetRef matches routes carrying a large community in the
	// named large CommunitySet.
	// +optional
	LargeCommunitySetRef *LocalObjectRef `json:"largeCommunitySetRef,omitempty"`

	// LocalPreference matches routes by LOCAL_PREF.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4294967295
	LocalPreference *int64 `json:"localPreference,omitempty"`

	// MED matches routes by Multi-Exit Discriminator.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4294967295
	MED *int64 `json:"med,omitempty"`
}

// PolicySetActions are the changes a permit term makes to a route.
type PolicySetActions struct {
	// LocalPreference sets LOCAL_PREF.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4294967295
	LocalPreference *int64 `json:"localPreference,omitempty"`

	// Metric sets the MED.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4294967295
	Metric *int64 `json:"metric,omitempty"`

	// Origin sets the origin attribute.
	// +optional
	Origin *BGPOrigin `json:"origin,omitempty"`

	// AsPath prepends to the AS path.
	// +optional
	AsPath *PolicyASPathSet `json:"asPath,omitempty"`

	// NextHop overrides the next hop.
	// +optional
	NextHop *PolicyNextHopSet `json:"nextHop,omitempty"`

	// StandardCommunities adds to or replaces the route's standard
	// communities.
	// +optional
	StandardCommunities *StandardCommunityAction `json:"standardCommunities,omitempty"`

	// LargeCommunities adds to or replaces the route's large communities.
	// +optional
	LargeCommunities *LargeCommunityAction `json:"largeCommunities,omitempty"`

	// DeleteCommunitySetRef removes the standard communities in the named
	// CommunitySet.
	// +optional
	DeleteCommunitySetRef *LocalObjectRef `json:"deleteCommunitySetRef,omitempty"`

	// DeleteLargeCommunitySetRef removes the large communities in the named
	// CommunitySet.
	// +optional
	DeleteLargeCommunitySetRef *LocalObjectRef `json:"deleteLargeCommunitySetRef,omitempty"`
}

// PolicyASPathSet prepends an AS number to the AS path.
type PolicyASPathSet struct {
	// Prepend is how many times the AS number is prepended.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=10
	Prepend int32 `json:"prepend"`

	// ASN is the AS number prepended. Unset prepends the local ASN.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4294967295
	ASN *int64 `json:"asn,omitempty"`
}

// PolicyNextHopSet overrides a route's next hop.
//
// +kubebuilder:validation:XValidation:rule="(has(self.self) && self.self) != has(self.address)",message="set either self: true or address, not both"
type PolicyNextHopSet struct {
	// Self sets the next hop to the element's own session address.
	// +optional
	Self *bool `json:"self,omitempty"`

	// Address sets the next hop to this IP address.
	// +optional
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="address must be a valid IP address"
	Address *string `json:"address,omitempty"`
}

// StandardCommunityAction sets standard communities on a route.
type StandardCommunityAction struct {
	// Operation is Add or Replace.
	Operation CommunityOperation `json:"operation"`

	// Values are ASN:NN communities or well-known community names.
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=21
	// +kubebuilder:validation:XValidation:rule="self.all(c, (c.matches('^[0-9]{1,5}:[0-9]{1,5}$') && int(c.split(':')[0]) <= 65535 && int(c.split(':')[1]) <= 65535) || c in ['graceful-shutdown', 'no-export', 'no-advertise', 'blackhole', 'local-AS', 'internet', 'no-llgr', 'llgr-stale', 'accept-own'])",message="each value must be ASN:NN or a well-known community name"
	Values []string `json:"values"`
}

// LargeCommunityAction sets large communities on a route.
type LargeCommunityAction struct {
	// Operation is Add or Replace.
	Operation CommunityOperation `json:"operation"`

	// Values are ASN:NN:NN large communities.
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="self.all(c, c.matches('^[0-9]{1,10}:[0-9]{1,10}:[0-9]{1,10}$') && c.split(':').all(n, int(n) <= 4294967295))",message="each value must be ASN:NN:NN with each number at most 4294967295"
	Values []string `json:"values"`
}

// PolicyDefinitionList is a list of PolicyDefinition objects.
//
// +kubebuilder:object:root=true
type PolicyDefinitionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PolicyDefinition `json:"items"`
}
