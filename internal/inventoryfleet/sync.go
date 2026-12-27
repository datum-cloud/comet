// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package inventoryfleet

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/retry"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// Reasons of the InventorySynced condition, and of a MappingFailure that is
// about writing, not mapping.
const (
	// ReasonSynced means the element's Fleet device is present and mirrored.
	ReasonSynced = "Synced"

	// ReasonDeviceNotFound means Fleet has no device with the element's UID.
	ReasonDeviceNotFound = "DeviceNotFound"

	// ReasonDeviceReplaced means Fleet has a device of the element's name with
	// another UID: the device was deleted and created again. The sync does not
	// adopt the element for the new device.
	ReasonDeviceReplaced = "DeviceReplaced"

	// ReasonNotNetworkDevice means the device's effective function is no
	// longer network.
	ReasonNotNetworkDevice = "NotNetworkDevice"

	// ReasonNotInSite means the device's facility is no longer in the
	// element's site, or in any configured site.
	ReasonNotInSite = "NotInSite"

	// ReasonElementConflict is a MappingFailure reason. A different object
	// has the name of a device's element: one the sync does not own, or one
	// that mirrors a different device. The sync leaves it alone.
	ReasonElementConflict = "ElementConflict"

	// ReasonUndecodable is a MappingFailure reason. A Fleet record does not
	// have the shape the sync reads.
	ReasonUndecodable = "Undecodable"
)

// statusRefreshAfter is how stale an element's inventorySyncedTime may get
// before a pass writes it again with nothing else to change, so that a change
// to a record that many devices share does not write every element. Passes
// run on events, so a quiet system keeps the time of its last pass.
const statusRefreshAfter = time.Minute

// defaultSiteCacheWait is how long a pass waits for one site's cache before it
// gives up on that site for the pass and goes on to the next.
const defaultSiteCacheWait = 10 * time.Second

const probeTimeout = 5 * time.Second

// informerRetryInterval is how often a site's element watch tries again to
// start while the site's API server does not answer.
const informerRetryInterval = 5 * time.Second

// fleetGroupVersion is the Fleet API the sync reads.
var fleetGroupVersion = schema.GroupVersion{Group: "fleet.datumapis.com", Version: "v1alpha1"}

// The Fleet kinds the sync watches.
const (
	kindDevice      = "Device"
	kindDeviceType  = "DeviceType"
	kindDeviceClaim = "DeviceClaim"
	kindRack        = "Rack"
	kindFacility    = "Facility"
	kindSite        = "Site"
)

var watchedKinds = []string{kindDevice, kindDeviceType, kindDeviceClaim, kindRack, kindFacility, kindSite}

// controllerName names the sync's controller.
const controllerName = "inventory-fleet"

// Target is one site cluster and the credential for it.
type Target struct {
	ClusterEntry

	// Config is the REST configuration with the sync's credential for the
	// cluster.
	Config *rest.Config
}

// Runtime is what the sync runs on.
type Runtime struct {
	// Fleet is the REST configuration for Fleet's API server.
	Fleet *rest.Config

	// FleetNamespace is the Fleet namespace that holds the inventory.
	FleetNamespace string

	// InstallationNamespace is the namespace of comet's objects in each site
	// cluster.
	InstallationNamespace string

	// Targets are the site clusters.
	Targets []Target

	// Platforms maps a DeviceType name to a Platform name.
	Platforms map[string]string

	// ProbeInterval is how often the sync checks that Fleet answers.
	ProbeInterval time.Duration

	// SiteCacheWait is how long a pass waits for a site's cache to sync
	// before it skips the site for that pass. Zero is 10 seconds.
	SiteCacheWait time.Duration

	// Metrics are the sync's metrics. Setup registers them with the
	// controller-runtime registry while the sync is the leader.
	Metrics *Metrics

	// Registerer is where the metrics are registered. Nil registers nothing.
	Registerer prometheus.Registerer

	// Clock is the source of the times the sync writes. Nil is the real one.
	Clock clock.PassiveClock

	// SkipNameValidation lets more than one sync run in a process, which only
	// tests do.
	SkipNameValidation bool
}

