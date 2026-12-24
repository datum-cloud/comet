// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package inventoryfleet

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	clocktesting "k8s.io/utils/clock/testing"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

func deviceType(name string, class Function) *DeviceType {
	return &DeviceType{Metadata: metav1.ObjectMeta{Name: name}, Spec: DeviceTypeSpec{Class: class}}
}

func rackClaim(name, rack string) *DeviceClaim {
	return &DeviceClaim{
		Metadata: metav1.ObjectMeta{Name: name},
		Spec:     DeviceClaimSpec{Placement: Placement{Scope: "RackUnits", RackRef: &LocalReference{Name: rack}}},
	}
}

func facilityClaim(name, facility string) *DeviceClaim {
	return &DeviceClaim{
		Metadata: metav1.ObjectMeta{Name: name},
		Spec:     DeviceClaimSpec{Placement: Placement{Scope: ScopeFacility, FacilityRef: &LocalReference{Name: facility}}},
	}
}

func fleetSite(name string, facilities ...string) *Site {
	s := &Site{Metadata: metav1.ObjectMeta{Name: name}}
	for _, f := range facilities {
		s.Spec.FacilityRefs = append(s.Spec.FacilityRefs, LocalReference{Name: f})
	}

	return s
}

// fixture is a catalog and configuration with a network device type, a rack
// in a facility that one configured site lists, and a facility claim.
func fixture() (Catalog, Config) {
	return Catalog{
		DeviceTypes: map[string]*DeviceType{
			"switch-a":  deviceType("switch-a", FunctionNetwork),
			"server-a":  deviceType("server-a", FunctionServer),
			"classless": deviceType("classless", ""),
		},
		Claims: map[string]*DeviceClaim{
			"claim-rack":     rackClaim("claim-rack", "rack-1"),
			"claim-facility": facilityClaim("claim-facility", "fac-1"),
			"claim-orphan":   facilityClaim("claim-orphan", "fac-elsewhere"),
			"claim-both":     facilityClaim("claim-both", "fac-shared"),
			"claim-long":     rackClaim("claim-long", strings.Repeat("r", 64)),
			"claim-norack":   rackClaim("claim-norack", "no-such-rack"),
		},
		Racks: map[string]*Rack{
			"rack-1":                {Metadata: metav1.ObjectMeta{Name: "rack-1"}, Spec: RackSpec{FacilityRef: LocalReference{Name: "fac-1"}}},
			strings.Repeat("r", 64): {Metadata: metav1.ObjectMeta{Name: strings.Repeat("r", 64)}, Spec: RackSpec{FacilityRef: LocalReference{Name: "fac-1"}}},
		},
		Sites: map[string]*Site{
			"fleet-east": fleetSite("fleet-east", "fac-1", "fac-shared"),
			"fleet-west": fleetSite("fleet-west", "fac-shared"),
		},
	}, Config{
		Sites:     []SiteMapping{{Name: "east", FleetSite: "fleet-east"}, {Name: "west", FleetSite: "fleet-west"}},
		Platforms: map[string]string{"switch-a": "router-os-1"},
	}
}

func device(name, deviceTypeName, claim string, mutate func(*DeviceSpec)) *Device {
	d := &Device{
		Metadata: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)},
		Spec: DeviceSpec{
			ClaimRef: LocalReference{Name: claim},
			Identity: DeviceIdentity{Serial: "SN1"},
		},
	}
	if deviceTypeName != "" {
		d.Spec.DeviceTypeRef = &LocalReference{Name: deviceTypeName}
	}
	if mutate != nil {
		mutate(&d.Spec)
	}

	return d
}

func TestSelected(t *testing.T) {
	catalog, _ := fixture()
	tests := []struct {
		name   string
		device *Device
		want   bool
	}{
		{"no function, network class", device("d", "switch-a", "claim-rack", nil), true},
		{"function server over a network class", device("d", "switch-a", "claim-rack", func(s *DeviceSpec) { s.Function = FunctionServer }), false},
		{"function network over a server class", device("d", "server-a", "claim-rack", func(s *DeviceSpec) { s.Function = FunctionNetwork }), true},
		{"no function, no class", device("d", "classless", "claim-rack", nil), false},
		{"no function, no device type", device("d", "", "claim-rack", nil), false},
		{"no function, device type not found", device("d", "unknown", "claim-rack", nil), false},
		{"power class", device("d", "power-a", "claim-rack", nil), false},
	}
	catalog.DeviceTypes["power-a"] = deviceType("power-a", FunctionPower)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Selected(tt.device, catalog.DeviceTypes); got != tt.want {
				t.Errorf("Selected = %v, want %v", got, tt.want)
			}
		})
	}

	_, config := fixture()
	if MapDevice(device("d", "server-a", "claim-rack", nil), catalog, config).Element != nil {
		t.Errorf("a device that is not selected maps to an element")
	}
	if MapDevice(device("d", "switch-a", "claim-rack", nil), catalog, config).Element == nil {
		t.Errorf("a selected device maps to no element")
	}
}

