// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package galactic

import (
	"fmt"
	"net/netip"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	galacticv1alpha1 "go.datum.net/galactic/api/network/v1alpha1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// nodePeer creates the BGPPeer that a member router holds toward the element,
// as Galactic's generator writes it, and sets its session state.
func (h *harness) nodePeer(router, address string, state galacticv1alpha1.BGPPeerState) *galacticv1alpha1.BGPPeer {
	h.t.Helper()
	peer := &galacticv1alpha1.BGPPeer{
		ObjectMeta: metav1.ObjectMeta{Name: router + "-" + addressToken(netip.MustParseAddr(address)), Namespace: fabricNS},
		Spec: galacticv1alpha1.BGPPeerSpec{
			RouterTarget:    galacticv1alpha1.RouterTarget{RouterRef: &galacticv1alpha1.RouterRef{Name: router}},
			PeerASN:         elementASN,
			Address:         address,
			AddressFamilies: []galacticv1alpha1.AddressFamily{{AFI: galacticv1alpha1.AFIIPv4, SAFI: galacticv1alpha1.SAFIUnicast}},
		},
	}
	h.create(peer)
	h.setPeerState(peer, state)

	return peer
}

func (h *harness) setPeerState(peer *galacticv1alpha1.BGPPeer, state galacticv1alpha1.BGPPeerState) {
	h.t.Helper()
	eventually(h.t, func() error {
		if err := h.c.Get(h.t.Context(), client.ObjectKeyFromObject(peer), peer); err != nil {
			return err
		}
		peer.Status.SessionState = state

		return h.c.Status().Update(h.t.Context(), peer)
	})
}

// deployment creates the fabric deployment of router m1 on node-m1, and sets the revision it
// reports as applied.
func (h *harness) deployment() *galacticv1alpha1.FabricRouterDeployment {
	h.t.Helper()
	d := &galacticv1alpha1.FabricRouterDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "m1", Namespace: fabricNS},
		Spec: galacticv1alpha1.FabricRouterDeploymentSpec{
			RouterRef: galacticv1alpha1.FabricObjectIdentity{Name: "m1", UID: "00000000-0000-0000-0000-000000000001"},
			Target:    galacticv1alpha1.FabricNodeIdentity{NodeName: "node-m1", NodeUID: "00000000-0000-0000-0000-000000000002"},
			Source:    galacticv1alpha1.FabricConfigSourceConfigMap,
		},
	}
	h.create(d)
	h.setApplied(d, "rev-1")

	return d
}

func (h *harness) setApplied(d *galacticv1alpha1.FabricRouterDeployment, revision string) {
	h.t.Helper()
	eventually(h.t, func() error {
		if err := h.c.Get(h.t.Context(), client.ObjectKeyFromObject(d), d); err != nil {
			return err
		}
		d.Status.AppliedRevision = revision

		return h.c.Status().Update(h.t.Context(), d)
	})
}

// waitGalactic waits until the neighbor toward address reports want under
// status.galactic, and nothing there if want is empty.
func (h *harness) waitGalactic(address string, want cometv1alpha1.BGPNeighborGalacticStatus) {
	h.t.Helper()
	eventually(h.t, func() error {
		got, err := h.neighbors()
		if err != nil {
			return err
		}
		n := got[address]
		if n == nil {
			return fmt.Errorf("no neighbor toward %s", address)
		}
		have := cometv1alpha1.BGPNeighborGalacticStatus{}
		if n.Status.Galactic != nil {
			have = *n.Status.Galactic
		}
		if have != want {
			return fmt.Errorf("neighbor toward %s reports %+v, want %+v", address, have, want)
		}
		if want == (cometv1alpha1.BGPNeighborGalacticStatus{}) && n.Status.Galactic != nil {
			return fmt.Errorf("neighbor toward %s holds an empty status.galactic", address)
		}

		return nil
	})
}

