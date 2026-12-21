// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/pkg/declaration"
)

// +kubebuilder:rbac:groups=comet.datumapis.com,resources=interfaces;vlans;bgpinstances;bgpneighbors;bgppeergroups;policydefinitions;prefixsets;communitysets;bgpnetworks;staticroutes,verbs=get;list;watch
// +kubebuilder:rbac:groups=comet.datumapis.com,resources=interfaces/status;vlans/status;bgpinstances/status;bgpneighbors/status;bgppeergroups/status;policydefinitions/status;prefixsets/status;communitysets/status;bgpnetworks/status;staticroutes/status,verbs=get;patch

// Cache indexes that map a platform to its elements, and an element to its
// intent.
const (
	elementPlatformIndex = "status.resolved.platformRef.name"
	intentElementIndex   = "spec.networkElementRef.name"
)

// coverage is an intent object's Covered condition, and whether its element
// is ready, which admission also needs.
type coverage struct {
	condition    metav1.Condition
	elementReady bool
}

// checkCoverage checks the fields obj sets against the coverage its element's
// platform declares.
func checkCoverage(ctx context.Context, c client.Reader, kind string, obj cometv1alpha1.IntentObject) (coverage, error) {
	out := coverage{condition: metav1.Condition{
		Type:               cometv1alpha1.IntentCovered,
		Status:             metav1.ConditionUnknown,
		ObservedGeneration: obj.GetGeneration(),
	}}
	cond := &out.condition

	elementName := obj.GetNetworkElementRef().Name
	var element cometv1alpha1.NetworkElement
	switch err := c.Get(ctx, client.ObjectKey{Namespace: obj.GetNamespace(), Name: elementName}, &element); {
	case apierrors.IsNotFound(err):
		cond.Reason = cometv1alpha1.ReasonElementNotFound
		cond.Message = fmt.Sprintf("network element %s does not exist", elementName)

		return out, nil
	case err != nil:
		return out, fmt.Errorf("get network element %s: %w", elementName, err)
	}
	out.elementReady = meta.IsStatusConditionTrue(element.Status.Conditions, cometv1alpha1.NetworkElementReady)

	platformName := resolvedPlatform(&element)
	if platformName == "" {
		cond.Reason = cometv1alpha1.ReasonPlatformUnresolved
		cond.Message = fmt.Sprintf("network element %s has no resolved platform", elementName)

		return out, nil
	}
	var platform cometv1alpha1.Platform
	switch err := c.Get(ctx, client.ObjectKey{Namespace: obj.GetNamespace(), Name: platformName}, &platform); {
	case apierrors.IsNotFound(err):
		cond.Reason = cometv1alpha1.ReasonPlatformNotFound
		cond.Message = fmt.Sprintf("platform %s does not exist", platformName)

		return out, nil
	case err != nil:
		return out, fmt.Errorf("get platform %s: %w", platformName, err)
	}
	if ready := platformReadiness(&platform); ready.Status != metav1.ConditionTrue {
		cond.Reason = cometv1alpha1.ReasonPlatformNotReady
		cond.Message = fmt.Sprintf("platform %s is not ready: %s", platformName, ready.Reason)

		return out, nil
	}

	fields, err := uncoveredFields(&platform, kind, obj)
	if err != nil {
		return out, err
	}
	if len(fields) == 0 {
		cond.Status = metav1.ConditionTrue
		cond.Reason = cometv1alpha1.ReasonCovered
		cond.Message = fmt.Sprintf("every field is covered by %s", platformName)

		return out, nil
	}
	// Every field is named, with no cap: the kind's schema bounds the list, and
	// the author has to remove each one.
	cond.Status = metav1.ConditionFalse
	cond.Reason = cometv1alpha1.ReasonNotCovered
	cond.Message = strings.Join(fields, "; ")

	return out, nil
}

