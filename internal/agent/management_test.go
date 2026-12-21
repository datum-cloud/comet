// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	testingclock "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/pkg/gnmitest"
)

// iface is an entry of /interfaces with one subinterface.
func iface(name string, index int, family string, ips ...string) string {
	var addresses []string
	for _, ip := range ips {
		addresses = append(addresses, fmt.Sprintf(`{"ip": %q, "state": {"ip": %q}}`, ip, ip))
	}

	return fmt.Sprintf(`{"name": %q, "subinterfaces": {"subinterface": [{"index": %d, %q: {"addresses": {"address": [%s]}}}]}}`,
		name, index, family, strings.Join(addresses, ", "))
}

// instance is an entry of /network-instances that holds members by their id,
// interface and subinterface.
func instance(name, instanceType string, members ...string) string {
	var list []string
	for _, id := range members {
		name, index, _ := strings.Cut(id, ".")
		list = append(list, fmt.Sprintf(`{"id": %q, "config": {"id": %q, "interface": %q, "subinterface": %s}}`, id, id, name, index))
	}

	return fmt.Sprintf(`{"name": %q, "config": {"name": %q, "type": "openconfig-network-instance-types:%s"}, "interfaces": {"interface": [%s]}}`,
		name, name, instanceType, strings.Join(list, ", "))
}

// elementConfig is a config tree with the interfaces and network instances.
func elementConfig(interfaces, instances []string) string {
	return fmt.Sprintf(`{%s, "interfaces": {"interface": [%s]}, "network-instances": {"network-instance": [%s]}}`,
		strings.TrimSuffix(strings.TrimPrefix(chassisConfig, "{"), "}"), strings.Join(interfaces, ", "), strings.Join(instances, ", "))
}

// connectedAt is a session whose connection reached addr. The fake target
// listens on 127.0.0.1 only.
type connectedAt struct {
	*gnmi.Session
	addr netip.Addr
}

func (c connectedAt) RemoteAddr() netip.Addr { return c.addr }

// stateOnly is a session to an element that has no config for the network
// instance name. The fake target does not tell config from state.
type stateOnly struct {
	*gnmi.Session
	name string
}

func (s stateOnly) NetworkInstances(ctx context.Context, named []string) ([]gnmi.NetworkInstance, error) {
	instances, err := s.Session.NetworkInstances(ctx, named)
	if slices.Contains(named, s.name) {
		return instances, err
	}

	return slices.DeleteFunc(instances, func(i gnmi.NetworkInstance) bool { return i.Name == s.name }), err
}

// testPassword is what dialTarget's session logs in with.
const testPassword = "not-a-real-password"

