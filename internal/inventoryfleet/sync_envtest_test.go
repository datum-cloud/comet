// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package inventoryfleet

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/controller"
	"go.datum.net/comet/internal/testenv"
)

const (
	testNamespace = "comet-system"
	fleetNS       = "inventory"
	platformName  = "router-os"
)

func username(account string) string {
	return "system:serviceaccount:" + testNamespace + ":" + account
}

// siteCluster is an API server that stands for one site's cluster, with the
// writer webhook served, so that admission refuses what it would refuse in
// production.
type siteCluster struct {
	*testenv.Env

	// sync is the REST configuration of the fleet-sync identity.
	sync *rest.Config

	// The clients write as each identity of the installation.
	syncClient      client.Client
	deploymentRepo  client.Client
	cometController client.Client
}

func serviceAccountConfig(t *testing.T, env *testenv.Env, name string) *rest.Config {
	t.Helper()
	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name}}
	if err := env.Client.Create(t.Context(), account); err != nil {
		t.Fatal(err)
	}
	token := &authenticationv1.TokenRequest{}
	if err := env.Client.SubResource("token").Create(t.Context(), account, token); err != nil {
		t.Fatal(err)
	}
	cfg := rest.AnonymousClientConfig(env.Config)
	cfg.BearerToken = token.Status.Token
	cfg.QPS = -1

	return cfg
}

func startSiteCluster(t *testing.T, site string) *siteCluster {
	t.Helper()
	env := testenv.Start(t, testenv.WithWebhooks())
	create := func(obj client.Object) {
		t.Helper()
		if err := env.Client.Create(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
	}
	create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}})
	// RBAC allows every account everything, so that only admission can refuse
	// a write.
	create(&rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "test-identities"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "Group", Name: "system:serviceaccounts"}},
	})
	s := &siteCluster{Env: env}
	newClient := func(cfg *rest.Config) client.Client {
		c, err := client.New(cfg, client.Options{Scheme: env.Scheme})
		if err != nil {
			t.Fatal(err)
		}

		return c
	}
	s.sync = serviceAccountConfig(t, env, cometv1alpha1.ManagedByFleetSync)
	s.syncClient = newClient(s.sync)
	s.deploymentRepo = newClient(serviceAccountConfig(t, env, cometv1alpha1.ManagedByDeploymentRepo))
	s.cometController = newClient(serviceAccountConfig(t, env, cometv1alpha1.ManagedByCometController))
	serviceAccountConfig(t, env, cometv1alpha1.ManagedByCometAgent)

	cfg := &controller.Config{
		InstallationNamespace: testNamespace,
		Site:                  site,
		WriterIdentities: map[string]string{
			cometv1alpha1.ManagedByDeploymentRepo:  username(cometv1alpha1.ManagedByDeploymentRepo),
			cometv1alpha1.ManagedByCometController: username(cometv1alpha1.ManagedByCometController),
			cometv1alpha1.ManagedByCometAgent:      username(cometv1alpha1.ManagedByCometAgent),
			cometv1alpha1.ManagedByFleetSync:       username(cometv1alpha1.ManagedByFleetSync),
		},
		NamespaceController: "system:serviceaccount:kube-system:namespace-controller",
		GarbageCollector:    "system:serviceaccount:kube-system:generic-garbage-collector",
		StuckTargetAfter:    time.Minute,
	}
	mgr, err := ctrl.NewManager(env.Config, ctrl.Options{
		Scheme:        env.Scheme,
		Metrics:       metricsserver.Options{BindAddress: "0"},
		WebhookServer: env.WebhookServer(),
		Controller:    config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.SetupWebhooks(mgr, cfg); err != nil {
		t.Fatal(err)
	}
	runManager(t, mgr)
	started := mgr.GetWebhookServer().StartedChecker()
	eventually(t, "the webhooks of "+site+" are served", func() error { return started(nil) })

	return s
}

// runManager starts mgr and stops it when the test ends, before the API
// servers stop.
func runManager(t *testing.T, mgr ctrl.Manager) {
	t.Helper()
	// Not t.Context(), which ends before the cleanups.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	var once sync.Once
	t.Cleanup(func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("manager: %v", err)
			}
		})
	})
}

