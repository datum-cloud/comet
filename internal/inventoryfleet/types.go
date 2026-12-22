// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package inventoryfleet

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The types below are the Fleet records the sync reads, in the
// fleet.datumapis.com/v1alpha1 API group. Fleet keeps its Go types internal to
// its module, so the sync declares its own read-only copies. Each holds only
// the fields the sync uses, and nothing here imports Fleet. Each holds its
// object metadata in a named field, not an embedded one, so that controller-gen
// does not take the types for CRDs.

// Function is what a piece of rack equipment is: the value of both
// DeviceType.spec.class and Device.spec.function.
type Function string

// Fleet's function values.
const (
	FunctionServer  Function = "server"
	FunctionNetwork Function = "network"
	FunctionPower   Function = "power"
	FunctionPassive Function = "passive"
)

// DeviceLifecycle is the service state of a Device. Fleet and comet use the
// same values.
type DeviceLifecycle string

// ScopeFacility is the Placement scope that names a facility. Every other
// scope names a rack.
const ScopeFacility = "Facility"

// LocalReference names a Fleet object in the referrer's namespace.
type LocalReference struct {
	Name string `json:"name"`
}

// Device is one actual asset.
type Device struct {
	Metadata metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec     DeviceSpec        `json:"spec"`
}

// DeviceSpec holds the Device fields the sync reads. It does not read
// reportedPlacement, which is what the hardware reports about itself, not
// where Fleet says it is installed.
type DeviceSpec struct {
	DeviceTypeRef *LocalReference `json:"deviceTypeRef,omitempty"`
	ClaimRef      LocalReference  `json:"claimRef"`
	Identity      DeviceIdentity  `json:"identity"`
	Lifecycle     DeviceLifecycle `json:"lifecycle,omitempty"`
	Function      Function        `json:"function,omitempty"`
	Components    []Component     `json:"components,omitempty"`
}

// ComponentTypeNetworkPort is the type of a Device component that is a network
// port, in Device.spec.components.
const ComponentTypeNetworkPort = "NetworkPort"

// Component is one entry of Device.spec.components. The sync reads the ID and
// the type only.
type Component struct {
	ID   string `json:"id,omitempty"`
	Type string `json:"type,omitempty"`
}

// DeviceIdentity is the Device's detected chassis identity.
type DeviceIdentity struct {
	Serial       string `json:"serial,omitempty"`
	Unidentified bool   `json:"unidentified,omitempty"`
}

// DeviceType is a hardware model.
type DeviceType struct {
	Metadata metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec     DeviceTypeSpec    `json:"spec"`
}

// DeviceTypeSpec holds the DeviceType fields the sync reads.
type DeviceTypeSpec struct {
	// Class is the default function of a Device of this model.
	Class Function `json:"class,omitempty"`
}

// DeviceClaim records where a Device is installed.
type DeviceClaim struct {
	Metadata metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec     DeviceClaimSpec   `json:"spec"`
}

// DeviceClaimSpec holds the DeviceClaim fields the sync reads.
type DeviceClaimSpec struct {
	Placement Placement `json:"placement"`
}

// Placement is the typed installation scope. A facility scope names
// facilityRef, and every rack scope names rackRef.
type Placement struct {
	Scope       string          `json:"scope"`
	FacilityRef *LocalReference `json:"facilityRef,omitempty"`
	RackRef     *LocalReference `json:"rackRef,omitempty"`
}

// Rack is a rack in a facility.
type Rack struct {
	Metadata metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec     RackSpec          `json:"spec"`
}

// RackSpec holds the Rack fields the sync reads.
type RackSpec struct {
	FacilityRef LocalReference `json:"facilityRef"`
}

// Facility is a building or room that holds racks. The sync reads it by name
// only, through the references to it.
type Facility struct {
	Metadata metav1.ObjectMeta `json:"metadata,omitempty"`
}

// Site is a group of facilities.
type Site struct {
	Metadata metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec     SiteSpec          `json:"spec"`
}

// SiteSpec holds the Site fields the sync reads.
type SiteSpec struct {
	FacilityRefs []LocalReference `json:"facilityRefs,omitempty"`
}
