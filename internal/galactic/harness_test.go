// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package galactic

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	eventsv1 "k8s.io/api/events/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	galacticv1alpha1 "go.datum.net/galactic/api/network/v1alpha1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/testenv"
)

const (
	// installNS is comet's installation namespace, and fabricNS the namespace
	// of the Galactic objects.
	installNS = "comet-system"
	fabricNS  = "fabric"

	// moduleUser is the identity comet-galactic runs as. It is bound to the
	// roles in config/rbac/galactic_role.yaml and nothing else.
	moduleUser = "comet-galactic-test"

	routingDomain = "fabric-domain"
	cell          = "cell-a"
	elementCell   = "elements"
	transport     = "fabric"
	memberASN     = 64512
	elementASN    = 64999
)

// galacticCRDs returns the module directory of the Galactic version in go.mod
// and its CRD directory.
func galacticCRDs(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "go.datum.net/galactic").Output()
	if err != nil {
		t.Fatalf("find the Galactic module: %v", err)
	}
	dir := filepath.Join(strings.TrimSpace(string(out)), "config", "crd")
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}

	return dir
}

// galacticCRDFiles are the CRDs the module reads, so the envtest API server
// serves only what the tests use.
func galacticCRDFiles(t *testing.T) []string {
	t.Helper()
	dir := galacticCRDs(t)
	var files []string
	for _, plural := range []string{"fabrictopologies", "fabricendpoints", "bgprouters", "bgppeerprofiles"} {
		files = append(files, filepath.Join(dir, "galactic.datumapis.com_"+plural+".yaml"))
	}

	return files
}

// harness is an API server with Galactic's CRDs, and comet-galactic running
// against it as moduleUser.
type harness struct {
	t   *testing.T
	env *testenv.Env

	// c is the test's own client, an administrator that knows both APIs.
	c      client.Client
	scheme *runtime.Scheme

	stop func()
}

func newScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme, cometv1alpha1.AddToScheme, galacticv1alpha1.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}

	return s
}

// startAPI starts the API server and binds moduleUser to the generated role,
// without starting the module.
func startAPI(t *testing.T) *harness {
	t.Helper()
	env := testenv.Start(t, testenv.WithCRDPaths(galacticCRDFiles(t)...))
	h := &harness{t: t, env: env, scheme: newScheme(t)}
	c, err := client.New(env.Config, client.Options{Scheme: h.scheme})
	if err != nil {
		t.Fatal(err)
	}
	h.c = c
	for _, ns := range []string{installNS, fabricNS} {
		h.create(&unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": ns},
		}})
	}
	h.bindRole()

	return h
}

// start is startAPI, and runs the module.
func start(t *testing.T) *harness {
	t.Helper()
	h := startAPI(t)
	h.run()

	return h
}

// bindRole creates the roles that `task generate` wrote for the module, and
// binds moduleUser to each.
func (h *harness) bindRole() {
	h.t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "galactic_role.yaml"))
	if err != nil {
		h.t.Fatal(err)
	}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	roles := 0
	for {
		u := &unstructured.Unstructured{}
		if err := decoder.Decode(&u.Object); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			h.t.Fatal(err)
		}
		if len(u.Object) == 0 {
			continue
		}
		roles++
		h.create(u)
		binding := &unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"name": u.GetName() + "-test", "namespace": u.GetNamespace()},
			"roleRef":  map[string]any{"apiGroup": rbacv1.GroupName, "kind": u.GetKind(), "name": u.GetName()},
			"subjects": []any{map[string]any{"apiGroup": rbacv1.GroupName, "kind": "User", "name": moduleUser}},
		}}
		binding.SetAPIVersion("rbac.authorization.k8s.io/v1")
		if u.GetKind() == "ClusterRole" {
			binding.SetKind("ClusterRoleBinding")
			binding.SetNamespace("")
		} else {
			binding.SetKind("RoleBinding")
		}
		h.create(binding)
	}
	if roles != 2 {
		h.t.Fatalf("galactic_role.yaml holds %d roles, want a ClusterRole and a Role", roles)
	}
}