func dialTarget(t *testing.T, initialConfig string) (*gnmi.Session, *gnmitest.Target) {
	t.Helper()
	ca, err := gnmitest.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{ca: ca, config: initialConfig}
	f.startTarget(t, testSerial)
	reach := f.resolved(t).GNMI
	session, err := gnmi.Dial(t.Context(), gnmi.Config{
		Addresses: reach.Addresses, Port: reach.Port, RootCAs: ca.Pool(), Certificate: f.issue(t, ca, "agent"),
		Username: "test-user", Password: testPassword,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)

	return session, f.target
}

func TestCheckOutOfBand(t *testing.T) {
	const (
		mgmt0    = "/interfaces/interface[name=mgmt0]"
		mgmtVRF  = "/network-instances/network-instance[name=mgmt]"
		passed   = cometv1alpha1.ReasonManagementOutOfBand
		inBand   = cometv1alpha1.ReasonInBandManagement
		notFound = cometv1alpha1.ReasonManagementAddressNotFound
	)
	list := func(s ...string) []string { return s }
	mgmtInstance := instance("mgmt", "L3VRF", "mgmt0.0")
	emptyDefault := instance("default", "DEFAULT_INSTANCE", "eth1.0")

	for name, tc := range map[string]struct {
		interfaces, instances []string
		// addr is the address the session reached. Default: 127.0.0.1, which
		// it really did.
		addr       string
		never      []string
		wantReason string
		wantText   string
	}{
		"out of band": {
			list(iface("mgmt0", 0, "ipv4", "127.0.0.1"), iface("eth1", 0, "ipv4", "192.0.2.1")), list(emptyDefault, mgmtInstance),
			"", list(mgmt0, mgmtVRF), passed, `"mgmt0"`,
		},
		"a second address of the interface": {
			list(iface("mgmt0", 0, "ipv4", "192.0.2.9", "127.0.0.1")), list(emptyDefault, mgmtInstance),
			"", list(mgmt0, mgmtVRF), passed, "",
		},
		"IPv6, spelled another way": {
			list(iface("mgmt0", 0, "openconfig-if-ip:ipv6", "fe80::1", "2001:0DB8:0:0::0010")), list(emptyDefault, mgmtInstance),
			"2001:db8::10", list(mgmt0, mgmtVRF), passed, "2001:db8::10",
		},
		"IPv6 on an owned interface": {
			list(iface("mgmt0", 0, "ipv4", "192.0.2.9"), iface("eth1", 0, "ipv6", "2001:db8::10")), list(emptyDefault, mgmtInstance),
			"2001:db8::10", list(mgmt0), inBand, `"eth1"`,
		},
		"subinterface 100": {
			list(iface("mgmt0", 100, "ipv4", "127.0.0.1")), list(emptyDefault, instance("mgmt", "L3VRF", "mgmt0.100")),
			"", list(mgmt0, mgmtVRF), passed, "",
		},
		"subinterface 100, of which only 0 is in the instance": {
			list(iface("mgmt0", 100, "ipv4", "127.0.0.1")), list(emptyDefault, mgmtInstance),
			"", list(mgmt0), inBand, "no network instance",
		},
		"subinterface 100 in the default instance": {
			list(iface("mgmt0", 100, "ipv4", "127.0.0.1")), list(instance("default", "DEFAULT_INSTANCE", "mgmt0.100"), mgmtInstance),
			"", list(mgmt0), inBand, "default network instance",
		},
		"an owned interface": {
			list(iface("eth1", 0, "ipv4", "127.0.0.1")), list(instance("mgmt", "L3VRF", "eth1.0")),
			"", list(mgmt0), inBand, `"eth1", which is under none of the platform's neverOwnedPaths`,
		},
		"in the default instance": {
			list(iface("mgmt0", 0, "ipv4", "127.0.0.1")), list(instance("default", "L3VRF", "mgmt0.0")),
			"", list(mgmt0), inBand, `in the default network instance "default"`,
		},
		"in the default instance by its type": {
			list(iface("mgmt0", 0, "ipv4", "127.0.0.1")), list(instance("global", "DEFAULT_INSTANCE", "mgmt0.0")),
			"", list(mgmt0), inBand, `in the default network instance "global"`,
		},
		"in no instance": {
			list(iface("mgmt0", 0, "ipv4", "127.0.0.1")), list(emptyDefault),
			"", list(mgmt0), inBand, "no network instance",
		},
		"on two interfaces, one of them owned": {
			list(iface("mgmt0", 0, "ipv4", "127.0.0.1"), iface("eth1", 0, "ipv4", "127.0.0.1")), list(instance("mgmt", "L3VRF", "mgmt0.0", "eth1.0")),
			"", list(mgmt0, mgmtVRF), inBand, `"eth1"`,
		},
		"in an owned instance": {
			list(iface("mgmt0", 0, "ipv4", "127.0.0.1")), list(emptyDefault, mgmtInstance),
			"", list(mgmt0), inBand, `in network instance "mgmt", which is under none of the platform's neverOwnedPaths`,
		},
		"in two instances, one of them owned": {
			list(iface("mgmt0", 0, "ipv4", "127.0.0.1")), list(emptyDefault, mgmtInstance, instance("shared", "L3VRF", "mgmt0.0")),
			"", list(mgmt0, mgmtVRF), inBand, `in network instance "shared"`,
		},
		"in two never-owned instances": {
			list(iface("mgmt0", 0, "ipv4", "127.0.0.1")), list(emptyDefault, mgmtInstance, instance("shared", "L3VRF", "mgmt0.0")),
			"", list(mgmt0, mgmtVRF, "/network-instances/network-instance[name=shared]"), passed, "",
		},
		"every instance never owned": {
			list(iface("mgmt0", 0, "ipv4", "127.0.0.1")), list(emptyDefault, mgmtInstance),
			"", list(mgmt0, "/network-instances/network-instance[name=*]"), passed, "",
		},
		"in the default instance, with every instance never owned": {
			list(iface("mgmt0", 0, "ipv4", "127.0.0.1")), list(instance("default", "DEFAULT_INSTANCE", "mgmt0.0")),
			"", list(mgmt0, "/network-instances/network-instance[name=*]"), inBand, "default network instance",
		},
		"a never-owned path below the instance": {
			list(iface("mgmt0", 0, "ipv4", "127.0.0.1")), list(emptyDefault, mgmtInstance),
			"", list(mgmt0, mgmtVRF+"/interfaces"), inBand, `"mgmt"`,
		},
		"on no interface": {
			list(iface("mgmt0", 0, "ipv4", "192.0.2.9")), list(emptyDefault, mgmtInstance),
			"", list(mgmt0), notFound, "127.0.0.1",
		},
		"no never-owned path": {
			list(iface("mgmt0", 0, "ipv4", "127.0.0.1")), list(emptyDefault, mgmtInstance),
			"", nil, inBand, "no neverOwnedPaths",
		},
		"a never-owned path below the interface": {
			list(iface("mgmt0", 0, "ipv4", "127.0.0.1")), list(emptyDefault, mgmtInstance),
			"", list(mgmt0 + "/subinterfaces"), inBand, "neverOwnedPaths",
		},
		"every interface never owned": {
			list(iface("mgmt0", 0, "ipv4", "127.0.0.1")), list(emptyDefault, mgmtInstance),
			"", list("/system", "/interfaces/interface[name=*]", mgmtVRF), passed, "",
		},
	} {
		t.Run(name, func(t *testing.T) {
			session, target := dialTarget(t, elementConfig(tc.interfaces, tc.instances))
			var element managedElement = session
			if tc.addr != "" {
				element = connectedAt{session, netip.MustParseAddr(tc.addr)}
			}
			got, err := checkOutOfBand(t.Context(), element, tc.never)
			if err != nil {
				t.Fatal(err)
			}
			if got.reason != tc.wantReason || (got.status == metav1.ConditionTrue) != (tc.wantReason == passed) || !strings.Contains(got.message, tc.wantText) {
				t.Errorf("outcome = %+v, want reason %s and a message with %q", got, tc.wantReason, tc.wantText)
			}
			if n := len(target.SetRequests()); n != 0 {
				t.Errorf("the target received %d Sets, want none", n)
			}
		})
	}

	// The session reads an instance without config only if it is named.
	t.Run("an instance in state only", func(t *testing.T) {
		session, _ := dialTarget(t, elementConfig(list(iface("mgmt0", 0, "ipv4", "127.0.0.1")), list(emptyDefault, mgmtInstance)))
		for never, want := range map[string]string{mgmtVRF: passed, "/network-instances/network-instance[name=*]": inBand} {
			got, err := checkOutOfBand(t.Context(), stateOnly{session, "mgmt"}, list(mgmt0, never))
			if err != nil || got.reason != want {
				t.Errorf("outcome with %s = %+v, %v, want reason %s", never, got, err, want)
			}
		}
	})

	t.Run("the message is bounded and redacted", func(t *testing.T) {
		name := "vrf-" + testPassword + "-" + strings.Repeat("x", 5000)
		session, _ := dialTarget(t, elementConfig(list(iface("mgmt0", 0, "ipv4", "127.0.0.1")), list(emptyDefault, instance(name, "L3VRF", "mgmt0.0"))))
		got, err := checkOutOfBand(t.Context(), session, list(mgmt0))
		if err != nil {
			t.Fatal(err)
		}
		if got.reason != inBand || !strings.Contains(got.message, `in network instance "vrf-[redacted]-xxx`) || strings.Contains(got.message, testPassword) || len(got.message) > 1024 {
			t.Errorf("outcome = %+v, want a short message that names the instance without the password", got)
		}
	})

	t.Run("a failed read is an error", func(t *testing.T) {
		session, _ := dialTarget(t, elementConfig(nil, nil))
		session.Close()
		if got, err := checkOutOfBand(t.Context(), session, []string{mgmt0}); err == nil {
			t.Errorf("outcome = %+v, want an error", got)
		}
	})
}

// hungChecks is a check reconciler for elements hung-<n> and quick. The check
// of a hung element ends only with its context.
type hungChecks struct {
	client.Client
	reconciler *checkReconciler
	// secrets holds what the elements' sessions were opened with.
	secrets secretReader
	// requests are the hung elements' and then quick's.
	requests []reconcile.Request
	// running counts the hung checks at this moment.
	running atomic.Int32
}

func newHungChecks(t *testing.T, clk *testingclock.FakeClock, hung int) *hungChecks {
	t.Helper()
	f, want := offline(t, testingclock.NewFakeClock(time.Unix(1700000000, 0)), testSerial)
	scheme := runtime.NewScheme()
	if err := cometv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	platform := &cometv1alpha1.Platform{ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: "platform-1", UID: "uid-1"}}
	objects := []client.Object{platform}
	h := &hungChecks{secrets: secretReader{f.key.Name: {"ca.crt": want.caBundle, corev1.TLSCertKey: want.certificate, corev1.TLSPrivateKeyKey: want.key}}}
	for i := range hung + 1 {
		name := fmt.Sprintf("hung-%d", i)
		if i == hung {
			name = "quick"
		}
		// The check tells the hung elements by their never-owned paths, so
		// the quick one has a platform of its own.
		e := &cometv1alpha1.NetworkElement{ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: name}, Spec: cometv1alpha1.NetworkElementSpec{Site: testSite, Serial: testSerial}}
		e.Status.Resolved = f.resolved(t)
		e.Status.Resolved.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: "platform-1"}
		// What an earlier session gave.
		setCondition(e, cometv1alpha1.NetworkElementOutOfBandManagement, metav1.ConditionTrue, cometv1alpha1.ReasonManagementOutOfBand, "earlier")
		if name == "quick" {
			e.Status.Conditions = nil
			quick := platform.DeepCopy()
			quick.Name, quick.UID, quick.Spec.NeverOwnedPaths = "platform-2", "uid-2", []string{"/quick"}
			published, err := convertDeclaration(testDeclaration("router-os"))
			if err != nil {
				t.Fatal(err)
			}
			quick.Spec.SemanticsVersion, quick.Status.Declaration = published.SemanticsVersion, published
			objects = append(objects, quick)
			e.Status.Resolved.PlatformRef.Name = quick.Name
		}
		objects = append(objects, e)
		key := types.NamespacedName{Namespace: installNamespace, Name: name}
		h.requests = append(h.requests, reconcile.Request{NamespacedName: key})
		f.sessions.ensure(key, want)
		until(t, "the session is open", func() bool { _, ok := f.sessions.Get(key); return ok })
	}
	h.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&cometv1alpha1.NetworkElement{}).Build()
	h.reconciler = newCheckReconciler(networkElementReconciler{client: h.Client, secrets: h.secrets, sessions: f.sessions, site: testSite, namespace: installNamespace}, clk)
	h.reconciler.check = func(ctx context.Context, _ managedElement, never []string) (outcome, error) {
		if len(never) > 0 {
			return outcome{metav1.ConditionTrue, cometv1alpha1.ReasonManagementOutOfBand, "passed"}, nil
		}
		if n := h.running.Add(1); n > maxChecks {
			t.Errorf("%d checks run at once, want at most %d", n, maxChecks)
		}
		defer h.running.Add(-1)
		<-ctx.Done()

		return outcome{}, errors.New("gNMI call failed")
	}

	return h
}

