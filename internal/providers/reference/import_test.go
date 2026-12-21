// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package reference

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/protobuf/proto"

	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

func resources(resp *providerv1alpha1.ImportResponse) map[string]string {
	out := map[string]string{}
	for _, r := range resp.GetResources() {
		out[r.GetKind()+"/"+r.GetName()] = string(r.GetJson())
	}
	return out
}

func wantObject(kind, name, spec string) string {
	return string(resource(kind, name, spec).GetJson())
}

func TestImport(t *testing.T) {
	resp := importConfig(t, notify("leaf1",
		upd("/interfaces", `{"interface":[
			{"name":"eth1/1","config":{"name":"eth1/1","type":"iana-if-type:ethernetCsmacd","mtu":9000,"loopback-mode":"FACILITY"},
			 "state":{"oper-status":"UP"},
			 "ethernet":{"config":{"port-speed":"openconfig-if-ethernet:SPEED_100GB"}}},
			{"name":"eth2","config":{"name":"eth2","type":"iana-if-type:ethernetCsmacd","enabled":false}},
			{"name":"vlan10","config":{"name":"vlan10","type":"iana-if-type:l3ipvlan"}}]}`),
		upd("/network-instances/network-instance[name=default]/vlans/vlan[vlan-id=10]/config/name", `"servers"`),
		upd("/system/clock/config/timezone-name", `"UTC"`),
	))
	diff(t, "resources", resources(resp), map[string]string{
		"Interface/leaf1-eth1-1": wantObject("Interface", "leaf1-eth1-1", `"name":"eth1/1","type":"Ethernet","adminState":"Up","mtu":9000`),
		"VLAN/leaf1-vlan-10":     wantObject("VLAN", "leaf1-vlan-10", `"vlanID":10,"name":"servers"`),
	})
	// eth2 has exactly the unused-port config, so it is neither.
	refused := map[string]string{
		"/interfaces/interface[name=eth1/1]/config/loopback-mode":       `"FACILITY"`,
		"/interfaces/interface[name=eth1/1]/ethernet/config/port-speed": `"openconfig-if-ethernet:SPEED_100GB"`,
		"/interfaces/interface[name=vlan10]/name":                       `"vlan10"`,
		"/interfaces/interface[name=vlan10]/config/name":                `"vlan10"`,
		"/interfaces/interface[name=vlan10]/config/type":                `"iana-if-type:l3ipvlan"`,
		"/system/clock/config/timezone-name":                            `"UTC"`,
	}
	n := resp.GetRefusedLeaves().GetGnmi().GetNotifications()[0]
	diff(t, "refused leaves", leafValues(n), refused)
	if n.GetPrefix().GetTarget() != "leaf1" {
		t.Errorf("refused leaves are for target %q, want leaf1", n.GetPrefix().GetTarget())
	}
	reasons := refusals(resp.GetRefusals())
	for p := range refused {
		if reasons[p] == "" {
			t.Errorf("%s has no refusal with a reason", p)
		}
	}
}