// run starts the module as moduleUser, on a scheme without Galactic's kinds,
// which Setup must add.
func (h *harness) run() {
	h.t.Helper()
	cfg := rest.CopyConfig(h.env.Config)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: moduleUser}
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, cometv1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			h.t.Fatal(err)
		}
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		// Controller names are unique per process, and more than one test
		// runs the module.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		h.t.Fatal(err)
	}
	if err := Setup(mgr, &Config{InstallationNamespace: installNS}); err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	var once sync.Once
	h.stop = func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				h.t.Errorf("manager: %v", err)
			}
		})
	}
	// Before the cleanup that stops the API server.
	h.t.Cleanup(h.stop)
}

func (h *harness) create(obj client.Object) {
	h.t.Helper()
	if err := h.c.Create(h.t.Context(), obj); err != nil {
		h.t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
	}
}

// eventually retries check until it passes, and fails the test with its last
// error after the deadline.
func eventually(t *testing.T, check func() error) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// consistently fails the test if check stops passing within a few seconds,
// which is long enough for the module to act on what was just written.
func consistently(t *testing.T, check func() error) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err := check(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// router creates a member router and its endpoint record, in cell-a.
func (h *harness) router(name, v4, v6 string, labels map[string]string) {
	h.t.Helper()
	h.create(&galacticv1alpha1.BGPRouter{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: fabricNS},
		Spec: galacticv1alpha1.BGPRouterSpec{
			RouterClassName: ptr.To("fabric-frr"),
			Plane:           ptr.To(galacticv1alpha1.BGPRoutingPlaneUnderlay),
			TargetRef:       galacticv1alpha1.TargetRef{Kind: "Node", Name: "node-" + name},
			LocalASN:        memberASN,
			RouterID:        "192.0.2." + strings.TrimPrefix(v4, "198.51.100."),
			AddressFamilies: []galacticv1alpha1.AddressFamily{
				{AFI: galacticv1alpha1.AFIIPv4, SAFI: galacticv1alpha1.SAFIUnicast},
				{AFI: galacticv1alpha1.AFIIPv6, SAFI: galacticv1alpha1.SAFIUnicast},
			},
		},
	})
	h.endpoint(name+"-ep", cell, name, v4, v6, memberASN, labels, nil)
}

// endpoint creates a FabricEndpoint record on the fabric transport.
func (h *harness) endpoint(name, endpointCell, router, v4, v6 string, asn int64, labels, annotations map[string]string) *galacticv1alpha1.FabricEndpoint {
	h.t.Helper()
	ep := &galacticv1alpha1.FabricEndpoint{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: fabricNS, Labels: labels, Annotations: annotations},
		Spec: galacticv1alpha1.FabricEndpointSpec{
			RoutingDomain: routingDomain, Cell: endpointCell, Transport: transport, ASN: asn,
			RouterRef: galacticv1alpha1.LocalObjectRef{Name: router},
		},
	}
	if v4 != "" {
		ep.Spec.Addresses.IPv4 = ptr.To(v4)
	}
	if v6 != "" {
		ep.Spec.Addresses.IPv6 = ptr.To(v6)
	}
	h.create(ep)

	return ep
}

// element creates the endpoint record of a network element, annotated with
// the element's name. No Galactic topology generates for its cell.
func (h *harness) element(name, v4, v6 string, labels map[string]string) *galacticv1alpha1.FabricEndpoint {
	h.t.Helper()

	return h.endpoint(name+"-ep", elementCell, name+"-router", v4, v6, elementASN, labels,
		map[string]string{ElementAnnotation: name})
}