func (h *hungChecks) outOfBand(t *testing.T, name string) *metav1.Condition {
	t.Helper()
	var e cometv1alpha1.NetworkElement
	if err := h.Get(t.Context(), types.NamespacedName{Namespace: installNamespace, Name: name}, &e); err != nil {
		t.Fatal(err)
	}
	for _, c := range e.Status.Conditions {
		if c.Type == cometv1alpha1.NetworkElementOutOfBandManagement {
			return &c
		}
	}

	return nil
}

// start runs the reconciler in a controller with its own options, and returns
// the controller's queue.
func (h *hungChecks) start(t *testing.T) workqueue.TypedRateLimitingInterface[reconcile.Request] {
	t.Helper()
	opts := h.reconciler.options()
	opts.Reconciler = h.reconciler
	opts.SkipNameValidation = ptr.To(true)
	c, err := controller.NewUnmanaged("checks", opts)
	if err != nil {
		t.Fatal(err)
	}
	queues := make(chan workqueue.TypedRateLimitingInterface[reconcile.Request], 1)
	if err := c.Watch(source.Func(func(_ context.Context, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		queues <- queue

		return nil
	})); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})

	return <-queues
}

func (h *hungChecks) quickPassed(t *testing.T) func() bool {
	t.Helper()

	return func() bool {
		got := h.outOfBand(t, "quick")

		return got != nil && got.Status == metav1.ConditionTrue
	}
}

