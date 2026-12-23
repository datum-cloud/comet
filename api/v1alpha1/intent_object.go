// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// IntentCovered is true while the element's platform covers every field the
// intent object sets, and unknown until the element has a ready platform.
const IntentCovered = "Covered"

// Reasons of the Covered condition.
const (
	// ReasonCovered means the platform covers every field.
	ReasonCovered = "Covered"

	// ReasonNotCovered means the object sets a field the platform does not
	// cover. The message names each one.
	ReasonNotCovered = "NotCovered"

	// ReasonElementNotFound means the element does not exist.
	ReasonElementNotFound = "ElementNotFound"

	// ReasonPlatformUnresolved means the element has no resolved platform.
	ReasonPlatformUnresolved = "PlatformUnresolved"

	// ReasonPlatformNotFound means the element's platform does not exist.
	ReasonPlatformNotFound = "PlatformNotFound"

	// ReasonPlatformNotReady means the element's platform is not ready.
	ReasonPlatformNotReady = "PlatformNotReady"
)

// IntentObject is an object of any intent kind.
//
// +kubebuilder:object:generate=false
type IntentObject interface {
	metav1.Object
	runtime.Object

	// GetNetworkElementRef returns the reference to the element the object
	// configures.
	GetNetworkElementRef() NetworkElementRef

	// GetIntentStatus returns the object's status, for reading and writing.
	GetIntentStatus() *IntentStatus
}

// IntentKinds returns one empty object of every intent kind.
func IntentKinds() []IntentObject {
	var kinds []IntentObject
	for _, obj := range intentObjects() {
		if intent, ok := obj.(IntentObject); ok {
			kinds = append(kinds, intent)
		}
	}

	return kinds
}

// GetNetworkElementRef implements IntentObject.
func (o *Interface) GetNetworkElementRef() NetworkElementRef { return o.Spec.NetworkElementRef }

// GetIntentStatus implements IntentObject.
func (o *Interface) GetIntentStatus() *IntentStatus { return &o.Status }

// GetNetworkElementRef implements IntentObject.
func (o *VLAN) GetNetworkElementRef() NetworkElementRef { return o.Spec.NetworkElementRef }

// GetIntentStatus implements IntentObject.
func (o *VLAN) GetIntentStatus() *IntentStatus { return &o.Status }

// GetNetworkElementRef implements IntentObject.
func (o *BGPInstance) GetNetworkElementRef() NetworkElementRef { return o.Spec.NetworkElementRef }

// GetIntentStatus implements IntentObject.
func (o *BGPInstance) GetIntentStatus() *IntentStatus { return &o.Status }

// GetNetworkElementRef implements IntentObject.
func (o *BGPNeighbor) GetNetworkElementRef() NetworkElementRef { return o.Spec.NetworkElementRef }

// GetIntentStatus implements IntentObject.
func (o *BGPNeighbor) GetIntentStatus() *IntentStatus { return &o.Status.IntentStatus }

// GetNetworkElementRef implements IntentObject.
func (o *BGPPeerGroup) GetNetworkElementRef() NetworkElementRef { return o.Spec.NetworkElementRef }

// GetIntentStatus implements IntentObject.
func (o *BGPPeerGroup) GetIntentStatus() *IntentStatus { return &o.Status }

// GetNetworkElementRef implements IntentObject.
func (o *PolicyDefinition) GetNetworkElementRef() NetworkElementRef { return o.Spec.NetworkElementRef }

// GetIntentStatus implements IntentObject.
func (o *PolicyDefinition) GetIntentStatus() *IntentStatus { return &o.Status }

// GetNetworkElementRef implements IntentObject.
func (o *PrefixSet) GetNetworkElementRef() NetworkElementRef { return o.Spec.NetworkElementRef }

// GetIntentStatus implements IntentObject.
func (o *PrefixSet) GetIntentStatus() *IntentStatus { return &o.Status }

// GetNetworkElementRef implements IntentObject.
func (o *CommunitySet) GetNetworkElementRef() NetworkElementRef { return o.Spec.NetworkElementRef }

// GetIntentStatus implements IntentObject.
func (o *CommunitySet) GetIntentStatus() *IntentStatus { return &o.Status }

// GetNetworkElementRef implements IntentObject.
func (o *BGPNetwork) GetNetworkElementRef() NetworkElementRef { return o.Spec.NetworkElementRef }

// GetIntentStatus implements IntentObject.
func (o *BGPNetwork) GetIntentStatus() *IntentStatus { return &o.Status }

// GetNetworkElementRef implements IntentObject.
func (o *StaticRoute) GetNetworkElementRef() NetworkElementRef { return o.Spec.NetworkElementRef }

// GetIntentStatus implements IntentObject.
func (o *StaticRoute) GetIntentStatus() *IntentStatus { return &o.Status }