func eventually(t *testing.T, what string, check func() error) {
	t.Helper()
	var last error
	err := wait.PollUntilContextTimeout(t.Context(), 100*time.Millisecond, 90*time.Second, true, func(context.Context) (bool, error) {
		last = check()

		return last == nil, nil
	})
	if err != nil {
		t.Fatalf("%s: %v (last: %v)", what, err, last)
	}
}

// consistently fails if check fails at any time in the next d.
func consistently(t *testing.T, what string, d time.Duration, check func() error) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if err := check(); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// fleetObject returns a Fleet object in the inventory namespace.
func fleetObject(kind, name string, spec map[string]any) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetGroupVersionKind(fleetGroupVersion.WithKind(kind))
	u.SetNamespace(fleetNS)
	u.SetName(name)

	return u
}

func ref(name string) map[string]any { return map[string]any{"name": name} }

// fleetFixture writes Fleet's inventory for the cases, through Fleet's CRDs.
type fleetFixture struct {
	t     *testing.T
	fleet *testenv.Env
}

func (f *fleetFixture) create(obj *unstructured.Unstructured) *unstructured.Unstructured {
	f.t.Helper()
	if err := f.fleet.Client.Create(f.t.Context(), obj); err != nil {
		f.t.Fatalf("create Fleet %s %s: %v", obj.GetKind(), obj.GetName(), err)
	}

	return obj
}

// catalog creates two sites with one facility each, a rack in the first, and a
// network and a server device type.
func (f *fleetFixture) catalog() {
	for _, facility := range []string{"facility-a", "facility-b"} {
		f.create(fleetObject(kindFacility, facility, map[string]any{"displayName": facility, "locationRef": ref("location")}))
	}
	f.create(fleetObject(kindSite, "fleet-a", map[string]any{"displayName": "A", "code": "A", "facilityRefs": []any{ref("facility-a")}}))
	f.create(fleetObject(kindSite, "fleet-b", map[string]any{"displayName": "B", "code": "B", "facilityRefs": []any{ref("facility-b")}}))
	f.create(fleetObject(kindRack, "rack-1", map[string]any{"displayName": "R1", "facilityRef": ref("facility-a")}))
	for name, class := range map[string]string{"switch-model": "network", "server-model": "server"} {
		f.create(fleetObject(kindDeviceType, name, map[string]any{
			"displayName": name, "manufacturerRef": ref("maker"), "model": name, "class": class,
		}))
	}
}

// device creates a Device with a claim that places it in a rack, or in a
// facility when rack is empty.
func (f *fleetFixture) device(name, deviceType, facility, rack string) *unstructured.Unstructured {
	f.t.Helper()

	return f.deviceWith(name, deviceType, facility, rack, nil)
}

// deviceWith is device with the given components, as {id, type} pairs.
func (f *fleetFixture) deviceWith(name, deviceType, facility, rack string, components [][2]string) *unstructured.Unstructured {
	f.t.Helper()
	placement := map[string]any{"scope": "Facility", "facilityRef": ref(facility)}
	if rack != "" {
		placement = map[string]any{"scope": "RackMembership", "rackRef": ref(rack)}
	}
	f.create(fleetObject(kindDeviceClaim, "claim-"+name, map[string]any{
		"lifecycle": "Installation", "deviceTypeRef": ref(deviceType), "placement": placement,
	}))

	spec := map[string]any{
		"claimRef": ref("claim-" + name), "deviceTypeRef": ref(deviceType),
		"identity": map[string]any{"model": deviceType, "serial": "SERIAL-" + name},
	}
	if len(components) > 0 {
		var list []any
		for _, c := range components {
			list = append(list, map[string]any{"id": c[0], "name": c[0], "type": c[1]})
		}
		spec["components"] = list
		// Fleet refuses typed components without it.
		spec["topologyAuthority"] = "Cable"
	}

	return f.create(fleetObject(kindDevice, name, spec))
}

// harness is one sync against one Fleet and two site clusters.
type harness struct {
	t        *testing.T
	fleet    *fleetFixture
	sites    map[string]*siteCluster
	registry *prometheus.Registry
}

func startHarness(t *testing.T) *harness {
	t.Helper()

	return startHarnessWith(t, nil)
}