// A result stands for one session, and only while the agent holds the element.
func TestCheckedOnce(t *testing.T) {
	h := newHungChecks(t, testingclock.NewFakeClock(time.Unix(1700000000, 0)), 0)
	calls := 0
	h.reconciler.check = func(context.Context, managedElement, []string) (outcome, error) {
		calls++

		return outcome{metav1.ConditionTrue, cometv1alpha1.ReasonManagementOutOfBand, "passed"}, nil
	}
	quick := h.requests[0]
	reconciled := func(wantCalls int) {
		t.Helper()
		if _, err := h.reconciler.Reconcile(t.Context(), quick); err != nil {
			t.Fatal(err)
		}
		if calls != wantCalls {
			t.Errorf("the element was checked %d times, want %d", calls, wantCalls)
		}
	}
	reconciled(1)
	reconciled(1)

	sessions := h.reconciler.elements.sessions
	first, _ := sessions.Get(quick.NamespacedName)
	want := sessions.workers[quick.NamespacedName].settings
	sessions.stop(quick.NamespacedName)
	reconciled(1)
	if got := h.outOfBand(t, "quick"); got.Status != metav1.ConditionUnknown || got.Reason != cometv1alpha1.ReasonNoSession {
		t.Errorf("condition without a session = %+v, want Unknown NoSession", got)
	}
	sessions.ensure(quick.NamespacedName, want)
	until(t, "there is another session", func() bool {
		s, ok := sessions.Get(quick.NamespacedName)

		return ok && s != first
	})
	reconciled(2)

	var e cometv1alpha1.NetworkElement
	if err := h.Get(t.Context(), quick.NamespacedName, &e); err != nil {
		t.Fatal(err)
	}
	e.Spec.Site = "site-b"
	if err := h.Update(t.Context(), &e); err != nil {
		t.Fatal(err)
	}
	reconciled(2)
	if n := len(h.reconciler.checked); n != 0 {
		t.Errorf("the agent keeps %d results of elements that left its site", n)
	}
}

