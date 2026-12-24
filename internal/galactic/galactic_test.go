// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package galactic

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	galacticv1alpha1 "go.datum.net/galactic/api/network/v1alpha1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

const (
	member1 = "198.51.100.1"
	member2 = "198.51.100.2"
	tor     = "198.51.100.10"
)

// meshFabric creates two member routers and one element, each on the fabric
// transport, selected by fabricLabels.
// policies creates the named BGPPolicies, which Galactic needs to exist before
// it generates anything for a topology that names them.
func (h *harness) policies(names ...string) {
	h.t.Helper()
	for _, name := range names {
		h.create(&galacticv1alpha1.BGPPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: fabricNS},
			Spec: galacticv1alpha1.BGPPolicySpec{Terms: []galacticv1alpha1.BGPPolicyTerm{{
				Sequence: 1, Action: galacticv1alpha1.BGPPolicyActionPermit,
				Match: galacticv1alpha1.BGPPolicyMatch{Any: true},
			}}},
		})
	}
}

func meshFabric(h *harness) {
	h.t.Helper()
	h.router("m1", member1, "", fabricLabels)
	h.router("m2", member2, "", fabricLabels)
	h.element("", fabricLabels)
}

func meshTopology(h *harness, settings galacticv1alpha1.FabricSessionSettings, update galacticv1alpha1.FabricUpdateSource) {
	h.t.Helper()
	h.topology(func(s *galacticv1alpha1.FabricTopologySpec) {
		s.Mesh = []galacticv1alpha1.FabricMeshRelationship{{
			Name: "mesh", Transports: []string{transport}, Families: ipv4Only(), UpdateSource: update,
			EndpointSelector: fabricSelector(), Settings: settings,
		}}
	})
}

// Acceptance, mesh: two member routers and one annotated endpoint on a shared
// transport yield two neighbors on the element, with the member's address and
// ASN, the session's unicast family, the element's address as the session
// source, and the mesh's family settings.
func TestMesh(t *testing.T) {
	h := start(t)
	meshFabric(h)
	settings := galacticv1alpha1.BGPPeerFamilySettings{
		AFI: galacticv1alpha1.AFIIPv4, SAFI: galacticv1alpha1.SAFIUnicast,
		SoftReconfigurationInbound: ptr.To(true),
		PrefixLimit: &galacticv1alpha1.BGPPrefixLimit{
			Maximum: 1000, WarningThresholdPercent: ptr.To[int32](80),
			Action: galacticv1alpha1.BGPPrefixLimitRestart, RestartMinutes: ptr.To[int32](5),
		},
		SendCommunity:   ptr.To(galacticv1alpha1.SendCommunityTypeBoth),
		AllowASIn:       ptr.To[int32](2),
		ImportPolicyRef: &galacticv1alpha1.LocalObjectRef{Name: "fabric-in"},
		ExportPolicyRef: &galacticv1alpha1.LocalObjectRef{Name: "fabric-out"},
		NextHopMode:     ptr.To(galacticv1alpha1.BGPNextHopSelf),
	}
	h.policies("fabric-in", "fabric-out")
	meshTopology(h, galacticv1alpha1.FabricSessionSettings{
		Transport: &galacticv1alpha1.BGPPeerTransport{
			EBGPMultihopTTL: ptr.To[int32](3), AdvertisementIntervalSeconds: ptr.To[int32](10),
			ConnectRetrySeconds: ptr.To[int32](30), ExtendedNextHop: ptr.To(true),
		},
		FamilySettings: []galacticv1alpha1.BGPPeerFamilySettings{settings},
	}, "")

	got := h.waitNeighbors(member1, member2)
	wantFamily := cometv1alpha1.BGPFamilySettings{
		AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIUnicast,
		SoftReconfigurationInbound: ptr.To(true),
		PrefixLimit: &cometv1alpha1.BGPPrefixLimit{
			Maximum: 1000, WarningThresholdPercent: ptr.To[int32](80),
			Action: cometv1alpha1.BGPPrefixLimitRestart, RestartMinutes: ptr.To[int32](5),
		},
		SendCommunity:   ptr.To(cometv1alpha1.SendCommunityBoth),
		AllowASIn:       ptr.To[int32](2),
		ImportPolicyRef: &cometv1alpha1.LocalObjectRef{Name: "fabric-in"},
		ExportPolicyRef: &cometv1alpha1.LocalObjectRef{Name: "fabric-out"},
		NextHopMode:     ptr.To(cometv1alpha1.BGPNextHopSelf),
	}
	for address, n := range got {
		if n.Namespace != installNS || n.Labels[cometv1alpha1.ManagedByLabel] != cometv1alpha1.ManagedByCometGalactic {
			t.Errorf("neighbor %s is in %q with labels %v, want %q labeled managed by comet-galactic", n.Name, n.Namespace, n.Labels, installNS)
		}
		if n.Name != neighborName(address) {
			t.Errorf("neighbor toward %s is named %s, want %s", address, n.Name, neighborName(address))
		}
		want := cometv1alpha1.BGPNeighborSpec{
			NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: "tor-1"},
			PeerASN:           memberASN,
			Address:           address,
			AddressFamilies:   []cometv1alpha1.AddressFamily{{AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIUnicast}},
			Transport: &cometv1alpha1.BGPTransport{
				EBGPMultihopTTL: ptr.To[int32](3), AdvertisementIntervalSeconds: ptr.To[int32](10),
				ConnectRetrySeconds: ptr.To[int32](30), ExtendedNextHop: ptr.To(true), LocalAddress: ptr.To(tor),
			},
			FamilySettings: []cometv1alpha1.BGPFamilySettings{wantFamily},
		}
		if !equality.Semantic.DeepEqual(n.Spec, want) {
			t.Errorf("neighbor toward %s has spec %+v, want %+v", address, n.Spec, want)
		}
	}
}