func TestMapDeviceIdentity(t *testing.T) {
	catalog, config := fixture()

	got := MapDevice(device("tor-1", "switch-a", "claim-rack", nil), catalog, config)
	if len(got.Failures) != 0 || got.Element == nil {
		t.Fatalf("result = %+v", got)
	}
	e := got.Element
	if e.Name != "tor-1" || e.Spec.FleetDeviceRef == nil || e.Spec.FleetDeviceRef.Name != "tor-1" || e.Spec.FleetDeviceRef.UID != "uid-tor-1" {
		t.Errorf("name and device ref = %q, %+v", e.Name, e.Spec.FleetDeviceRef)
	}
	if e.Spec.Serial != "SN1" {
		t.Errorf("serial = %q", e.Spec.Serial)
	}
	if e.Spec.Lifecycle != cometv1alpha1.LifecycleActive {
		t.Errorf("an unset lifecycle reads as %q", e.Spec.Lifecycle)
	}

	got = MapDevice(device("tor-2", "switch-a", "claim-rack", func(s *DeviceSpec) { s.Lifecycle = "Decommissioning" }), catalog, config)
	if got.Element.Spec.Lifecycle != cometv1alpha1.LifecycleDecommissioning {
		t.Errorf("lifecycle = %q", got.Element.Spec.Lifecycle)
	}

	got = MapDevice(device("a-device-with-a-long-name-"+strings.Repeat("x", 230), "switch-a", "claim-rack", nil), catalog, config)
	if got.Element != nil || len(got.Failures) != 1 || got.Failures[0].Reason != ReasonNameTooLong {
		t.Errorf("a name that is too long: %+v", got)
	}
}

func TestMapDeviceUnidentified(t *testing.T) {
	catalog, config := fixture()
	d := device("tor-1", "switch-a", "claim-rack", func(s *DeviceSpec) {
		s.Identity = DeviceIdentity{Unidentified: true}
	})

	got := MapDevice(d, catalog, config)
	if got.Element == nil || len(got.Failures) != 0 {
		t.Fatalf("result = %+v", got)
	}
	if got.Element.Spec.Serial != "" {
		t.Errorf("serial = %q, want none", got.Element.Spec.Serial)
	}

	// A device with only a system UUID has no serial either.
	d = device("tor-2", "switch-a", "claim-rack", func(s *DeviceSpec) { s.Identity = DeviceIdentity{} })
	if got := MapDevice(d, catalog, config); got.Element == nil || got.Element.Spec.Serial != "" {
		t.Errorf("a device with no serial: %+v", got)
	}
}