// What the agent read on a session opened with other settings does not count,
// whichever way the element's settings changed.
func TestOldSession(t *testing.T) {
	moved := func(e *cometv1alpha1.NetworkElement) {
		// The first address still answers, so there can be a new session.
		e.Status.Resolved.GNMI.Addresses = []string{"127.0.0.1", "192.0.2.1"}
	}
	for name, change := range map[string]func(*hungChecks, *cometv1alpha1.NetworkElement){
		"spec": func(_ *hungChecks, e *cometv1alpha1.NetworkElement) {
			e.Generation, e.Status.ObservedGeneration = 2, 2
			moved(e)
		},
		"spec that is not resolved yet": func(_ *hungChecks, e *cometv1alpha1.NetworkElement) { e.Generation = 2 },
		"binding":                       func(_ *hungChecks, e *cometv1alpha1.NetworkElement) { moved(e) },
		"Secret": func(h *hungChecks, _ *cometv1alpha1.NetworkElement) {
			for _, data := range h.secrets {
				data[corev1.BasicAuthUsernameKey] = []byte("another")
			}
		},
		"Secret that is not valid": func(h *hungChecks, _ *cometv1alpha1.NetworkElement) {
			for _, data := range h.secrets {
				data[corev1.BasicAuthPasswordKey] = []byte("without a username")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHungChecks(t, testingclock.NewFakeClock(time.Unix(1700000000, 0)), 0)
			calls := 0
			h.reconciler.check = func(context.Context, managedElement, []string) (outcome, error) {
				calls++

				return outcome{metav1.ConditionTrue, cometv1alpha1.ReasonManagementOutOfBand, "passed"}, nil
			}
			key, sessions := h.requests[0].NamespacedName, h.reconciler.elements.sessions
			get := func() *cometv1alpha1.NetworkElement {
				t.Helper()
				var e cometv1alpha1.NetworkElement
				if err := h.Get(t.Context(), key, &e); err != nil {
					t.Fatal(err)
				}

				return &e
			}
			update := func(change func(*cometv1alpha1.NetworkElement)) {
				t.Helper()
				e := get()
				change(e)
				status := e.Status
				if err := h.Update(t.Context(), e); err != nil {
					t.Fatal(err)
				}
				e.Status = status
				if err := h.Status().Update(t.Context(), e); err != nil {
					t.Fatal(err)
				}
			}
			reconciled := func(status metav1.ConditionStatus, wantCalls int) *cometv1alpha1.NetworkElement {
				t.Helper()
				if _, err := h.reconciler.Reconcile(t.Context(), h.requests[0]); err != nil {
					t.Fatal(err)
				}
				e := get()
				for _, conditionType := range []string{cometv1alpha1.NetworkElementOutOfBandManagement, cometv1alpha1.NetworkElementPlatformSupported} {
					c := meta.FindStatusCondition(e.Status.Conditions, conditionType)
					if c == nil || c.Status != status || c.ObservedGeneration != e.Generation || status != metav1.ConditionTrue && c.Reason != cometv1alpha1.ReasonCheckPending {
						t.Fatalf("condition %s = %+v, want %s for generation %d", conditionType, c, status, e.Generation)
					}
				}
				if calls != wantCalls {
					t.Errorf("the element was checked %d times, want %d", calls, wantCalls)
				}

				return e
			}
			reconciled(metav1.ConditionTrue, 1)
			first, _ := sessions.Get(key)

			update(func(e *cometv1alpha1.NetworkElement) { change(h, e) })
			waiting := reconciled(metav1.ConditionUnknown, 1)
			// Its own write queues the element again, and must not lead to another.
			if again := reconciled(metav1.ConditionUnknown, 1); again.ResourceVersion != waiting.ResourceVersion {
				t.Error("the agent wrote the status again while it waits for a session")
			}

			update(func(e *cometv1alpha1.NetworkElement) {
				e.Status.ObservedGeneration = e.Generation
				moved(e)
			})
			for _, data := range h.secrets {
				data[corev1.BasicAuthUsernameKey] = []byte("another")
			}
			want, err := loadSettings(t.Context(), h.secrets, get())
			if err != nil {
				t.Fatal(err)
			}
			sessions.ensure(key, want)
			until(t, "there is another session", func() bool {
				s, ok := sessions.Get(key)

				return ok && s != first
			})
			reconciled(metav1.ConditionTrue, 2)
		})
	}
}

