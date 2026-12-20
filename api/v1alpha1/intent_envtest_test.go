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
		&cometv1alpha1.BGPPeerGroup{
			ObjectMeta: meta("leaf1-spines"),
			Spec: cometv1alpha1.BGPPeerGroupSpec{
				NetworkElementRef: elementRef(),
				PeerASN:           ptr.To[int64](64497),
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
				NextHop:           ptr.To("fe80::1"),
				Interface:         ptr.To[cometv1alpha1.InterfaceName]("eth1/1"),
				Preference:        ptr.To[int32](250),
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

func refusals() []refusal {
	vlanWithID := func(name string, id int32) *cometv1alpha1.VLAN {
		return &cometv1alpha1.VLAN{
			ObjectMeta: meta(name),
			Spec:       cometv1alpha1.VLANSpec{NetworkElementRef: elementRef(), VLANID: cometv1alpha1.VLANID(id)},
		}
	}
	ifWith := func(name string, typ cometv1alpha1.InterfaceType, addrs ...cometv1alpha1.IPPrefix) *cometv1alpha1.Interface {
		return &cometv1alpha1.Interface{
			ObjectMeta: meta(name),
			Spec: cometv1alpha1.InterfaceSpec{
				NetworkElementRef: elementRef(),
				Name:              "eth9/9",
				Type:              typ,
				Addresses:         addrs,
			},
		}
	}
	instance := func(name string, ni cometv1alpha1.NetworkInstance) *cometv1alpha1.BGPInstance {
		return &cometv1alpha1.BGPInstance{
			ObjectMeta: meta(name),
			Spec: cometv1alpha1.BGPInstanceSpec{
				NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: "leaf2"},
				NetworkInstance:   ni,
				LocalASN:          64496,
				RouterID:          "192.0.2.254",
				AddressFamilies:   []cometv1alpha1.AddressFamily{{AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIUnicast}},
			},
		}
	}

	return []refusal{
		{"VLAN ID 0", vlanWithID("vlan-zero", 0), []string{"spec.vlanID"}},
		{"VLAN ID 4095", vlanWithID("vlan-4095", 4095), []string{"spec.vlanID"}},
		{"unknown Interface type", ifWith("bad-type", "Tunnel"), []string{"spec.type", "Unsupported value"}},
		{"BGPInstance outside default", instance("leaf2-red", "red"), []string{"spec.networkInstance", "Unsupported value"}},
		{"Interface address without a length", ifWith("addr-no-length", cometv1alpha1.InterfaceTypeEthernet, "192.0.2.1"), []string{"spec.addresses[0]"}},
		{"Interface address not an IP", ifWith("addr-not-ip", cometv1alpha1.InterfaceTypeEthernet, "not-an-ip/24"), []string{"spec.addresses[0]"}},
		{"Interface IPv4 length 33", ifWith("addr-v4-33", cometv1alpha1.InterfaceTypeEthernet, "192.0.2.1/33"), []string{"spec.addresses[0]"}},
		{"Interface IPv6 length 129", ifWith("addr-v6-129", cometv1alpha1.InterfaceTypeEthernet, "192.0.2.1/31", "2001:db8::1/129"), []string{"spec.addresses[1]"}},
		{"BGPInstance not named for its element", instance("leaf2-bgp", cometv1alpha1.NetworkInstanceDefault), []string{"metadata.name must be <spec.networkElementRef.name>-<spec.networkInstance>"}},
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

	t.Run("networkElementRef is immutable", func(t *testing.T) {
		var vlan cometv1alpha1.VLAN
		if err := c.Get(ctx, client.ObjectKey{Namespace: testNamespace, Name: "leaf1-vlan100"}, &vlan); err != nil {
			t.Fatal(err)
		}
		vlan.Spec.NetworkElementRef.Name = "leaf2"
		err := c.Update(ctx, &vlan)
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.networkElementRef") {
			t.Errorf("update = %v, want Invalid naming spec.networkElementRef", err)
		}
	})
}