// uncoveredFields names each field obj sets that platform, which is ready,
// does not cover, as "<field>: not covered by <platform>".
func uncoveredFields(platform *cometv1alpha1.Platform, kind string, obj cometv1alpha1.IntentObject) ([]string, error) {
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", kind, err)
	}
	fields, err := declaration.Uncovered(platform.Status.Declaration.Coverage, kind, raw)
	if err != nil {
		return nil, err
	}
	for i, f := range fields {
		fields[i] = fmt.Sprintf("%s: not covered by %s", f, platform.Name)
	}

	return fields, nil
}

// resolvedPlatform is the name of the element's effective platform, or "".
func resolvedPlatform(element *cometv1alpha1.NetworkElement) string {
	if element.Status.Resolved == nil || element.Status.Resolved.PlatformRef == nil {
		return ""
	}

	return element.Status.Resolved.PlatformRef.Name
}

// setupCoverage registers the cache indexes and one coverage reconciler per
// intent kind.
func setupCoverage(mgr ctrl.Manager) error {
	indexer := mgr.GetFieldIndexer()
	err := indexer.IndexField(context.Background(), &cometv1alpha1.NetworkElement{}, elementPlatformIndex, func(obj client.Object) []string {
		if element, ok := obj.(*cometv1alpha1.NetworkElement); ok && resolvedPlatform(element) != "" {
			return []string{resolvedPlatform(element)}
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("index network elements by platform: %w", err)
	}
	for _, intent := range cometv1alpha1.IntentKinds() {
		gvk, err := apiutil.GVKForObject(intent, mgr.GetScheme())
		if err != nil {
			return fmt.Errorf("coverage reconciler: %w", err)
		}
		err = indexer.IndexField(context.Background(), intent, intentElementIndex, indexIntent)
		if err != nil {
			return fmt.Errorf("index %s by element: %w", gvk.Kind, err)
		}
		if err := (&coverageReconciler{client: mgr.GetClient(), scheme: mgr.GetScheme(), gvk: gvk}).setup(mgr, intent); err != nil {
			return fmt.Errorf("%s coverage reconciler: %w", gvk.Kind, err)
		}
	}

	return nil
}

// indexIntent indexes an intent object by its element.
func indexIntent(obj client.Object) []string {
	if intent, ok := obj.(cometv1alpha1.IntentObject); ok {
		return []string{intent.GetNetworkElementRef().Name}
	}

	return nil
}

// coverageReconciler sets the Covered condition of one intent kind's objects.
// In their status it writes only that and observedGeneration.
type coverageReconciler struct {
	client client.Client
	scheme *runtime.Scheme
	gvk    schema.GroupVersionKind
}

// declarationChanged admits an update of a platform only if it changes the
// declaration. A platform's spec cannot change.
var declarationChanged = predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
	before, ok := e.ObjectOld.(*cometv1alpha1.Platform)
	after, ok2 := e.ObjectNew.(*cometv1alpha1.Platform)

	return !ok || !ok2 || !equality.Semantic.DeepEqual(before.Status.Declaration, after.Status.Declaration)
}}

func (r *coverageReconciler) setup(mgr ctrl.Manager, intent client.Object) error {
	// The agent writes an element's status often. Only its platform changes
	// what covers its intent.
	platformChanged := predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok := e.ObjectOld.(*cometv1alpha1.NetworkElement)
		after, ok2 := e.ObjectNew.(*cometv1alpha1.NetworkElement)

		return !ok || !ok2 || resolvedPlatform(before) != resolvedPlatform(after)
	}}

	return ctrl.NewControllerManagedBy(mgr).
		Named("coverage-"+strings.ToLower(r.gvk.Kind)).
		For(intent).
		Watches(&cometv1alpha1.NetworkElement{}, handler.EnqueueRequestsFromMapFunc(r.elementIntent), builder.WithPredicates(platformChanged)).
		Watches(&cometv1alpha1.Platform{}, handler.EnqueueRequestsFromMapFunc(r.platformIntent), builder.WithPredicates(declarationChanged)).
		Complete(r)
}

