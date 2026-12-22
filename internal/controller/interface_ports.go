// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// interfacePortReconciler sets the FleetPort condition of each Ethernet
// Interface whose element records the network ports of its Fleet device. It
// writes only that condition in the interface's status.
type interfacePortReconciler struct {
	client client.Client
}

// portsChanged admits an update of an element only if it changes the ports.
var portsChanged = predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
	before, ok := e.ObjectOld.(*cometv1alpha1.NetworkElement)
	after, ok2 := e.ObjectNew.(*cometv1alpha1.NetworkElement)

	return !ok || !ok2 || !slices.Equal(before.Status.NetworkPorts, after.Status.NetworkPorts)
}}

// setup registers the reconciler. It needs the intent-by-element cache index
// that setupCoverage registers.
func (r *interfacePortReconciler) setup(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("interface-fleet-port").
		For(&cometv1alpha1.Interface{}).
		Watches(&cometv1alpha1.NetworkElement{}, handler.EnqueueRequestsFromMapFunc(r.elementInterfaces), builder.WithPredicates(portsChanged)).
		Complete(r)
}

// fleetPortCondition returns the FleetPort condition of an interface on an
// element that records ports, or nil when the interface has none.
func fleetPortCondition(iface *cometv1alpha1.Interface, element *cometv1alpha1.NetworkElement) *metav1.Condition {
	if iface.Spec.Type != cometv1alpha1.InterfaceTypeEthernet || len(element.Status.NetworkPorts) == 0 {
		return nil
	}
	cond := &metav1.Condition{Type: cometv1alpha1.InterfaceFleetPort, ObservedGeneration: iface.Generation}
	// The names are compared as they are: an interface name may be longer than
	// a Fleet component ID, and then matches none.
	if slices.Contains(element.Status.NetworkPorts, string(iface.Spec.Name)) {
		cond.Status = metav1.ConditionTrue
		cond.Reason = cometv1alpha1.ReasonFleetPortFound
		cond.Message = fmt.Sprintf("port %s is one of the network ports Fleet records for element %s", iface.Spec.Name, element.Name)

		return cond
	}
	cond.Status = metav1.ConditionFalse
	cond.Reason = cometv1alpha1.ReasonFleetPortNotFound
	cond.Message = fmt.Sprintf("port %s is not one of the %d network ports Fleet records for element %s",
		iface.Spec.Name, len(element.Status.NetworkPorts), element.Name)

	return cond
}

// Reconcile checks one interface and updates its status if that changed.
func (r *interfacePortReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	var iface cometv1alpha1.Interface
	if err := r.client.Get(ctx, req.NamespacedName, &iface); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	var element cometv1alpha1.NetworkElement
	key := client.ObjectKey{Namespace: iface.Namespace, Name: iface.Spec.NetworkElementRef.Name}
	var want *metav1.Condition
	switch err := r.client.Get(ctx, key, &element); {
	case apierrors.IsNotFound(err):
		// No element, no ports. The element's creation reconciles the interface.
	case err != nil:
		return reconcile.Result{}, fmt.Errorf("get network element %s: %w", key.Name, err)
	default:
		want = fleetPortCondition(&iface, &element)
	}

	before := iface.DeepCopy()
	if want == nil {
		meta.RemoveStatusCondition(&iface.Status.Conditions, cometv1alpha1.InterfaceFleetPort)
	} else {
		meta.SetStatusCondition(&iface.Status.Conditions, *want)
	}
	if equality.Semantic.DeepEqual(before.Status, iface.Status) {
		return reconcile.Result{}, nil
	}

	return reconcile.Result{}, patchStatus(ctx, r.client, before, &iface)
}

// elementInterfaces maps an element to its interfaces.
func (r *interfacePortReconciler) elementInterfaces(ctx context.Context, element client.Object) []reconcile.Request {
	var list cometv1alpha1.InterfaceList
	err := r.client.List(ctx, &list, client.InNamespace(element.GetNamespace()), client.MatchingFields{intentElementIndex: element.GetName()})
	if err != nil {
		log.FromContext(ctx).Error(err, "list interfaces of an element", "element", element.GetName())

		return nil
	}
	requests := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
	}

	return requests
}
