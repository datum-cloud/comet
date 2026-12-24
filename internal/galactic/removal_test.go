// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package galactic

import (
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	galacticv1alpha1 "go.datum.net/galactic/api/network/v1alpha1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// peer creates the node-side BGPPeer of a session: on the member router,
// toward the element's address.
func (h *harness) peer(name, router, address string, labels map[string]string) *galacticv1alpha1.BGPPeer {
	h.t.Helper()
	p := &galacticv1alpha1.BGPPeer{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: fabricNS, Labels: labels},
		Spec: galacticv1alpha1.BGPPeerSpec{
			RouterTarget: galacticv1alpha1.RouterTarget{RouterRef: &galacticv1alpha1.RouterRef{Name: router}},
			PeerASN:      elementASN,
			Address:      address,
			AddressFamilies: []galacticv1alpha1.AddressFamily{
				{AFI: galacticv1alpha1.AFIIPv4, SAFI: galacticv1alpha1.SAFIUnicast},
			},
		},
	}
	h.create(p)

	return p
}

// generatedLabels are the labels Galactic gives the peers it generates.
var generatedLabels = map[string]string{
	"app.kubernetes.io/managed-by":           "fabric-topology",
	"galactic.datumapis.com/fabric-topology": "topology",
}

// externalOnly is a relationship that yields no element session, so that a
// topology that has it in place of its mesh ends every pairing.
func externalOnly() []galacticv1alpha1.FabricExternalRelationship {
	return []galacticv1alpha1.FabricExternalRelationship{{
		Name:      "upstream",
		Transport: ptr.To(transport),
		Routers:   galacticv1alpha1.FabricTopologyMembers{Routers: []galacticv1alpha1.LocalObjectRef{{Name: "m1"}}},
		Peers:     []galacticv1alpha1.FabricExternalPeer{{Address: "203.0.113.1", ASN: 65001}},
	}}
}

// setRelationships replaces the topology's mesh and external relationships.
func (h *harness) setRelationships(mesh []galacticv1alpha1.FabricMeshRelationship, external []galacticv1alpha1.FabricExternalRelationship) {
	h.t.Helper()
	eventually(h.t, func() error {
		var t galacticv1alpha1.FabricTopology
		if err := h.c.Get(h.t.Context(), client.ObjectKey{Namespace: fabricNS, Name: "topology"}, &t); err != nil {
			return err
		}
		t.Spec.Mesh, t.Spec.External = mesh, external

		return h.c.Update(h.t.Context(), &t)
	})
}

// meshOf is the mesh relationship that meshTopology creates.
func meshOf(settings galacticv1alpha1.FabricSessionSettings) []galacticv1alpha1.FabricMeshRelationship {
	return []galacticv1alpha1.FabricMeshRelationship{{
		Name: "mesh", Transports: []string{transport}, Families: ipv4Only(),
		EndpointSelector: fabricSelector(), Settings: settings,
	}}
}

// endMesh ends the pairings.
func (h *harness) endMesh() {
	h.t.Helper()
	h.setRelationships(nil, externalOnly())
}

func (h *harness) restoreMesh(settings galacticv1alpha1.FabricSessionSettings) {
	h.t.Helper()
	h.setRelationships(meshOf(settings), nil)
}

// waitingOnMember1 waits until the neighbor toward the first member says it waits for the
// node side, and returns it.
func (h *harness) waitingOnMember1() *cometv1alpha1.BGPNeighbor {
	address := member1
	h.t.Helper()
	var out *cometv1alpha1.BGPNeighbor
	eventually(h.t, func() error {
		got, err := h.neighbors()
		if err != nil {
			return err
		}
		n := got[address]
		if n == nil {
			return fmt.Errorf("no neighbor toward %s, have %v", address, keys(got))
		}
		c := condition(n, ConditionAwaitingNodeSide)
		if c == nil || c.Status != metav1.ConditionTrue || c.Reason != ReasonNodeSidePeerExists {
			return fmt.Errorf("neighbor toward %s has condition %+v, want %s true", address, c, ConditionAwaitingNodeSide)
		}
		out = n

		return nil
	})

	return out
}

func (h *harness) deletePeer(p *galacticv1alpha1.BGPPeer) {
	h.t.Helper()
	if err := h.c.Delete(h.t.Context(), p); err != nil {
		h.t.Fatal(err)
	}
}