// Setup loads the credentials the settings name and registers the sync with
// mgr.
func Setup(mgr ctrl.Manager, settings *Settings) error {
	rt := Runtime{
		FleetNamespace:        settings.FleetNamespace,
		InstallationNamespace: settings.InstallationNamespace,
		Platforms:             settings.Platforms,
		ProbeInterval:         settings.ProbeInterval,
		Registerer:            metrics.Registry,
	}
	var err error
	if rt.Fleet, err = loadKubeconfig(settings.FleetKubeconfig); err != nil {
		return fmt.Errorf("kubeconfig for Fleet: %w", err)
	}
	for _, entry := range settings.Clusters {
		cfg, err := loadKubeconfig(entry.Kubeconfig)
		if err != nil {
			return fmt.Errorf("kubeconfig of site %s: %w", entry.Site, err)
		}
		rt.Targets = append(rt.Targets, Target{ClusterEntry: entry, Config: cfg})
	}

	return Register(mgr, rt)
}

func loadKubeconfig(path string) (*rest.Config, error) {
	cfg, err := clientcmd.BuildConfigFromFlags("", path)
	if err != nil {
		return nil, err
	}
	cfg.UserAgent = "comet-inventory-fleet"
	// A pass reads and may write every element of a site.
	cfg.QPS, cfg.Burst = 50, 100

	return cfg, nil
}

// site is a site cluster as the sync sees it.
type site struct {
	entry ClusterEntry
	// cluster reads elements from its cache and writes them to the API server
	// with the sync's credential for the cluster.
	cluster cluster.Cluster
	probe   func(context.Context) error
	down    bool
}

func siteProbe(cfg *rest.Config, c cluster.Cluster, namespace string) (func(context.Context) error, error) {
	live, err := dynamic.NewForConfigAndClient(cfg, c.GetHTTPClient())
	if err != nil {
		return nil, err
	}
	elements := live.Resource(cometv1alpha1.GroupVersion.WithResource("networkelements")).Namespace(namespace)

	return func(ctx context.Context) error {
		_, err := elements.List(ctx, metav1.ListOptions{Limit: 1})

		return err
	}, nil
}

// Register adds the sync's clusters, controller and probe to mgr. It watches
// Fleet and each site cluster's elements, and reconciles every time any of
// them changes.
func Register(mgr ctrl.Manager, rt Runtime) error {
	if rt.Clock == nil {
		rt.Clock = clock.RealClock{}
	}
	if rt.Metrics == nil {
		rt.Metrics = NewMetrics(rt.Clock)
	}
	if rt.SiteCacheWait == 0 {
		rt.SiteCacheWait = defaultSiteCacheWait
	}
	scheme := mgr.GetScheme()

	fleet, err := cluster.New(rt.Fleet, func(o *cluster.Options) {
		o.Scheme = scheme
		o.Cache.DefaultNamespaces = map[string]cache.Config{rt.FleetNamespace: {}}
	})
	if err != nil {
		return fmt.Errorf("connect to Fleet: %w", err)
	}
	if err := mgr.Add(fleet); err != nil {
		return err
	}

	r := &reconciler{
		fleet: fleet, fleetNamespace: rt.FleetNamespace, namespace: rt.InstallationNamespace,
		config: Config{Platforms: rt.Platforms}, metrics: rt.Metrics, clock: rt.Clock,
		cacheWait: rt.SiteCacheWait,
	}
	for _, target := range rt.Targets {
		c, err := cluster.New(target.Config, func(o *cluster.Options) {
			o.Scheme = scheme
			o.Cache.DefaultNamespaces = map[string]cache.Config{rt.InstallationNamespace: {}}
		})
		if err != nil {
			return fmt.Errorf("connect to the cluster of site %s: %w", target.Site, err)
		}
		if err := mgr.Add(c); err != nil {
			return err
		}
		probe, err := siteProbe(target.Config, c, rt.InstallationNamespace)
		if err != nil {
			return fmt.Errorf("probe the cluster of site %s: %w", target.Site, err)
		}
		r.sites = append(r.sites, &site{entry: target.ClusterEntry, cluster: c, probe: probe})
		r.config.Sites = append(r.config.Sites, SiteMapping{Name: target.Site, FleetSite: target.FleetSite})
	}

	opts := controller.Options{
		Reconciler: r, MaxConcurrentReconciles: 1,
		SkipNameValidation: ptr.To(rt.SkipNameValidation),
	}
	c, err := controller.New(controllerName, mgr, opts)
	if err != nil {
		return err
	}
	// Every change reconciles the whole inventory. The queue merges the
	// changes that arrive while a pass runs, so one pass sees them all.
	enqueue := func(context.Context, client.Object) []reconcile.Request { return []reconcile.Request{passRequest} }
	for _, kind := range watchedKinds {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(fleetGroupVersion.WithKind(kind))
		if err := c.Watch(source.Kind(fleet.GetCache(), client.Object(u), handler.EnqueueRequestsFromMapFunc(enqueue))); err != nil {
			return fmt.Errorf("watch Fleet %s: %w", kind, err)
		}
	}
	// A site cluster's elements are watched too, so that an edit or a delete
	// there is put right. The sync's own status writes change neither the
	// generation nor the labels, so they do not wake it. The watch does not
	// wait for the site's cache: a site that does not answer must not stop the
	// controller, and with it the sync of every other site, from starting.
	for _, s := range r.sites {
		if err := c.Watch(watchElements(s.entry.Site, s.cluster.GetCache(), log.Log.WithName(controllerName))); err != nil {
			return fmt.Errorf("watch the elements of site %s: %w", s.entry.Site, err)
		}
	}

	wake := make(chan event.GenericEvent, 1)
	if err := c.Watch(source.Channel(wake, handler.EnqueueRequestsFromMapFunc(enqueue))); err != nil {
		return err
	}
	probe := &prober{
		check:    r.probeFleet,
		interval: rt.ProbeInterval,
		log:      log.Log.WithName(controllerName),
		onUp: func() {
			select {
			case wake <- event.GenericEvent{Object: &unstructured.Unstructured{}}:
			default:
			}
		},
		onResult: r.probed,
	}
	r.reachable = &probe.up
	if err := mgr.Add(probe); err != nil {
		return err
	}
	if rt.Registerer != nil {
		return mgr.Add(&metricsExporter{metrics: rt.Metrics, registry: rt.Registerer})
	}

	return nil
}