// startHarnessWith is startHarness with the sync's credential for each site in
// unreachable pointing at an address where nothing listens, as for a site
// cluster that is down when the sync starts.
func startHarnessWith(t *testing.T, unreachable map[string]bool) *harness {
	t.Helper()
	crd, err := filepath.Abs(filepath.Join("testdata", "fleet.datumapis.com.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	fleet := testenv.Start(t, testenv.WithCRDPaths(crd))
	if err := fleet.Client.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: fleetNS}}); err != nil {
		t.Fatal(err)
	}
	h := &harness{
		t: t, fleet: &fleetFixture{t: t, fleet: fleet}, registry: prometheus.NewRegistry(),
		sites: map[string]*siteCluster{"site-a": startSiteCluster(t, "site-a"), "site-b": startSiteCluster(t, "site-b")},
	}
	h.fleet.catalog()

	// The sync's manager has nothing of its own to reach here: leader election
	// is off.
	mgr, err := ctrl.NewManager(fleet.Config, ctrl.Options{
		Scheme:  fleet.Scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	m := NewMetrics(clock.RealClock{})
	if err := m.Register(h.registry); err != nil {
		t.Fatal(err)
	}
	rt := Runtime{
		Fleet:                 fleet.Config,
		FleetNamespace:        fleetNS,
		InstallationNamespace: testNamespace,
		Platforms:             map[string]string{"switch-model": platformName},
		ProbeInterval:         100 * time.Millisecond,
		SiteCacheWait:         time.Second,
		Metrics:               m,
		SkipNameValidation:    true,
	}
	for name, fleetSite := range map[string]string{"site-a": "fleet-a", "site-b": "fleet-b"} {
		cfg := h.sites[name].sync
		if unreachable[name] {
			cfg = &rest.Config{Host: "https://127.0.0.1:1", Timeout: time.Second, QPS: -1}
		}
		rt.Targets = append(rt.Targets, Target{
			ClusterEntry: ClusterEntry{Site: name, FleetSite: fleetSite},
			Config:       cfg,
		})
	}
	if err := Register(mgr, rt); err != nil {
		t.Fatal(err)
	}
	runManager(t, mgr)

	return h
}

func (h *harness) elements(site string) map[string]*cometv1alpha1.NetworkElement {
	h.t.Helper()
	list := &cometv1alpha1.NetworkElementList{}
	if err := h.sites[site].Client.List(h.t.Context(), list, client.InNamespace(testNamespace)); err != nil {
		h.t.Fatal(err)
	}
	got := map[string]*cometv1alpha1.NetworkElement{}
	for i := range list.Items {
		got[list.Items[i].Name] = &list.Items[i]
	}

	return got
}

func (h *harness) element(site, name string) (*cometv1alpha1.NetworkElement, error) {
	e := &cometv1alpha1.NetworkElement{}
	err := h.sites[site].Client.Get(h.t.Context(), client.ObjectKey{Namespace: testNamespace, Name: name}, e)

	return e, err
}

// counter returns the value of the counter with the labels, or zero.
func (h *harness) counter(name string, labels map[string]string) float64 {
	h.t.Helper()
	families, err := h.registry.Gather()
	if err != nil {
		h.t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
	metric:
		for _, m := range family.GetMetric() {
			for _, l := range m.GetLabel() {
				if labels[l.GetName()] != l.GetValue() {
					continue metric
				}
			}

			return m.GetCounter().GetValue()
		}
	}

	return 0
}

// gauge returns the value of the unlabeled gauge, or -1 when it is absent.
func (h *harness) gauge(name string) float64 {
	h.t.Helper()
	families, err := h.registry.Gather()
	if err != nil {
		h.t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == name && len(family.GetMetric()) > 0 {
			return family.GetMetric()[0].GetGauge().GetValue()
		}
	}

	return -1
}

func syncedCondition(e *cometv1alpha1.NetworkElement) *metav1.Condition {
	return meta.FindStatusCondition(e.Status.Conditions, cometv1alpha1.NetworkElementInventorySynced)
}

// TestSync runs the sync as the fleet-sync identity against site clusters that
// serve the admission webhooks, and against Fleet's CRDs as Fleet publishes
// them. The cases share the clusters and run in order: each builds on the one
// before.
func TestSync(t *testing.T) {
	h := startHarness(t)

	t.Run("each cluster gets only its own site's elements", func(t *testing.T) {
		devA := h.fleet.device("sw-a", "switch-model", "facility-a", "rack-1")
		devB := h.fleet.device("sw-b", "switch-model", "facility-b", "")
		h.fleet.device("srv-a", "server-model", "facility-a", "")

		eventually(t, "both elements are delivered and synced", func() error {
			for site, name := range map[string]string{"site-a": "sw-a", "site-b": "sw-b"} {
				e, err := h.element(site, name)
				if err != nil {
					return err
				}
				if c := syncedCondition(e); c == nil || c.Status != metav1.ConditionTrue || e.Status.InventorySyncedTime == nil {
					return fmt.Errorf("%s in %s: condition %v, time %v", name, site, c, e.Status.InventorySyncedTime)
				}
			}

			return nil
		})
		// Neither cluster has anything else: not the other site's element, and
		// not the server.
		for site, want := range map[string][]string{"site-a": {"sw-a"}, "site-b": {"sw-b"}} {
			if got := slices.Sorted(maps.Keys(h.elements(site))); !slices.Equal(got, want) {
				t.Errorf("elements of %s = %v, want %v", site, got, want)
			}
		}

		swA, _ := h.element("site-a", "sw-a")
		swB, _ := h.element("site-b", "sw-b")
		for _, tc := range []struct {
			e      *cometv1alpha1.NetworkElement
			site   string
			device *unstructured.Unstructured
			domain string
		}{{swA, "site-a", devA, "rack-1"}, {swB, "site-b", devB, ""}} {
			if got := tc.e.Labels[cometv1alpha1.ManagedByLabel]; got != cometv1alpha1.ManagedByFleetSync {
				t.Errorf("%s: label = %q, want fleet-sync", tc.e.Name, got)
			}
			want := cometv1alpha1.NetworkElementSpec{
				FleetDeviceRef: &cometv1alpha1.FleetDeviceReference{Name: tc.device.GetName(), UID: tc.device.GetUID()},
				Site:           tc.site,
				Serial:         "SERIAL-" + tc.device.GetName(),
				Lifecycle:      cometv1alpha1.LifecycleActive,
				FailureDomain:  tc.domain,
				PlatformRef:    &cometv1alpha1.InventoryObjectReference{Name: platformName},
			}
			if !apiequality.Semantic.DeepEqual(tc.e.Spec, want) {
				t.Errorf("%s: spec = %+v, want %+v", tc.e.Name, tc.e.Spec, want)
			}
			if tc.e.Spec.FleetDeviceRef.UID == "" {
				t.Errorf("%s: the device reference has no UID", tc.e.Name)
			}
			if c := syncedCondition(tc.e); c.Reason != ReasonSynced {
				t.Errorf("%s: reason = %q", tc.e.Name, c.Reason)
			}
		}
		if got := h.counter("comet_inventory_fleet_objects_written_total", map[string]string{"site": "site-a"}); got < 1 {
			t.Errorf("objects written to site-a = %v, want at least 1", got)
		}
	})

	t.Run("the device's network ports are recorded on its element's status", func(t *testing.T) {
		h.fleet.deviceWith("sw-p", "switch-model", "facility-a", "", [][2]string{
			{"Ethernet1", "NetworkPort"}, {"psu1", "PowerInlet"}, {"console0", "ConsolePort"}, {"Ethernet2", "NetworkPort"},
		})
		eventually(t, "the ports are written with the synced condition", func() error {
			e, err := h.element("site-a", "sw-p")
			if err != nil {
				return err
			}
			if c := syncedCondition(e); c == nil || c.Status != metav1.ConditionTrue {
				return fmt.Errorf("condition = %v", c)
			}
			if !slices.Equal(e.Status.NetworkPorts, []string{"Ethernet1", "Ethernet2"}) {
				return fmt.Errorf("ports = %v", e.Status.NetworkPorts)
			}

			return nil
		})

		patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"components":[{"id":"Ethernet1","name":"Ethernet1","type":"NetworkPort"}]}}`))
		if err := h.fleet.fleet.Client.Patch(t.Context(), fleetObject(kindDevice, "sw-p", nil), patch); err != nil {
			t.Fatal(err)
		}
		eventually(t, "a changed port list is written", func() error {
			e, _ := h.element("site-a", "sw-p")
			if e == nil || !slices.Equal(e.Status.NetworkPorts, []string{"Ethernet1"}) {
				return fmt.Errorf("element %v", e)
			}

			return nil
		})

		// A device with no network port components leaves the list unset.
		h.fleet.deviceWith("sw-q", "switch-model", "facility-a", "", [][2]string{{"psu1", "PowerInlet"}})
		eventually(t, "the element is synced", func() error {
			e, err := h.element("site-a", "sw-q")
			if err != nil {
				return err
			}
			if c := syncedCondition(e); c == nil || c.Status != metav1.ConditionTrue {
				return fmt.Errorf("condition = %v", c)
			}
			if e.Status.NetworkPorts != nil {
				return fmt.Errorf("ports = %v, want unset", e.Status.NetworkPorts)
			}

			return nil
		})
	})

	t.Run("a decommissioning device changes its element, and a deleted one is marked not synced", func(t *testing.T) {
		patch := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"lifecycle":"Decommissioning"}}`))
		if err := h.fleet.fleet.Client.Patch(t.Context(), fleetObject(kindDevice, "sw-a", nil), patch); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the lifecycle is copied and the status follows it", func() error {
			e, err := h.element("site-a", "sw-a")
			if err != nil {
				return err
			}
			if e.Spec.Lifecycle != cometv1alpha1.LifecycleDecommissioning {
				return fmt.Errorf("lifecycle = %q", e.Spec.Lifecycle)
			}
			if c := syncedCondition(e); c == nil || c.ObservedGeneration != e.Generation {
				return fmt.Errorf("condition = %v, generation %d", c, e.Generation)
			}

			return nil
		})

		// Another writer's condition, which the sync must keep.
		err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			e, err := h.element("site-a", "sw-a")
			if err != nil {
				return err
			}
			meta.SetStatusCondition(&e.Status.Conditions, metav1.Condition{
				Type: cometv1alpha1.NetworkElementReady, Status: metav1.ConditionFalse, Reason: cometv1alpha1.ReasonFieldUnresolved,
			})

			return h.sites["site-a"].cometController.Status().Update(t.Context(), e)
		})
		if err != nil {
			t.Fatal(err)
		}
		before, _ := h.element("site-a", "sw-a")

		if err := h.fleet.fleet.Client.Delete(t.Context(), fleetObject(kindDevice, "sw-a", nil)); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the element is marked not synced", func() error {
			e, err := h.element("site-a", "sw-a")
			if err != nil {
				return err
			}
			if c := syncedCondition(e); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonDeviceNotFound {
				return fmt.Errorf("condition = %v", c)
			}

			return nil
		})
		after, err := h.element("site-a", "sw-a")
		if err != nil {
			t.Fatalf("the element was removed: %v", err)
		}
		if !apiequality.Semantic.DeepEqual(after.Spec, before.Spec) {
			t.Errorf("spec changed:\n got %+v\nwant %+v", after.Spec, before.Spec)
		}
		if after.Generation != before.Generation {
			t.Errorf("generation = %d, want %d", after.Generation, before.Generation)
		}
		if !after.Status.InventorySyncedTime.Equal(before.Status.InventorySyncedTime) {
			t.Errorf("last read time = %v, want the last read of the device, %v", after.Status.InventorySyncedTime, before.Status.InventorySyncedTime)
		}
		if c := meta.FindStatusCondition(after.Status.Conditions, cometv1alpha1.NetworkElementReady); c == nil {
			t.Error("the condition another writer set was dropped")
		}
	})

	t.Run("an element the sync does not own is left alone and counted", func(t *testing.T) {
		// A hand-authored element has the name of a device, and so does one
		// the sync owns for a different device.
		hand := &cometv1alpha1.NetworkElement{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: testNamespace, Name: "sw-c",
				Labels: map[string]string{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByDeploymentRepo},
			},
			Spec: cometv1alpha1.NetworkElementSpec{Site: "site-b"},
		}
		if err := h.sites["site-b"].deploymentRepo.Create(t.Context(), hand); err != nil {
			t.Fatal(err)
		}
		h.fleet.device("sw-c", "switch-model", "facility-b", "")

		// The sync mirrors sw-d, and then Fleet replaces the device with
		// another of the same name, which has another UID.
		old := h.fleet.device("sw-d", "switch-model", "facility-b", "")
		eventually(t, "sw-d is delivered", func() error {
			e, err := h.element("site-b", "sw-d")
			if err != nil {
				return err
			}
			if c := syncedCondition(e); c == nil || c.Status != metav1.ConditionTrue {
				return fmt.Errorf("condition = %v", c)
			}

			return nil
		})
		other, _ := h.element("site-b", "sw-d")
		if err := h.fleet.fleet.Client.Delete(t.Context(), fleetObject(kindDevice, "sw-d", nil)); err != nil {
			t.Fatal(err)
		}
		replacement := h.fleet.create(fleetObject(kindDevice, "sw-d", map[string]any{
			"claimRef": ref("claim-sw-d"), "deviceTypeRef": ref("switch-model"),
			"identity": map[string]any{"model": "switch-model", "serial": "SERIAL-sw-d-2"},
		}))
		if replacement.GetUID() == old.GetUID() {
			t.Fatal("the replacement has the old UID")
		}
		conflicts := func() float64 {
			return h.counter("comet_inventory_fleet_mapping_failures_total", map[string]string{"reason": ReasonElementConflict})
		}
		eventually(t, "both conflicts are counted", func() error {
			if got := conflicts(); got != 2 {
				return fmt.Errorf("conflicts = %v, want 2", got)
			}

			return nil
		})
		// A conflict that persists is counted once, however many passes see it.
		consistently(t, "the conflicts are not counted again", time.Second, func() error {
			if got := conflicts(); got != 2 {
				return fmt.Errorf("conflicts = %v, want 2", got)
			}

			return nil
		})

		// The sync has passed over both. It never wrote the hand-authored
		// element. The other one still mirrors the first device: its spec and
		// device reference are the same.
		stored, err := h.element("site-b", "sw-c")
		if err != nil {
			t.Fatal(err)
		}
		if stored.ResourceVersion != hand.ResourceVersion {
			t.Errorf("sw-c was written: resourceVersion %s, want %s", stored.ResourceVersion, hand.ResourceVersion)
		}
		if syncedCondition(stored) != nil || stored.Status.InventorySyncedTime != nil {
			t.Errorf("sw-c has sync status: %+v", stored.Status)
		}
		stored, err = h.element("site-b", "sw-d")
		if err != nil {
			t.Fatal(err)
		}
		if !apiequality.Semantic.DeepEqual(stored.Spec, other.Spec) || stored.Spec.FleetDeviceRef.UID != old.GetUID() {
			t.Errorf("sw-d changed: spec %+v, want %+v", stored.Spec, other.Spec)
		}
		// The element says its device was replaced.
		if c := syncedCondition(stored); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonDeviceReplaced {
			t.Errorf("sw-d condition = %v, want InventorySynced=False, %s", c, ReasonDeviceReplaced)
		}
		// The other devices of the site are still served.
		if e, err := h.element("site-b", "sw-b"); err != nil || syncedCondition(e).Status != metav1.ConditionTrue {
			t.Errorf("sw-b = %v, %v", e, err)
		}
	})

	t.Run("an unreachable Fleet changes no element", func(t *testing.T) {
		snapshot := func() map[string]string {
			got := map[string]string{}
			for site := range h.sites {
				for name, e := range h.elements(site) {
					got[site+"/"+name] = e.ResourceVersion
				}
			}

			return got
		}
		before := snapshot()
		if len(before) != 6 {
			t.Fatalf("elements before = %v, want sw-a, sw-b, sw-c, sw-d, sw-p and sw-q", before)
		}
		// Open watches can hold up its shutdown past the stop timeout, which then
		// kills it.
		if err := h.fleet.fleet.Environment.ControlPlane.GetAPIServer().Stop(); err != nil && !strings.Contains(err.Error(), "timeout waiting for process") {
			t.Fatal(err)
		}
		// Long enough for the sync's probes, a tenth of a second apart, to see
		// it.
		time.Sleep(time.Second)

		// A change in a site cluster wakes the sync, and with Fleet down it must
		// not put that right.
		drifted, _ := h.element("site-b", "sw-b")
		drifted.Spec.Lifecycle = cometv1alpha1.LifecycleRetired
		if err := h.sites["site-b"].syncClient.Update(t.Context(), drifted); err != nil {
			t.Fatal(err)
		}
		driftedVersion := h.elements("site-b")["sw-b"].ResourceVersion
		before["site-b/sw-b"] = driftedVersion
		consistently(t, "no element changes", 3*time.Second, func() error {
			now := snapshot()
			for key, rv := range before {
				if now[key] != rv {
					return fmt.Errorf("%s was written: resourceVersion %s, was %s", key, now[key], rv)
				}
			}
			if e, _ := h.element("site-b", "sw-b"); e.Spec.Lifecycle != cometv1alpha1.LifecycleRetired {
				return errors.New("the sync reverted the change to sw-b while Fleet was down")
			}

			return nil
		})
	})
}