// Acceptance, node side: a session's neighbor reports the state of the member
// router's BGPPeer toward the element, and the node and applied revision of
// the router's fabric deployment. Each follows its Galactic object as it
// changes, and a router with no deployment leaves node and revision empty.
func TestNodeSide(t *testing.T) {
	h := start(t)
	meshFabric(h)
	meshTopology(h, galacticv1alpha1.FabricSessionSettings{}, "")
	h.waitNeighbors(member1, member2)

	// Nothing from Galactic yet.
	h.waitGalactic(member1, cometv1alpha1.BGPNeighborGalacticStatus{})
	h.waitGalactic(member2, cometv1alpha1.BGPNeighborGalacticStatus{})

	peer1 := h.nodePeer("m1", tor, galacticv1alpha1.BGPPeerStateEstablished)
	h.nodePeer("m2", tor, galacticv1alpha1.BGPPeerStateActive)
	// A peer toward another address is not this session's.
	h.nodePeer("m1", "203.0.113.77", galacticv1alpha1.BGPPeerStateIdle)
	deployment1 := h.deployment()

	h.waitGalactic(member1, cometv1alpha1.BGPNeighborGalacticStatus{Node: "node-m1", PeerState: "Established", FabricRevision: "rev-1"})
	// m2 has no deployment: its node and revision stay empty.
	h.waitGalactic(member2, cometv1alpha1.BGPNeighborGalacticStatus{PeerState: "Active"})

	// Status-only changes reach the neighbor.
	h.setPeerState(peer1, galacticv1alpha1.BGPPeerStateIdle)
	h.setApplied(deployment1, "rev-2")
	h.waitGalactic(member1, cometv1alpha1.BGPNeighborGalacticStatus{Node: "node-m1", PeerState: "Idle", FabricRevision: "rev-2"})

	// A deployment that goes away, and a peer that goes away, are reported
	// as nothing.
	if err := h.c.Delete(t.Context(), deployment1); err != nil {
		t.Fatal(err)
	}
	h.waitGalactic(member1, cometv1alpha1.BGPNeighborGalacticStatus{PeerState: "Idle"})
	if err := h.c.Delete(t.Context(), peer1); err != nil {
		t.Fatal(err)
	}
	h.waitGalactic(member1, cometv1alpha1.BGPNeighborGalacticStatus{})
}

// controllerObservedGeneration is the observedGeneration the test's controller writes.
const controllerObservedGeneration = 41

// Acceptance, two writers: comet-controller's conditions and comet-galactic's
// fields live together in one status, and neither writer removes the other's.
func TestNeighborStatusWriters(t *testing.T) {
	h := start(t)
	meshFabric(h)
	meshTopology(h, galacticv1alpha1.FabricSessionSettings{}, "")
	h.create(&cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Name: elementName, Namespace: installNS},
		Spec:       cometv1alpha1.NetworkElementSpec{Site: "site-a"},
	})
	peer := h.nodePeer("m1", tor, galacticv1alpha1.BGPPeerStateEstablished)
	h.deployment()
	h.nodePeer("m2", tor, galacticv1alpha1.BGPPeerStateEstablished)
	want := cometv1alpha1.BGPNeighborGalacticStatus{Node: "node-m1", PeerState: "Established", FabricRevision: "rev-1"}
	h.waitGalactic(member1, want)

	// comet-controller writes its condition with a merge patch under an
	// optimistic lock, as patchStatus does.
	name := client.ObjectKey{Namespace: installNS, Name: neighborName(member1)}
	eventually(t, func() error {
		var n cometv1alpha1.BGPNeighbor
		if err := h.c.Get(t.Context(), name, &n); err != nil {
			return err
		}
		if meta.FindStatusCondition(n.Status.Conditions, ConditionElementFound) == nil {
			return fmt.Errorf("no ElementFound condition yet")
		}
		before := n.DeepCopy()
		meta.SetStatusCondition(&n.Status.Conditions, metav1.Condition{
			Type: cometv1alpha1.IntentCovered, Status: metav1.ConditionTrue, Reason: "Covered", Message: "covered",
		})
		// A value no neighbor's generation takes, so a write by the module shows.
		n.Status.ObservedGeneration = controllerObservedGeneration

		return h.c.Status().Patch(t.Context(), &n, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}),
			client.FieldOwner("comet-controller"))
	})

	// comet-galactic reports a change, and the controller's condition stays.
	h.setPeerState(peer, galacticv1alpha1.BGPPeerStateActive)
	want.PeerState = "Active"
	h.waitGalactic(member1, want)
	consistently(t, func() error {
		var n cometv1alpha1.BGPNeighbor
		if err := h.c.Get(t.Context(), name, &n); err != nil {
			return err
		}
		if n.Status.ObservedGeneration != controllerObservedGeneration {
			return fmt.Errorf("status.observedGeneration is %d, want the controller's %d: the module must not write it", n.Status.ObservedGeneration, controllerObservedGeneration)
		}
		if !meta.IsStatusConditionTrue(n.Status.Conditions, cometv1alpha1.IntentCovered) {
			return fmt.Errorf("the module removed the controller's %s condition: %+v", cometv1alpha1.IntentCovered, n.Status.Conditions)
		}
		if c := meta.FindStatusCondition(n.Status.Conditions, ConditionElementFound); c == nil || c.Status != metav1.ConditionTrue {
			return fmt.Errorf("condition %+v, want %s true", c, ConditionElementFound)
		}

		return nil
	})

	// The controller writes again, and the module's fields stay.
	eventually(t, func() error {
		var n cometv1alpha1.BGPNeighbor
		if err := h.c.Get(t.Context(), name, &n); err != nil {
			return err
		}
		before := n.DeepCopy()
		meta.SetStatusCondition(&n.Status.Conditions, metav1.Condition{
			Type: cometv1alpha1.IntentCovered, Status: metav1.ConditionFalse, Reason: "Uncovered", Message: "not covered",
		})

		return h.c.Status().Patch(t.Context(), &n, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}),
			client.FieldOwner("comet-controller"))
	})
	consistently(t, func() error {
		var n cometv1alpha1.BGPNeighbor
		if err := h.c.Get(t.Context(), name, &n); err != nil {
			return err
		}
		if !equality.Semantic.DeepEqual(n.Status.Galactic, &want) {
			return fmt.Errorf("status.galactic is %+v, want %+v", n.Status.Galactic, want)
		}
		if !meta.IsStatusConditionFalse(n.Status.Conditions, cometv1alpha1.IntentCovered) {
			return fmt.Errorf("conditions %+v, want %s false", n.Status.Conditions, cometv1alpha1.IntentCovered)
		}

		return nil
	})
}

