// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"fmt"

	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// Leader election needs the leases and events.
//
// +kubebuilder:rbac:groups=coordination.k8s.io,namespace=comet-system,resources=leases,verbs=get;create;update
// +kubebuilder:rbac:groups="";events.k8s.io,namespace=comet-system,resources=events,verbs=create;patch

// Setup registers every comet-controller reconciler and webhook with mgr, which
// must use leader election. It fails if cfg does not name the installation's
// writers.
func Setup(mgr ctrl.Manager, cfg *Config) error {
	if err := cfg.validate(); err != nil {
		return fmt.Errorf("configuration: %w", err)
	}
	if err := (&networkElementReconciler{client: mgr.GetClient()}).setup(mgr); err != nil {
		return fmt.Errorf("network element reconciler: %w", err)
	}
	if err := (&platformReconciler{client: mgr.GetClient()}).setup(mgr); err != nil {
		return fmt.Errorf("platform reconciler: %w", err)
	}
	if err := setupCoverage(mgr); err != nil {
		return err
	}
	// After setupCoverage, whose cache indexes it uses.
	if err := (&interfacePortReconciler{client: mgr.GetClient()}).setup(mgr); err != nil {
		return fmt.Errorf("interface port reconciler: %w", err)
	}
	revisions := &revisionReconciler{client: mgr.GetClient(), live: mgr.GetAPIReader(), scheme: mgr.GetScheme()}
	if err := revisions.setup(mgr); err != nil {
		return fmt.Errorf("revision reconciler: %w", err)
	}
	enrollments := &enrollmentReconciler{client: mgr.GetClient(), live: mgr.GetAPIReader(), events: mgr.GetEventRecorder("comet-controller")}
	if err := enrollments.setup(mgr); err != nil {
		return fmt.Errorf("enrollment reconciler: %w", err)
	}
	releases := &releaseReconciler{
		client: mgr.GetClient(), live: mgr.GetAPIReader(), clock: clock.RealClock{},
		events: mgr.GetEventRecorder("comet-controller"), stuckAfter: cfg.StuckTargetAfter,
	}
	if cfg.clock != nil {
		releases.clock = cfg.clock
	}
	if err := releases.setup(mgr); err != nil {
		return fmt.Errorf("release reconciler: %w", err)
	}
	collector := &controllerCollector{reader: mgr.GetClient(), namespace: cfg.InstallationNamespace}
	if err := mgr.Add(&metricsExporter{collector: collector, registry: metrics.Registry}); err != nil {
		return fmt.Errorf("controller metrics: %w", err)
	}
	if err := setupWebhooks(mgr, cfg); err != nil {
		return err
	}

	return nil
}

// SetupWebhooks registers only comet-controller's admission webhooks with mgr,
// for tests of another component that must run against real admission. It
// fails if cfg does not name the installation's writers.
func SetupWebhooks(mgr ctrl.Manager, cfg *Config) error {
	if err := cfg.validate(); err != nil {
		return fmt.Errorf("configuration: %w", err)
	}

	return setupWebhooks(mgr, cfg)
}

// patchStatus writes the status after holds, where before is the object as it
// was read.
//
// A merge patch replaces the whole condition list, and other components write
// conditions of their own. The lock makes a patch from a stale read fail, and
// be retried, instead of undoing theirs.
func patchStatus(ctx context.Context, c client.Client, before, after client.Object) error {
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	if err := c.Status().Patch(ctx, after, patch); err != nil {
		return client.IgnoreNotFound(fmt.Errorf("patch status: %w", err))
	}

	return nil
}