// TestImportOutsideAPILimits checks that a value the schema takes and the
// typed field does not is refused, and never in an object the API server
// would reject.
func TestImportOutsideAPILimits(t *testing.T) {
	const instance = "/network-instances/network-instance[name=default]/protocols/protocol[identifier=BGP][name=BGP]/bgp"
	const static = "/network-instances/network-instance[name=default]/protocols/protocol[identifier=STATIC][name=STATIC]/static-routes"
	const family = `"afi-safis":{"afi-safi":[{"afi-safi-name":"IPV4_UNICAST","config":{"afi-safi-name":"IPV4_UNICAST","enabled":true}}]}`
	for name, tc := range map[string]struct {
		update  *gnmi.Update
		objects []string
		refused string
	}{
		"VLAN name with a space": {
			upd("/network-instances/network-instance[name=default]/vlans/vlan[vlan-id=10]", `{"vlan-id":10,"config":{"vlan-id":10,"name":"old servers"}}`),
			[]string{"VLAN/vlan-10"},
			"/network-instances/network-instance[name=default]/vlans/vlan[vlan-id=10]/config/name",
		},
		"keepalive over the hold time": {
			upd(instance+"/neighbors/neighbor[neighbor-address=192.0.2.1]", `{"neighbor-address":"192.0.2.1","config":{"neighbor-address":"192.0.2.1","peer-as":64501},"timers":{"config":{"hold-time":9,"keepalive-interval":20}},`+family+`}`),
			[]string{"BGPNeighbor/192-0-2-1"},
			instance + "/neighbors/neighbor[neighbor-address=192.0.2.1]/timers/config/keepalive-interval",
		},
		"BFD interval of part of a millisecond": {
			upd(instance+"/neighbors/neighbor[neighbor-address=192.0.2.1]", `{"neighbor-address":"192.0.2.1","config":{"neighbor-address":"192.0.2.1","peer-as":64501},"enable-bfd":{"config":{"enabled":true,"required-minimum-receive":300500}},`+family+`}`),
			[]string{"BGPNeighbor/192-0-2-1"},
			instance + "/neighbors/neighbor[neighbor-address=192.0.2.1]/enable-bfd/config/required-minimum-receive",
		},
		"next hop of the other family": {
			upd(static+"/static[prefix=198.51.100.0/24]", `{"prefix":"198.51.100.0/24","config":{"prefix":"198.51.100.0/24"},"next-hops":{"next-hop":[{"index":"0","config":{"index":"0","next-hop":"2001:db8::1"}}]}}`),
			nil,
			static + "/static[prefix=198.51.100.0/24]/next-hops/next-hop[index=0]/config/next-hop",
		},
		"address on a switchport": {
			upd("/interfaces/interface[name=eth1]", `{"name":"eth1","config":{"name":"eth1","type":"iana-if-type:ethernetCsmacd"},"ethernet":{"switched-vlan":{"config":{"interface-mode":"ACCESS","access-vlan":10}}},"subinterfaces":{"subinterface":[{"index":0,"config":{"index":0},"ipv4":{"addresses":{"address":[{"ip":"192.0.2.1","config":{"ip":"192.0.2.1","prefix-length":24}}]}}}]}}`),
			[]string{"Interface/eth1"},
			"/interfaces/interface[name=eth1]/ethernet/switched-vlan/config/access-vlan",
		},
		"statements out of order": {
			upd("/routing-policy/policy-definitions/policy-definition[name=export]", `{"name":"export","config":{"name":"export"},"statements":{"statement":[{"name":"20","config":{"name":"20"},"actions":{"config":{"policy-result":"ACCEPT_ROUTE"}}},{"name":"10","config":{"name":"10"},"actions":{"config":{"policy-result":"REJECT_ROUTE"}}}]}}`),
			nil,
			"/routing-policy/policy-definitions/policy-definition[name=export]/statements/statement[name=20]/actions/config/policy-result",
		},
	} {
		t.Run(name, func(t *testing.T) {
			resp := importConfig(t, notify("", tc.update))
			if got := slices.Sorted(maps.Keys(resources(resp))); !slices.Equal(got, tc.objects) {
				t.Errorf("objects = %v, want %v", got, tc.objects)
			}
			if refusals(resp.GetRefusals())[tc.refused] == "" {
				t.Errorf("refusals = %v, want %s", refusals(resp.GetRefusals()), tc.refused)
			}
		})
	}
}

// TestImportNames checks that two interfaces whose names become the same
// object name get two objects, whatever order the element sends them in.
func TestImportNames(t *testing.T) {
	a := upd("/interfaces/interface[name=eth1/1]/config", `{"name":"eth1/1","type":"iana-if-type:ethernetCsmacd","mtu":1500}`)
	b := upd("/interfaces/interface[name=eth1.1]/config", `{"name":"eth1.1","type":"iana-if-type:ethernetCsmacd","mtu":9000}`)
	first, second := importConfig(t, notify("leaf1", a, b)), importConfig(t, notify("leaf1", b, a))
	if len(resources(first)) != 2 {
		t.Errorf("objects = %v, want two", slices.Sorted(maps.Keys(resources(first))))
	}
	diff(t, "the other order", resources(second), resources(first))
}