// updateSource None leaves the session source to the element.
func TestMeshWithoutUpdateSource(t *testing.T) {
	h := start(t)
	meshFabric(h)
	meshTopology(h, galacticv1alpha1.FabricSessionSettings{}, galacticv1alpha1.FabricUpdateSourceNone)
	for address, n := range h.waitNeighbors(member1, member2) {
		if n.Spec.Transport != nil {
			t.Errorf("neighbor toward %s has transport %+v, want none", address, n.Spec.Transport)
		}
	}
}

func reflection(settings func(r *galacticv1alpha1.FabricReflectionRelationship)) func(*galacticv1alpha1.FabricTopologySpec) {
	return func(s *galacticv1alpha1.FabricTopologySpec) {
		r := galacticv1alpha1.FabricReflectionRelationship{
			Name: "rr", Transports: []string{transport}, Families: ipv4Only(),
			ReflectorSelector: metav1.LabelSelector{MatchLabels: map[string]string{"role": "reflector"}},
			ClientSelector:    metav1.LabelSelector{MatchLabels: map[string]string{"role": "client"}},
			Reflector: galacticv1alpha1.FabricSessionSettings{FamilySettings: []galacticv1alpha1.BGPPeerFamilySettings{{
				AFI: galacticv1alpha1.AFIIPv4, SAFI: galacticv1alpha1.SAFIUnicast,
				ImportPolicyRef: &galacticv1alpha1.LocalObjectRef{Name: "from-client"},
			}}},
			Client: galacticv1alpha1.FabricSessionSettings{FamilySettings: []galacticv1alpha1.BGPPeerFamilySettings{{
				AFI: galacticv1alpha1.AFIIPv4, SAFI: galacticv1alpha1.SAFIUnicast,
				NextHopMode: ptr.To(galacticv1alpha1.BGPNextHopSelf),
			}}},
		}
		if settings != nil {
			settings(&r)
		}
		s.Reflection = []galacticv1alpha1.FabricReflectionRelationship{r}
	}
}

