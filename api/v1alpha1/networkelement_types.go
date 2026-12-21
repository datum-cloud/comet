// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// Lifecycle is a network element's lifecycle stage, with Fleet's values.
//
// +kubebuilder:validation:Enum=Active;Decommissioning;Retired
type Lifecycle string

const (
	// LifecycleActive is an element in service.
	LifecycleActive Lifecycle = "Active"

	// LifecycleDecommissioning is an element leaving service. It takes no
	// new activations.
	LifecycleDecommissioning Lifecycle = "Decommissioning"

	// LifecycleRetired is an element out of service for good. It takes no
	// new activations.
	LifecycleRetired Lifecycle = "Retired"
)

// NetworkElement condition types.
const (
	// NetworkElementReady is true when every reach field is resolved and
	// nothing blocks the element.
	NetworkElementReady = "Ready"

	// NetworkElementReachable is true while the agent holds a gNMI session to
	// the element.
	NetworkElementReachable = "Reachable"

	// NetworkElementIdentityVerified is true when the serial the element
	// reports equals spec.serial.
	NetworkElementIdentityVerified = "IdentityVerified"

	// NetworkElementPlatformSupported is true when the element's model, OS
	// and gNMI capabilities are ones its Platform's provider declares.
	NetworkElementPlatformSupported = "PlatformSupported"

	// NetworkElementInventorySynced is true while the Fleet sync still finds
	// the element's Fleet record.
	NetworkElementInventorySynced = "InventorySynced"
)

// NetworkElement condition reasons.
const (
	// ReasonBindingConflict means two NetworkElementBindings supply the same
	// field for one element.
	ReasonBindingConflict = "BindingConflict"

	// ReasonFieldUnresolved means neither the element nor a binding supplies
	// a required field.
	ReasonFieldUnresolved = "FieldUnresolved"

	// ReasonResolved means every required field is resolved.
	ReasonResolved = "Resolved"
)

// Reasons of the Reachable and IdentityVerified conditions. Both can also
// have ReasonFieldUnresolved.
const (
	// ReasonConnected means the agent holds a session to the element.
	ReasonConnected = "Connected"

	// ReasonConnecting means the agent has not finished its first attempt
	// with the element's current settings.
	ReasonConnecting = "Connecting"

	// ReasonConnectionLost means the session's connection ended and the agent
	// is opening another.
	ReasonConnectionLost = "ConnectionLost"

	// ReasonConnectionFailed means the agent could not connect to any of the
	// element's addresses.
	ReasonConnectionFailed = "ConnectionFailed"

	// ReasonTLSRefused means the element's certificate did not verify, or the
	// element refused the agent's.
	ReasonTLSRefused = "TLSRefused"

	// ReasonGNMIFailed means the agent connected, but a gNMI call it needs
	// failed.
	ReasonGNMIFailed = "GNMIFailed"

	// ReasonCredentialsInvalid means a Secret the element names is missing or
	// does not hold what a session needs.
	ReasonCredentialsInvalid = "CredentialsInvalid"

	// ReasonIdentityRefused means the agent closed the session because it
	// could not verify the element's identity.
	ReasonIdentityRefused = "IdentityRefused"

	// ReasonSerialMatches means the element reports the serial in its spec.
	ReasonSerialMatches = "SerialMatches"

	// ReasonSerialMismatch means the element reports a different serial.
	ReasonSerialMismatch = "SerialMismatch"

	// ReasonSerialMissing means the element's spec has no serial, or the
	// element does not report exactly one chassis with a serial.
	ReasonSerialMissing = "SerialMissing"

	// ReasonNoSession means there is no session to verify identity on.
	ReasonNoSession = "NoSession"
)

// DefaultGNMIPort is the gNMI port the controller resolves when neither the
// element nor a binding supplies one. IANA assigns it to gNMI.
const DefaultGNMIPort int32 = 9339

// NetworkElementSpec is a network element's identity, placement and reach.
//
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.fleetDeviceRef) || (has(self.fleetDeviceRef) && self.fleetDeviceRef == oldSelf.fleetDeviceRef)",message="fleetDeviceRef is immutable once set"
type NetworkElementSpec struct {
	// FleetDeviceRef names the Fleet Device this element mirrors. It is
	// absent on a hand-authored element, may be set once, and cannot change
	// or be removed after that.
	//
	// +optional
	FleetDeviceRef *FleetDeviceReference `json:"fleetDeviceRef,omitempty"`

	// Site is the site the element is in. An agent reconciles only its own
	// site's elements.
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Site string `json:"site"`

	// Serial is the element's serial number, or the serial or UUID a virtual
	// element's platform exposes. The agent refuses an element that reports a
	// different one. It is absent when Fleet has not identified the element.
	//
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Serial string `json:"serial,omitempty"`

	// Lifecycle is the element's lifecycle stage.
	//
	// +optional
	// +kubebuilder:default=Active
	Lifecycle Lifecycle `json:"lifecycle,omitempty"`

	// FailureDomain is the set of elements that back each other up, such as
	// a pair of top-of-rack switches.
	//
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	FailureDomain string `json:"failureDomain,omitempty"`

	// Reach is how to reach the element. A value here wins over a
	// NetworkElementBinding.
	//
	// +optional
	Reach *ElementReach `json:"reach,omitempty"`
}

