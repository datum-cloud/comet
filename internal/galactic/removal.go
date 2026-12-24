// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package galactic

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	galacticv1alpha1 "go.datum.net/galactic/api/network/v1alpha1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

const (
	// AnnotationNodeSide records, on a neighbor the module wrote, the session's
	// node side as Galactic identifies it: the namespace and name of the member
	// router, and the element's address, which is the remote address of the
	// peer Galactic writes there. The pairing that produced the neighbor may be
	// gone when the module needs this, so it cannot be read back from the
	// endpoint records.
	AnnotationNodeSide = "comet.datumapis.com/galactic-node-side"

	// ConditionAwaitingNodeSide is true while the module keeps a neighbor whose
	// pairing has ended, because Galactic still configures the node side.
	ConditionAwaitingNodeSide = "AwaitingNodeSide"

	// ReasonNodeSidePeerExists is the reason of a true AwaitingNodeSide.
	ReasonNodeSidePeerExists = "NodeSidePeerExists"

	// ReasonNodeSideUnknown is the reason of a true AwaitingNodeSide on a
	// neighbor that records no node side, so that the module cannot tell
	// whether Galactic still configures its session.
	ReasonNodeSideUnknown = "NodeSideUnknown"
)

// nodeSideValue is the value of AnnotationNodeSide.
func nodeSideValue(namespace, router string, element netip.Addr) string {
	return namespace + "/" + router + "/" + element.String()
}

// nodeSide is where Galactic configures a session's node side.
type nodeSide struct {
	namespace, router string
	address           netip.Addr

	// anyRouter is true for a neighbor with no annotation, whose router is
	// unknown, so that a peer toward its address on any router counts.
	anyRouter bool
}

// nodeSideOf reads the node side of a neighbor the module wrote. It reports
// false when the neighbor names none.
func nodeSideOf(n *cometv1alpha1.BGPNeighbor) (nodeSide, bool) {
	if v, ok := n.Annotations[AnnotationNodeSide]; ok {
		parts := strings.SplitN(v, "/", 3)
		if len(parts) == 3 {
			if a, err := netip.ParseAddr(parts[2]); err == nil {
				return nodeSide{namespace: parts[0], router: parts[1], address: a}, true
			}
		}
	}
	// A neighbor written before the annotation existed: the session's source
	// is the element's address, when the relationship set one.
	if t := n.Spec.Transport; t != nil && t.LocalAddress != nil {
		if a, err := netip.ParseAddr(*t.LocalAddress); err == nil {
			return nodeSide{address: a, anyRouter: true}, true
		}
	}

	return nodeSide{}, false
}

// find returns a peer that configures the session: on the member router, by
// reference, toward the element's address. Galactic identifies a session that
// way, and the labels it generates peers with are not part of that: it hands a
// peer to manual control by removing them.
func (s nodeSide) find(peers []galacticv1alpha1.BGPPeer) *galacticv1alpha1.BGPPeer {
	for i := range peers {
		p := &peers[i]
		if !s.anyRouter && (p.Namespace != s.namespace || p.Spec.RouterRef == nil || p.Spec.RouterRef.Name != s.router) {
			continue
		}
		if a, err := netip.ParseAddr(p.Spec.Address); err == nil && a == s.address {
			return p
		}
	}

	return nil
}

// remove deletes what no session wants any more, in the order the design
// gives: a neighbor only once Galactic has removed the node side, and a peer
// group once no neighbor names it. It touches only objects with the module's
// label.
//
// incomplete holds the namespaces whose plan could not generate everything its
// topologies want. A neighbor whose node side is in one of them is kept, as is
// a neighbor that names no namespace, since it may belong to any.
func (r *reconciler) remove(ctx context.Context, wantNeighbors, wantGroups, incomplete map[string]bool) error {
	var neighbors cometv1alpha1.BGPNeighborList
	if err := r.live.List(ctx, &neighbors, client.InNamespace(r.namespace),
		client.MatchingLabels{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByCometGalactic}); err != nil {
		return wrap("list neighbors", err)
	}
	var stale []*cometv1alpha1.BGPNeighbor
	for i := range neighbors.Items {
		n := &neighbors.Items[i]
		if wantNeighbors[n.Name] || !n.DeletionTimestamp.IsZero() || keptForIncomplete(n, incomplete) {
			continue
		}
		stale = append(stale, n)
	}
	var errs []error
	if len(stale) > 0 {
		var peers galacticv1alpha1.BGPPeerList
		if err := r.client.List(ctx, &peers); err != nil {
			return wrap("list peers", err)
		}
		for _, n := range stale {
			errs = append(errs, r.removeNeighbor(ctx, n, peers.Items))
		}
	}

	return errors.Join(append(errs, r.removeGroups(ctx, wantGroups))...)
}