// Acceptance, reflection: an element that is a client gets the client
// settings, and one that is a reflector gets the reflector settings with every
// family marked route reflector client.
func TestReflection(t *testing.T) {
	t.Run("client", func(t *testing.T) {
		h := start(t)
		h.router("m1", member1, "", map[string]string{"role": "reflector"})
		h.router("m2", member2, "", map[string]string{"role": "reflector"})
		h.element("", map[string]string{"role": "client"})
		h.policies("from-client")
		h.topology(reflection(nil))

		for address, n := range h.waitNeighbors(member1, member2) {
			want := []cometv1alpha1.BGPFamilySettings{{
				AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIUnicast, NextHopMode: ptr.To(cometv1alpha1.BGPNextHopSelf),
			}}
			if !equality.Semantic.DeepEqual(n.Spec.FamilySettings, want) {
				t.Errorf("neighbor toward %s has family settings %+v, want the client's %+v", address, n.Spec.FamilySettings, want)
			}
		}
	})

	t.Run("reflector", func(t *testing.T) {
		h := start(t)
		h.router("m1", member1, "", map[string]string{"role": "client"})
		h.router("m2", member2, "", map[string]string{"role": "client"})
		h.element("", map[string]string{"role": "reflector"})
		h.policies("from-client")
		h.topology(reflection(nil))

		for address, n := range h.waitNeighbors(member1, member2) {
			want := []cometv1alpha1.BGPFamilySettings{{
				AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIUnicast,
				ImportPolicyRef:      &cometv1alpha1.LocalObjectRef{Name: "from-client"},
				RouteReflectorClient: ptr.To(true),
			}}
			if !equality.Semantic.DeepEqual(n.Spec.FamilySettings, want) {
				t.Errorf("neighbor toward %s has family settings %+v, want the reflector's %+v", address, n.Spec.FamilySettings, want)
			}
		}
	})

	// With a peer profile, every family the profile carries is marked.
	t.Run("reflector with a profile", func(t *testing.T) {
		h := start(t)
		h.router("m1", member1, "2001:db8::1", map[string]string{"role": "client"})
		h.element("2001:db8::10", map[string]string{"role": "reflector"})
		h.create(&galacticv1alpha1.BGPPeerProfile{
			ObjectMeta: metav1.ObjectMeta{Name: "fabric", Namespace: fabricNS},
			Spec: galacticv1alpha1.BGPPeerProfileSpec{AddressFamilies: []galacticv1alpha1.BGPPeerFamilySettings{
				{AFI: galacticv1alpha1.AFIIPv4, SAFI: galacticv1alpha1.SAFIUnicast},
				{AFI: galacticv1alpha1.AFIIPv6, SAFI: galacticv1alpha1.SAFIUnicast},
			}},
		})
		h.policies("from-client")
		h.topology(reflection(func(r *galacticv1alpha1.FabricReflectionRelationship) {
			r.Reflector = galacticv1alpha1.FabricSessionSettings{PeerProfileRef: &galacticv1alpha1.LocalObjectRef{Name: "fabric"}}
		}))

		n := h.waitNeighbors(member1)[member1]
		var marked []string
		for _, f := range n.Spec.FamilySettings {
			if ptr.Deref(f.RouteReflectorClient, false) {
				marked = append(marked, string(f.AFI))
			}
		}
		if !slices.Equal(marked, []string{"ipv4", "ipv6"}) {
			t.Errorf("neighbor marks %v as route reflector client, want ipv4 and ipv6; family settings %+v", marked, n.Spec.FamilySettings)
		}
	})
}

