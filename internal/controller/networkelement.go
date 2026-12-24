// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// +kubebuilder:rbac:groups=comet.datumapis.com,resources=networkelements;networkelementbindings,verbs=get;list;watch
// +kubebuilder:rbac:groups=comet.datumapis.com,resources=networkelements/status,verbs=get;patch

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
	res.keepFailureDomain(element.Status.Resolved)
	before := element.DeepCopy()
	element.Status.Resolved = res.resolved
	element.Status.ObservedGeneration = element.Generation
	meta.SetStatusCondition(&element.Status.Conditions, needsOutOfBand(res.readyCondition(element.Generation), element.Status.Conditions))
	if equality.Semantic.DeepEqual(before.Status, element.Status) {
		return reconcile.Result{}, nil
	}

	return reconcile.Result{}, patchStatus(ctx, r.client, before, &element)
}

// needsOutOfBand returns ready, or a false condition when ready is true but
// the agent has not found the element to be managed out of band. A condition
// the agent has not written for the current spec counts as not passed. The
// message tells an element that failed the check from one that was not
// checked, such as one without a session.
func needsOutOfBand(ready metav1.Condition, conditions []metav1.Condition) metav1.Condition {
	if ready.Status != metav1.ConditionTrue {
		return ready
	}
	check := meta.FindStatusCondition(conditions, cometv1alpha1.NetworkElementOutOfBandManagement)
	switch {
	case check == nil:
		ready.Message = "out-of-band management has not been checked: the agent has not reported on the element"
	case check.Status == metav1.ConditionTrue && check.ObservedGeneration >= ready.ObservedGeneration:
		return ready
	case check.Status == metav1.ConditionTrue:
		// The element can have moved to a site with no agent to check it.
		ready.Message = "out-of-band management has not been checked: the agent's result is for an earlier spec"
	case check.Status == metav1.ConditionFalse:
		ready.Message = "the element is not managed out of band: " + check.Message
	default:
		ready.Message = "out-of-band management has not been checked: " + check.Message
	}
	ready.Status = metav1.ConditionFalse
	ready.Reason = cometv1alpha1.ReasonInBandManagement

	return ready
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