// FleetDeviceReference names a Fleet Device.
type FleetDeviceReference struct {
	// Name is the Device's name.
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// UID is the Device's UID.
	//
	// +required
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	UID types.UID `json:"uid"`
}

// NetworkElementStatus is what the controller resolved, what the agent
// observed and when the Fleet sync last read the element.
type NetworkElementStatus struct {
	// ObservedGeneration is the spec generation the status describes.
	//
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Resolved is the element's effective reach, written by the controller.
	//
	// +optional
	Resolved *ResolvedReach `json:"resolved,omitempty"`

	// Observed is what the agent read from the element.
	//
	// +optional
	Observed *ObservedElement `json:"observed,omitempty"`

	// InventorySyncedTime is when the Fleet sync last read the element's
	// Fleet record.
	//
	// +optional
	InventorySyncedTime *metav1.Time `json:"inventorySyncedTime,omitempty"`

	// Conditions are Ready, Reachable, IdentityVerified, PlatformSupported
	// and InventorySynced.
	//
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// ResolvedReach is an element's effective reach and failure domain, and the
// bindings they came from.
type ResolvedReach struct {
	ElementReach `json:",inline"`

	// FailureDomain is the effective failure domain.
	//
	// +optional
	FailureDomain string `json:"failureDomain,omitempty"`

	// Bindings are the NetworkElementBindings that supplied a value.
	//
	// +optional
	// +listType=set
	Bindings []string `json:"bindings,omitempty"`

	// Sources say where each value came from. A field that is unset has no
	// entry.
	//
	// +optional
	// +listType=map
	// +listMapKey=field
	Sources []ResolvedFieldSource `json:"sources,omitempty"`
}

// ResolvedSource is the kind of place a resolved value came from.
//
// +kubebuilder:validation:Enum=Spec;Binding;Default
type ResolvedSource string

const (
	// ResolvedSourceSpec is the element's own spec.
	ResolvedSourceSpec ResolvedSource = "Spec"

	// ResolvedSourceBinding is a NetworkElementBinding.
	ResolvedSourceBinding ResolvedSource = "Binding"

	// ResolvedSourceDefault is comet's own default.
	ResolvedSourceDefault ResolvedSource = "Default"
)

// ResolvedFieldSource is where one resolved value came from.
type ResolvedFieldSource struct {
	// Field is the value's path in status.resolved, such as role or
	// gnmi.port.
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	Field string `json:"field"`

	// Source is where the value came from.
	//
	// +required
	Source ResolvedSource `json:"source"`

	// Binding names the NetworkElementBinding that supplied the value, when
	// source is Binding.
	//
	// +optional
	Binding string `json:"binding,omitempty"`
}

// ObservedElement is what the agent read from an element over gNMI.
type ObservedElement struct {
	// Model is the element's hardware or virtual model.
	//
	// +optional
	Model string `json:"model,omitempty"`

	// Serial is the serial the element reports.
	//
	// +optional
	Serial string `json:"serial,omitempty"`

	// OSVersion is the network OS version the element reports.
	//
	// +optional
	OSVersion string `json:"osVersion,omitempty"`

	// GNMIVersion is the gNMI version the element reports.
	//
	// +optional
	GNMIVersion string `json:"gnmiVersion,omitempty"`

	// Encodings are the gNMI encodings the element supports.
	//
	// +optional
	// +listType=set
	Encodings []string `json:"encodings,omitempty"`
}

// NetworkElement is comet's handle on one network element: anything that
// forwards traffic and speaks gNMI. The Fleet sync writes it from Fleet's
// inventory, or an operator writes it by hand where there is no Fleet.
//
// Its name is at most 242 characters. A ConfigRevision is named after its
// element plus a hyphen and ten hex digits, and Kubernetes allows 253.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=ne,categories=comet
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 242",message="metadata.name must be at most 242 characters, so that a ConfigRevision name, which adds 11 characters, fits the Kubernetes limit of 253"
// +kubebuilder:printcolumn:name="Site",type=string,JSONPath=`.spec.site`
// +kubebuilder:printcolumn:name="Lifecycle",type=string,JSONPath=`.spec.lifecycle`
// +kubebuilder:printcolumn:name="Platform",type=string,JSONPath=`.status.resolved.platformRef.name`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type NetworkElement struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec NetworkElementSpec `json:"spec"`

	// +optional
	Status NetworkElementStatus `json:"status,omitempty"`
}

// NetworkElementList is a list of NetworkElements.
//
// +kubebuilder:object:root=true
type NetworkElementList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []NetworkElement `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &NetworkElement{}, &NetworkElementList{})

		return nil
	})
}
