// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package galactic

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	galacticv1alpha1 "go.datum.net/galactic/api/network/v1alpha1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// testSession is the session of a topology in a namespace, toward address,
// through the peer profile of the given name and ASN.
func testSession(namespace, address, profile string, asn int64) *session {
	p := &galacticv1alpha1.BGPPeerProfile{
		ObjectMeta: metav1.ObjectMeta{Name: profile, Namespace: namespace},
		Spec:       galacticv1alpha1.BGPPeerProfileSpec{PeerASN: ptr.To(asn)},
	}
	group := peerGroup("tor-1", namespace, p)
	neighbor := &cometv1alpha1.BGPNeighbor{}
	neighbor.Name = objectName("tor-1", address)
	neighbor.Spec.Address = address
	neighbor.Spec.PeerGroupRef = &cometv1alpha1.LocalObjectRef{Name: group.Name}

	return &session{
		topology: &galacticv1alpha1.FabricTopology{ObjectMeta: metav1.ObjectMeta{Name: "fabric", Namespace: namespace}},
		neighbor: neighbor,
		group:    group,
	}
}

// Same-named peer profiles of two namespaces get two peer groups.
func TestPeerGroupNamesDifferByNamespace(t *testing.T) {
	a := testSession("ns-a", "192.0.2.1", "fabric", 65001)
	b := testSession("ns-b", "192.0.2.2", "fabric", 65002)
	if a.group.Name == b.group.Name {
		t.Fatalf("both namespaces generate peer group %s", a.group.Name)
	}

	groups, neighbors, events := dedupe([]*session{a, b})
	if len(groups) != 2 || len(neighbors) != 2 || len(events) != 0 {
		t.Errorf("got %d groups, %d neighbors, %d events, want 2, 2, 0", len(groups), len(neighbors), len(events))
	}
}

// A session that generates an existing name with other content is dropped
// and reported to its topology; identical content is not reported.
func TestDedupeReportsLostObjects(t *testing.T) {
	first := testSession("ns-a", "192.0.2.1", "fabric", 65001)
	same := testSession("ns-a", "192.0.2.1", "fabric", 65001)
	same.topology = &galacticv1alpha1.FabricTopology{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "ns-a"}}
	other := testSession("ns-b", "192.0.2.1", "fabric", 65002)

	groups, neighbors, events := dedupe([]*session{first, same, other})
	if len(groups) != 2 || len(neighbors) != 1 || neighbors[0] != first {
		t.Fatalf("got %d groups and %d neighbors, want 2 groups and the first neighbor", len(groups), len(neighbors))
	}
	if len(events) != 1 || events[0].topology != other.topology || events[0].reason != ReasonDuplicateObject {
		t.Errorf("got events %+v, want one %s for the topology that lost", events, ReasonDuplicateObject)
	}
}