// Acceptance, peer profile: a relationship that names a profile yields one
// peer group for the element, with the profile's ASN, transport and families,
// and the neighbors name it. A named BFD profile sets BFD enabled and no timer.
func TestPeerProfile(t *testing.T) {
	h := start(t)
	meshFabric(h)
	h.create(&galacticv1alpha1.BGPPeerProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "fabric", Namespace: fabricNS},
		Spec: galacticv1alpha1.BGPPeerProfileSpec{
			PeerASN: ptr.To[int64](memberASN),
			Transport: &galacticv1alpha1.BGPPeerTransport{
				EBGPMultihopTTL: ptr.To[int32](2), BFDProfile: ptr.To(galacticv1alpha1.FRRObjectName("fast")),
			},
			AddressFamilies: []galacticv1alpha1.BGPPeerFamilySettings{{
				AFI: galacticv1alpha1.AFIIPv4, SAFI: galacticv1alpha1.SAFIUnicast, AllowASIn: ptr.To[int32](1),
			}},
		},
	})
	meshTopology(h, galacticv1alpha1.FabricSessionSettings{
		PeerProfileRef: &galacticv1alpha1.LocalObjectRef{Name: "fabric"},
		Transport:      &galacticv1alpha1.BGPPeerTransport{BFDProfile: ptr.To(galacticv1alpha1.FRRObjectName("fast"))},
	}, "")

	neighbors := h.waitNeighbors(member1, member2)
	var groups cometv1alpha1.BGPPeerGroupList
	eventually(t, func() error {
		if err := h.c.List(t.Context(), &groups, client.InNamespace(installNS)); err != nil {
			return err
		}
		if len(groups.Items) != 1 {
			return fmt.Errorf("%d peer groups, want 1", len(groups.Items))
		}

		return nil
	})
	group := groups.Items[0]
	if group.Name != objectName("tor-1", fabricNS, "fabric") || group.Labels[cometv1alpha1.ManagedByLabel] != cometv1alpha1.ManagedByCometGalactic {
		t.Errorf("peer group %s has labels %v", group.Name, group.Labels)
	}
	wantGroup := cometv1alpha1.BGPPeerGroupSpec{
		NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: "tor-1"},
		PeerASN:           ptr.To[int64](memberASN),
		Transport:         &cometv1alpha1.BGPTransport{EBGPMultihopTTL: ptr.To[int32](2)},
		BFD:               &cometv1alpha1.BGPBFD{Enabled: true},
		AddressFamilies: []cometv1alpha1.BGPFamilySettings{{
			AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIUnicast, AllowASIn: ptr.To[int32](1),
		}},
	}
	if !equality.Semantic.DeepEqual(group.Spec, wantGroup) {
		t.Errorf("peer group has spec %+v, want %+v", group.Spec, wantGroup)
	}
	for address, n := range neighbors {
		if n.Spec.PeerGroupRef == nil || n.Spec.PeerGroupRef.Name != group.Name {
			t.Errorf("neighbor toward %s has peerGroupRef %v, want %s", address, n.Spec.PeerGroupRef, group.Name)
		}
		if n.Spec.AddressFamilies != nil {
			t.Errorf("neighbor toward %s sets addressFamilies %v, which the peer group carries", address, n.Spec.AddressFamilies)
		}
		if bfd := n.Spec.BFD; bfd == nil || !bfd.Enabled || bfd.DetectMultiplier != nil ||
			bfd.ReceiveIntervalMilliseconds != nil || bfd.TransmitIntervalMilliseconds != nil {
			t.Errorf("neighbor toward %s has bfd %+v, want enabled and no timer", address, bfd)
		}
	}
}

// Acceptance, no session: an external relationship, an endpoint record that
// names an interface, and a record without the annotation yield no object.
func TestNoSession(t *testing.T) {
	h := start(t)
	h.router("m1", member1, "", fabricLabels)
	h.router("m2", member2, "", fabricLabels)
	h.element("", fabricLabels)

	// An element's record that names an interface is not usable: Galactic
	// generates no session over one. The field cannot be added after
	// creation, so this record is created whole.
	h.create(&galacticv1alpha1.FabricEndpoint{
		ObjectMeta: metav1.ObjectMeta{
			Name: "tor-3-ep", Namespace: fabricNS, Labels: fabricLabels,
			Annotations: map[string]string{ElementAnnotation: "tor-3"},
		},
		Spec: galacticv1alpha1.FabricEndpointSpec{
			RoutingDomain: routingDomain, Cell: elementCell, Transport: transport, ASN: elementASN,
			RouterRef: galacticv1alpha1.LocalObjectRef{Name: "tor-3-router"},
			Addresses: galacticv1alpha1.FabricEndpointAddresses{IPv4: ptr.To("198.51.100.12")},
			Interface: ptr.To("eth0"),
		},
	})
	// A record with no annotation.
	h.endpoint("plain-ep", elementCell, "plain-router", "198.51.100.13", "", elementASN, fabricLabels, nil)

	h.topology(func(s *galacticv1alpha1.FabricTopologySpec) {
		s.Mesh = []galacticv1alpha1.FabricMeshRelationship{{
			Name: "mesh", Transports: []string{transport}, Families: ipv4Only(), EndpointSelector: fabricSelector(),
		}}
		s.External = []galacticv1alpha1.FabricExternalRelationship{{
			Name:      "upstream",
			Transport: ptr.To(transport),
			Routers:   galacticv1alpha1.FabricTopologyMembers{Routers: []galacticv1alpha1.LocalObjectRef{{Name: "m1"}}},
			Peers:     []galacticv1alpha1.FabricExternalPeer{{Address: "203.0.113.1", ASN: 65001}},
		}}
	})

	// tor-1 is the control: once its sessions exist, the module has seen every
	// record in the same pass, and the others yielded nothing.
	for address, n := range h.waitNeighbors(member1, member2) {
		if n.Spec.NetworkElementRef.Name != "tor-1" {
			t.Errorf("neighbor toward %s is on %s, want tor-1", address, n.Spec.NetworkElementRef.Name)
		}
	}
	var groups cometv1alpha1.BGPPeerGroupList
	if err := h.c.List(t.Context(), &groups); err != nil || len(groups.Items) != 0 {
		t.Errorf("peer groups %v (error %v), want none", groups.Items, err)
	}
}