func TestNormalize(t *testing.T) {
	const static = "/network-instances/network-instance[name=default]/protocols/protocol[identifier=STATIC][name=STATIC]/static-routes"
	in := notify("leaf1",
		upd("/openconfig-interfaces:interfaces/interface[name=eth2]", `{"name":"eth2","config":{"name":"eth2","type":"ethernetCsmacd","enabled":true,"mtu":1500.0,"loopback-mode":"NONE"},"state":{"oper-status":"UP"},"ethernet":{"switched-vlan":{"config":{"interface-mode":"TRUNK","trunk-vlans":["20..22",10]}}},"subinterfaces":{"subinterface":[{"index":0,"config":{"index":0}}]}}`),
		upd("/interfaces/interface[name=eth1]/subinterfaces/subinterface[index=0]/ipv6/addresses/address[ip=2001:DB8:0:0::1]/config/prefix-length", `64`),
		upd(static, `{"static":[{"prefix":"198.51.100.0/24","config":{"prefix":"198.51.100.0/24"},"next-hops":{"next-hop":[{"index":"1","config":{"index":"1","next-hop":"192.0.2.2"}},{"index":"0","config":{"index":"0","next-hop":"192.0.2.1"}}]}}]}`),
		upd("/routing-policy/policy-definitions/policy-definition[name=import]/statements", `{"statement":[{"name":"20","config":{"name":"20"}},{"name":"3","config":{"name":"3"}}]}`),
		upd("/system/clock/config/timezone-name", `"UTC"`),
	)
	got := normalize(t, in)
	const eth1, route = "/interfaces/interface[name=eth1]", static + "/static[prefix=198.51.100.0/24]"
	const protocol = "/network-instances/network-instance[name=default]/protocols/protocol[identifier=STATIC][name=STATIC]"
	const addr = eth1 + "/subinterfaces/subinterface[index=0]/ipv6/addresses/address[ip=2001:db8::1]"
	diff(t, "canonical form", leafValues(got), map[string]string{
		"/interfaces/interface[name=eth2]/name":                                         `"eth2"`,
		"/interfaces/interface[name=eth2]/config/name":                                  `"eth2"`,
		"/interfaces/interface[name=eth2]/config/type":                                  `"iana-if-type:ethernetCsmacd"`,
		"/interfaces/interface[name=eth2]/config/mtu":                                   `1500`,
		"/interfaces/interface[name=eth2]/ethernet/switched-vlan/config/interface-mode": `"TRUNK"`,
		"/interfaces/interface[name=eth2]/ethernet/switched-vlan/config/trunk-vlans":    `[10,20,21,22]`,
		// The platform's schema leaves this one out, so it is kept as it is.
		"/interfaces/interface[name=eth2]/config/loopback-mode": `"NONE"`,
		eth1 + "/name":        `"eth1"`,
		eth1 + "/config/name": `"eth1"`,
		eth1 + "/subinterfaces/subinterface[index=0]/index":        `0`,
		eth1 + "/subinterfaces/subinterface[index=0]/config/index": `0`,
		addr + "/ip":                   `"2001:db8::1"`,
		addr + "/config/ip":            `"2001:db8::1"`,
		addr + "/config/prefix-length": `64`,
		"/network-instances/network-instance[name=default]/name":                        `"default"`,
		"/network-instances/network-instance[name=default]/config/name":                 `"default"`,
		protocol + "/identifier":                                                        `"openconfig-policy-types:STATIC"`,
		protocol + "/name":                                                              `"STATIC"`,
		protocol + "/config/identifier":                                                 `"openconfig-policy-types:STATIC"`,
		protocol + "/config/name":                                                       `"STATIC"`,
		route + "/prefix":                                                               `"198.51.100.0/24"`,
		route + "/config/prefix":                                                        `"198.51.100.0/24"`,
		route + "/next-hops/next-hop[index=192.0.2.1]/index":                            `"192.0.2.1"`,
		route + "/next-hops/next-hop[index=192.0.2.1]/config/index":                     `"192.0.2.1"`,
		route + "/next-hops/next-hop[index=192.0.2.1]/config/next-hop":                  `"192.0.2.1"`,
		route + "/next-hops/next-hop[index=192.0.2.2]/index":                            `"192.0.2.2"`,
		route + "/next-hops/next-hop[index=192.0.2.2]/config/index":                     `"192.0.2.2"`,
		route + "/next-hops/next-hop[index=192.0.2.2]/config/next-hop":                  `"192.0.2.2"`,
		"/routing-policy/policy-definitions/policy-definition[name=import]/name":        `"import"`,
		"/routing-policy/policy-definitions/policy-definition[name=import]/config/name": `"import"`,
		"/routing-policy/policy-definitions/policy-definition[name=import]/statements":  `{"statement":[{"config":{"name":"20"},"name":"20"},{"config":{"name":"3"},"name":"3"}]}`,
		"/system/clock/config/timezone-name":                                            `"UTC"`,
	})
	if !slices.IsSortedFunc(got.GetUpdate(), func(a, b *gnmi.Update) int { return comparePaths(a.GetPath(), b.GetPath()) }) {
		t.Error("updates are not sorted by path")
	}

	again := normalize(t, gnmiPayload(&providerv1alpha1.GNMIPayload{Notifications: []*gnmi.Notification{got}}))
	if !proto.Equal(got, again) {
		t.Errorf("Normalize of its own output changed it:\n%v\nto\n%v", got, again)
	}
}