// watchElements returns a source that wakes the sync when an element of the
// site changes in a way the sync must put right. Unlike a Kind source it
// starts at once and does not wait for the site's cache to sync, so a site
// whose API server does not answer cannot keep the controller from starting.
// It keeps trying to start the site's informer until the API server answers.
func watchElements(siteName string, ca cache.Cache, logger logr.Logger) source.Source {
	return source.Func(func(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		wake := func() { q.Add(passRequest) }
		handler := toolscache.ResourceEventHandlerFuncs{
			AddFunc:    func(any) { wake() },
			DeleteFunc: func(any) { wake() },
			UpdateFunc: func(oldObj, newObj any) {
				oldE, okOld := oldObj.(*cometv1alpha1.NetworkElement)
				newE, okNew := newObj.(*cometv1alpha1.NetworkElement)
				if !okOld || !okNew || oldE.Generation != newE.Generation || !maps.Equal(oldE.Labels, newE.Labels) {
					wake()
				}
			},
		}
		go func() {
			var informer cache.Informer
			err := wait.PollUntilContextCancel(ctx, informerRetryInterval, true, func(ctx context.Context) (bool, error) {
				var err error
				informer, err = ca.GetInformer(ctx, &cometv1alpha1.NetworkElement{}, cache.BlockUntilSynced(false))
				if err != nil {
					logger.Info("cannot start the watch of a site's elements yet; trying again", "site", siteName, "error", err.Error())

					return false, nil
				}

				return true, nil
			})
			if err != nil {
				return
			}
			if _, err := informer.AddEventHandler(handler); err != nil {
				logger.Error(err, "cannot add the handler to the watch of a site's elements", "site", siteName)
			}
		}()

		return nil
	})
}

// passRequest is the one request the sync handles: a pass over the whole
// inventory.
var passRequest = reconcile.Request{NamespacedName: types.NamespacedName{Name: "inventory"}}

// reconciler is one pass over Fleet's inventory and every site cluster.
type reconciler struct {
	fleet          cluster.Cluster
	fleetNamespace string
	namespace      string
	config         Config
	sites          []*site
	metrics        *Metrics
	clock          clock.PassiveClock

	// cacheWait is how long syncSite waits for a site's cache.
	cacheWait time.Duration

	// reachable is whether Fleet answered the last probe.
	reachable *atomic.Bool

	// passOK is whether the last pass that ran wrote everything it needed to.
	passOK atomic.Bool

	sitesUp atomic.Bool

	// failing are the failures the last pass counted, by device and reason, so
	// that a failure that persists is counted once, not once per pass. Only
	// the controller's one worker uses it.
	failing map[string]bool
}