// TestSyncSiteUnreachable starts the sync while one site's cluster does not
// answer. The other site is brought up to date, the manager keeps running,
// and the time since the last sync keeps growing, so the stale-inventory alert
// can fire. Before the fix the manager exited after the default cache sync
// timeout of 2 minutes, and no site was synced in the meantime.
func TestSyncSiteUnreachable(t *testing.T) {
	h := startHarnessWith(t, map[string]bool{"site-b": true})
	h.fleet.device("sw-a", "switch-model", "facility-a", "rack-1")
	h.fleet.device("sw-b", "switch-model", "facility-b", "")

	eventually(t, "the reachable site's element is delivered and synced", func() error {
		e, err := h.element("site-a", "sw-a")
		if err != nil {
			return err
		}
		if c := syncedCondition(e); c == nil || c.Status != metav1.ConditionTrue {
			return fmt.Errorf("sw-a in site-a: condition %v", c)
		}

		return nil
	})

	// Every pass fails for the unreachable site, so nothing resets the series.
	const series = "comet_inventory_fleet_seconds_since_last_sync"
	before := h.gauge(series)
	time.Sleep(2 * time.Second)
	if after := h.gauge(series); before < 0 || after < before+1.5 {
		t.Errorf("%s went from %v to %v in 2 seconds, want it to keep growing", series, before, after)
	}
	if got := slices.Sorted(maps.Keys(h.elements("site-b"))); len(got) != 0 {
		t.Errorf("elements of site-b = %v, want none: the sync cannot reach it", got)
	}
}