// topology creates cell-a's topology, with m1 and m2 as members.
func (h *harness) topology(mutate func(*galacticv1alpha1.FabricTopologySpec)) *galacticv1alpha1.FabricTopology {
	h.t.Helper()
	topology := &galacticv1alpha1.FabricTopology{
		ObjectMeta: metav1.ObjectMeta{Name: "topology", Namespace: fabricNS},
		Spec: galacticv1alpha1.FabricTopologySpec{
			RoutingDomain: routingDomain, Cell: cell,
			Members: galacticv1alpha1.FabricTopologyMembers{Routers: []galacticv1alpha1.LocalObjectRef{{Name: "m1"}, {Name: "m2"}}},
		},
	}
	mutate(&topology.Spec)
	h.create(topology)

	return topology
}

// fabricLabels select every endpoint of a test.
var fabricLabels = map[string]string{"fabric": "yes"}

func fabricSelector() metav1.LabelSelector {
	return metav1.LabelSelector{MatchLabels: fabricLabels}
}

func ipv4Only() []galacticv1alpha1.FabricSessionFamily {
	return []galacticv1alpha1.FabricSessionFamily{galacticv1alpha1.FabricSessionFamilyIPv4}
}

// neighborName is the name the module gives the element's neighbor toward the
// address.
func neighborName(element, address string) string {
	return objectName(element, addressToken(netip.MustParseAddr(address)))
}

// neighbors lists the BGPNeighbors in the installation namespace by address.
func (h *harness) neighbors() (map[string]*cometv1alpha1.BGPNeighbor, error) {
	var list cometv1alpha1.BGPNeighborList
	if err := h.c.List(h.t.Context(), &list, client.InNamespace(installNS)); err != nil {
		return nil, err
	}
	out := map[string]*cometv1alpha1.BGPNeighbor{}
	for i := range list.Items {
		address := list.Items[i].Spec.Address
		if out[address] != nil {
			return nil, fmt.Errorf("two neighbors toward %s", address)
		}
		out[address] = &list.Items[i]
	}

	return out, nil
}

// waitNeighbors waits until there are exactly the neighbors toward the given
// addresses, and returns them by address.
func (h *harness) waitNeighbors(addresses ...string) map[string]*cometv1alpha1.BGPNeighbor {
	h.t.Helper()
	var got map[string]*cometv1alpha1.BGPNeighbor
	eventually(h.t, func() error {
		var err error
		if got, err = h.neighbors(); err != nil {
			return err
		}
		if len(got) != len(addresses) {
			return fmt.Errorf("neighbors toward %v, want %v", keys(got), addresses)
		}
		for _, a := range addresses {
			if got[a] == nil {
				return fmt.Errorf("no neighbor toward %s, have %v", a, keys(got))
			}
		}

		return nil
	})

	return got
}

func keys(m map[string]*cometv1alpha1.BGPNeighbor) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}

	return out
}

// events returns the events with the reason about the object, in any
// namespace.
func (h *harness) events(reason, kind, name string) ([]eventsv1.Event, error) {
	var list eventsv1.EventList
	if err := h.c.List(h.t.Context(), &list); err != nil {
		return nil, err
	}
	var out []eventsv1.Event
	for _, e := range list.Items {
		if e.Reason == reason && e.Regarding.Kind == kind && e.Regarding.Name == name {
			out = append(out, e)
		}
	}

	return out, nil
}

// waitEvent waits for an event with the reason about the object, whose note
// holds every word, and returns it.
func (h *harness) waitEvent(reason, kind, name string, words ...string) eventsv1.Event {
	h.t.Helper()
	var found eventsv1.Event
	eventually(h.t, func() error {
		list, err := h.events(reason, kind, name)
		if err != nil {
			return err
		}
		for _, e := range list {
			ok := true
			for _, w := range words {
				ok = ok && strings.Contains(e.Note, w)
			}
			if ok {
				found = e

				return nil
			}
		}

		return fmt.Errorf("no %s event about %s %s naming %v, have %d with that reason", reason, kind, name, words, len(list))
	})

	return found
}

func condition(n *cometv1alpha1.BGPNeighbor, conditionType string) *metav1.Condition {
	return meta.FindStatusCondition(n.Status.Conditions, conditionType)
}