func TestMapDevicePlacement(t *testing.T) {
	catalog, config := fixture()

	t.Run("the claim's placement wins over the reported one", func(t *testing.T) {
		// The Device's own reported placement is not even declared in the
		// sync's types. A claim in rack-1 gives east and rack-1.
		got := MapDevice(device("tor-1", "switch-a", "claim-rack", nil), catalog, config)
		if got.Element == nil {
			t.Fatalf("result = %+v", got)
		}
		if got.Element.Spec.Site != "east" || got.Element.Spec.FailureDomain != "rack-1" {
			t.Errorf("site and failure domain = %q, %q", got.Element.Spec.Site, got.Element.Spec.FailureDomain)
		}
	})

	t.Run("a rack placement gives the rack as failure domain", func(t *testing.T) {
		for _, scope := range []string{"RackMembership", "RackUnits", "NonRackUnitMount"} {
			c := rackClaim("claim-rack", "rack-1")
			c.Spec.Placement.Scope = scope
			cat := catalog
			cat.Claims = map[string]*DeviceClaim{"claim-rack": c}
			got := MapDevice(device("tor-1", "switch-a", "claim-rack", nil), cat, config)
			if got.Element == nil || got.Element.Spec.FailureDomain != "rack-1" {
				t.Errorf("%s: result = %+v", scope, got)
			}
		}
	})

	t.Run("a facility placement gives no failure domain", func(t *testing.T) {
		got := MapDevice(device("tor-1", "switch-a", "claim-facility", nil), catalog, config)
		if got.Element == nil || len(got.Failures) != 0 {
			t.Fatalf("result = %+v", got)
		}
		if got.Element.Spec.Site != "east" || got.Element.Spec.FailureDomain != "" {
			t.Errorf("site and failure domain = %q, %q", got.Element.Spec.Site, got.Element.Spec.FailureDomain)
		}
	})

	t.Run("a facility that no configured site lists gives no element", func(t *testing.T) {
		got := MapDevice(device("tor-1", "switch-a", "claim-orphan", nil), catalog, config)
		if got.Element != nil || len(got.Failures) != 0 {
			t.Errorf("result = %+v", got)
		}
	})

	t.Run("a facility that two configured sites list is a mapping error", func(t *testing.T) {
		got := MapDevice(device("tor-1", "switch-a", "claim-both", nil), catalog, config)
		if got.Element != nil || len(got.Failures) != 1 || got.Failures[0].Reason != ReasonAmbiguousSite {
			t.Fatalf("result = %+v", got)
		}
		if msg := got.Failures[0].Error(); !strings.Contains(msg, "east") || !strings.Contains(msg, "west") {
			t.Errorf("the error does not name both sites: %s", msg)
		}
	})

	t.Run("a site that Fleet does not have lists nothing", func(t *testing.T) {
		cfg := config
		cfg.Sites = []SiteMapping{{Name: "east", FleetSite: "no-such-site"}}
		if got := MapDevice(device("tor-1", "switch-a", "claim-rack", nil), catalog, cfg); got.Element != nil || len(got.Failures) != 0 {
			t.Errorf("result = %+v", got)
		}
	})

	t.Run("a rack name over 63 characters is a mapping failure", func(t *testing.T) {
		got := MapDevice(device("tor-1", "switch-a", "claim-long", nil), catalog, config)
		if len(got.Failures) != 1 || got.Failures[0].Reason != ReasonFailureDomainTooLong {
			t.Fatalf("result = %+v", got)
		}
		if got.Element == nil || got.Element.Spec.FailureDomain != "" {
			t.Errorf("the element keeps no failure domain: %+v", got.Element)
		}
	})

	t.Run("a missing record is a mapping failure", func(t *testing.T) {
		for name, claim := range map[string]string{"no claim": "no-such-claim", "no rack": "claim-norack"} {
			got := MapDevice(device("tor-1", "switch-a", claim, nil), catalog, config)
			if got.Element != nil || len(got.Failures) != 1 || got.Failures[0].Reason != ReasonPlacementUnresolved {
				t.Errorf("%s: result = %+v", name, got)
			}
		}
	})
}

func TestMapDevicePlatform(t *testing.T) {
	catalog, config := fixture()

	got := MapDevice(device("tor-1", "switch-a", "claim-rack", nil), catalog, config)
	if len(got.Failures) != 0 || got.Element == nil || got.Element.Spec.PlatformRef == nil || got.Element.Spec.PlatformRef.Name != "router-os-1" {
		t.Errorf("a device type in the table: %+v", got)
	}

	config.Platforms = map[string]string{"other-type": "router-os-1"}
	got = MapDevice(device("tor-1", "switch-a", "claim-rack", nil), catalog, config)
	if got.Element == nil {
		t.Fatalf("a device type not in the table gives no element: %+v", got)
	}
	if got.Element.Spec.PlatformRef != nil {
		t.Errorf("platform = %+v, want none", got.Element.Spec.PlatformRef)
	}
	if len(got.Failures) != 1 || got.Failures[0].Reason != ReasonPlatformUnmapped {
		t.Errorf("failures = %+v", got.Failures)
	}
	if got.Element.Spec.Site != "east" {
		t.Errorf("the rest of the element is still mapped: %+v", got.Element.Spec)
	}
}

func TestMapDeviceNetworkPorts(t *testing.T) {
	catalog, config := fixture()
	components := func(c ...Component) func(*DeviceSpec) {
		return func(s *DeviceSpec) { s.Components = c }
	}
	for name, tc := range map[string]struct {
		components []Component
		want       []string
	}{
		"none":     {nil, nil},
		"no ports": {[]Component{{ID: "psu1", Type: "PowerInlet"}, {ID: "console0", Type: "ConsolePort"}}, nil},
		"only network ports, in order": {
			[]Component{
				{ID: "Ethernet2", Type: ComponentTypeNetworkPort}, {ID: "psu1", Type: "PowerInlet"}, {ID: "console0", Type: "ConsolePort"},
				{ID: "front1", Type: "FrontPort"}, {ID: "Ethernet1", Type: ComponentTypeNetworkPort}, {ID: "slot1", Type: "Module"},
			},
			[]string{"Ethernet2", "Ethernet1"},
		},
		"a repeated ID once": {[]Component{{ID: "Ethernet1", Type: ComponentTypeNetworkPort}, {ID: "Ethernet1", Type: ComponentTypeNetworkPort}}, []string{"Ethernet1"}},
	} {
		t.Run(name, func(t *testing.T) {
			got := MapDevice(device("tor-1", "switch-a", "claim-rack", components(tc.components...)), catalog, config)
			if got.Element == nil {
				t.Fatalf("result = %+v", got)
			}
			if !slices.Equal(got.Element.Status.NetworkPorts, tc.want) {
				t.Errorf("ports = %v, want %v", got.Element.Status.NetworkPorts, tc.want)
			}
			if tc.want == nil && got.Element.Status.NetworkPorts != nil {
				t.Errorf("ports = %#v, want unset", got.Element.Status.NetworkPorts)
			}
		})
	}
}

