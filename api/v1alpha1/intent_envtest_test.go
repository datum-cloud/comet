// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/testenv"
)

const (
	testNamespace = "default"
	testElement   = "leaf1"
)

// intentShortNames is each intent kind's short name from
// docs/design.md#api. crd_names_test.go checks the whole table against the
// design; this test checks what the API server serves.
var intentShortNames = map[string]string{
	"Interface":        "cif",
	"VLAN":             "cvlan",
	"BGPInstance":      "bgpi",
	"BGPNeighbor":      "bgpn",
	"BGPPeerGroup":     "bgppg",
	"PolicyDefinition": "poldef",
	"PrefixSet":        "pfxset",
	"CommunitySet":     "commset",
	"BGPNetwork":       "bgpnet",
	"StaticRoute":      "sroute",
}

func meta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: testNamespace}
}

func seconds(n int) *metav1.Duration {
	return &metav1.Duration{Duration: time.Duration(n) * time.Second}
}

func elementRef() cometv1alpha1.NetworkElementRef {
	return cometv1alpha1.NetworkElementRef{Name: testElement}
}

// validObjects returns one valid object of every intent kind, each using
// most of its kind's fields.
func validObjects() []client.Object {
	unicast4 := cometv1alpha1.AddressFamily{AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIUnicast}
	unicast6 := cometv1alpha1.AddressFamily{AFI: cometv1alpha1.AFIIPv6, SAFI: cometv1alpha1.SAFIUnicast}
	vlan := func(id int32) *cometv1alpha1.VLANID { v := cometv1alpha1.VLANID(id); return &v }

	return []client.Object{
		&cometv1alpha1.Interface{
			ObjectMeta: meta("leaf1-eth1-1"),
			Spec: cometv1alpha1.InterfaceSpec{
				NetworkElementRef: elementRef(),
				Name:              "eth1/1",
				Type:              cometv1alpha1.InterfaceTypeEthernet,
				AdminState:        cometv1alpha1.AdminStateUp,
				Description:       "uplink to spine1",
				MTU:               ptr.To[int32](9100),
				Addresses:         []cometv1alpha1.IPPrefix{"192.0.2.1/31", "2001:db8::1/127"},
			},
		},
		&cometv1alpha1.Interface{
			ObjectMeta: meta("leaf1-bond1"),
			Spec: cometv1alpha1.InterfaceSpec{
				NetworkElementRef: elementRef(),
				Name:              "bond1",
				Type:              cometv1alpha1.InterfaceTypeAggregate,
				Aggregate: &cometv1alpha1.InterfaceAggregate{
					Members:  []cometv1alpha1.InterfaceName{"eth1/2", "eth1/3"},
					LACPMode: cometv1alpha1.LACPModeActive,
					LACPRate: ptr.To(cometv1alpha1.LACPRateFast),
					MinLinks: ptr.To[int32](1),
				},
				Switchport: &cometv1alpha1.InterfaceSwitchport{
					Mode:       cometv1alpha1.SwitchportModeTrunk,
					NativeVLAN: vlan(1),
					TrunkVLANs: []cometv1alpha1.VLANID{100, 200},
				},
			},
		},
		&cometv1alpha1.Interface{
			ObjectMeta: meta("leaf1-eth1-4-100"),
			Spec: cometv1alpha1.InterfaceSpec{
				NetworkElementRef: elementRef(),
				Name:              "eth1/4.100",
				Type:              cometv1alpha1.InterfaceTypeSubinterface,
				IPv6LinkLocalOnly: ptr.To(true),
				Addresses:         []cometv1alpha1.IPPrefix{"198.51.100.1/24"},
				Subinterface: &cometv1alpha1.InterfaceSubinterface{
					Parent: "eth1/4",
					Index:  100,
					VLANID: vlan(100),
				},
			},
		},
		&cometv1alpha1.VLAN{
			ObjectMeta: meta("leaf1-vlan100"),
			Spec: cometv1alpha1.VLANSpec{
				NetworkElementRef: elementRef(),
				VLANID:            100,
				Name:              "servers",
				SVIInterfaceRef:   &cometv1alpha1.LocalObjectRef{Name: "leaf1-vlan100-svi"},
			},
		},
		&cometv1alpha1.BGPInstance{
			ObjectMeta: meta(testElement + "-default"),
			Spec: cometv1alpha1.BGPInstanceSpec{
				NetworkElementRef: elementRef(),
				NetworkInstance:   cometv1alpha1.NetworkInstanceDefault,
				LocalASN:          64496,
				RouterID:          "192.0.2.255",
				AddressFamilies:   []cometv1alpha1.AddressFamily{unicast4, unicast6},
				FamilySettings: []cometv1alpha1.BGPInstanceFamilySettings{
					{AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIUnicast, MaximumPaths: ptr.To[int32](8)},
				},
			},
		},
		&cometv1alpha1.BGPNeighbor{
			ObjectMeta: meta("leaf1-spine1"),
			Spec: cometv1alpha1.BGPNeighborSpec{
				NetworkElementRef: elementRef(),
				PeerASN:           64497,
				Address:           "2001:db8::",
				Description:       "spine1",
				PeerGroupRef:      &cometv1alpha1.LocalObjectRef{Name: "leaf1-spines"},
				Transport: &cometv1alpha1.BGPTransport{
					EBGPMultihopTTL:              ptr.To[int32](2),
					AdvertisementIntervalSeconds: ptr.To[int32](0),
					ConnectRetrySeconds:          ptr.To[int32](10),
					ExtendedNextHop:              ptr.To(true),
					LocalAddress:                 ptr.To("lo0"),
				},
				HoldTime:      &metav1.Duration{Duration: 9 * time.Second},
				KeepaliveTime: &metav1.Duration{Duration: 3 * time.Second},
				BFD: &cometv1alpha1.BGPBFD{
					Enabled:                      true,
					DetectMultiplier:             ptr.To[int32](3),
					ReceiveIntervalMilliseconds:  ptr.To[int32](300),
					TransmitIntervalMilliseconds: ptr.To[int32](300),
				},
				AddressFamilies: []cometv1alpha1.AddressFamily{unicast4, unicast6},
				FamilySettings: []cometv1alpha1.BGPFamilySettings{{
					AFI:                        cometv1alpha1.AFIIPv4,
					SAFI:                       cometv1alpha1.SAFIUnicast,
					SoftReconfigurationInbound: ptr.To(true),
					PrefixLimit: &cometv1alpha1.BGPPrefixLimit{
						Maximum:        1000,
						Action:         cometv1alpha1.BGPPrefixLimitRestart,
						RestartMinutes: ptr.To[int32](5),
					},
					SendCommunity:   ptr.To(cometv1alpha1.SendCommunityBoth),
					AllowASIn:       ptr.To[int32](1),
					ImportPolicyRef: &cometv1alpha1.LocalObjectRef{Name: "leaf1-from-spine"},
					ExportPolicyRef: &cometv1alpha1.LocalObjectRef{Name: "leaf1-to-spine"},
					NextHopMode:     ptr.To(cometv1alpha1.BGPNextHopSelf),
				}},
			},
		},
		&cometv1alpha1.BGPNeighbor{
			ObjectMeta: meta("leaf1-unnumbered"),
			Spec: cometv1alpha1.BGPNeighborSpec{
				NetworkElementRef: elementRef(),
				PeerASN:           64498,
				// An unnumbered session: a link-local peer address on the
				// named interface.
				Address:         "fe80::2",
				Interface:       ptr.To[cometv1alpha1.InterfaceName]("eth1/4"),
				HoldTime:        seconds(180),
				KeepaliveTime:   seconds(60),
				AddressFamilies: []cometv1alpha1.AddressFamily{unicast6},
			},
		},
		&cometv1alpha1.BGPPeerGroup{
			ObjectMeta: meta("leaf1-slow-timers"),
			Spec: cometv1alpha1.BGPPeerGroupSpec{
				NetworkElementRef: elementRef(),
				HoldTime:          seconds(65535),
				KeepaliveTime:     seconds(21845),
			},
		},
		&cometv1alpha1.BGPPeerGroup{
			ObjectMeta: meta("leaf1-spines"),
			Spec: cometv1alpha1.BGPPeerGroupSpec{
				NetworkElementRef: elementRef(),
				PeerASN:           ptr.To[int64](64497),
				HoldTime:          seconds(180),
				KeepaliveTime:     seconds(60),
				Transport:         &cometv1alpha1.BGPTransport{ExtendedNextHop: ptr.To(true)},
				BFD:               &cometv1alpha1.BGPBFD{Enabled: true},
				AddressFamilies: []cometv1alpha1.BGPFamilySettings{
					{AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIUnicast, RouteReflectorClient: ptr.To(false)},
					{AFI: cometv1alpha1.AFIL2VPN, SAFI: cometv1alpha1.SAFIEVPN},
				},
			},
		},
		&cometv1alpha1.PolicyDefinition{
			ObjectMeta: meta("leaf1-to-spine"),
			Spec: cometv1alpha1.PolicyDefinitionSpec{
				NetworkElementRef: elementRef(),
				Terms: []cometv1alpha1.PolicyTerm{
					{
						Sequence: 10,
						Match: cometv1alpha1.PolicyMatch{
							AddressFamilies: []cometv1alpha1.AddressFamily{unicast4},
							PrefixSetRef:    &cometv1alpha1.LocalObjectRef{Name: "leaf1-local"},
							CommunitySetRef: &cometv1alpha1.LocalObjectRef{Name: "leaf1-tags"},
						},
						Action: cometv1alpha1.PolicyActionPermit,
						Set: &cometv1alpha1.PolicySetActions{
							LocalPreference: ptr.To[int64](200),
							Metric:          ptr.To[int64](10),
							Origin:          ptr.To(cometv1alpha1.BGPOriginIGP),
							AsPath:          &cometv1alpha1.PolicyASPathSet{Prepend: 2},
							NextHop:         &cometv1alpha1.PolicyNextHopSet{Self: ptr.To(true)},
							StandardCommunities: &cometv1alpha1.StandardCommunityAction{
								Operation: cometv1alpha1.CommunityOperationAdd,
								Values:    []string{"64496:100", "no-export"},
							},
							LargeCommunities: &cometv1alpha1.LargeCommunityAction{
								Operation: cometv1alpha1.CommunityOperationReplace,
								Values:    []string{"64496:1:2"},
							},
						},
					},
					{Sequence: 20, Match: cometv1alpha1.PolicyMatch{Any: ptr.To(true)}, Action: cometv1alpha1.PolicyActionDeny},
				},
			},
		},
		&cometv1alpha1.PrefixSet{
			ObjectMeta: meta("leaf1-local"),
			Spec: cometv1alpha1.PrefixSetSpec{
				NetworkElementRef: elementRef(),
				Mode:              cometv1alpha1.PrefixSetModeMixed,
				Prefixes: []cometv1alpha1.PrefixSetEntry{
					{Prefix: "192.0.2.0/24", GE: ptr.To[int32](24), LE: ptr.To[int32](32)},
					{Prefix: "2001:db8::/32"},
				},
			},
		},
		&cometv1alpha1.CommunitySet{
			ObjectMeta: meta("leaf1-tags"),
			Spec: cometv1alpha1.CommunitySetSpec{
				NetworkElementRef: elementRef(),
				Type:              cometv1alpha1.CommunitySetTypeStandard,
				Entries:           []string{"64496:100", "192.0.2.1:7", "no-export"},
			},
		},
		&cometv1alpha1.CommunitySet{
			ObjectMeta: meta("leaf1-tags-limits"),
			Spec: cometv1alpha1.CommunitySetSpec{
				NetworkElementRef: elementRef(),
				Type:              cometv1alpha1.CommunitySetTypeStandard,
				// Every well-known name the standardCommunities action
				// accepts, and the largest ASN:NN and IP:NN values.
				Entries: []string{
					"0:0", "65535:65535", "192.0.2.1:65535",
					"graceful-shutdown", "no-export", "no-advertise", "blackhole",
					"local-AS", "internet", "no-llgr", "llgr-stale", "accept-own",
				},
			},
		},
		&cometv1alpha1.CommunitySet{
			ObjectMeta: meta("leaf1-large-limits"),
			Spec: cometv1alpha1.CommunitySetSpec{
				NetworkElementRef: elementRef(),
				Type:              cometv1alpha1.CommunitySetTypeLarge,
				Entries:           []string{"0:0:0", "4294967295:4294967295:4294967295"},
			},
		},
		&cometv1alpha1.BGPNetwork{
			ObjectMeta: meta("leaf1-loopbacks"),
			Spec: cometv1alpha1.BGPNetworkSpec{
				NetworkElementRef: elementRef(),
				AddressFamily:     cometv1alpha1.UnicastFamilyIPv4,
				Prefixes:          []cometv1alpha1.IPPrefix{"192.0.2.255/32", "198.51.100.0/24"},
				PolicyRef:         &cometv1alpha1.LocalObjectRef{Name: "leaf1-to-spine"},
			},
		},
		&cometv1alpha1.StaticRoute{
			ObjectMeta: meta("leaf1-default-route"),
			Spec: cometv1alpha1.StaticRouteSpec{
				NetworkElementRef: elementRef(),
				AddressFamily:     cometv1alpha1.UnicastFamilyIPv6,
				Destination:       "::/0",
				Action:            cometv1alpha1.StaticRouteNextHop,
				// A link-local next hop, which needs the interface.
				NextHop:    ptr.To("fe80::1"),
				Interface:  ptr.To[cometv1alpha1.InterfaceName]("eth1/1"),
				Preference: ptr.To[int32](250),
			},
		},
	}
}

