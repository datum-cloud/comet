// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"flag"
	"fmt"
	"net"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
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

	// ProviderCert, ProviderKey and ProviderCA are PEM files for mutual TLS
	// with platform providers.
	ProviderCert, ProviderKey, ProviderCA string

	// ProviderPort is the port of every provider's Service.
	ProviderPort int

	// HoldDown, FlapCount and FlapWindow are the Applier's settings for the
	// health of a committed epoch (see applyConfig).
	HoldDown   time.Duration
	FlapCount  int
	FlapWindow time.Duration

	// Version is the agent's build, which it reports in each deployment's
	// status.agentVersion. It is not a flag.
	Version string

	// providerDialer, when set, connects to providers in place of a TCP
	// dial. Tests set it, because no provider Service resolves there.
	providerDialer interface {
		DialContext(ctx context.Context, network, address string) (net.Conn, error)
	}
}

// AddFlags defines the flags on fs.
func (o *Options) AddFlags(fs *flag.FlagSet) {
	fs.StringVar(&o.Site, "site", "", "The site whose elements this agent holds sessions to. Required.")
	fs.StringVar(&o.ProviderCert, "provider-tls-cert", "", "The PEM file with the client certificate presented to platform providers. Required.")
	fs.StringVar(&o.ProviderKey, "provider-tls-key", "", "The PEM file with the key of --provider-tls-cert. Required.")
	fs.StringVar(&o.ProviderCA, "provider-ca", "", "The PEM file with the CA certificates that platform providers' certificates must chain to. Required.")
	fs.IntVar(&o.ProviderPort, "provider-port", 9443, "The port of the platform providers' Services.")
	fs.DurationVar(&o.HoldDown, "hold-down", defaultHoldDown,
		"How long the health of a committed epoch must fail without a break before Ready reports Unhealthy. 0 means the default.")
	fs.IntVar(&o.FlapCount, "flap-count", defaultFlapCount,
		"How many failures of a committed epoch's health within --flap-window make Ready report Unhealthy at once. At least 2.")
	fs.DurationVar(&o.FlapWindow, "flap-window", defaultFlapWindow,
		"The window --flap-count counts failures in, and how long health must then hold before Ready turns True again. 0 means the default.")
}

// Check validates the flags.
func (o *Options) Check() error {
	for _, required := range []struct{ name, value string }{
		{"site", o.Site},
		{"provider-tls-cert", o.ProviderCert},
		{"provider-tls-key", o.ProviderKey},
		{"provider-ca", o.ProviderCA},
	} {
		if required.value == "" {
			return fmt.Errorf("--%s is required", required.name)
		}
	}
	if o.ProviderPort < 1 || o.ProviderPort > 65535 {
		return fmt.Errorf("--provider-port %d is out of range", o.ProviderPort)
	}
	if o.HoldDown < 0 {
		return fmt.Errorf("--hold-down %s is negative", o.HoldDown)
	}
	if o.FlapCount < 2 {
		return fmt.Errorf("--flap-count %d is below 2", o.FlapCount)
	}
	if o.FlapWindow < 0 {
		return fmt.Errorf("--flap-window %s is negative", o.FlapWindow)
	}

	return nil
}

// Setup registers comet-agent's sessions and reconcilers with mgr.
func (o *Options) Setup(mgr ctrl.Manager) error {
	files := providerFiles{cert: o.ProviderCert, key: o.ProviderKey, ca: o.ProviderCA}
	// The files are read for each connection too. A wrong path should stop the
	// agent here rather than fail every provider later.
	if _, _, err := files.load(); err != nil {
		return err
	}
	c := clock.RealClock{}
	providers := newProviders(files, o.ProviderPort, c)
	if o.providerDialer != nil {
		providers.dial = func(ctx context.Context, address string) (net.Conn, error) {
			return o.providerDialer.DialContext(ctx, "tcp", address)
		}
	}

	return setup(mgr, o.Site, installNamespace, newSessions(c), providers, activationConfig{
		apply:    &applyConfig{clock: c, holdDown: o.HoldDown, flapCount: o.FlapCount, flapWindow: o.FlapWindow},
		version:  o.Version,
		registry: metrics.Registry,
	})
}

