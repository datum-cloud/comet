// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"fmt"
	"slices"

	"github.com/openconfig/gnmi/proto/gnmi"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/pkg/declaration"
)

// +kubebuilder:rbac:groups=comet.datumapis.com,resources=platforms,verbs=get;list;watch
// +kubebuilder:rbac:groups=comet.datumapis.com,resources=platforms/status,verbs=get;patch

// platformReconciler checks each Platform against the declaration the agent
// publishes to its status. It writes only observedGeneration and the Ready
// condition.
type platformReconciler struct {
	client client.Client
}

func (r *platformReconciler) setup(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("platform").
		For(&cometv1alpha1.Platform{}).
		Complete(r)
}

// Reconcile checks one platform and updates its status if that changed.
func (r *platformReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	var platform cometv1alpha1.Platform
	if err := r.client.Get(ctx, req.NamespacedName, &platform); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	before := platform.DeepCopy()
	platform.Status.ObservedGeneration = platform.Generation
	meta.SetStatusCondition(&platform.Status.Conditions, platformReadiness(&platform))
	if equality.Semantic.DeepEqual(before.Status, platform.Status) {
		return reconcile.Result{}, nil
	}

	return reconcile.Result{}, patchStatus(ctx, r.client, before, &platform)
}

// platformReadiness is the Ready condition that platform's spec and published
// declaration give. Coverage checks call it too, rather than read the
// condition, which can describe an earlier declaration.
func platformReadiness(platform *cometv1alpha1.Platform) metav1.Condition {
	c := metav1.Condition{
		Type:               cometv1alpha1.PlatformReady,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: platform.Generation,
	}
	decl := platform.Status.Declaration
	if decl == nil {
		c.Reason = cometv1alpha1.ReasonDeclarationMissing
		c.Message = "the provider's declaration has not been published"

		return c
	}
	if decl.SemanticsVersion != platform.Spec.SemanticsVersion {
		c.Reason = cometv1alpha1.ReasonSemanticsVersionMismatch
		c.Message = fmt.Sprintf("the declaration has semantics version %q, and the platform pins %q", decl.SemanticsVersion, platform.Spec.SemanticsVersion)

		return c
	}
	if paths := notOwnable(platform.Spec.OwnedPaths, decl.OwnablePaths); len(paths) > 0 {
		c.Reason = cometv1alpha1.ReasonPathsNotOwnable
		c.Message = "ownedPaths not at or under a path the provider can own: " + joinCapped(paths)

		return c
	}
	c.Status = metav1.ConditionTrue
	c.Reason = cometv1alpha1.ReasonDeclarationMatches
	c.Message = "the provider's declaration matches the platform"

	return c
}

// notOwnable returns the owned paths that are at or under none of the
// ownable ones. A path that does not parse is not ownable, and makes no other
// path ownable.
func notOwnable(owned, ownable []string) []string {
	patterns := make([]*gnmi.Path, 0, len(ownable))
	for _, s := range ownable {
		if p, err := declaration.ParsePath(s); err == nil {
			patterns = append(patterns, p)
		}
	}

	var out []string
	for _, s := range owned {
		p, err := declaration.ParsePath(s)
		if err != nil || !slices.ContainsFunc(patterns, func(pattern *gnmi.Path) bool { return declaration.Under(p, pattern) }) {
			out = append(out, s)
		}
	}

	return out
}