// failure counts a failure the first pass that sees it, and records it as
// current for the next pass.
func (r *reconciler) failure(current map[string]bool, device, reason string) {
	key := device + "/" + reason
	if !r.failing[key] {
		r.metrics.Failed(reason)
	}
	current[key] = true
}

var _ reconcile.Reconciler = &reconciler{}

// Reconcile makes each site cluster's elements match Fleet. It writes nothing
// while Fleet does not answer: the sites keep the copies they have, and the
// probe wakes the sync when Fleet is back.
func (r *reconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	if !r.reachable.Load() {
		log.FromContext(ctx).Info("Fleet does not answer; writing nothing")

		return reconcile.Result{}, nil
	}
	snapshot, err := r.read(ctx)
	if err != nil {
		r.passOK.Store(false)

		return reconcile.Result{}, err
	}

	var errs []error
	current := map[string]bool{}
	defer func() { r.failing = current }()
	desired := map[string]map[string]*Result{}
	for _, key := range snapshot.undecodable {
		r.failure(current, key, ReasonUndecodable)
	}
	for _, name := range slices.Sorted(maps.Keys(snapshot.devices)) {
		device := snapshot.devices[name]
		result := MapDevice(device, snapshot.catalog, r.config)
		for _, failure := range result.Failures {
			r.failure(current, failure.Device, failure.Reason)
			log.FromContext(ctx).V(1).Info("device not fully mapped", "device", failure.Device, "reason", failure.Reason, "message", failure.Message)
		}
		snapshot.results[name] = &result
		if result.Element != nil {
			if desired[result.Element.Spec.Site] == nil {
				desired[result.Element.Spec.Site] = map[string]*Result{}
			}
			desired[result.Element.Spec.Site][name] = &result
		}
	}

	lists := r.listSites(ctx)
	for i, s := range r.sites {
		errs = append(errs, r.syncSite(ctx, s, lists[i], desired[s.entry.Site], snapshot, current))
	}
	if err := errors.Join(errs...); err != nil {
		r.passOK.Store(false)

		return reconcile.Result{}, err
	}
	r.passOK.Store(true)
	if r.sitesUp.Load() {
		r.metrics.Synced()
	}

	return reconcile.Result{}, nil
}

// probed runs after each probe of Fleet. While every pass has succeeded, a
// probe that finds Fleet and every site answering also shows that the sites are
// up to date, since the watches would have woken the sync otherwise.
func (r *reconciler) probed(ctx context.Context, up bool) {
	r.sitesUp.Store(r.probeSites(ctx))
	if up && r.sitesUp.Load() && r.passOK.Load() {
		r.metrics.Synced()
	}
}

func (r *reconciler) probeSites(ctx context.Context) bool {
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	errs := make([]error, len(r.sites))
	var wg sync.WaitGroup
	for i, s := range r.sites {
		wg.Go(func() { errs[i] = s.probe(probeCtx) })
	}
	wg.Wait()
	if ctx.Err() != nil {
		return false
	}
	for i, s := range r.sites {
		switch down := errs[i] != nil; {
		case down && !s.down:
			log.FromContext(ctx).Error(errs[i], "a site cluster refuses the sync's credential or does not answer", "site", s.entry.Site)
		case !down && s.down:
			log.FromContext(ctx).Info("a site cluster answers again", "site", s.entry.Site)
		}
		s.down = errs[i] != nil
	}

	return errors.Join(errs...) == nil
}

// probeFleet asks Fleet's API server for one Site, as a live read.
func (r *reconciler) probeFleet(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(fleetGroupVersion.WithKind(kindSite + "List"))

	return r.fleet.GetAPIReader().List(ctx, list, client.InNamespace(r.fleetNamespace), client.Limit(1))
}

// snapshot is Fleet's inventory at one moment.
type snapshot struct {
	catalog Catalog
	// devices are every Device by name, decoded.
	devices map[string]*Device
	// present are the names of the Devices that could not be decoded too.
	present map[string]bool
	// undecodable are the records that could not be decoded, as
	// "<kind>/<name>" in order.
	undecodable []string
	results     map[string]*Result
}