func TestMapDeviceUndecodable(t *testing.T) {
	catalog, config := fixture()
	catalog.Undecodable = map[string]bool{
		"DeviceType/broken-type":   true,
		"DeviceClaim/broken-claim": true,
		"Rack/broken-rack":         true,
	}
	catalog.Claims["claim-broken-rack"] = rackClaim("claim-broken-rack", "broken-rack")

	failed := func(t *testing.T, got Result, want string) {
		t.Helper()
		if got.Element != nil || len(got.Failures) != 1 || got.Failures[0].Reason != ReasonUndecodable {
			t.Fatalf("result = %+v", got)
		}
		if !strings.Contains(got.Failures[0].Message, want) {
			t.Errorf("message %q does not name %s", got.Failures[0].Message, want)
		}
	}

	t.Run("an undecodable DeviceType is a failure, not a non-network device", func(t *testing.T) {
		got := MapDevice(device("tor-1", "broken-type", "claim-facility", nil), catalog, config)
		failed(t, got, "DeviceType/broken-type")
	})

	t.Run("a device with its own function does not need its DeviceType", func(t *testing.T) {
		d := device("tor-1", "broken-type", "claim-facility", func(s *DeviceSpec) { s.Function = FunctionNetwork })
		if got := MapDevice(d, catalog, config); got.Element == nil {
			t.Errorf("result = %+v", got)
		}
	})

	t.Run("an undecodable claim or rack is a failure", func(t *testing.T) {
		failed(t, MapDevice(device("tor-1", "switch-a", "broken-claim", nil), catalog, config), "DeviceClaim/broken-claim")
		failed(t, MapDevice(device("tor-1", "switch-a", "claim-broken-rack", nil), catalog, config), "Rack/broken-rack")
	})

	t.Run("an undecodable Site is a failure unless another site lists the facility", func(t *testing.T) {
		cat := catalog
		cat.Sites = map[string]*Site{"fleet-west": fleetSite("fleet-west", "fac-shared")}
		cat.Undecodable = map[string]bool{"Site/fleet-east": true}
		failed(t, MapDevice(device("tor-1", "switch-a", "claim-facility", nil), cat, config), "Site/fleet-east")

		// fac-elsewhere is listed by no decodable site, and one site is
		// broken, so it is still unknown.
		failed(t, MapDevice(device("tor-1", "switch-a", "claim-orphan", nil), cat, config), "Site/fleet-east")

		d := facilityClaim("claim-west", "fac-shared")
		cat.Claims = map[string]*DeviceClaim{"claim-west": d}
		cat.Undecodable["Site/fleet-east"] = true
		got := MapDevice(device("tor-1", "switch-a", "claim-west", nil), cat, config)
		if got.Element == nil || got.Element.Spec.Site != "west" {
			t.Errorf("result = %+v", got)
		}
	})
}

func TestUndecodableRecordsDoNotFlipElements(t *testing.T) {
	catalog, config := fixture()
	catalog.Undecodable = map[string]bool{"DeviceType/broken-type": true}
	d := device("tor-1", "broken-type", "claim-facility", nil)
	result := MapDevice(d, catalog, config)
	snap := &snapshot{catalog: catalog, devices: map[string]*Device{"tor-1": d}, results: map[string]*Result{"tor-1": &result}}
	e := &cometv1alpha1.NetworkElement{Spec: cometv1alpha1.NetworkElementSpec{
		FleetDeviceRef: &cometv1alpha1.FleetDeviceReference{Name: "tor-1", UID: d.Metadata.UID},
	}}

	r := &reconciler{}
	if reason, message := r.whyGone(e, snap); reason != "" {
		t.Errorf("whyGone = %q, %q; want the element left alone", reason, message)
	}
}

func TestFailureCountsOnceWhileItPersists(t *testing.T) {
	m := NewMetrics(clocktesting.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)))
	registry := prometheus.NewRegistry()
	if err := m.Register(registry); err != nil {
		t.Fatal(err)
	}
	r := &reconciler{metrics: m, failing: map[string]bool{}}
	for range 3 {
		current := map[string]bool{}
		r.failure(current, "DeviceType/broken-type", ReasonUndecodable)
		r.failing = current
	}
	got := gather(t, registry)["comet_inventory_fleet_mapping_failures_total{reason=Undecodable}"]
	if got != 1 {
		t.Errorf("Undecodable counted %v times over three passes, want 1", got)
	}
}
