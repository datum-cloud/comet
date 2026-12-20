// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

// ElementReach is how comet reaches a network element: its role, its
// platform, its gNMI endpoint and the credentials to use. A NetworkElement
// sets it in spec.reach, a NetworkElementBinding supplies it for the
// elements it selects, and the controller resolves the effective values into
// the element's status.resolved.
type ElementReach struct {
	// Role is the element's role in the network, such as a top-of-rack switch
	// or a spine. comet treats it as an opaque string.
	//
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Role string `json:"role,omitempty"`

	// PlatformRef names the Platform, in the element's namespace, that
	// compiles the element's config.
	//
	// +optional
	PlatformRef *InventoryObjectReference `json:"platformRef,omitempty"`

	// GNMI is the element's gNMI endpoint.
	//
	// +optional
	GNMI *GNMIReach `json:"gnmi,omitempty"`

	// CredentialsRef names the Secret, in the element's namespace, that holds
	// the credentials the agent presents to the element.
	//
	// +optional
	CredentialsRef *InventoryObjectReference `json:"credentialsRef,omitempty"`
}

// GNMIReach is a gNMI endpoint and how to verify it.
type GNMIReach struct {
	// Addresses are the management addresses or host names of the element,
	// tried in order.
	//
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	Addresses []string `json:"addresses,omitempty"`

	// Port is the gNMI port. It has no default here, because a default would
	// make every binding supply it and two bindings supplying one field
	// conflict; the controller applies the default when it resolves.
	//
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`

	// TLSServerName is the name the element's server certificate must carry,
	// when it differs from the address.
	//
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	TLSServerName string `json:"tlsServerName,omitempty"`

	// CABundleRef names the Secret key, in the element's namespace, that
	// holds the CA bundle the element's server certificate must chain to.
	//
	// +optional
	CABundleRef *InventorySecretKeyReference `json:"caBundleRef,omitempty"`
}

// InventoryObjectReference names an object in the referrer's namespace.
type InventoryObjectReference struct {
	// Name is the object's name.
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// InventorySecretKeyReference names one key of a Secret in the referrer's
// namespace.
type InventorySecretKeyReference struct {
	// Name is the Secret's name.
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Key is the key in the Secret's data.
	//
	// +optional
	// +kubebuilder:default=ca.crt
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Key string `json:"key,omitempty"`
}