// Acceptance, missing element: an annotation naming an element that does not
// exist still yields the neighbor, with a false condition and an event.
// Creating the element turns the condition true.
func TestMissingElement(t *testing.T) {
	h := start(t)
	meshFabric(h)
	meshTopology(h, galacticv1alpha1.FabricSessionSettings{}, "")

	name := neighborName(member1)
	eventually(t, func() error {
		var n cometv1alpha1.BGPNeighbor
		if err := h.c.Get(t.Context(), client.ObjectKey{Namespace: installNS, Name: name}, &n); err != nil {
			return err
		}
		c := condition(&n, ConditionElementFound)
		if c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonElementNotFound {
			return fmt.Errorf("condition %+v, want %s false for %s", c, ConditionElementFound, ReasonElementNotFound)
		}

		return nil
	})
	h.waitEvent(ReasonElementNotFound, "BGPNeighbor", name, `"tor-1"`)

	h.create(&cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Name: "tor-1", Namespace: installNS},
		Spec:       cometv1alpha1.NetworkElementSpec{Site: "site-a"},
	})
	eventually(t, func() error {
		var n cometv1alpha1.BGPNeighbor
		if err := h.c.Get(t.Context(), client.ObjectKey{Namespace: installNS, Name: name}, &n); err != nil {
			return err
		}
		c := condition(&n, ConditionElementFound)
		if c == nil || c.Status != metav1.ConditionTrue || c.Reason != ReasonElementFound {
			return fmt.Errorf("condition %+v, want %s true", c, ConditionElementFound)
		}

		return nil
	})
}

// Acceptance, missing peer profile: no neighbor is created, a neighbor
// written earlier keeps its spec, and an event names the profile.
func TestMissingPeerProfile(t *testing.T) {
	profileSettings := galacticv1alpha1.FabricSessionSettings{PeerProfileRef: &galacticv1alpha1.LocalObjectRef{Name: "fabric"}}

	t.Run("none created", func(t *testing.T) {
		h := start(t)
		meshFabric(h)
		meshTopology(h, profileSettings, "")
		h.waitEvent(ReasonPeerProfileNotFound, "FabricTopology", "topology", `"fabric"`)
		consistently(t, func() error {
			got, err := h.neighbors()
			if err == nil && len(got) != 0 {
				err = fmt.Errorf("neighbors %v, want none", keys(got))
			}

			return err
		})
	})

	t.Run("earlier neighbor keeps its spec", func(t *testing.T) {
		h := start(t)
		meshFabric(h)
		profile := &galacticv1alpha1.BGPPeerProfile{
			ObjectMeta: metav1.ObjectMeta{Name: "fabric", Namespace: fabricNS},
			Spec:       galacticv1alpha1.BGPPeerProfileSpec{PeerASN: ptr.To[int64](memberASN)},
		}
		h.create(profile)
		meshTopology(h, profileSettings, "")
		before := h.waitNeighbors(member1, member2)

		if err := h.c.Delete(t.Context(), profile); err != nil {
			t.Fatal(err)
		}
		h.waitEvent(ReasonPeerProfileNotFound, "FabricTopology", "topology", `"fabric"`)
		consistently(t, func() error {
			after, err := h.neighbors()
			if err != nil {
				return err
			}
			for address, n := range before {
				if after[address] == nil || !equality.Semantic.DeepEqual(after[address].Spec, n.Spec) {
					return fmt.Errorf("the neighbor toward %s changed or went", address)
				}
			}

			return nil
		})
	})
}

