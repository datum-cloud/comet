// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"net/netip"
	"slices"
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// A message that names the first instance with a problem has to name the same
// one each time.
func TestNetworkInstancesSorted(t *testing.T) {
	want := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	s := mustDial(t, startStub(t, &stubServer{get: func(string) (*gpb.GetResponse, error) {
		return &gpb.GetResponse{Notification: []*gpb.Notification{{Update: []*gpb.Update{jsonUpdate("/network-instances",
			`{"network-instance": [{"name": "c"}, {"name": "h"}, {"name": "a"}, {"name": "f"}, {"name": "b"}, {"name": "g"}, {"name": "e"}, {"name": "d"}]}`)}}}}, nil
	}}, "127.0.0.1"))
	instances, err := s.NetworkInstances(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for i := range instances {
		got = append(got, instances[i].Name)
	}
	if !slices.Equal(got, want) {
		t.Errorf("instances = %v, want %v", got, want)
	}
}

// Elements answer for interfaces and network instances in different shapes.
func TestManagementShapes(t *testing.T) {
	const instances = "/network-instances/network-instance"
	for name, tc := range map[string]struct{ interfaces, networkInstances []*gpb.Update }{
		"one value": {
			[]*gpb.Update{jsonUpdate("/interfaces", `{"openconfig-interfaces:interface": [{"name": "mgmt0", "subinterfaces": {"subinterface": [
			  {"index": 7, "openconfig-if-ip:ipv4": {"addresses": {"address": [{"ip": "192.0.2.1"}]}}}]}},
			  {"name": "vlan10", "openconfig-vlan:routed-vlan": {"openconfig-if-ip:ipv6": {"addresses": {"address": [{"state": {"ip": "2001:db8::1"}}]}}}}]}`)},
			[]*gpb.Update{jsonUpdate("/network-instances", `{"openconfig-network-instance:network-instance": [
			  {"name": "global", "state": {"type": "openconfig-network-instance-types:DEFAULT_INSTANCE"}, "interfaces": {"interface": [{"id": "vlan10"}]}},
			  {"name": "mgmt", "state": {"type": "L3VRF"}, "interfaces": {"interface": [{"id": "x", "state": {"interface": "mgmt0", "subinterface": 7}}]}}]}`)},
		},
		"a value per leaf": {
			[]*gpb.Update{
				textUpdate("/interfaces/interface[name=mgmt0]/subinterfaces/subinterface[index=7]/ipv4/addresses/address[ip=192.0.2.1]/state/ip", "192.0.2.1"),
				textUpdate("/interfaces/interface[name=vlan10]/routed-vlan/ipv6/addresses/address[ip=2001:db8::1]/state/ip", "2001:db8::1"),
			},
			[]*gpb.Update{
				textUpdate(instances+"[name=global]/state/type", "DEFAULT_INSTANCE"),
				textUpdate(instances+"[name=global]/interfaces/interface[id=vlan10]/state/id", "vlan10"),
				textUpdate(instances+"[name=mgmt]/interfaces/interface[id=x]/state/interface", "mgmt0"),
				{Path: jsonUpdate(instances+"[name=mgmt]/interfaces/interface[id=x]/state/subinterface", "").Path, Val: &gpb.TypedValue{Value: &gpb.TypedValue_UintVal{UintVal: 7}}},
			},
		},
		"an id that names the subinterface": {
			[]*gpb.Update{jsonUpdate("/interfaces", `{"interface": [{"name": "mgmt0", "subinterfaces": {"subinterface": [
			  {"index": 7, "ipv4": {"addresses": {"address": [{"ip": "192.0.2.1"}]}}}]}},
			  {"name": "vlan10", "routed-vlan": {"ipv6": {"addresses": {"address": [{"ip": "2001:db8::1"}, {"ip": "not an address"}]}}}}]}`)},
			[]*gpb.Update{
				jsonUpdate(instances+"[name=global]", `{"config": {"type": "DEFAULT_INSTANCE"}, "interfaces": {"interface": [{"id": "vlan10"}]}}`),
				jsonUpdate(instances+"[name=mgmt]", `{"interfaces": {"interface": [{"id": "mgmt0.7"}]}}`),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := mustDial(t, startStub(t, &stubServer{get: func(path string) (*gpb.GetResponse, error) {
				updates := map[string][]*gpb.Update{"interfaces": tc.interfaces, "network-instances": tc.networkInstances}[path]
				if updates == nil {
					return nil, status.Error(codes.NotFound, "no such path")
				}

				return &gpb.GetResponse{Notification: []*gpb.Notification{{Update: updates}}}, nil
			}}, "127.0.0.1"))

			mgmt := InterfaceAddress{"mgmt0", "7", netip.MustParseAddr("192.0.2.1")}
			vlan := InterfaceAddress{"vlan10", "", netip.MustParseAddr("2001:db8::1")}
			addresses, err := s.InterfaceAddresses(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(addresses, []InterfaceAddress{mgmt, vlan}) {
				t.Errorf("addresses = %+v, want %+v and %+v", addresses, mgmt, vlan)
			}

			got, err := s.NetworkInstances(t.Context(), []string{"mgmt"})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 2 {
				t.Fatalf("instances = %+v, want global and mgmt", got)
			}
			other := mgmt
			other.Subinterface = "0"
			for i := range got {
				n := &got[i]
				isDefault := n.Name == "global"
				if n.Default != isDefault || n.Holds(vlan) != isDefault || n.Holds(mgmt) == isDefault || n.Holds(other) {
					t.Errorf("instance %+v: default %t, holds vlan10 %t, mgmt0.7 %t, mgmt0.0 %t", n, n.Default, n.Holds(vlan), n.Holds(mgmt), n.Holds(other))
				}
			}
		})
	}
}
