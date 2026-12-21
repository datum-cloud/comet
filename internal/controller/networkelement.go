// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// +kubebuilder:rbac:groups=comet.datumapis.com,resources=networkelements;networkelementbindings,verbs=get;list;watch
// +kubebuilder:rbac:groups=comet.datumapis.com,resources=networkelements/status,verbs=get;patch

// Setup registers every comet-controller reconciler with mgr.
func Setup(mgr ctrl.Manager) error {
	if err := (&networkElementReconciler{client: mgr.GetClient()}).setup(mgr); err != nil {
		return fmt.Errorf("network element reconciler: %w", err)
	}

	return nil
}

// networkElementReconciler resolves each NetworkElement's effective reach from
// its spec and the bindings that select it. In the element's status it writes
// only resolved, observedGeneration and the Ready condition.
type networkElementReconciler struct {
	client client.Client
}

func (r *networkElementReconciler) setup(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("networkelement").
		For(&cometv1alpha1.NetworkElement{}).
		// On an update this maps the old and the new binding, so an element
		// the binding no longer selects is resolved again too.
		Watches(&cometv1alpha1.NetworkElementBinding{}, handler.EnqueueRequestsFromMapFunc(r.selectedElements)).
		Complete(r)
}

// Reconcile resolves one element and updates its status if that changed.
func (r *networkElementReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	var element cometv1alpha1.NetworkElement
	if err := r.client.Get(ctx, req.NamespacedName, &element); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	var bindings cometv1alpha1.NetworkElementBindingList
	if err := r.client.List(ctx, &bindings, client.InNamespace(element.Namespace)); err != nil {
		return reconcile.Result{}, fmt.Errorf("list bindings: %w", err)
	}

	var selecting []cometv1alpha1.NetworkElementBinding
	for i := range bindings.Items {
		ok, err := selects(&bindings.Items[i], element.Name, element.Labels)
		if err != nil {
			// The binding selects nothing until its selector is fixed, which
			// triggers a new reconcile. Failing here would stop every element
			// in the namespace from resolving.
			log.FromContext(ctx).Error(err, "ignoring a binding with an invalid selector")

			continue
		}
		if ok {
			selecting = append(selecting, bindings.Items[i])
		}
	}

	res := resolveReach(&element, selecting)
	before := element.DeepCopy()
	element.Status.Resolved = res.resolved
	element.Status.ObservedGeneration = element.Generation
	meta.SetStatusCondition(&element.Status.Conditions, res.readyCondition(element.Generation))
	if equality.Semantic.DeepEqual(before.Status, element.Status) {
		return reconcile.Result{}, nil
	}

	// A merge patch replaces the whole condition list, and the agent and the
	// Fleet sync write conditions of their own. The lock makes a patch from a
	// stale read fail, and be retried, instead of undoing theirs.
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	if err := r.client.Status().Patch(ctx, &element, patch); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(fmt.Errorf("patch status: %w", err))
	}

	return reconcile.Result{}, nil
}

// selectedElements maps a binding to the elements it selects.
func (r *networkElementReconciler) selectedElements(ctx context.Context, obj client.Object) []reconcile.Request {
	binding, ok := obj.(*cometv1alpha1.NetworkElementBinding)
	if !ok {
		return nil
	}
	var elements cometv1alpha1.NetworkElementList
	if err := r.client.List(ctx, &elements, client.InNamespace(binding.Namespace)); err != nil {
		log.FromContext(ctx).Error(err, "list elements for a binding", "binding", binding.Name)

		return nil
	}

	var requests []reconcile.Request
	for i := range elements.Items {
		element := &elements.Items[i]
		if ok, err := selects(binding, element.Name, element.Labels); err != nil {
			log.FromContext(ctx).Error(err, "binding selects no elements")

			return nil
		} else if ok {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(element)})
		}
	}

	return requests
}