// TestNormalizeRepeatedNextHop checks next hops whose indexes are in each
// other's way: two are the same, and one has the index another should have.
func TestNormalizeRepeatedNextHop(t *testing.T) {
	const static = "/network-instances/network-instance[name=default]/protocols/protocol[identifier=STATIC][name=STATIC]/static-routes/static[prefix=198.51.100.0/24]"
	for name, hops := range map[string]string{
		"same next hop twice":  `[{"index":"0","config":{"next-hop":"192.0.2.1"}},{"index":"00","config":{"next-hop":"192.0.2.1"}}]`,
		"index of another hop": `[{"index":"0","config":{"next-hop":"192.0.2.1"}},{"index":"192.0.2.1","config":{"next-hop":"192.0.2.2"}}]`,
	} {
		once := normalize(t, notify("", upd(static+"/next-hops", `{"next-hop":`+hops+`}`)))
		again := normalize(t, notify("", once.GetUpdate()...))
		if !proto.Equal(once, again) {
			t.Errorf("%s: Normalize of its own output changed it:\n%v\nto\n%v", name, once, again)
		}
		for i := range 2 {
			index := []string{"192.0.2.1", map[string]string{"same next hop twice": "0", "index of another hop": "192.0.2.2"}[name]}[i]
			if _, ok := leafValues(once)[static+"/next-hops/next-hop[index="+index+"]/config/next-hop"]; !ok {
				t.Errorf("%s: no next hop with index %s", name, index)
			}
		}
	}
}

// TestRefusedKeyOfTwo checks an entry with two keys, one of which the schema
// refuses and one of which the config leaves out. The provider fills in the
// second, and must not report it as the element's.
func TestRefusedKeyOfTwo(t *testing.T) {
	const prefix = "/routing-policy/defined-sets/prefix-sets/prefix-set[name=aggregates]/prefixes/prefix[ip-prefix=::ffff:192.0.2.1][masklength-range=exact]"
	payload := notify("", upd(prefix, `{"config":{"ip-prefix":"::ffff:192.0.2.1","masklength-range":null}}`))
	for p := range refusals(importConfig(t, payload).GetRefusals()) {
		if !strings.HasPrefix(p, prefix) {
			t.Errorf("refused %s, which is not in the config", p)
		}
	}
	once := normalize(t, payload)
	if len(leafValues(once)) != len(once.GetUpdate()) {
		t.Errorf("a path is in the result twice: %v", once)
	}
	if again := normalize(t, notify("", once.GetUpdate()...)); !proto.Equal(once, again) {
		t.Errorf("Normalize of its own output changed it:\n%v\nto\n%v", once, again)
	}
}