// refusal is an object the API server must refuse, and the text the error
// must hold: the field path, or the rule's message where a rule spans the
// object.
type refusal struct {
	name string
	obj  client.Object
	want []string
}

// variant returns the valid object named base, renamed to name and changed
// by mutate, so that each refusal breaks exactly one rule.
func variant[T client.Object](base, name string, mutate func(T)) client.Object {
	for _, obj := range validObjects() {
		if obj.GetName() == base {
			typed := obj.(T)
			typed.SetName(name)
			mutate(typed)

			return typed
		}
	}
	panic("no valid object named " + base)
}

func refusals() []refusal {
	vlan := func(id int32) *cometv1alpha1.VLANID { v := cometv1alpha1.VLANID(id); return &v }
	ipv6 := cometv1alpha1.AddressFamily{AFI: cometv1alpha1.AFIIPv6, SAFI: cometv1alpha1.SAFIUnicast}
	eth := func(name string, mutate func(*cometv1alpha1.Interface)) client.Object {
		return variant("leaf1-eth1-1", name, mutate)
	}
	bond := func(name string, mutate func(*cometv1alpha1.Interface)) client.Object {
		return variant("leaf1-bond1", name, mutate)
	}
	vlanID := func(name string, id int32) client.Object {
		return variant("leaf1-vlan100", name, func(v *cometv1alpha1.VLAN) { v.Spec.VLANID = cometv1alpha1.VLANID(id) })
	}
	instance := func(name string, mutate func(*cometv1alpha1.BGPInstance)) client.Object {
		return variant("leaf1-default", name, func(b *cometv1alpha1.BGPInstance) {
			b.Spec.NetworkElementRef.Name = strings.TrimSuffix(name, "-default")
			mutate(b)
		})
	}
	neighbor := func(name string, mutate func(*cometv1alpha1.BGPNeighbor)) client.Object {
		return variant("leaf1-spine1", name, mutate)
	}
	policy := func(name string, mutate func(*cometv1alpha1.PolicyDefinition)) client.Object {
		return variant("leaf1-to-spine", name, mutate)
	}
	prefixes := func(name string, mutate func(*cometv1alpha1.PrefixSet)) client.Object {
		return variant("leaf1-local", name, mutate)
	}
	communities := func(name string, mutate func(*cometv1alpha1.CommunitySet)) client.Object {
		return variant("leaf1-tags", name, mutate)
	}
	network := func(name string, mutate func(*cometv1alpha1.BGPNetwork)) client.Object {
		return variant("leaf1-loopbacks", name, mutate)
	}
	route := func(name string, mutate func(*cometv1alpha1.StaticRoute)) client.Object {
		return variant("leaf1-default-route", name, mutate)
	}
	addrs := func(a ...cometv1alpha1.IPPrefix) func(*cometv1alpha1.Interface) {
		return func(i *cometv1alpha1.Interface) { i.Spec.Addresses = a }
	}

	return []refusal{
		// The acceptance cases of #36.
		{"VLAN ID 0", vlanID("vlan-zero", 0), []string{"spec.vlanID"}},
		{"VLAN ID 4095", vlanID("vlan-4095", 4095), []string{"spec.vlanID"}},
		{"unknown Interface type", eth("bad-type", func(i *cometv1alpha1.Interface) { i.Spec.Type = "Tunnel" }), []string{"spec.type", "Unsupported value"}},
		{"BGPInstance outside default", instance("leaf2-red", func(b *cometv1alpha1.BGPInstance) { b.Spec.NetworkInstance = "red" }), []string{"spec.networkInstance", "Unsupported value"}},
		{"Interface address without a length", eth("addr-no-length", addrs("192.0.2.1")), []string{"spec.addresses[0]"}},
		{"Interface address not an IP", eth("addr-not-ip", addrs("not-an-ip/24")), []string{"spec.addresses[0]"}},
		{"Interface IPv4 length 33", eth("addr-v4-33", addrs("192.0.2.1/33")), []string{"spec.addresses[0]"}},
		{"Interface IPv6 length 129", eth("addr-v6-129", addrs("192.0.2.1/31", "2001:db8::1/129")), []string{"spec.addresses[1]"}},
		{"BGPInstance not named for its element", instance("leaf2-bgp", func(b *cometv1alpha1.BGPInstance) { b.Spec.NetworkElementRef.Name = "leaf2" }), []string{"metadata.name must be <spec.networkElementRef.name>-<spec.networkInstance>"}},

		// Interface.
		{"aggregate on an Ethernet", eth("eth-aggregate", func(i *cometv1alpha1.Interface) {
			i.Spec.Aggregate = &cometv1alpha1.InterfaceAggregate{Members: []cometv1alpha1.InterfaceName{"eth1/9"}}
		}), []string{"aggregate is required with, and only with, type Aggregate"}},
		{"Aggregate without aggregate", bond("bond-bare", func(i *cometv1alpha1.Interface) { i.Spec.Aggregate = nil }), []string{"aggregate is required with, and only with, type Aggregate"}},
		{"Subinterface without subinterface", variant("leaf1-eth1-4-100", "sub-bare", func(i *cometv1alpha1.Interface) { i.Spec.Subinterface = nil }), []string{"subinterface is required with, and only with, type Subinterface"}},
		{"switchport on a Loopback", eth("lo-switchport", func(i *cometv1alpha1.Interface) {
			i.Spec.Type = cometv1alpha1.InterfaceTypeLoopback
			i.Spec.Addresses = nil
			i.Spec.Switchport = &cometv1alpha1.InterfaceSwitchport{Mode: cometv1alpha1.SwitchportModeAccess, AccessVLAN: vlan(100)}
		}), []string{"switchport is not allowed on a Loopback or Subinterface"}},
		{"switchport with addresses", bond("bond-addressed", addrs("192.0.2.9/31")), []string{"a switchport has no addresses"}},
		{"ipv6LinkLocalOnly with an IPv6 address", eth("eth-lla", func(i *cometv1alpha1.Interface) { i.Spec.IPv6LinkLocalOnly = ptr.To(true) }), []string{"ipv6LinkLocalOnly excludes IPv6 addresses"}},
		{"Access port without accessVLAN", bond("bond-access", func(i *cometv1alpha1.Interface) {
			i.Spec.Switchport = &cometv1alpha1.InterfaceSwitchport{Mode: cometv1alpha1.SwitchportModeAccess}
		}), []string{"an Access port sets accessVLAN only"}},
		{"Trunk port with accessVLAN", bond("bond-trunk-access", func(i *cometv1alpha1.Interface) { i.Spec.Switchport.AccessVLAN = vlan(100) }), []string{"an Access port sets accessVLAN only"}},
		{"minLinks above members", bond("bond-minlinks", func(i *cometv1alpha1.Interface) { i.Spec.Aggregate.MinLinks = ptr.To[int32](3) }), []string{"minLinks must not exceed the number of members"}},
		{"Interface name with a space", eth("eth-name-space", func(i *cometv1alpha1.Interface) { i.Spec.Name = "eth 1" }), []string{"spec.name"}},

		// BGPInstance.
		{"IPv6 routerID", instance("leaf3-default", func(b *cometv1alpha1.BGPInstance) { b.Spec.RouterID = "2001:db8::1" }), []string{"routerID must be an IPv4 address"}},
		{"instance family settings for l2vpn", instance("leaf4-default", func(b *cometv1alpha1.BGPInstance) {
			b.Spec.AddressFamilies = append(b.Spec.AddressFamilies, cometv1alpha1.AddressFamily{AFI: cometv1alpha1.AFIL2VPN, SAFI: cometv1alpha1.SAFIEVPN})
			b.Spec.FamilySettings = []cometv1alpha1.BGPInstanceFamilySettings{{AFI: cometv1alpha1.AFIL2VPN, SAFI: cometv1alpha1.SAFIEVPN}}
		}), []string{"family settings cover ipv4 or ipv6 unicast"}},
		{"instance family settings for an inactive family", instance("leaf5-default", func(b *cometv1alpha1.BGPInstance) {
			b.Spec.AddressFamilies = []cometv1alpha1.AddressFamily{ipv6}
		}), []string{"every familySettings entry must be one of addressFamilies"}},

		// BGPNeighbor and its shared types.
		{"neighbor address not an IP", neighbor("nbr-address", func(n *cometv1alpha1.BGPNeighbor) { n.Spec.Address = "spine1" }), []string{"address must be a valid IPv4 or IPv6 address"}},
		{"holdTime of 2s", neighbor("nbr-hold", func(n *cometv1alpha1.BGPNeighbor) { n.Spec.HoldTime = seconds(2) }), []string{"spec.holdTime", "holdTime must be 0 or between 3s and 65535s"}},
		{"holdTime of 65536s", neighbor("nbr-hold-max", func(n *cometv1alpha1.BGPNeighbor) { n.Spec.HoldTime = seconds(65536) }), []string{"spec.holdTime", "holdTime must be 0 or between 3s and 65535s"}},
		{"keepaliveTime of 500ms", neighbor("nbr-keepalive-min", func(n *cometv1alpha1.BGPNeighbor) {
			n.Spec.KeepaliveTime = &metav1.Duration{Duration: 500 * time.Millisecond}
		}), []string{"spec.keepaliveTime", "keepaliveTime must be 0 or between 1s and 21845s"}},
		{"keepaliveTime of 21846s", neighbor("nbr-keepalive-max", func(n *cometv1alpha1.BGPNeighbor) {
			n.Spec.HoldTime, n.Spec.KeepaliveTime = nil, seconds(21846)
		}), []string{"spec.keepaliveTime", "keepaliveTime must be 0 or between 1s and 21845s"}},
		{"keepaliveTime equal to holdTime", neighbor("nbr-keepalive-order", func(n *cometv1alpha1.BGPNeighbor) {
			n.Spec.HoldTime, n.Spec.KeepaliveTime = seconds(90), seconds(90)
		}), []string{"spec.keepaliveTime", "keepaliveTime must be less than holdTime"}},
		{"link-local neighbor without interface", neighbor("nbr-ll-no-interface", func(n *cometv1alpha1.BGPNeighbor) { n.Spec.Address = "fe80::2" }), []string{"spec.interface", "a link-local IPv6 address needs an interface"}},
		{"interface on a global neighbor address", neighbor("nbr-global-interface", func(n *cometv1alpha1.BGPNeighbor) {
			n.Spec.Interface = ptr.To[cometv1alpha1.InterfaceName]("eth1/1")
		}), []string{"spec.interface", "interface is allowed only with a link-local IPv6 address"}},
		{"interface on an IPv4 neighbor address", neighbor("nbr-v4-interface", func(n *cometv1alpha1.BGPNeighbor) {
			n.Spec.Address, n.Spec.Interface = "169.254.0.2", ptr.To[cometv1alpha1.InterfaceName]("eth1/1")
		}), []string{"spec.interface", "interface is allowed only with a link-local IPv6 address"}},
		{"scoped link-local neighbor address", neighbor("nbr-scoped", func(n *cometv1alpha1.BGPNeighbor) {
			n.Spec.Address, n.Spec.Interface = "fe80::2%eth1", ptr.To[cometv1alpha1.InterfaceName]("eth1/1")
		}), []string{"spec.address", "address must be a valid IPv4 or IPv6 address"}},
		{"no families and no peer group", neighbor("nbr-no-families", func(n *cometv1alpha1.BGPNeighbor) {
			n.Spec.AddressFamilies, n.Spec.FamilySettings, n.Spec.PeerGroupRef = nil, nil, nil
		}), []string{"addressFamilies is required unless peerGroupRef supplies them"}},
		{"family settings for an inactive family", neighbor("nbr-inactive", func(n *cometv1alpha1.BGPNeighbor) { n.Spec.AddressFamilies = []cometv1alpha1.AddressFamily{ipv6} }), []string{"every familySettings entry must be one of addressFamilies"}},
		{"IPv4 with the evpn SAFI", neighbor("nbr-v4-evpn", func(n *cometv1alpha1.BGPNeighbor) {
			n.Spec.AddressFamilies = []cometv1alpha1.AddressFamily{{AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIEVPN}}
			n.Spec.FamilySettings = nil
		}), []string{"IPv4 only supports unicast SAFI"}},
		{"Restart without restartMinutes", neighbor("nbr-restart", func(n *cometv1alpha1.BGPNeighbor) { n.Spec.FamilySettings[0].PrefixLimit.RestartMinutes = nil }), []string{"restartMinutes is required with, and only with, action Restart"}},
		{"localAddress neither IP nor name", neighbor("nbr-local", func(n *cometv1alpha1.BGPNeighbor) { n.Spec.Transport.LocalAddress = ptr.To("lo 0") }), []string{"localAddress must be an IP address or an interface name"}},
		{"BFD detectMultiplier of 1", neighbor("nbr-bfd", func(n *cometv1alpha1.BGPNeighbor) { n.Spec.BFD.DetectMultiplier = ptr.To[int32](1) }), []string{"spec.bfd.detectMultiplier"}},

		{"IPv6 with the evpn SAFI", instance("leaf6-default", func(b *cometv1alpha1.BGPInstance) {
			b.Spec.AddressFamilies = []cometv1alpha1.AddressFamily{{AFI: cometv1alpha1.AFIIPv6, SAFI: cometv1alpha1.SAFIEVPN}}
			b.Spec.FamilySettings = nil
		}), []string{"spec.addressFamilies[0]", "IPv6 only supports unicast SAFI"}},
		{"L2VPN with the unicast SAFI", instance("leaf7-default", func(b *cometv1alpha1.BGPInstance) {
			b.Spec.AddressFamilies = []cometv1alpha1.AddressFamily{{AFI: cometv1alpha1.AFIL2VPN, SAFI: cometv1alpha1.SAFIUnicast}}
			b.Spec.FamilySettings = nil
		}), []string{"spec.addressFamilies[0]", "L2VPN only supports evpn SAFI"}},
		{"family settings IPv4 with evpn", neighbor("nbr-fs-v4", func(n *cometv1alpha1.BGPNeighbor) {
			n.Spec.FamilySettings = []cometv1alpha1.BGPFamilySettings{{AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIEVPN}}
		}), []string{"spec.familySettings[0]", "IPv4 only supports unicast SAFI"}},
		{"family settings IPv6 with evpn", neighbor("nbr-fs-v6", func(n *cometv1alpha1.BGPNeighbor) {
			n.Spec.FamilySettings = []cometv1alpha1.BGPFamilySettings{{AFI: cometv1alpha1.AFIIPv6, SAFI: cometv1alpha1.SAFIEVPN}}
		}), []string{"spec.familySettings[0]", "IPv6 only supports unicast SAFI"}},
		{"family settings L2VPN with unicast", neighbor("nbr-fs-l2vpn", func(n *cometv1alpha1.BGPNeighbor) {
			n.Spec.FamilySettings = []cometv1alpha1.BGPFamilySettings{{AFI: cometv1alpha1.AFIL2VPN, SAFI: cometv1alpha1.SAFIUnicast}}
		}), []string{"spec.familySettings[0]", "L2VPN only supports evpn SAFI"}},
		{"peer group holdTime of 2s", variant("leaf1-spines", "pg-hold", func(g *cometv1alpha1.BGPPeerGroup) {
			g.Spec.HoldTime = seconds(2)
		}), []string{"spec.holdTime", "holdTime must be 0 or between 3s and 65535s"}},
		{"peer group holdTime of 65536s", variant("leaf1-spines", "pg-hold-max", func(g *cometv1alpha1.BGPPeerGroup) {
			g.Spec.HoldTime = seconds(65536)
		}), []string{"spec.holdTime", "holdTime must be 0 or between 3s and 65535s"}},
		{"peer group keepaliveTime of 21846s", variant("leaf1-spines", "pg-keepalive", func(g *cometv1alpha1.BGPPeerGroup) {
			g.Spec.KeepaliveTime = seconds(21846)
		}), []string{"spec.keepaliveTime", "keepaliveTime must be 0 or between 1s and 21845s"}},
		{"peer group keepaliveTime above holdTime", variant("leaf1-spines", "pg-keepalive-order", func(g *cometv1alpha1.BGPPeerGroup) {
			g.Spec.HoldTime, g.Spec.KeepaliveTime = seconds(30), seconds(60)
		}), []string{"spec.keepaliveTime", "keepaliveTime must be less than holdTime"}},

		// PolicyDefinition.
		{"set on a deny term", policy("pol-deny-set", func(p *cometv1alpha1.PolicyDefinition) {
			p.Spec.Terms[1].Set = &cometv1alpha1.PolicySetActions{Metric: ptr.To[int64](1)}
		}), []string{"set actions are not permitted on deny terms"}},
		{"any with another condition", policy("pol-any", func(p *cometv1alpha1.PolicyDefinition) {
			p.Spec.Terms[1].Match.PrefixSetRef = &cometv1alpha1.LocalObjectRef{Name: "leaf1-local"}
		}), []string{"any excludes every other match condition"}},
		{"next hop self and address", policy("pol-nexthop", func(p *cometv1alpha1.PolicyDefinition) { p.Spec.Terms[0].Set.NextHop.Address = ptr.To("192.0.2.7") }), []string{"set either self: true or address, not both"}},
		{"next hop address not an IP", policy("pol-nexthop-ip", func(p *cometv1alpha1.PolicyDefinition) {
			p.Spec.Terms[0].Set.NextHop = &cometv1alpha1.PolicyNextHopSet{Address: ptr.To("gateway")}
		}), []string{"address must be a valid IP address"}},
		{"duplicate term sequence", policy("pol-dup-seq", func(p *cometv1alpha1.PolicyDefinition) { p.Spec.Terms[1].Sequence = 10 }), []string{"spec.terms[1]", "Duplicate value"}},
		{"standard community out of range", policy("pol-community", func(p *cometv1alpha1.PolicyDefinition) {
			p.Spec.Terms[0].Set.StandardCommunities.Values = []string{"70000:1"}
		}), []string{"each value must be ASN:NN or a well-known community name"}},
		{"large community with two parts", policy("pol-large", func(p *cometv1alpha1.PolicyDefinition) {
			p.Spec.Terms[0].Set.LargeCommunities.Values = []string{"64496:1"}
		}), []string{"each value must be ASN:NN:NN with each number at most 4294967295"}},
		{"large community part above 32 bits", policy("pol-large-range", func(p *cometv1alpha1.PolicyDefinition) {
			p.Spec.Terms[0].Set.LargeCommunities.Values = []string{"9999999999:1:1"}
		}), []string{"each value must be ASN:NN:NN with each number at most 4294967295"}},

		// PrefixSet.
		{"prefix with host bits", prefixes("pfx-host-bits", func(p *cometv1alpha1.PrefixSet) { p.Spec.Prefixes[0].Prefix = "192.0.2.1/24" }), []string{"prefix must have no host bits set"}},
		{"ge above 32 on IPv4", prefixes("pfx-ge-33", func(p *cometv1alpha1.PrefixSet) {
			p.Spec.Prefixes[0].GE, p.Spec.Prefixes[0].LE = ptr.To[int32](33), nil
		}), []string{"ge must not exceed 32 for IPv4 or 128 for IPv6"}},
		{"le above 32 on IPv4", prefixes("pfx-le-33", func(p *cometv1alpha1.PrefixSet) {
			p.Spec.Prefixes[0].GE, p.Spec.Prefixes[0].LE = nil, ptr.To[int32](33)
		}), []string{"le must not exceed 32 for IPv4 or 128 for IPv6"}},
		{"ge below the prefix length", prefixes("pfx-ge-short", func(p *cometv1alpha1.PrefixSet) { p.Spec.Prefixes[0].GE = ptr.To[int32](16) }), []string{"ge must be at least the prefix length"}},
		{"le below ge", prefixes("pfx-le-short", func(p *cometv1alpha1.PrefixSet) {
			p.Spec.Prefixes[0].GE, p.Spec.Prefixes[0].LE = ptr.To[int32](28), ptr.To[int32](26)
		}), []string{"le must be at least ge"}},
		{"IPv6 prefix in an IPv4 set", prefixes("pfx-mode", func(p *cometv1alpha1.PrefixSet) { p.Spec.Mode = cometv1alpha1.PrefixSetModeIPv4 }), []string{"every prefix must be in the set's mode"}},

		// CommunitySet.
		{"large entry in a standard set", communities("comm-standard", func(c *cometv1alpha1.CommunitySet) { c.Spec.Entries = []string{"64496:1:1"} }), []string{"standard entries must be ASN:NN or IP:NN with each number at most 65535, or a well-known name a set action accepts"}},
		{"standard ASN above 16 bits", communities("comm-asn-range", func(c *cometv1alpha1.CommunitySet) { c.Spec.Entries = []string{"4294967295:1"} }), []string{"standard entries must be ASN:NN or IP:NN with each number at most 65535, or a well-known name a set action accepts"}},
		{"standard value above 16 bits", communities("comm-value-range", func(c *cometv1alpha1.CommunitySet) { c.Spec.Entries = []string{"64496:65536"} }), []string{"standard entries must be ASN:NN or IP:NN with each number at most 65535, or a well-known name a set action accepts"}},
		{"IP:NN with an invalid address", communities("comm-ip", func(c *cometv1alpha1.CommunitySet) { c.Spec.Entries = []string{"999.0.2.1:7"} }), []string{"standard entries must be ASN:NN or IP:NN with each number at most 65535, or a well-known name a set action accepts"}},
		{"IP:NN value above 16 bits", communities("comm-ip-range", func(c *cometv1alpha1.CommunitySet) { c.Spec.Entries = []string{"192.0.2.1:65536"} }), []string{"standard entries must be ASN:NN or IP:NN with each number at most 65535, or a well-known name a set action accepts"}},
		{"unknown well-known name", communities("comm-name", func(c *cometv1alpha1.CommunitySet) { c.Spec.Entries = []string{"no-such-community"} }), []string{"standard entries must be ASN:NN or IP:NN with each number at most 65535, or a well-known name a set action accepts"}},
		{"standard entry in a large set", communities("comm-large", func(c *cometv1alpha1.CommunitySet) {
			c.Spec.Type = cometv1alpha1.CommunitySetTypeLarge
			c.Spec.Entries = []string{"64496:1"}
		}), []string{"large entries must be ASN:NN:NN with each number at most 4294967295"}},
		{"large part above 32 bits", communities("comm-large-range", func(c *cometv1alpha1.CommunitySet) {
			c.Spec.Type = cometv1alpha1.CommunitySetTypeLarge
			c.Spec.Entries = []string{"64496:4294967296:1"}
		}), []string{"large entries must be ASN:NN:NN with each number at most 4294967295"}},

		// BGPNetwork.
		{"network prefix outside the family", network("net-family", func(n *cometv1alpha1.BGPNetwork) { n.Spec.Prefixes = []cometv1alpha1.IPPrefix{"2001:db8::/32"} }), []string{"every prefix must be in addressFamily"}},
		{"network prefix with host bits", network("net-host-bits", func(n *cometv1alpha1.BGPNetwork) { n.Spec.Prefixes = []cometv1alpha1.IPPrefix{"198.51.100.1/24"} }), []string{"each prefix must have no host bits set"}},

		// StaticRoute.
		{"destination outside the family", route("sr-dest-family", func(r *cometv1alpha1.StaticRoute) { r.Spec.Destination = "192.0.2.0/24" }), []string{"destination must be in addressFamily"}},
		{"destination with host bits", route("sr-host-bits", func(r *cometv1alpha1.StaticRoute) { r.Spec.Destination = "2001:db8::1/64" }), []string{"destination must have no host bits set"}},
		{"NextHop without nextHop", route("sr-no-nexthop", func(r *cometv1alpha1.StaticRoute) { r.Spec.NextHop = nil }), []string{"nextHop is required with, and only with, action NextHop"}},
		{"Discard with nextHop", route("sr-discard-nexthop", func(r *cometv1alpha1.StaticRoute) {
			r.Spec.Action, r.Spec.Interface = cometv1alpha1.StaticRouteDiscard, nil
		}), []string{"nextHop is required with, and only with, action NextHop"}},
		{"nextHop outside the family", route("sr-nexthop-family", func(r *cometv1alpha1.StaticRoute) { r.Spec.NextHop, r.Spec.Interface = ptr.To("192.0.2.1"), nil }), []string{"nextHop must be in addressFamily"}},
		{"Discard with interface", route("sr-discard-interface", func(r *cometv1alpha1.StaticRoute) {
			r.Spec.Action, r.Spec.NextHop = cometv1alpha1.StaticRouteDiscard, nil
		}), []string{"interface is allowed only with action NextHop"}},
		{"nextHop not an IP", route("sr-nexthop-ip", func(r *cometv1alpha1.StaticRoute) { r.Spec.NextHop = ptr.To("gateway") }), []string{"nextHop must be a valid IP address"}},
		{"link-local nextHop without interface", route("sr-ll-no-interface", func(r *cometv1alpha1.StaticRoute) { r.Spec.Interface = nil }), []string{"a link-local nextHop needs an interface"}},
	}
}