// removalFabric creates the fabric, a mesh topology and a node-side peer on m1
// only, and waits for both neighbors.
func removalFabric(h *harness, peerLabels map[string]string) (*galacticv1alpha1.BGPPeer, map[string]*cometv1alpha1.BGPNeighbor) {
	h.t.Helper()
	meshFabric(h)
	h.topology(func(s *galacticv1alpha1.FabricTopologySpec) {
		s.Mesh = meshOf(galacticv1alpha1.FabricSessionSettings{})
	})
	peer := h.peer("m1-to-tor", "m1", tor, peerLabels)

	return peer, h.waitNeighbors(member1, member2)
}

// Acceptance, ordered removal: ending the pairing keeps the neighbor while the
// node-side peer exists, spec unchanged and with a condition that says it
// waits; deleting the peer then removes it without a resync. A session with no
// peer goes at once.
func TestRemovalWaitsForNodeSide(t *testing.T) {
	h := start(t)
	peer, before := removalFabric(h, generatedLabels)

	h.endMesh()

	// m2 has no peer: its neighbor goes at once, and m1's stays.
	waiting := h.waitingOnMember1()
	h.waitNeighbors(member1)
	if !equality.Semantic.DeepEqual(waiting.Spec, before[member1].Spec) {
		t.Errorf("the retained neighbor's spec is %+v, want %+v", waiting.Spec, before[member1].Spec)
	}
	consistently(t, func() error {
		got, err := h.neighbors()
		if err == nil && got[member1] == nil {
			err = fmt.Errorf("the neighbor is gone while its peer exists")
		}

		return err
	})

	h.deletePeer(peer)
	h.waitNeighbors()
}

// Acceptance, labels: a node-side peer without Galactic's generated labels
// still holds the neighbor, because Galactic identifies a session by router and
// address.
func TestRemovalIgnoresGeneratedLabels(t *testing.T) {
	h := start(t)
	peer, _ := removalFabric(h, nil)

	h.endMesh()
	h.waitingOnMember1()
	h.waitNeighbors(member1)

	h.deletePeer(peer)
	h.waitNeighbors()
}

// Acceptance, annotation: removing the annotation from the endpoint record
// ends the pairing as removing the relationship does.
func TestRemovalOnAnnotationRemoved(t *testing.T) {
	h := start(t)
	peer, _ := removalFabric(h, generatedLabels)

	eventually(t, func() error {
		var ep galacticv1alpha1.FabricEndpoint
		if err := h.c.Get(t.Context(), client.ObjectKey{Namespace: fabricNS, Name: elementName + "-ep"}, &ep); err != nil {
			return err
		}
		delete(ep.Annotations, ElementAnnotation)

		return h.c.Update(t.Context(), &ep)
	})
	h.waitingOnMember1()
	h.waitNeighbors(member1)

	h.deletePeer(peer)
	h.waitNeighbors()
}

// Acceptance, no peer: with no node-side peer, ending the pairing removes the
// neighbor at once, and a peer that is on another router or toward another
// address holds nothing.
func TestRemovalWithoutPeer(t *testing.T) {
	h := start(t)
	meshFabric(h)
	h.peer("m2-elsewhere", "m2", "198.51.100.77", generatedLabels)
	h.peer("m3-to-tor", "m3", tor, generatedLabels)
	h.topology(func(s *galacticv1alpha1.FabricTopologySpec) {
		s.Mesh = meshOf(galacticv1alpha1.FabricSessionSettings{})
	})
	h.waitNeighbors(member1, member2)

	h.endMesh()
	h.waitNeighbors()
}

// Acceptance, restore: restoring the relationship before the peer is gone
// keeps the neighbor and clears the waiting condition.
func TestRemovalRestored(t *testing.T) {
	h := start(t)
	peer, before := removalFabric(h, generatedLabels)

	h.endMesh()
	h.waitingOnMember1()
	h.waitNeighbors(member1)

	h.restoreMesh(galacticv1alpha1.FabricSessionSettings{})
	h.waitNeighbors(member1, member2)
	eventually(t, func() error {
		n := h.mustMember1Neighbor()
		if c := condition(n, ConditionAwaitingNodeSide); c != nil {
			return fmt.Errorf("condition %+v remains", c)
		}
		if n.UID != before[member1].UID || !equality.Semantic.DeepEqual(n.Spec, before[member1].Spec) {
			return fmt.Errorf("the neighbor was replaced or changed")
		}

		return nil
	})

	// The peer going now removes nothing, because the pairing is back.
	h.deletePeer(peer)
	consistently(t, func() error {
		got, err := h.neighbors()
		if err == nil && len(got) != 2 {
			err = fmt.Errorf("neighbors toward %v, want both", keys(got))
		}

		return err
	})
}