// TestNormalizeDeletes checks that a later notification's delete applies, and
// that the result still says so.
func TestNormalizeDeletes(t *testing.T) {
	p := gnmiPayload(&providerv1alpha1.GNMIPayload{Notifications: []*gnmi.Notification{
		{Update: []*gnmi.Update{
			upd("/interfaces/interface[name=eth1]/config/mtu", `1500`),
			upd("/interfaces/interface[name=eth1]/config/description", `"uplink"`),
		}},
		{Delete: []*gnmi.Path{upd("/interfaces/interface[name=eth1]/config/mtu", `0`).GetPath()}},
	}})
	got := normalize(t, p)
	if _, ok := leafValues(got)["/interfaces/interface[name=eth1]/config/mtu"]; ok {
		t.Error("the deleted leaf is still there")
	}
	if want := []string{"/interfaces/interface[name=eth1]/config/mtu"}; !slices.Equal(pathStrings(got.GetDelete()), want) {
		t.Errorf("deletes = %v, want %v", pathStrings(got.GetDelete()), want)
	}
}

// TestMalformedConfig checks values no element should send. Import refuses
// the leaf and returns only objects that compile, and Normalize shows the
// value as it is and stays idempotent.
func TestMalformedConfig(t *testing.T) {
	const eth1 = "/interfaces/interface[name=eth1]"
	for name, tc := range map[string]struct {
		config  string
		refused string
		value   string
	}{
		"fraction": {
			`{"config":{"name":"eth1","type":"iana-if-type:ethernetCsmacd","mtu":1500.5}}`,
			eth1 + "/config/mtu", `1500.5`,
		},
		"null": {
			`{"config":{"name":"eth1","type":"iana-if-type:ethernetCsmacd","mtu":null}}`,
			eth1 + "/config/mtu", `null`,
		},
		"name other than the key": {
			`{"config":{"name":"eth2","type":"iana-if-type:ethernetCsmacd"}}`,
			eth1 + "/config/name", `"eth2"`,
		},
		"index other than the key": {
			`{"config":{"name":"eth1","type":"iana-if-type:ethernetCsmacd"},"subinterfaces":{"subinterface":[{"index":0,"config":{"index":5}}]}}`,
			eth1 + "/subinterfaces/subinterface[index=0]/config/index", `5`,
		},
		"null in place of the key": {
			`{"config":{"name":"eth1","type":"iana-if-type:ethernetCsmacd"},"subinterfaces":{"subinterface":[{"index":0,"config":{"index":null},"ipv6":{"config":{"enabled":true}}}]}}`,
			eth1 + "/subinterfaces/subinterface[index=0]/config/index", `null`,
		},
		"key the schema refuses": {
			`{"config":{"name":"eth1","type":"iana-if-type:ethernetCsmacd"},"subinterfaces":{"subinterface":[{"index":0,"ipv6":{"config":{"enabled":true},"addresses":{"address":[{"ip":"::ffff:192.0.2.1","config":{"prefix-length":64}}]}}}]}}`,
			eth1 + "/subinterfaces/subinterface[index=0]/ipv6/addresses/address[ip=::ffff:192.0.2.1]/config/prefix-length", `64`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			payload := notify("", upd(eth1, tc.config))
			resp := importConfig(t, payload)
			if refusals(resp.GetRefusals())[tc.refused] == "" {
				t.Errorf("refusals = %v, want %s", refusals(resp.GetRefusals()), tc.refused)
			}
			if got := slices.Sorted(maps.Keys(resources(resp))); !slices.Equal(got, []string{"Interface/eth1"}) {
				t.Errorf("objects = %v, want Interface/eth1", got)
			}
			compiled(t, compile(t, "", resp.GetResources()...))

			once := normalize(t, payload)
			if got := leafValues(once)[tc.refused]; got != tc.value {
				t.Errorf("Normalize gives %s = %s, want %s", tc.refused, got, tc.value)
			}
			if len(leafValues(once)) != len(once.GetUpdate()) {
				t.Errorf("a path is in the result twice: %v", once)
			}
			again := normalize(t, gnmiPayload(&providerv1alpha1.GNMIPayload{Notifications: []*gnmi.Notification{once}}))
			if !proto.Equal(once, again) {
				t.Errorf("Normalize of its own output changed it:\n%v\nto\n%v", once, again)
			}
		})
	}
}