// TestIntentKinds checks the intent kinds against a real API server: each
// kind accepts a valid object, refuses invalid ones with the field named,
// and is served in the comet category under the design's short name.
func TestIntentKinds(t *testing.T) {
	env := testenv.Start(t)
	ctx := t.Context()
	c := env.Client

	t.Run("discovery", func(t *testing.T) {
		dc, err := discovery.NewDiscoveryClientForConfig(env.Config)
		if err != nil {
			t.Fatal(err)
		}
		resources, err := dc.ServerResourcesForGroupVersion(cometv1alpha1.GroupVersion.String())
		if err != nil {
			t.Fatal(err)
		}
		served := map[string]metav1.APIResource{}
		for _, r := range resources.APIResources {
			if !strings.Contains(r.Name, "/") {
				served[r.Kind] = r
			}
		}
		for kind, short := range intentShortNames {
			r, ok := served[kind]
			switch {
			case !ok:
				t.Errorf("%s is not served", kind)
			case !r.Namespaced:
				t.Errorf("%s is not namespaced", kind)
			case !slices.Contains(r.Categories, "comet"):
				t.Errorf("%s categories %q do not include comet", kind, r.Categories)
			case !slices.Equal(r.ShortNames, []string{short}):
				t.Errorf("%s short names %q, want [%s]", kind, r.ShortNames, short)
			}
		}
	})

	t.Run("valid objects", func(t *testing.T) {
		kinds := map[string]bool{}
		for _, obj := range validObjects() {
			if err := c.Create(ctx, obj); err != nil {
				t.Errorf("create %T %s: %v", obj, obj.GetName(), err)
			}
			gvk, err := c.GroupVersionKindFor(obj)
			if err != nil {
				t.Fatal(err)
			}
			kinds[gvk.Kind] = true
		}
		for kind := range intentShortNames {
			if !kinds[kind] {
				t.Errorf("no valid %s object is tested", kind)
			}
		}
	})

	t.Run("refusals", func(t *testing.T) {
		for _, tt := range refusals() {
			t.Run(tt.name, func(t *testing.T) {
				err := c.Create(ctx, tt.obj)
				if !apierrors.IsInvalid(err) {
					t.Fatalf("create = %v, want Invalid", err)
				}
				for _, want := range tt.want {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not hold %q", err, want)
					}
				}
			})
		}
	})

	t.Run("one BGPInstance per element", func(t *testing.T) {
		second := &cometv1alpha1.BGPInstance{
			ObjectMeta: meta(testElement + "-default"),
			Spec: cometv1alpha1.BGPInstanceSpec{
				NetworkElementRef: elementRef(),
				LocalASN:          64499,
				RouterID:          "192.0.2.253",
				AddressFamilies:   []cometv1alpha1.AddressFamily{{AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIUnicast}},
			},
		}
		if err := c.Create(ctx, second); !apierrors.IsAlreadyExists(err) {
			t.Errorf("second BGPInstance for %s: create = %v, want AlreadyExists", testElement, err)
		}
		other := second.DeepCopy()
		other.Name = testElement + "-second"
		if err := c.Create(ctx, other); !apierrors.IsInvalid(err) {
			t.Errorf("BGPInstance %s for %s: create = %v, want Invalid", other.Name, testElement, err)
		}
	})

	t.Run("immutable fields", func(t *testing.T) {
		patches := []struct {
			field, patch string
		}{
			{"networkElementRef", `{"spec":{"networkElementRef":{"name":"leaf2"}}}`},
		}
		for _, obj := range validObjects() {
			for _, p := range patches {
				err := c.Patch(ctx, obj, client.RawPatch(types.MergePatchType, []byte(p.patch)))
				if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), p.field+" is immutable") {
					t.Errorf("%T %s: changing %s = %v, want Invalid with %q", obj, obj.GetName(), p.field, err, p.field+" is immutable")
				}
			}
		}
		eth := validObjects()[0]
		for field, patch := range map[string]string{
			"name": `{"spec":{"name":"eth1/9"}}`,
			"type": `{"spec":{"type":"Loopback","addresses":null}}`,
		} {
			err := c.Patch(ctx, eth, client.RawPatch(types.MergePatchType, []byte(patch)))
			if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), field+" is immutable") {
				t.Errorf("Interface: changing %s = %v, want Invalid with %q", field, err, field+" is immutable")
			}
		}
	})
}