func setup(mgr ctrl.Manager, site, namespace string, sessions *Sessions, providers *providers, activation activationConfig) error {
	m := newAgentMetrics()
	registry := activation.registry
	if registry == nil {
		registry = prometheus.NewRegistry()
	}
	if err := mgr.Add(&metricsExporter{metrics: m, registry: registry}); err != nil {
		return fmt.Errorf("add the metrics: %w", err)
	}
	recorder := mgr.GetEventRecorder("comet-agent")
	reporter := &epochReporter{events: recorder, metrics: m}
	heartbeatClock := activation.heartbeatClock
	if heartbeatClock == nil {
		heartbeatClock = sessions.clock
	}
	beats := newHeartbeats(heartbeatClock, activation.version, m)
	if err := mgr.Add(beats); err != nil {
		return fmt.Errorf("add the heartbeats: %w", err)
	}

	sessions.metrics = m
	if err := mgr.Add(sessions); err != nil {
		return fmt.Errorf("add sessions: %w", err)
	}
	if err := mgr.Add(providers); err != nil {
		return fmt.Errorf("add providers: %w", err)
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

	checks := newCheckReconciler(*r, sessions.clock)
	err = ctrl.NewControllerManagedBy(mgr).
		Named("networkelement-checks").
		For(&cometv1alpha1.NetworkElement{}).
		Watches(&cometv1alpha1.Platform{}, handler.EnqueueRequestsFromMapFunc(r.platformElements)).
		// A Secret that changes and changes back can leave the session as it
		// is, so nothing else would end the wait for another one.
		WatchesRawSource(source.Kind(secrets, secret, handler.TypedEnqueueRequestsFromMapFunc(r.referringElements))).
		WatchesRawSource(sessions.Source()).
		WithOptions(checks.options()).
		Complete(checks)
	if err != nil {
		return fmt.Errorf("network element checks: %w", err)
	}

	platforms := &platformReconciler{client: mgr.GetClient(), providers: providers, namespace: namespace, clock: providers.clock}
	err = ctrl.NewControllerManagedBy(mgr).
		Named("platform-declaration").
		WatchesRawSource(source.Kind(mgr.GetCache(), &cometv1alpha1.Platform{},
			handler.TypedEnqueueRequestsFromMapFunc(platforms.platformProvider),
			predicate.TypedGenerationChangedPredicate[*cometv1alpha1.Platform]{})).
		WatchesRawSource(providers.source(func(_ context.Context, provider string) []reconcile.Request {
			return []reconcile.Request{providerRequest(provider)}
		})).
		Complete(platforms)
	if err != nil {
		return fmt.Errorf("platform reconciler: %w", err)
	}

	stager := newStagingReconciler(*r, mgr.GetAPIReader(), providers, sessions.clock)
	stager.heartbeats, stager.watches.metrics = beats, m
	err = setupStaging(mgr, stager, source.Kind(secrets, secret, handler.TypedEnqueueRequestsFromMapFunc(r.referringElements)))
	if err != nil {
		return err
	}

	if activation.apply != nil {
		a := newApplier(mgr.GetClient(), mgr.GetAPIReader(), sessions, providers, *activation.apply)
		a.events, a.reporter, a.metrics, a.heartbeats = recorder, reporter, m, beats
		if err := mgr.Add(a); err != nil {
			return fmt.Errorf("add the applier: %w", err)
		}
		activation.applier = a
		// Only an agent that applies can commit, so only it watches what it
		// committed.
		committed, err := newCommittedWatches(*activation.apply)
		if err != nil {
			return err
		}
		committed.metrics = m
		activation.committed = committed
		if err := mgr.Add(activation.committed); err != nil {
			return fmt.Errorf("add the committed watches: %w", err)
		}
	}

	activations := newActivationReconciler(*r, mgr.GetAPIReader(), providers, sessions.clock, activation)
	activations.reporter, activations.heartbeats = reporter, beats
	if _, ok := activation.applier.(recoverer); ok {
		// Only an agent that commits has a revision to find drift from. It
		// follows the subscriptions that staging keeps.
		activations.watches, activations.events = stager.watches, recorder
		stager.watches.drift = activations.enqueueDrift
	}

	return setupActivation(mgr, activations, source.Kind(secrets, secret, handler.TypedEnqueueRequestsFromMapFunc(r.referringElements)))
}

// setupActivation registers r. secrets queues the elements that use a Secret,
// as for staging.
func setupActivation(mgr ctrl.Manager, r *activationReconciler, secrets source.Source) error {
	// A deployment and its journal have the element's name. The deployment's
	// own status queues it only for a change of what the agent writes from
	// memory: Ready while it watches committed epochs, and Degraded and the
	// effective source while it applies.
	b := ctrl.NewControllerManagedBy(mgr)
	changed := predicate.Predicate(predicate.GenerationChangedPredicate{})
	if r.config.committed != nil {
		b = b.WatchesRawSource(r.config.committed.source())
		// Ready also follows a committed epoch's health, which can change and
		// change back before the cache holds the first write.
		changed = predicate.Or(changed, readyChanged())
	}
	if a, ok := r.config.applier.(*applier); ok {
		// A worker that stops lets recovery take its epoch over, and the
		// effective source move off Managed.
		b = b.WatchesRawSource(a.source())
		changed = predicate.Or(changed, degradedChanged())
	}
	if r.heartbeats != nil {
		// A deployment whose heartbeat is due.
		b = b.WatchesRawSource(r.heartbeats.source())
	}
	if r.watches != nil {
		// An element whose owned config changed is compared for drift.
		b = b.WatchesRawSource(r.driftSource())
	}
	err := b.
		Named("configdeployment-activation").
		For(&cometv1alpha1.ConfigDeployment{}, builder.WithPredicates(changed)).
		Watches(&cometv1alpha1.ActivationJournal{}, &handler.EnqueueRequestForObject{}).
		Watches(&cometv1alpha1.ReleaseAuthorization{}, handler.EnqueueRequestsFromMapFunc(r.authorizedDeployments)).
		Watches(&cometv1alpha1.NetworkElement{}, &handler.EnqueueRequestForObject{}, builder.WithPredicates(elementChanged())).
		Watches(&cometv1alpha1.Platform{}, handler.EnqueueRequestsFromMapFunc(r.elements.platformElements), builder.WithPredicates(declarationChanged())).
		WatchesRawSource(secrets).
		WatchesRawSource(r.elements.sessions.Source()).
		WatchesRawSource(r.providers.source(r.elements.providerElements)).
		WithOptions(r.options()).
		Complete(r)
	if err != nil {
		return fmt.Errorf("activation reconciler: %w", err)
	}

	return nil
}

// setupStaging registers r. secrets queues the elements that use a Secret,
// for the same reason as the checks need it.
func setupStaging(mgr ctrl.Manager, r *stagingReconciler, secrets source.Source) error {
	if err := mgr.Add(r.watches); err != nil {
		return fmt.Errorf("add the config subscriptions: %w", err)
	}
	// A deployment has its element's name. Its own status does not queue it.
	err := ctrl.NewControllerManagedBy(mgr).
		Named("configdeployment-staging").
		For(&cometv1alpha1.ConfigDeployment{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&cometv1alpha1.NetworkElement{}, &handler.EnqueueRequestForObject{}, builder.WithPredicates(elementChanged())).
		Watches(&cometv1alpha1.Platform{}, handler.EnqueueRequestsFromMapFunc(r.elements.platformElements), builder.WithPredicates(declarationChanged())).
		WatchesRawSource(secrets).
		WatchesRawSource(r.elements.sessions.Source()).
		WatchesRawSource(r.providers.source(r.elements.providerElements)).
		WatchesRawSource(r.source()).
		WithOptions(r.options()).
		Complete(r)
	if err != nil {
		return fmt.Errorf("staging reconciler: %w", err)
	}

	return nil
}