func (r *reconciler) read(ctx context.Context) (*snapshot, error) {
	s := &snapshot{
		catalog: Catalog{
			DeviceTypes: map[string]*DeviceType{}, Claims: map[string]*DeviceClaim{},
			Racks: map[string]*Rack{}, Sites: map[string]*Site{},
			Undecodable: map[string]bool{},
		},
		devices: map[string]*Device{}, present: map[string]bool{}, results: map[string]*Result{},
	}
	each := func(kind string, add func(name string, object map[string]any) error) error {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(fleetGroupVersion.WithKind(kind + "List"))
		if err := r.fleet.GetCache().List(ctx, list, client.InNamespace(r.fleetNamespace)); err != nil {
			return fmt.Errorf("list Fleet %ss: %w", kind, err)
		}
		for i := range list.Items {
			if err := add(list.Items[i].GetName(), list.Items[i].Object); err != nil {
				key := undecodableKey(kind, list.Items[i].GetName())
				s.catalog.Undecodable[key] = true
				s.undecodable = append(s.undecodable, key)
				log.FromContext(ctx).Info("cannot read a Fleet record", "kind", kind, "name", list.Items[i].GetName(), "error", err.Error())
			}
		}

		return nil
	}
	decode := func(object map[string]any, into any) error {
		return runtime.DefaultUnstructuredConverter.FromUnstructured(object, into)
	}
	for _, step := range []struct {
		kind string
		add  func(string, map[string]any) error
	}{
		{kindDeviceType, func(name string, o map[string]any) error {
			v := &DeviceType{}
			if err := decode(o, v); err != nil {
				return err
			}
			s.catalog.DeviceTypes[name] = v

			return nil
		}},
		{kindDeviceClaim, func(name string, o map[string]any) error {
			v := &DeviceClaim{}
			if err := decode(o, v); err != nil {
				return err
			}
			s.catalog.Claims[name] = v

			return nil
		}},
		{kindRack, func(name string, o map[string]any) error {
			v := &Rack{}
			if err := decode(o, v); err != nil {
				return err
			}
			s.catalog.Racks[name] = v

			return nil
		}},
		{kindSite, func(name string, o map[string]any) error {
			v := &Site{}
			if err := decode(o, v); err != nil {
				return err
			}
			s.catalog.Sites[name] = v

			return nil
		}},
		{kindDevice, func(name string, o map[string]any) error {
			s.present[name] = true
			v := &Device{}
			if err := decode(o, v); err != nil {
				return err
			}
			s.devices[name] = v

			return nil
		}},
	} {
		if err := each(step.kind, step.add); err != nil {
			return nil, err
		}
	}

	return s, nil
}

// siteList is the result of reading one site's elements through its cache.
type siteList struct {
	list *cometv1alpha1.NetworkElementList
	err  error
}

// listSites reads every site's elements through its cache, all sites at once.
// The read blocks until a site's cache has synced, and the cache does not look
// at the context while it finds the API's resource mappings, so each read runs
// in its own goroutine and is given up on after cacheWait. A site that does
// not answer then costs one wait for the whole pass, and holds back only its
// own sync. An abandoned read ends when the site answers or fails.
func (r *reconciler) listSites(ctx context.Context) []siteList {
	out := make([]siteList, len(r.sites))
	waitCtx, cancel := context.WithTimeout(ctx, r.cacheWait)
	defer cancel()
	var wg sync.WaitGroup
	for i, s := range r.sites {
		done := make(chan siteList, 1)
		go func() {
			list := &cometv1alpha1.NetworkElementList{}
			err := s.cluster.GetClient().List(waitCtx, list, client.InNamespace(r.namespace))
			done <- siteList{list: list, err: err}
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case out[i] = <-done:
			case <-waitCtx.Done():
				out[i] = siteList{err: fmt.Errorf("its cache has not synced within %s: %w", r.cacheWait, waitCtx.Err())}
			}
		}()
	}
	wg.Wait()

	return out
}

// syncSite writes one site's elements and marks the ones that lost their
// device. It returns every error, so that one element does not hold back the
// rest.
func (r *reconciler) syncSite(ctx context.Context, s *site, in siteList, want map[string]*Result, snap *snapshot, current map[string]bool) error {
	if in.err != nil {
		return fmt.Errorf("site %s: list elements: %w", s.entry.Site, in.err)
	}
	list := in.list

	var errs []error
	names := slices.Sorted(maps.Keys(want))
	for _, name := range names {
		if err := r.ensure(ctx, s, want[name], current); err != nil {
			errs = append(errs, fmt.Errorf("site %s: element %s: %w", s.entry.Site, name, err))
		}
	}
	for i := range list.Items {
		e := &list.Items[i]
		ref := e.Spec.FleetDeviceRef
		if _, ok := want[e.Name]; ok || ref == nil || e.Labels[cometv1alpha1.ManagedByLabel] != cometv1alpha1.ManagedByFleetSync {
			continue
		}
		reason, message := r.whyGone(e, snap)
		if reason == "" || !setNotSynced(e.DeepCopy(), reason, message) {
			continue
		}
		wrote, err := r.update(ctx, s, e, true, func(live *cometv1alpha1.NetworkElement) bool {
			return setNotSynced(live, reason, message)
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("site %s: element %s: %w", s.entry.Site, e.Name, err))
		} else if wrote {
			r.metrics.Written(s.entry.Site)
		}
	}

	return errors.Join(errs...)
}