// keptForIncomplete reports whether a stale neighbor may belong to a namespace
// whose plan is incomplete. Peer groups need no such check: removeGroups keeps
// every group a remaining neighbor names.
func keptForIncomplete(n *cometv1alpha1.BGPNeighbor, incomplete map[string]bool) bool {
	if len(incomplete) == 0 {
		return false
	}
	if side, ok := nodeSideOf(n); ok && !side.anyRouter {
		return incomplete[side.namespace]
	}

	return true
}

func (r *reconciler) removeNeighbor(ctx context.Context, n *cometv1alpha1.BGPNeighbor, peers []galacticv1alpha1.BGPPeer) error {
	side, ok := nodeSideOf(n)
	if !ok {
		// A neighbor from before the annotation, whose session sets no source
		// address: nothing says which router and address Galactic configures
		// for it, so deleting it could drop a session that is still up.
		return r.setWaiting(ctx, n, metav1.Condition{
			Type: ConditionAwaitingNodeSide, Status: metav1.ConditionTrue, Reason: ReasonNodeSideUnknown,
			Message: "No relationship pairs this neighbor any more, and it records no node side, so comet-galactic cannot tell whether Galactic still configures the session. " +
				"It keeps the neighbor unchanged; restoring the relationship records the node side and clears this, and once you have checked that Galactic has no BGPPeer for the session, delete the neighbor",
			ObservedGeneration: n.Generation,
		})
	}
	if peer := side.find(peers); peer != nil {
		return r.setWaiting(ctx, n, metav1.Condition{
			Type: ConditionAwaitingNodeSide, Status: metav1.ConditionTrue, Reason: ReasonNodeSidePeerExists,
			Message: fmt.Sprintf("No relationship pairs this neighbor any more, but BGPPeer %q in namespace %q still configures the node side of the session toward %s. "+
				"comet-galactic keeps the neighbor unchanged and deletes it once Galactic removes the peer; restoring the relationship clears this",
				peer.Name, peer.Namespace, side.address),
			ObservedGeneration: n.Generation,
		})
	}
	uid := n.UID

	return client.IgnoreNotFound(wrap("delete neighbor "+n.Name, r.client.Delete(ctx, n, client.Preconditions{UID: &uid})))
}

// setWaiting sets the neighbor's AwaitingNodeSide condition.
func (r *reconciler) setWaiting(ctx context.Context, n *cometv1alpha1.BGPNeighbor, c metav1.Condition) error {
	before := n.DeepCopy()
	meta.SetStatusCondition(&n.Status.Conditions, c)
	if equality.Semantic.DeepEqual(before.Status, n.Status) {
		return nil
	}
	// The controller writes conditions in the same list, and a merge patch
	// replaces it, so a patch from a stale read must fail.
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})

	return client.IgnoreNotFound(wrap("patch status of neighbor "+n.Name, r.client.Status().Patch(ctx, n, patch)))
}

// removeGroups deletes the peer groups the module wrote that no session wants
// and no neighbor, of any writer, names.
func (r *reconciler) removeGroups(ctx context.Context, wantGroups map[string]bool) error {
	var groups cometv1alpha1.BGPPeerGroupList
	if err := r.live.List(ctx, &groups, client.InNamespace(r.namespace),
		client.MatchingLabels{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByCometGalactic}); err != nil {
		return wrap("list peer groups", err)
	}
	var unwanted []*cometv1alpha1.BGPPeerGroup
	for i := range groups.Items {
		if g := &groups.Items[i]; !wantGroups[g.Name] && g.DeletionTimestamp.IsZero() {
			unwanted = append(unwanted, g)
		}
	}
	if len(unwanted) == 0 {
		return nil
	}
	// Read past the cache, so that a neighbor deleted a moment ago is gone.
	var neighbors cometv1alpha1.BGPNeighborList
	if err := r.live.List(ctx, &neighbors, client.InNamespace(r.namespace)); err != nil {
		return wrap("list neighbors", err)
	}
	named := map[string]bool{}
	for i := range neighbors.Items {
		if ref := neighbors.Items[i].Spec.PeerGroupRef; ref != nil {
			named[ref.Name] = true
		}
	}
	var errs []error
	for _, g := range unwanted {
		if named[g.Name] {
			continue
		}
		uid := g.UID
		errs = append(errs, client.IgnoreNotFound(wrap("delete peer group "+g.Name, r.client.Delete(ctx, g, client.Preconditions{UID: &uid}))))
	}

	return errors.Join(errs...)
}