func (h *harness) mustMember1Neighbor() *cometv1alpha1.BGPNeighbor {
	h.t.Helper()
	got, err := h.neighbors()
	if err != nil {
		h.t.Fatal(err)
	}
	if got[member1] == nil {
		h.t.Fatalf("no neighbor toward %s", member1)
	}

	return got[member1]
}

// groupCount fails unless the installation namespace holds want peer groups.
func (h *harness) groupCount(want int) error {
	groups, err := h.groups()
	if err != nil {
		return err
	}
	if len(groups) != want {
		return fmt.Errorf("%d peer groups, want %d", len(groups), want)
	}

	return nil
}

func (h *harness) groups() ([]cometv1alpha1.BGPPeerGroup, error) {
	var list cometv1alpha1.BGPPeerGroupList
	err := h.c.List(h.t.Context(), &list, client.InNamespace(installNS))

	return list.Items, err
}

// Acceptance, peer groups: the module deletes a peer group it wrote once no
// neighbor names it, and keeps it while one does.
func TestRemovalPeerGroup(t *testing.T) {
	h := start(t)
	meshFabric(h)
	h.create(&galacticv1alpha1.BGPPeerProfile{
		ObjectMeta: metav1.ObjectMeta{Name: "fabric", Namespace: fabricNS},
		Spec:       galacticv1alpha1.BGPPeerProfileSpec{PeerASN: ptr.To[int64](memberASN)},
	})
	settings := galacticv1alpha1.FabricSessionSettings{PeerProfileRef: &galacticv1alpha1.LocalObjectRef{Name: "fabric"}}
	h.topology(func(s *galacticv1alpha1.FabricTopologySpec) { s.Mesh = meshOf(settings) })
	peer := h.peer("m1-to-tor", "m1", tor, generatedLabels)
	h.waitNeighbors(member1, member2)
	eventually(t, func() error {
		return h.groupCount(1)
	})

	h.endMesh()
	h.waitingOnMember1()
	h.waitNeighbors(member1)
	// The neighbor toward m1 still names the group.
	consistently(t, func() error {
		return h.groupCount(1)
	})

	h.deletePeer(peer)
	h.waitNeighbors()
	eventually(t, func() error {
		return h.groupCount(0)
	})
}

// Acceptance, incomplete namespace: a topology that Galactic holds keeps the
// stale neighbors of its own namespace, and no more. Those of a namespace
// whose plan is complete are removed.
func TestRemovalSkipsOnlyIncompleteNamespace(t *testing.T) {
	const other = "other"
	h := start(t)
	meshFabric(h)
	h.create(&unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": other},
	}})
	// A topology that wants no element session (external relationships yield
	// none): its plan is complete.
	h.create(&galacticv1alpha1.FabricTopology{
		ObjectMeta: metav1.ObjectMeta{Name: "topology", Namespace: other},
		Spec: galacticv1alpha1.FabricTopologySpec{
			RoutingDomain: routingDomain, Cell: cell,
			Members:  galacticv1alpha1.FabricTopologyMembers{Routers: []galacticv1alpha1.LocalObjectRef{{Name: "m1"}}},
			External: externalOnly(),
		},
	})

	stale := func(name, namespace, address string) *cometv1alpha1.BGPNeighbor {
		return &cometv1alpha1.BGPNeighbor{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: installNS,
				Labels:      map[string]string{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByCometGalactic},
				Annotations: map[string]string{AnnotationNodeSide: namespace + "/m1/" + address},
			},
			Spec: cometv1alpha1.BGPNeighborSpec{
				NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: "tor-9"},
				Address:           address,
				PeerASN:           65500,
				AddressFamilies:   []cometv1alpha1.AddressFamily{{AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIUnicast}},
			},
		}
	}
	// The fabric namespace's topology names a policy it lacks, so Galactic
	// holds it and its plan is incomplete.
	setting := galacticv1alpha1.BGPPeerFamilySettings{
		AFI: galacticv1alpha1.AFIIPv4, SAFI: galacticv1alpha1.SAFIUnicast,
		ImportPolicyRef: &galacticv1alpha1.LocalObjectRef{Name: "fabric-policy"},
	}
	meshTopology(h, galacticv1alpha1.FabricSessionSettings{
		FamilySettings: []galacticv1alpha1.BGPPeerFamilySettings{setting},
	}, "")
	h.waitEvent(ReasonPolicyNotFound, "FabricTopology", "topology", `"fabric-policy"`)

	// Only now do the stale neighbors exist, so that the plan of the fabric
	// namespace is known to be incomplete when the module first sees them.
	held := stale("stale-held", fabricNS, "198.51.100.50")
	gone := stale("stale-complete", other, "198.51.100.51")
	h.create(held)
	h.create(gone)

	eventually(t, func() error {
		err := h.c.Get(t.Context(), client.ObjectKeyFromObject(gone), &cometv1alpha1.BGPNeighbor{})
		if err == nil {
			return fmt.Errorf("neighbor %s of the complete namespace is still there", gone.Name)
		}

		return client.IgnoreNotFound(err)
	})
	consistently(t, func() error {
		return h.c.Get(t.Context(), client.ObjectKeyFromObject(held), &cometv1alpha1.BGPNeighbor{})
	})
}