// whyGone says why an element this sync owns has no device to mirror in its
// site, or returns an empty reason when the sync should leave it alone: Fleet's
// record of the name is another device's, or could not be mapped.
func (r *reconciler) whyGone(e *cometv1alpha1.NetworkElement, snap *snapshot) (reason, message string) {
	name := e.Spec.FleetDeviceRef.Name
	device := snap.devices[name]
	switch {
	case snap.present[name] && device == nil:
		return "", ""
	case device != nil && unmappable(snap.results[name]):
		return "", ""
	case device == nil:
		return ReasonDeviceNotFound, fmt.Sprintf("Fleet has no device %s.", name)
	case device.Metadata.UID != e.Spec.FleetDeviceRef.UID:
		return ReasonDeviceReplaced, replacedMessage(name)
	case !Selected(device, snap.catalog.DeviceTypes):
		return ReasonNotNetworkDevice, fmt.Sprintf("Fleet device %s no longer has the function network.", name)
	}
	result := snap.results[name]
	switch {
	case result == nil || (len(result.Failures) > 0 && result.Element == nil):
		return "", ""
	case result.Element == nil:
		return ReasonNotInSite, fmt.Sprintf("Fleet device %s is in no configured site.", name)
	default:
		return ReasonNotInSite, fmt.Sprintf("Fleet device %s is now in site %s.", name, result.Element.Spec.Site)
	}
}

// unmappable reports whether the device's result is an undecodable record's
// failure with no element: what the device is cannot be told.
func unmappable(result *Result) bool {
	return result != nil && result.Element == nil && slices.ContainsFunc(result.Failures, func(f MappingFailure) bool { return f.Reason == ReasonUndecodable })
}

// ensure creates the element for a device or brings the one that is there up
// to date, unless the object with its name is not this device's.
func (r *reconciler) ensure(ctx context.Context, s *site, res *Result, current map[string]bool) error {
	want := res.Element
	key := client.ObjectKey{Namespace: r.namespace, Name: want.Name}
	stored := &cometv1alpha1.NetworkElement{}
	err := s.cluster.GetClient().Get(ctx, key, stored)
	if apierrors.IsNotFound(err) {
		return r.create(ctx, s, res)
	}
	if err != nil {
		return err
	}
	if !mirrors(stored, want) {
		if replaced(stored, want) {
			r.markReplaced(ctx, s, stored)
		}
		r.conflict(ctx, s, stored, want)
		r.failure(current, want.Spec.FleetDeviceRef.Name, ReasonElementConflict)

		return nil
	}

	// Work out from the cached object whether anything needs writing, so that
	// a pass over a site that is up to date makes no live reads.
	needSpec := applySpec(stored.DeepCopy(), want, res)
	if !needSpec && !setSynced(stored.DeepCopy(), r.clock.Now(), false, want.Status.NetworkPorts) {
		return nil
	}
	wrote, err := r.update(ctx, s, stored, false, func(live *cometv1alpha1.NetworkElement) bool {
		return applySpec(live, want, res)
	})
	if err != nil {
		return err
	}
	specWritten := wrote
	wroteStatus, err := r.update(ctx, s, stored, true, func(live *cometv1alpha1.NetworkElement) bool {
		return setSynced(live, r.clock.Now(), specWritten, want.Status.NetworkPorts)
	})
	if err != nil {
		return err
	}
	if wrote || wroteStatus {
		r.metrics.Written(s.entry.Site)
	}

	return nil
}

// replaced reports whether stored is the sync's element of a device that has
// the name of want's device and another UID.
func replaced(stored, want *cometv1alpha1.NetworkElement) bool {
	ref, wantRef := stored.Spec.FleetDeviceRef, want.Spec.FleetDeviceRef
	return stored.Labels[cometv1alpha1.ManagedByLabel] == cometv1alpha1.ManagedByFleetSync &&
		ref != nil && wantRef != nil && ref.Name == wantRef.Name && ref.UID != wantRef.UID
}

