// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"errors"
	"flag"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/source"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// installNamespace holds everything of one comet installation, element
// credentials included. The agent's access to Secrets is limited to it.
const installNamespace = "comet-system"

// Leader election needs the leases and events.
//
// +kubebuilder:rbac:groups=coordination.k8s.io,namespace=comet-system,resources=leases,verbs=get;create;update
// +kubebuilder:rbac:groups="";events.k8s.io,namespace=comet-system,resources=events,verbs=create;patch

// Options are comet-agent's own flags.
type Options struct {
	// Site is the site whose elements the agent reconciles.
	Site string
}

// AddFlags defines the flags on fs.
func (o *Options) AddFlags(fs *flag.FlagSet) {
	fs.StringVar(&o.Site, "site", "", "The site whose elements this agent holds sessions to. Required.")
}

// Check validates the flags.
func (o *Options) Check() error {
	if o.Site == "" {
		return errors.New("--site is required")
	}

	return nil
}

// Setup registers comet-agent's sessions and reconcilers with mgr.
func (o *Options) Setup(mgr ctrl.Manager) error {
	return setup(mgr, o.Site, installNamespace, newSessions(clock.RealClock{}))
}

func setup(mgr ctrl.Manager, site, namespace string, sessions *Sessions) error {
	if err := mgr.Add(sessions); err != nil {
		return fmt.Errorf("add sessions: %w", err)
	}

	// The manager's cache covers every namespace, and the agent may read
	// Secrets in one only. This one holds metadata, which is enough to notice
	// a change, so that the agent does not keep every Secret in memory.
	secrets, err := cache.New(mgr.GetConfig(), cache.Options{
		HTTPClient:        mgr.GetHTTPClient(),
		Scheme:            mgr.GetScheme(),
		Mapper:            mgr.GetRESTMapper(),
		DefaultNamespaces: map[string]cache.Config{namespace: {}},
	})
	if err != nil {
		return fmt.Errorf("create the Secret cache: %w", err)
	}
	if err := mgr.Add(secrets); err != nil {
		return fmt.Errorf("add the Secret cache: %w", err)
	}

	r := &networkElementReconciler{
		client:    mgr.GetClient(),
		secrets:   mgr.GetAPIReader(),
		sessions:  sessions,
		site:      site,
		namespace: namespace,
	}
	secret := &metav1.PartialObjectMetadata{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}}
	err = ctrl.NewControllerManagedBy(mgr).
		Named("networkelement-session").
		For(&cometv1alpha1.NetworkElement{}).
		WatchesRawSource(source.Kind(secrets, secret, handler.TypedEnqueueRequestsFromMapFunc(r.referringElements))).
		WatchesRawSource(sessions.Source()).
		Complete(r)
	if err != nil {
		return fmt.Errorf("network element reconciler: %w", err)
	}

	return nil
}