// Reconcile checks one object and updates its status if that changed.
func (r *coverageReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	obj, err := newIntent(r.scheme, r.gvk)
	if err != nil {
		return reconcile.Result{}, err
	}
	if err := r.client.Get(ctx, req.NamespacedName, obj); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	result, err := checkCoverage(ctx, r.client, r.gvk.Kind, obj)
	if err != nil {
		return reconcile.Result{}, err
	}

	before, ok := obj.DeepCopyObject().(cometv1alpha1.IntentObject)
	if !ok {
		return reconcile.Result{}, fmt.Errorf("%s is not an intent kind", r.gvk.Kind)
	}
	status := obj.GetIntentStatus()
	status.ObservedGeneration = obj.GetGeneration()
	meta.SetStatusCondition(&status.Conditions, result.condition)
	if equality.Semantic.DeepEqual(before.GetIntentStatus(), status) {
		return reconcile.Result{}, nil
	}

	return reconcile.Result{}, patchStatus(ctx, r.client, before, obj)
}

// newIntent returns an empty object of an intent kind.
func newIntent(scheme *runtime.Scheme, gvk schema.GroupVersionKind) (cometv1alpha1.IntentObject, error) {
	obj, err := scheme.New(gvk)
	if err != nil {
		return nil, err
	}
	intent, ok := obj.(cometv1alpha1.IntentObject)
	if !ok {
		return nil, fmt.Errorf("%s is not an intent kind", gvk.Kind)
	}

	return intent, nil
}

// platformIntent maps a platform to the intent of every element it is the
// effective platform of.
func (r *coverageReconciler) platformIntent(ctx context.Context, platform client.Object) []reconcile.Request {
	var requests []reconcile.Request
	for _, element := range elementsOnPlatform(ctx, r.client, platform) {
		requests = append(requests, r.elementIntent(ctx, &element)...)
	}

	return requests
}

// elementsOnPlatform lists the elements platform is the effective platform of.
func elementsOnPlatform(ctx context.Context, c client.Reader, platform client.Object) []cometv1alpha1.NetworkElement {
	var elements cometv1alpha1.NetworkElementList
	if err := c.List(ctx, &elements, client.InNamespace(platform.GetNamespace()), client.MatchingFields{elementPlatformIndex: platform.GetName()}); err != nil {
		log.FromContext(ctx).Error(err, "list elements of a platform", "platform", platform.GetName())

		return nil
	}

	return elements.Items
}

// elementIntent maps an element to its intent of the reconciler's kind.
func (r *coverageReconciler) elementIntent(ctx context.Context, element client.Object) []reconcile.Request {
	objects, err := listIntent(ctx, r.client, r.scheme, r.gvk, client.ObjectKeyFromObject(element))
	if err != nil {
		log.FromContext(ctx).Error(err, "list intent of an element", "element", element.GetName())

		return nil
	}
	var requests []reconcile.Request
	for _, obj := range objects {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
	}

	return requests
}

// listIntent lists the element's intent of one kind.
func listIntent(ctx context.Context, c client.Reader, scheme *runtime.Scheme, gvk schema.GroupVersionKind, element client.ObjectKey) ([]cometv1alpha1.IntentObject, error) {
	obj, err := scheme.New(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err != nil {
		return nil, err
	}
	list, ok := obj.(client.ObjectList)
	if !ok {
		return nil, fmt.Errorf("%s has no list kind", gvk.Kind)
	}
	if err := c.List(ctx, list, client.InNamespace(element.Namespace), client.MatchingFields{intentElementIndex: element.Name}); err != nil {
		return nil, fmt.Errorf("list %s: %w", gvk.Kind, err)
	}
	var out []cometv1alpha1.IntentObject
	err = meta.EachListItem(list, func(item runtime.Object) error {
		intent, ok := item.(cometv1alpha1.IntentObject)
		if !ok {
			return fmt.Errorf("%s is not an intent kind", gvk.Kind)
		}
		out = append(out, intent)

		return nil
	})

	return out, err
}