func replacedMessage(name string) string {
	return fmt.Sprintf("Fleet device %s was deleted and created again with another UID. "+
		"Delete this element to let the sync create one for the new device.", name)
}

// markReplaced sets InventorySynced false on the element of a replaced device.
func (r *reconciler) markReplaced(ctx context.Context, s *site, stored *cometv1alpha1.NetworkElement) {
	reason, message := ReasonDeviceReplaced, replacedMessage(stored.Spec.FleetDeviceRef.Name)
	if !setNotSynced(stored.DeepCopy(), reason, message) {
		return
	}
	wrote, err := r.update(ctx, s, stored, true, func(live *cometv1alpha1.NetworkElement) bool {
		return setNotSynced(live, reason, message)
	})
	if err != nil {
		log.FromContext(ctx).Error(err, "mark the element of a replaced device not synced", "site", s.entry.Site, "element", stored.Name)
	} else if wrote {
		r.metrics.Written(s.entry.Site)
	}
}

func (r *reconciler) create(ctx context.Context, s *site, res *Result) error {
	obj := res.Element.DeepCopy()
	obj.Namespace = r.namespace
	obj.Labels = map[string]string{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByFleetSync}
	if err := s.cluster.GetClient().Create(ctx, obj); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// Created since the cache's read. Its event wakes the next pass.
			return nil
		}

		return fmt.Errorf("create: %w", err)
	}
	if _, err := r.update(ctx, s, obj, true, func(live *cometv1alpha1.NetworkElement) bool {
		return setSynced(live, r.clock.Now(), true, res.Element.Status.NetworkPorts)
	}); err != nil {
		return err
	}
	r.metrics.Written(s.entry.Site)

	return nil
}

func (r *reconciler) conflict(ctx context.Context, s *site, stored, want *cometv1alpha1.NetworkElement) {
	log.FromContext(ctx).V(1).Info("an element with the device's name is not the sync's mirror of it; leaving it alone",
		"site", s.entry.Site, "element", stored.Name, "device", want.Spec.FleetDeviceRef.Name,
		"managedBy", stored.Labels[cometv1alpha1.ManagedByLabel])
}

// errNotMirror is returned by update when the live object is no longer the
// device's element.
var errNotMirror = errors.New("the object is not the sync's element of the device")

// update reads the element live, checks that it still mirrors the same
// device, applies change and writes the object, or its status, if change
// returns true. A status is read, changed and updated whole, so the other
// conditions in it are kept. It retries a conflict with a fresh read.
func (r *reconciler) update(ctx context.Context, s *site, like *cometv1alpha1.NetworkElement, status bool,
	change func(*cometv1alpha1.NetworkElement) bool,
) (wrote bool, err error) {
	c := s.cluster.GetClient()
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		wrote = false
		live := &cometv1alpha1.NetworkElement{}
		if err := s.cluster.GetAPIReader().Get(ctx, client.ObjectKeyFromObject(like), live); err != nil {
			return err
		}
		if !mirrors(live, like) {
			return errNotMirror
		}
		if !change(live) {
			return nil
		}
		wrote = true
		if status {
			return c.Status().Update(ctx, live)
		}

		return c.Update(ctx, live)
	})
	if errors.Is(err, errNotMirror) {
		r.conflict(ctx, s, like, like)

		return false, nil
	}
	if apierrors.IsNotFound(err) {
		// Deleted since the read. The delete wakes the sync.
		return false, nil
	}

	return wrote && err == nil, err
}

// mirrors reports whether the stored element is the sync's element of the same
// device as want: labeled as the sync's, and with the same device reference.
func mirrors(stored, want *cometv1alpha1.NetworkElement) bool {
	ref, wantRef := stored.Spec.FleetDeviceRef, want.Spec.FleetDeviceRef
	return stored.Labels[cometv1alpha1.ManagedByLabel] == cometv1alpha1.ManagedByFleetSync &&
		ref != nil && wantRef != nil && *ref == *wantRef
}