// Galactic holds a topology that names a policy the namespace lacks, and
// writes none of its peers, so comet-galactic writes no element side either
// until the policy exists.
func TestMissingPolicy(t *testing.T) {
	for _, direction := range []string{"import", "export"} {
		t.Run(direction, func(t *testing.T) {
			h := start(t)
			meshFabric(h)
			setting := galacticv1alpha1.BGPPeerFamilySettings{AFI: galacticv1alpha1.AFIIPv4, SAFI: galacticv1alpha1.SAFIUnicast}
			ref := &galacticv1alpha1.LocalObjectRef{Name: "fabric-policy"}
			if direction == "import" {
				setting.ImportPolicyRef = ref
			} else {
				setting.ExportPolicyRef = ref
			}
			meshTopology(h, galacticv1alpha1.FabricSessionSettings{
				FamilySettings: []galacticv1alpha1.BGPPeerFamilySettings{setting},
			}, "")
			h.waitEvent(ReasonPolicyNotFound, "FabricTopology", "topology", `"fabric-policy"`)
			consistently(t, func() error {
				got, err := h.neighbors()
				if err == nil && len(got) != 0 {
					err = fmt.Errorf("neighbors %v, want none", keys(got))
				}

				return err
			})

			h.create(&galacticv1alpha1.BGPPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: "fabric-policy", Namespace: fabricNS},
				Spec: galacticv1alpha1.BGPPolicySpec{Terms: []galacticv1alpha1.BGPPolicyTerm{{
					Sequence: 1, Action: galacticv1alpha1.BGPPolicyActionPermit,
					Match: galacticv1alpha1.BGPPolicyMatch{Any: true},
				}}},
			})
			h.waitNeighbors(member1, member2)
		})
	}
}

// Galactic holds a topology that would give a router more sessions than
// maxSessionsPerRouter, counting the peers it generated earlier and no longer
// wants, and so does comet-galactic.
func TestTooManySessions(t *testing.T) {
	t.Run("sessions of the relationships", func(t *testing.T) {
		h := start(t)
		meshFabric(h)
		// Each member peers with the other member and with the element.
		topology := h.topology(func(s *galacticv1alpha1.FabricTopologySpec) {
			s.MaxSessionsPerRouter = 1
			s.Mesh = []galacticv1alpha1.FabricMeshRelationship{{
				Name: "mesh", Transports: []string{transport}, Families: ipv4Only(), EndpointSelector: fabricSelector(),
			}}
		})
		h.waitEvent(ReasonTooManySessions, "FabricTopology", "topology", "m1", "m2")
		consistently(t, func() error {
			got, err := h.neighbors()
			if err == nil && len(got) != 0 {
				err = fmt.Errorf("neighbors %v, want none", keys(got))
			}

			return err
		})

		eventually(t, func() error {
			if err := h.c.Get(t.Context(), client.ObjectKeyFromObject(topology), topology); err != nil {
				return err
			}
			topology.Spec.MaxSessionsPerRouter = 2

			return h.c.Update(t.Context(), topology)
		})
		h.waitNeighbors(member1, member2)
	})

	t.Run("retained peers", func(t *testing.T) {
		h := start(t)
		h.router("m1", member1, "", fabricLabels)
		h.element("", fabricLabels)
		topology := h.topology(func(s *galacticv1alpha1.FabricTopologySpec) {
			s.Members.Routers = []galacticv1alpha1.LocalObjectRef{{Name: "m1"}}
			s.MaxSessionsPerRouter = 2
			s.Mesh = []galacticv1alpha1.FabricMeshRelationship{{
				Name: "mesh", Transports: []string{transport}, Families: ipv4Only(), EndpointSelector: fabricSelector(),
			}}
		})
		// One session toward the element is within the limit.
		h.waitNeighbors(member1)

		// Two peers the topology generated before, which no relationship
		// wants now, make three.
		for _, address := range []string{"203.0.113.9", "203.0.113.10"} {
			h.create(&galacticv1alpha1.BGPPeer{
				ObjectMeta: metav1.ObjectMeta{
					Name: "retained-" + address, Namespace: fabricNS,
					Labels: map[string]string{
						galacticv1alpha1.LabelManagedBy:      galacticv1alpha1.ManagedByFabricTopology,
						galacticv1alpha1.LabelFabricTopology: topology.Name,
					},
					Annotations: map[string]string{galacticv1alpha1.AnnotationFabricTopologyUID: string(topology.UID)},
				},
				Spec: galacticv1alpha1.BGPPeerSpec{
					RouterTarget:    galacticv1alpha1.RouterTarget{RouterRef: &galacticv1alpha1.RouterRef{Name: "m1"}},
					PeerASN:         65001,
					Address:         address,
					AddressFamilies: []galacticv1alpha1.AddressFamily{{AFI: galacticv1alpha1.AFIIPv4, SAFI: galacticv1alpha1.SAFIUnicast}},
				},
			})
		}
		h.waitEvent(ReasonTooManySessions, "FabricTopology", "topology", "m1")
	})
}

