// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package inventoryfleet

import (
	"fmt"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

const (
	// maxElementName is the longest NetworkElement name. See the element's
	// validation rule.
	maxElementName = 242

	// maxFailureDomain is the length limit of spec.failureDomain.
	maxFailureDomain = 63
)

// Reasons of a MappingFailure.
const (
	// ReasonPlacementUnresolved means a record the Device's placement needs is
	// missing or names nothing.
	ReasonPlacementUnresolved = "PlacementUnresolved"

	// ReasonAmbiguousSite means two configured sites list the Device's
	// facility.
	ReasonAmbiguousSite = "AmbiguousSite"

	// ReasonPlatformUnmapped means the lookup table has no platform for the
	// Device's type.
	ReasonPlatformUnmapped = "PlatformUnmapped"

	// ReasonFailureDomainTooLong means the rack's name does not fit in
	// spec.failureDomain.
	ReasonFailureDomainTooLong = "FailureDomainTooLong"

	// ReasonNameTooLong means the Device's name does not fit in an element's
	// name.
	ReasonNameTooLong = "NameTooLong"
)

// MappingFailure is something the sync could not map for one Device.
type MappingFailure struct {
	// Device is the name of the Fleet Device.
	Device string
	// Reason is one of the Reason constants of this package.
	Reason  string
	Message string
}

// Error implements error.
func (f MappingFailure) Error() string {
	return fmt.Sprintf("device %s: %s: %s", f.Device, f.Reason, f.Message)
}

// SiteMapping ties a comet site to the Fleet Site whose facilities it holds.
type SiteMapping struct {
	// Name is the comet site name, which becomes an element's spec.site.
	Name string
	// FleetSite is the name of the Fleet Site.
	FleetSite string
}

// Config is what the sync is configured with.
type Config struct {
	// Sites are the comet sites the sync writes elements for.
	Sites []SiteMapping

	// Platforms maps a DeviceType name to the name of a comet Platform. It is
	// data, so a deployment supplies it.
	Platforms map[string]string
}

// Catalog is the Fleet records one namespace holds, each by name. A Device and
// the records it references are in the same namespace.
type Catalog struct {
	DeviceTypes map[string]*DeviceType
	Claims      map[string]*DeviceClaim
	Racks       map[string]*Rack
	Sites       map[string]*Site

	// Undecodable names the records that exist in Fleet but could not be
	// decoded, as "<kind>/<name>". They are in none of the maps above, so a
	// lookup that finds nothing can tell a missing record from a broken one.
	Undecodable map[string]bool
}

// undecodableKey is the key of a record in Catalog.Undecodable.
func undecodableKey(kind, name string) string { return kind + "/" + name }

// Result is what one Device maps to.
type Result struct {
	// Element is the element for the Device. It is nil when the Device is not
	// a network device, when its facility is in no configured site, and when a
	// failure leaves nothing to write. The element's name and spec are set.
	Element *cometv1alpha1.NetworkElement

	// Failures are what could not be mapped. An element can come with
	// failures, and then lacks the fields that failed.
	Failures []MappingFailure
}

// FunctionOf returns the Device's effective function: its own function when
// set, else the class of its DeviceType, else none. It repeats Fleet's rule.
func FunctionOf(device *Device, deviceTypes map[string]*DeviceType) Function {
	if device == nil {
		return ""
	}
	if device.Spec.Function != "" {
		return device.Spec.Function
	}
	if device.Spec.DeviceTypeRef == nil {
		return ""
	}
	deviceType := deviceTypes[device.Spec.DeviceTypeRef.Name]
	if deviceType == nil {
		return ""
	}

	return deviceType.Spec.Class
}

// Selected reports whether the sync mirrors the Device: its effective
// function is network.
func Selected(device *Device, deviceTypes map[string]*DeviceType) bool {
	return FunctionOf(device, deviceTypes) == FunctionNetwork
}

// MapDevice maps one Fleet Device to a network element. The sync's only
// inputs are the arguments, so the result is the same on every call.
func MapDevice(device *Device, catalog Catalog, config Config) Result {
	// A device with no function of its own takes it from its DeviceType. When
	// that record cannot be decoded, the function is unknown, not absent.
	if device.Spec.Function == "" && device.Spec.DeviceTypeRef != nil {
		if key := undecodableKey(kindDeviceType, device.Spec.DeviceTypeRef.Name); catalog.Undecodable[key] {
			return Result{Failures: []MappingFailure{{Device: device.Metadata.Name, Reason: ReasonUndecodable, Message: fmt.Sprintf("%s cannot be decoded, so the device's function is unknown", key)}}}
		}
	}
	if !Selected(device, catalog.DeviceTypes) {
		return Result{}
	}

	fail := func(reason, format string, args ...any) MappingFailure {
		return MappingFailure{Device: device.Metadata.Name, Reason: reason, Message: fmt.Sprintf(format, args...)}
	}

	if len(device.Metadata.Name) > maxElementName {
		return Result{Failures: []MappingFailure{fail(ReasonNameTooLong, "the name is %d characters and an element's is at most %d", len(device.Metadata.Name), maxElementName)}}
	}

	rack, facility, failure := placementOf(device, catalog)
	if failure != nil {
		return Result{Failures: []MappingFailure{*failure}}
	}

	site, ambiguous := siteOf(facility, catalog, config)
	if site == "" && len(ambiguous) == 0 {
		// No decodable site lists the facility. A site that cannot be decoded
		// might.
		for _, mapping := range config.Sites {
			if key := undecodableKey(kindSite, mapping.FleetSite); catalog.Undecodable[key] {
				return Result{Failures: []MappingFailure{fail(ReasonUndecodable, "%s cannot be decoded, so it is unknown whether it lists facility %s", key, facility)}}
			}
		}
	}
	switch {
	case len(ambiguous) > 1:
		return Result{Failures: []MappingFailure{fail(ReasonAmbiguousSite, "facility %s is listed by %d configured sites: %s", facility, len(ambiguous), strings.Join(ambiguous, ", "))}}
	case site == "":
		return Result{}
	}

	element := &cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Name: device.Metadata.Name},
		Spec: cometv1alpha1.NetworkElementSpec{
			FleetDeviceRef: &cometv1alpha1.FleetDeviceReference{Name: device.Metadata.Name, UID: device.Metadata.UID},
			Site:           site,
			Lifecycle:      cometv1alpha1.Lifecycle(device.Spec.Lifecycle),
		},
	}
	if element.Spec.Lifecycle == "" {
		element.Spec.Lifecycle = cometv1alpha1.LifecycleActive
	}
	if !device.Spec.Identity.Unidentified {
		element.Spec.Serial = strings.TrimSpace(device.Spec.Identity.Serial)
	}

	element.Status.NetworkPorts = networkPortsOf(device)

	result := Result{Element: element}
	switch {
	case rack == "":
		// A facility placement has no failure domain.
	case len(rack) > maxFailureDomain:
		result.Failures = append(result.Failures, fail(ReasonFailureDomainTooLong, "rack %s is %d characters and a failure domain is at most %d", rack, len(rack), maxFailureDomain))
	default:
		element.Spec.FailureDomain = rack
	}

	if platform := platformOf(device, config); platform != "" {
		element.Spec.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: platform}
	} else {
		result.Failures = append(result.Failures, fail(ReasonPlatformUnmapped, "no platform is configured for device type %q", deviceTypeName(device)))
	}

	return result
}