// applySpec sets the fields the sync owns. A field whose mapping failed keeps
// the stored value. It reports whether anything changed.
func applySpec(live, want *cometv1alpha1.NetworkElement, res *Result) bool {
	before := live.Spec.DeepCopy()
	failed := func(reason string) bool {
		return slices.ContainsFunc(res.Failures, func(f MappingFailure) bool { return f.Reason == reason })
	}
	live.Spec.Site = want.Spec.Site
	live.Spec.Serial = want.Spec.Serial
	live.Spec.Lifecycle = want.Spec.Lifecycle
	if !failed(ReasonFailureDomainTooLong) {
		live.Spec.FailureDomain = want.Spec.FailureDomain
	}
	if !failed(ReasonPlatformUnmapped) {
		live.Spec.PlatformRef = want.Spec.PlatformRef
	}

	return !apiequality.Semantic.DeepEqual(before, &live.Spec)
}

// setSynced sets InventorySynced true, the time of this read and the device's
// network ports, unless they are current and nothing else changed, in which
// case it returns false. All three are written in one status update.
func setSynced(live *cometv1alpha1.NetworkElement, now time.Time, force bool, ports []string) bool {
	cond := meta.FindStatusCondition(live.Status.Conditions, cometv1alpha1.NetworkElementInventorySynced)
	current := cond != nil && cond.Status == metav1.ConditionTrue && cond.ObservedGeneration == live.Generation &&
		live.Status.InventorySyncedTime != nil && now.Sub(live.Status.InventorySyncedTime.Time) < statusRefreshAfter &&
		slices.Equal(live.Status.NetworkPorts, ports)
	if current && !force {
		return false
	}
	meta.SetStatusCondition(&live.Status.Conditions, metav1.Condition{
		Type: cometv1alpha1.NetworkElementInventorySynced, Status: metav1.ConditionTrue, Reason: ReasonSynced,
		Message: "The Fleet device is present and mirrored.", ObservedGeneration: live.Generation,
	})
	t := metav1.NewTime(now)
	live.Status.InventorySyncedTime = &t
	live.Status.NetworkPorts = slices.Clone(ports)

	return true
}

// setNotSynced sets InventorySynced false and keeps the time of the last read.
// It returns false when the condition already says so.
func setNotSynced(live *cometv1alpha1.NetworkElement, reason, message string) bool {
	cond := meta.FindStatusCondition(live.Status.Conditions, cometv1alpha1.NetworkElementInventorySynced)
	if cond != nil && cond.Status == metav1.ConditionFalse && cond.Reason == reason && cond.Message == message {
		return false
	}
	meta.SetStatusCondition(&live.Status.Conditions, metav1.Condition{
		Type: cometv1alpha1.NetworkElementInventorySynced, Status: metav1.ConditionFalse, Reason: reason,
		Message: message, ObservedGeneration: live.Generation,
	})

	return true
}

// prober checks that Fleet answers, once at start and then on an interval, and
// reports each result. The interval is stalled-watch detection: a watch that is
// down raises no event.
type prober struct {
	check    func(context.Context) error
	interval time.Duration
	log      logr.Logger
	onUp     func()
	onResult func(ctx context.Context, up bool)

	up atomic.Bool
}

var (
	_ manager.Runnable               = &prober{}
	_ manager.LeaderElectionRunnable = &prober{}
)

// NeedLeaderElection is true: only the replica that writes needs to know.
func (p *prober) NeedLeaderElection() bool { return true }

// Start probes until ctx ends.
func (p *prober) Start(ctx context.Context) error {
	p.probe(ctx)
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			p.probe(ctx)
		}
	}
}

func (p *prober) probe(ctx context.Context) {
	err := p.check(ctx)
	up := err == nil
	was := p.up.Swap(up)
	switch {
	case up && !was:
		p.log.Info("Fleet answers")
		p.onUp()
	case !up && was:
		p.log.Info("Fleet does not answer; the sync writes nothing until it does", "error", err.Error())
	}
	if ctx.Err() == nil {
		p.onResult(ctx, up)
	}
}

// metricsExporter registers the metrics while the manager is the leader, so
// only the replica that writes reports them.
type metricsExporter struct {
	metrics  *Metrics
	registry prometheus.Registerer
}

func (m *metricsExporter) Start(ctx context.Context) error {
	if err := m.metrics.Register(m.registry); err != nil {
		return fmt.Errorf("register the sync's metrics: %w", err)
	}
	<-ctx.Done()
	for _, c := range m.metrics.Collectors() {
		m.registry.Unregister(c)
	}

	return nil
}

func (m *metricsExporter) NeedLeaderElection() bool { return true }