// Acceptance, ownership: a neighbor of the same name that the deployment repo
// owns is left unchanged and reported with an event.
func TestOwnership(t *testing.T) {
	h := start(t)
	meshFabric(h)
	name := neighborName(member1)
	foreign := &cometv1alpha1.BGPNeighbor{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: installNS,
			Labels: map[string]string{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByDeploymentRepo},
		},
		Spec: cometv1alpha1.BGPNeighborSpec{
			NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: "tor-1"},
			PeerASN:           65500,
			Address:           member1,
			AddressFamilies:   []cometv1alpha1.AddressFamily{{AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIUnicast}},
		},
	}
	h.create(foreign)
	meshTopology(h, galacticv1alpha1.FabricSessionSettings{}, "")

	// The other member's neighbor shows the module has run.
	h.waitNeighbors(member1, member2)
	h.waitEvent(ReasonNotOwned, "BGPNeighbor", name, cometv1alpha1.ManagedByLabel)
	var after cometv1alpha1.BGPNeighbor
	if err := h.c.Get(t.Context(), client.ObjectKeyFromObject(foreign), &after); err != nil {
		t.Fatal(err)
	}
	if !equality.Semantic.DeepEqual(after.Spec, foreign.Spec) || after.Labels[cometv1alpha1.ManagedByLabel] != cometv1alpha1.ManagedByDeploymentRepo {
		t.Errorf("the deployment repo's neighbor changed to %+v with labels %v", after.Spec, after.Labels)
	}
	if c := condition(&after, ConditionElementFound); c != nil {
		t.Errorf("the module wrote condition %+v on an object it does not own", c)
	}
}

// Acceptance, access: an identity bound to the generated role cannot create,
// update or delete any Galactic kind, nor any comet kind other than BGP
// neighbors and peer groups, which it may create, update and delete one at a
// time, and whose status it may patch. It may delete no collection of them, and
// delete nothing outside the installation namespace; TestRemovalLeavesOtherWriters
// covers what it deletes inside it.
func TestAccess(t *testing.T) {
	h := startAPI(t)

	plurals := func(dir, group string) []string {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range entries {
			if name, ok := strings.CutPrefix(e.Name(), group+"_"); ok && strings.HasSuffix(name, ".yaml") {
				out = append(out, strings.TrimSuffix(name, ".yaml"))
			}
		}

		return out
	}
	comet := plurals(filepath.Join("..", "..", "config", "crd", "bases"), "comet.datumapis.com")
	galactic := plurals(galacticCRDs(t), "galactic.datumapis.com")
	if len(comet) < 19 || len(galactic) < 40 {
		t.Fatalf("found %d comet and %d Galactic kinds, want every CRD of both", len(comet), len(galactic))
	}

	allowed := map[string]bool{
		"comet.datumapis.com/bgpneighbors/create":       true,
		"comet.datumapis.com/bgpneighbors/update":       true,
		"comet.datumapis.com/bgpneighbors/delete":       true,
		"comet.datumapis.com/bgppeergroups/delete":      true,
		"comet.datumapis.com/bgppeergroups/create":      true,
		"comet.datumapis.com/bgppeergroups/update":      true,
		"comet.datumapis.com/bgpneighbors/status/patch": true,
	}
	can := func(group, resource, namespace, verb string) bool {
		t.Helper()
		review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
			User: moduleUser,
			ResourceAttributes: &authorizationv1.ResourceAttributes{
				Namespace: namespace, Verb: verb, Group: group, Resource: resource,
			},
		}}
		if err := h.c.Create(t.Context(), review); err != nil {
			t.Fatal(err)
		}

		return review.Status.Allowed
	}
	// The authorizer learns of a new binding a moment after it is created.
	eventually(t, func() error {
		if !can("comet.datumapis.com", "bgpneighbors", installNS, "create") {
			return fmt.Errorf("the role is not bound yet")
		}

		return nil
	})
	for group, kinds := range map[string][]string{"comet.datumapis.com": comet, "galactic.datumapis.com": galactic} {
		for _, plural := range kinds {
			for _, resource := range []string{plural, plural + "/status"} {
				for _, namespace := range []string{installNS, fabricNS} {
					for _, verb := range []string{"create", "update", "patch", "delete", "deletecollection"} {
						want := namespace == installNS && allowed[group+"/"+resource+"/"+verb]
						if got := can(group, resource, namespace, verb); got != want {
							t.Errorf("may %s %s.%s in %s: %v, want %v", verb, resource, group, namespace, got, want)
						}
					}
				}
			}
		}
	}
	// What it reads, it reads in every namespace.
	for group, resources := range map[string][]string{
		"galactic.datumapis.com": {"fabrictopologies", "fabricendpoints", "bgprouters", "bgppeerprofiles", "bgppolicies", "bgppeers", "fabricrouterdeployments"},
		"comet.datumapis.com":    {"networkelements", "bgpneighbors", "bgppeergroups"},
	} {
		for _, resource := range resources {
			for _, verb := range []string{"get", "list", "watch"} {
				if !can(group, resource, "", verb) {
					t.Errorf("may not %s %s.%s", verb, resource, group)
				}
			}
		}
	}
	if can("", "secrets", installNS, "get") {
		t.Error("may read Secrets")
	}
}