// A Secret that changes while the check reads the element makes its result one
// of an old session.
func TestSecretChangedDuringCheck(t *testing.T) {
	h := newHungChecks(t, testingclock.NewFakeClock(time.Unix(1700000000, 0)), 0)
	h.reconciler.check = func(context.Context, managedElement, []string) (outcome, error) {
		for _, data := range h.secrets {
			data[corev1.BasicAuthUsernameKey] = []byte("another")
		}

		return outcome{metav1.ConditionTrue, cometv1alpha1.ReasonManagementOutOfBand, "passed"}, nil
	}
	if _, err := h.reconciler.Reconcile(t.Context(), h.requests[0]); err != nil {
		t.Fatal(err)
	}
	if got := h.outOfBand(t, "quick"); got == nil || got.Status != metav1.ConditionUnknown || got.Reason != cometv1alpha1.ReasonCheckPending {
		t.Errorf("condition = %+v, want Unknown CheckPending", got)
	}
}

// Hung elements do not hold up another one: neither while there is a place
// left, nor, when they take every place, beyond the time limit.
func TestHungChecks(t *testing.T) {
	for name, hung := range map[string]int{"one place left": maxChecks - 1, "no place left": maxChecks} {
		t.Run(name, func(t *testing.T) {
			clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))
			h := newHungChecks(t, clk, hung)
			queue := h.start(t)
			for _, request := range h.requests[:hung] {
				queue.Add(request)
			}
			until(t, "every hung check runs", func() bool { return h.running.Load() == int32(hung) })
			queue.Add(h.requests[hung])

			if hung < maxChecks {
				until(t, "the other element is checked", h.quickPassed(t))
				// An earlier session's result does not stand meanwhile.
				if got := h.outOfBand(t, "hung-0"); got.Status != metav1.ConditionUnknown || got.Reason != cometv1alpha1.ReasonCheckPending {
					t.Errorf("condition of a hung element = %+v, want Unknown CheckPending before its time is up", got)
				}

				return
			}
			clk.Step(checkTimeout)
			until(t, "the other element is checked", h.quickPassed(t))
			until(t, "the hung element is reported", func() bool { return h.outOfBand(t, "hung-0").Reason != cometv1alpha1.ReasonCheckPending })
			got := h.outOfBand(t, "hung-0")
			if got.Status != metav1.ConditionUnknown || got.Reason != cometv1alpha1.ReasonGNMIFailed || !strings.Contains(got.Message, "timed out") {
				t.Errorf("condition of a hung element = %+v, want Unknown GNMIFailed for a timeout", got)
			}
		})
	}
}