func TestSyncReportsARevokedSiteCredential(t *testing.T) {
	h := startHarness(t)
	h.fleet.device("sw-a", "switch-model", "facility-a", "rack-1")
	h.fleet.device("sw-b", "switch-model", "facility-b", "")
	synced := func(site, name string) func() error {
		return func() error {
			e, err := h.element(site, name)
			if err != nil {
				return err
			}
			if c := syncedCondition(e); c == nil || c.Status != metav1.ConditionTrue {
				return fmt.Errorf("condition = %v", c)
			}

			return nil
		}
	}
	eventually(t, "sw-a is synced", synced("site-a", "sw-a"))
	eventually(t, "sw-b is synced", synced("site-b", "sw-b"))
	const series = "comet_inventory_fleet_seconds_since_last_sync"
	eventually(t, "the sync is up to date", func() error {
		if got := h.gauge(series); got < 0 || got > 0.5 {
			return fmt.Errorf("%s = %v", series, got)
		}

		return nil
	})

	account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: cometv1alpha1.ManagedByFleetSync}}
	if err := h.sites["site-b"].Client.Delete(t.Context(), account); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the time since the last sync grows while Fleet is idle", func() error {
		if got := h.gauge(series); got < 3 {
			return fmt.Errorf("%s = %v, want at least 3", series, got)
		}

		return nil
	})

	h.fleet.device("sw-c", "switch-model", "facility-a", "rack-1")
	eventually(t, "the other site is still served", synced("site-a", "sw-c"))
	if got := h.gauge(series); got < 3 {
		t.Errorf("%s = %v after a pass that wrote to the other site, want it to keep growing", series, got)
	}
}