// Acceptance, stop: once the module stops, the neighbors and peer groups stay
// as they were, and none carries an owner reference or a finalizer, so that
// nothing removes them with the module or with the Galactic objects.
func TestStop(t *testing.T) {
	h := start(t)
	meshFabric(h)
	h.create(&galacticv1alpha1.BGPPeerProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "fabric", Namespace: fabricNS},
		Spec:       galacticv1alpha1.BGPPeerProfileSpec{PeerASN: ptr.To[int64](memberASN)},
	})
	topology := h.topology(func(s *galacticv1alpha1.FabricTopologySpec) {
		s.Mesh = []galacticv1alpha1.FabricMeshRelationship{{
			Name: "mesh", Transports: []string{transport}, Families: ipv4Only(), EndpointSelector: fabricSelector(),
			Settings: galacticv1alpha1.FabricSessionSettings{PeerProfileRef: &galacticv1alpha1.LocalObjectRef{Name: "fabric"}},
		}}
	})
	h.waitNeighbors(member1, member2)

	snapshot := func() (map[string]cometv1alpha1.BGPNeighborSpec, map[string]cometv1alpha1.BGPPeerGroupSpec, error) {
		var neighbors cometv1alpha1.BGPNeighborList
		var groups cometv1alpha1.BGPPeerGroupList
		if err := h.c.List(t.Context(), &neighbors, client.InNamespace(installNS)); err != nil {
			return nil, nil, err
		}
		if err := h.c.List(t.Context(), &groups, client.InNamespace(installNS)); err != nil {
			return nil, nil, err
		}
		ns, gs := map[string]cometv1alpha1.BGPNeighborSpec{}, map[string]cometv1alpha1.BGPPeerGroupSpec{}
		for _, o := range neighbors.Items {
			if len(o.OwnerReferences) != 0 || len(o.Finalizers) != 0 {
				return nil, nil, fmt.Errorf("neighbor %s has owner references %v and finalizers %v", o.Name, o.OwnerReferences, o.Finalizers)
			}
			ns[o.Name] = o.Spec
		}
		for _, o := range groups.Items {
			if len(o.OwnerReferences) != 0 || len(o.Finalizers) != 0 {
				return nil, nil, fmt.Errorf("peer group %s has owner references %v and finalizers %v", o.Name, o.OwnerReferences, o.Finalizers)
			}
			gs[o.Name] = o.Spec
		}

		return ns, gs, nil
	}
	neighbors, groups, err := snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(neighbors) != 2 || len(groups) != 1 {
		t.Fatalf("%d neighbors and %d peer groups, want 2 and 1", len(neighbors), len(groups))
	}

	h.stop()
	// The Galactic objects can go, and the garbage collector does not run in
	// envtest, but the objects must hold nothing that asks it to.
	if err := h.c.Delete(t.Context(), topology); err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	consistently(t, func() error {
		n, g, err := snapshot()
		if err != nil {
			return err
		}
		if !equality.Semantic.DeepEqual(n, neighbors) || !equality.Semantic.DeepEqual(g, groups) {
			return fmt.Errorf("the neighbors or peer groups changed after the module stopped")
		}

		return nil
	})
}
