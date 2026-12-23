// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package galactic

import (
	"context"
	"errors"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	galacticv1alpha1 "go.datum.net/galactic/api/network/v1alpha1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// nodeData is what Galactic reports about the node side of sessions: the
// peers, and each router's fabric deployment. It is read once per pass, from
// every namespace, so that a neighbor keeps following its node side whether or
// not a topology still pairs it.
type nodeData struct {
	peers       []galacticv1alpha1.BGPPeer
	deployments map[types.NamespacedName]*galacticv1alpha1.FabricRouterDeployment
}

func (r *reconciler) readNodes(ctx context.Context) (*nodeData, error) {
	var peers galacticv1alpha1.BGPPeerList
	if err := r.client.List(ctx, &peers); err != nil {
		return nil, wrap("list peers", err)
	}
	var deployments galacticv1alpha1.FabricRouterDeploymentList
	if err := r.client.List(ctx, &deployments); err != nil {
		return nil, wrap("list router deployments", err)
	}
	out := &nodeData{peers: peers.Items, deployments: map[types.NamespacedName]*galacticv1alpha1.FabricRouterDeployment{}}
	for i := range deployments.Items {
		d := &deployments.Items[i]
		if d.DeletionTimestamp.IsZero() {
			out.deployments[types.NamespacedName{Namespace: d.Namespace, Name: d.Spec.RouterRef.Name}] = d
		}
	}

	return out, nil
}

// statusOf is what Galactic reports about the node side of the neighbor's
// session, found by the neighbor's recorded node side: the state of the
// BGPPeer that the member router holds toward the element's address, and the
// node and applied revision of the router's fabric deployment. It is nil when
// Galactic reports nothing. A router with no peer or no deployment leaves the
// matching fields empty.
func (d *nodeData) statusOf(n *cometv1alpha1.BGPNeighbor) *cometv1alpha1.BGPNeighborGalacticStatus {
	side, ok := nodeSideOf(n)
	if !ok {
		return nil
	}
	var out cometv1alpha1.BGPNeighborGalacticStatus
	namespace, router := side.namespace, side.router
	if peer := side.find(d.peers); peer != nil {
		out.PeerState = string(peer.Status.SessionState)
		if side.anyRouter && peer.Spec.RouterRef != nil {
			namespace, router = peer.Namespace, peer.Spec.RouterRef.Name
		}
	}
	if dep := d.deployments[types.NamespacedName{Namespace: namespace, Name: router}]; dep != nil && router != "" {
		out.Node = dep.Spec.Target.NodeName
		out.FabricRevision = dep.Status.AppliedRevision
	}
	if out == (cometv1alpha1.BGPNeighborGalacticStatus{}) {
		return nil
	}

	return &out
}

// reportUnpaired reports the node side of every neighbor the module owns that
// no session wrote in this pass: one whose relationship is gone and which waits
// for Galactic to remove the node side, and one of a topology that Galactic
// holds. Only status.galactic changes; the neighbor's other fields stay.
func (r *reconciler) reportUnpaired(ctx context.Context, paired map[string]bool, nodes *nodeData) error {
	var neighbors cometv1alpha1.BGPNeighborList
	if err := r.live.List(ctx, &neighbors, client.InNamespace(r.namespace),
		client.MatchingLabels{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByCometGalactic}); err != nil {
		return wrap("list neighbors", err)
	}
	var errs []error
	for i := range neighbors.Items {
		n := &neighbors.Items[i]
		if paired[n.Name] || !n.DeletionTimestamp.IsZero() {
			continue
		}
		galactic := nodes.statusOf(n)
		if equality.Semantic.DeepEqual(n.Status.Galactic, galactic) {
			continue
		}
		// An apply removes what the module applied before and leaves out now,
		// so the fields it owns besides status.galactic go in again as they are.
		var conditions []metav1.Condition
		if c := meta.FindStatusCondition(n.Status.Conditions, ConditionElementFound); c != nil {
			conditions = append(conditions, *c)
		}
		if err := r.applyStatus(ctx, n, conditions, n.Status.ObservedGeneration, galactic); err != nil {
			errs = append(errs, client.IgnoreNotFound(wrap("apply status of neighbor "+n.Name, err)))
		}
	}

	return errors.Join(errs...)
}