// Acceptance, unpaired neighbor: a neighbor that no relationship pairs any
// more, and that waits for the node side to go, keeps following the node
// side's peer and deployment. Once the peer is gone the module deletes the
// neighbor, so it never reports a state for a peer that is not there.
func TestNodeSideUnpaired(t *testing.T) {
	h := start(t)
	meshFabric(h)
	meshTopology(h, galacticv1alpha1.FabricSessionSettings{}, "")
	h.waitNeighbors(member1, member2)
	peer := h.nodePeer("m1", tor, galacticv1alpha1.BGPPeerStateEstablished)
	deployment := h.deployment()
	h.waitGalactic(member1, cometv1alpha1.BGPNeighborGalacticStatus{Node: "node-m1", PeerState: "Established", FabricRevision: "rev-1"})

	// The relationship ends. The neighbor toward m1 waits for its peer, and
	// the one toward m2, which has no peer, goes.
	h.endMesh()
	h.waitingOnMember1()
	h.waitGalactic(member1, cometv1alpha1.BGPNeighborGalacticStatus{Node: "node-m1", PeerState: "Established", FabricRevision: "rev-1"})

	// The node side changes while nothing pairs the neighbor.
	h.setPeerState(peer, galacticv1alpha1.BGPPeerStateIdle)
	h.setApplied(deployment, "rev-2")
	h.waitGalactic(member1, cometv1alpha1.BGPNeighborGalacticStatus{Node: "node-m1", PeerState: "Idle", FabricRevision: "rev-2"})
	// The condition that says it waits, and the spec, are still there.
	h.waitingOnMember1()

	// The peer goes, and so does the neighbor.
	h.deletePeer(peer)
	eventually(t, func() error {
		got, err := h.neighbors()
		if err != nil {
			return err
		}
		if n := got[member1]; n != nil {
			return fmt.Errorf("neighbor toward %s still exists, reporting %+v", member1, n.Status.Galactic)
		}

		return nil
	})
}

// Acceptance, held topology: while Galactic holds the topology, the module
// leaves its neighbors as they are, and their node side still follows
// Galactic: a peer that goes leaves peerState empty.
func TestNodeSideHeld(t *testing.T) {
	h := start(t)
	meshFabric(h)
	meshTopology(h, galacticv1alpha1.FabricSessionSettings{}, "")
	h.waitNeighbors(member1, member2)
	peer := h.nodePeer("m1", tor, galacticv1alpha1.BGPPeerStateEstablished)
	deployment := h.deployment()
	h.waitGalactic(member1, cometv1alpha1.BGPNeighborGalacticStatus{Node: "node-m1", PeerState: "Established", FabricRevision: "rev-1"})

	// The relationship now names a peer profile that does not exist, which
	// Galactic holds the topology for.
	h.setRelationships(meshOf(galacticv1alpha1.FabricSessionSettings{
		PeerProfileRef: &galacticv1alpha1.LocalObjectRef{Name: "absent"},
	}), nil)
	h.waitEvent(ReasonPeerProfileNotFound, "FabricTopology", "topology", "absent")

	h.setPeerState(peer, galacticv1alpha1.BGPPeerStateActive)
	h.setApplied(deployment, "rev-2")
	h.waitGalactic(member1, cometv1alpha1.BGPNeighborGalacticStatus{Node: "node-m1", PeerState: "Active", FabricRevision: "rev-2"})

	h.deletePeer(peer)
	h.waitGalactic(member1, cometv1alpha1.BGPNeighborGalacticStatus{Node: "node-m1", FabricRevision: "rev-2"})
	// Nothing is removed while the topology is held.
	h.waitNeighbors(member1, member2)
}