// placementOf reads the Device's claim and returns the rack name, which is
// empty for a facility placement, and the facility name.
func placementOf(device *Device, catalog Catalog) (rack, facility string, failure *MappingFailure) {
	unresolved := func(format string, args ...any) (string, string, *MappingFailure) {
		return "", "", &MappingFailure{Device: device.Metadata.Name, Reason: ReasonPlacementUnresolved, Message: fmt.Sprintf(format, args...)}
	}

	undecodable := func(kind, name string) (string, string, *MappingFailure) {
		key := undecodableKey(kind, name)

		return "", "", &MappingFailure{Device: device.Metadata.Name, Reason: ReasonUndecodable, Message: key + " cannot be decoded"}
	}

	claim := catalog.Claims[device.Spec.ClaimRef.Name]
	if claim == nil && catalog.Undecodable[undecodableKey(kindDeviceClaim, device.Spec.ClaimRef.Name)] {
		return undecodable(kindDeviceClaim, device.Spec.ClaimRef.Name)
	}
	if claim == nil {
		return unresolved("claim %q is not found", device.Spec.ClaimRef.Name)
	}
	placement := claim.Spec.Placement
	if placement.Scope == ScopeFacility {
		if placement.FacilityRef == nil || placement.FacilityRef.Name == "" {
			return unresolved("claim %q has a facility scope and no facility", claim.Metadata.Name)
		}

		return "", placement.FacilityRef.Name, nil
	}

	if placement.RackRef == nil || placement.RackRef.Name == "" {
		return unresolved("claim %q has scope %q and no rack", claim.Metadata.Name, placement.Scope)
	}
	r := catalog.Racks[placement.RackRef.Name]
	if r == nil && catalog.Undecodable[undecodableKey(kindRack, placement.RackRef.Name)] {
		return undecodable(kindRack, placement.RackRef.Name)
	}
	if r == nil {
		return unresolved("rack %q is not found", placement.RackRef.Name)
	}
	if r.Spec.FacilityRef.Name == "" {
		return unresolved("rack %q names no facility", r.Metadata.Name)
	}

	return r.Metadata.Name, r.Spec.FacilityRef.Name, nil
}

// siteOf returns the comet site whose Fleet Site lists the facility. When
// more than one does, it returns all their names.
func siteOf(facility string, catalog Catalog, config Config) (site string, ambiguous []string) {
	var matches []string
	for _, mapping := range config.Sites {
		fleetSite := catalog.Sites[mapping.FleetSite]
		if fleetSite == nil {
			continue
		}
		for _, ref := range fleetSite.Spec.FacilityRefs {
			if ref.Name == facility {
				matches = append(matches, mapping.Name)

				break
			}
		}
	}
	switch len(matches) {
	case 0:
		return "", nil
	case 1:
		return matches[0], nil
	default:
		return "", matches
	}
}

// networkPortsOf returns the IDs of the Device's NetworkPort components, in
// the Device's order and without repeats, or nil when there are none. Other
// component types, such as power and console ports, are left out.
func networkPortsOf(device *Device) []string {
	var ports []string
	for _, c := range device.Spec.Components {
		if c.Type == ComponentTypeNetworkPort && c.ID != "" && !slices.Contains(ports, c.ID) {
			ports = append(ports, c.ID)
		}
	}

	return ports
}

func platformOf(device *Device, config Config) string {
	if device.Spec.DeviceTypeRef == nil {
		return ""
	}

	return config.Platforms[device.Spec.DeviceTypeRef.Name]
}

func deviceTypeName(device *Device) string {
	if device.Spec.DeviceTypeRef == nil {
		return ""
	}

	return device.Spec.DeviceTypeRef.Name
}