// Acceptance, ownership: the module deletes no neighbor or peer group that
// another writer labeled, nor one with no label, whatever the plan says.
func TestRemovalLeavesOtherWriters(t *testing.T) {
	h := start(t)
	meshFabric(h)
	spec := cometv1alpha1.BGPNeighborSpec{
		NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: "tor-9"},
		PeerASN:           65500,
		AddressFamilies:   []cometv1alpha1.AddressFamily{{AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIUnicast}},
	}
	var others []client.Object
	var addresses []string
	for name, labels := range map[string]map[string]string{
		"repo":      {cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByDeploymentRepo},
		"fleet":     {cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByFleetSync},
		"unlabeled": nil,
	} {
		spec := spec
		spec.Address = "198.51.100." + fmt.Sprint(90+len(addresses))
		addresses = append(addresses, spec.Address)
		neighbor := &cometv1alpha1.BGPNeighbor{
			ObjectMeta: metav1.ObjectMeta{Name: "other-" + name, Namespace: installNS, Labels: labels}, Spec: spec,
		}
		group := &cometv1alpha1.BGPPeerGroup{
			ObjectMeta: metav1.ObjectMeta{Name: "other-" + name, Namespace: installNS, Labels: labels},
			Spec: cometv1alpha1.BGPPeerGroupSpec{
				NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: "tor-9"},
				PeerASN:           ptr.To[int64](65500),
			},
		}
		h.create(neighbor)
		h.create(group)
		others = append(others, neighbor, group)
	}
	h.topology(func(s *galacticv1alpha1.FabricTopologySpec) {
		s.Mesh = meshOf(galacticv1alpha1.FabricSessionSettings{})
	})
	h.waitNeighbors(append([]string{member1, member2}, addresses...)...)
	h.endMesh()
	// Ending the pairings removes the module's own, which shows it has run.
	h.waitNeighbors(addresses...)
	for _, o := range others {
		key := client.ObjectKeyFromObject(o)
		fresh := o.DeepCopyObject().(client.Object)
		if err := h.c.Get(t.Context(), key, fresh); apierrors.IsNotFound(err) {
			t.Errorf("%T %s was deleted", o, key.Name)
		} else if err != nil {
			t.Error(err)
		}
	}
}

// Acceptance, legacy neighbor: a neighbor that records no node side (no
// annotation, and a session with no source address) is kept when no pairing
// wants it, because the module cannot tell whether Galactic still configures
// its session; restoring the pairing records the node side and clears the
// condition.
func TestRemovalKeepsNeighborWithoutNodeSide(t *testing.T) {
	h := start(t)
	peer, _ := removalFabric(h, generatedLabels)

	h.endMesh()
	h.waitingOnMember1()

	// Make the retained neighbor look like one written before the annotation
	// existed, for a topology whose updateSource is none.
	eventually(t, func() error {
		n := h.mustMember1Neighbor()
		delete(n.Annotations, AnnotationNodeSide)
		n.Spec.Transport.LocalAddress = nil

		return h.c.Update(t.Context(), n)
	})
	eventually(t, func() error {
		c := condition(h.mustMember1Neighbor(), ConditionAwaitingNodeSide)
		if c == nil || c.Status != metav1.ConditionTrue || c.Reason != ReasonNodeSideUnknown {
			return fmt.Errorf("condition is %+v, want %s true with reason %s", c, ConditionAwaitingNodeSide, ReasonNodeSideUnknown)
		}

		return nil
	})
	consistently(t, func() error {
		got, err := h.neighbors()
		if err == nil && got[member1] == nil {
			err = fmt.Errorf("the neighbor without a node side was deleted")
		}

		return err
	})

	h.restoreMesh(galacticv1alpha1.FabricSessionSettings{})
	h.waitNeighbors(member1, member2)
	eventually(t, func() error {
		n := h.mustMember1Neighbor()
		if n.Annotations[AnnotationNodeSide] == "" {
			return fmt.Errorf("the node side was not recorded")
		}
		if c := condition(n, ConditionAwaitingNodeSide); c != nil {
			return fmt.Errorf("condition %+v remains", c)
		}

		return nil
	})
	h.deletePeer(peer)
}
