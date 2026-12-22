// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/protobuf/proto"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/testenv"
	"go.datum.net/comet/pkg/gnmitest"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// fakeProvider answers Describe with its declarations.
type fakeProvider struct {
	providerv1alpha1.UnimplementedProviderServer
	declarations []*providerv1alpha1.Declaration
}

func (p *fakeProvider) Describe(context.Context, *providerv1alpha1.DescribeRequest) (*providerv1alpha1.DescribeResponse, error) {
	return &providerv1alpha1.DescribeResponse{Declarations: p.declarations}, nil
}

// providerNet is the network that holds the providers' Services.
type providerNet struct {
	ca    *gnmitest.CA
	files providerFiles

	mu        sync.Mutex
	listeners map[string]string
}

func newProviderNet(t *testing.T) *providerNet {
	t.Helper()
	ca, err := gnmitest.NewCA()
	if err != nil {
		t.Fatal(err)
	}

	return &providerNet{ca: ca, files: writeProviderFiles(t, ca, ca), listeners: map[string]string{}}
}

// writeProviderFiles writes a client certificate that issuer signed, and
// trusted's CA certificate.
func writeProviderFiles(t *testing.T, issuer, trusted *gnmitest.CA) providerFiles {
	t.Helper()
	cert, err := issuer.Issue("comet-agent")
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}

		return path
	}

	return providerFiles{
		cert: write("tls.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})),
		key:  write("tls.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})),
		ca:   write("ca.crt", trusted.PEM()),
	}
}

// providers returns an agent's providers that dial through the network.
func (n *providerNet) providers(c clock.Clock) *providers {
	p := newProviders(n.files, 9443, c)
	p.dial = func(ctx context.Context, address string) (net.Conn, error) { return n.DialContext(ctx, "tcp", address) }

	return p
}

// DialContext connects to the provider whose Service has the address.
func (n *providerNet) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	n.mu.Lock()
	listener, ok := n.listeners[address]
	n.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("nothing listens on %s", address)
	}

	return (&net.Dialer{}).DialContext(ctx, network, listener)
}

// serve is serveProvider for a provider that only has declarations.
func (n *providerNet) serve(t *testing.T, name, certName string, declarations ...*providerv1alpha1.Declaration) (stop func()) {
	t.Helper()

	return n.serveProvider(t, name, certName, &fakeProvider{declarations: declarations})
}

// serveProvider runs a provider behind the Service name until the test ends
// or stop is called. Its certificate is for certName, or for the Service.
func (n *providerNet) serveProvider(t *testing.T, name, certName string, provider providerv1alpha1.ProviderServer) (stop func()) {
	t.Helper()
	host := name + "." + installNamespace + ".svc"
	if certName == "" {
		certName = host
	}
	cert, err := n.ca.Issue(certName)
	if err != nil {
		t.Fatal(err)
	}
	tlsConfig, err := providerv1alpha1.ServerTLSConfig(cert, n.ca.Pool())
	if err != nil {
		t.Fatal(err)
	}
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- providerv1alpha1.Serve(ctx, listener, provider, tlsConfig)
	}()
	address := net.JoinHostPort(host, "9443")
	n.mu.Lock()
	n.listeners[address] = listener.Addr().String()
	n.mu.Unlock()
	stop = sync.OnceFunc(func() {
		n.mu.Lock()
		delete(n.listeners, address)
		n.mu.Unlock()
		cancel()
		if err := <-done; err != nil {
			t.Errorf("provider: %v", err)
		}
	})
	t.Cleanup(stop)

	return stop
}

func testPlatform(name, provider, providerPlatform string) *cometv1alpha1.Platform {
	return &cometv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: name},
		Spec: cometv1alpha1.PlatformSpec{
			Provider:         provider,
			ProviderPlatform: providerPlatform,
			SemanticsVersion: "1.0.0",
			OwnedPaths:       []string{"/interfaces/interface[name=*]"},
			NeverOwnedPaths:  []string{"/interfaces/interface[name=mgmt0]", "/network-instances/network-instance[name=mgmt]"},
		},
	}
}

// testDeclaration declares the OS train that the fake target runs.
func testDeclaration(name string, coverage ...string) *providerv1alpha1.Declaration {
	return &providerv1alpha1.Declaration{
		Name:             name,
		SemanticsVersion: "1.0.0",
		OsTrains:         []string{"1.2.2", "1.2.3"},
		Coverage:         coverage,
		OwnablePaths:     []*gpb.Path{gnmitest.MustParsePath("/interfaces/interface[name=*]")},
		Transports:       []string{providerv1alpha1.TransportGNMI},
	}
}

// logs records the lines a JSON logger writes to it.
type logs struct {
	mu    sync.Mutex
	lines []string
}

func (l *logs) Write(line []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, string(line))

	return len(line), nil
}

// notPublished reports whether a line says that the platform has no
// declaration of the provider, and why.
func (l *logs) notPublished(platform, provider, reason string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	return slices.ContainsFunc(l.lines, func(line string) bool {
		return strings.Contains(line, `"declaration not published"`) && strings.Contains(line, fmt.Sprintf(`"platform":%q`, platform)) &&
			strings.Contains(line, fmt.Sprintf(`"provider":%q`, provider)) && strings.Contains(line, reason)
	})
}

func fakeClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := cometv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&cometv1alpha1.NetworkElement{}, &cometv1alpha1.Platform{}).Build()
}

func getPlatform(t *testing.T, c client.Client, name string) *cometv1alpha1.Platform {
	t.Helper()
	var p cometv1alpha1.Platform
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: installNamespace, Name: name}, &p); err != nil {
		t.Fatal(err)
	}

	return &p
}

func TestDeclarationDetails(t *testing.T) {
	want := testDeclaration("router-os", "Interface.spec.mtu", "Interface.spec.mtu")
	want.OwnablePaths = append(want.OwnablePaths, gnmitest.MustParsePath("/interfaces/interface[name=*]"))
	want.ElementModels = []string{"model-1"}
	want.GnmiCapabilities = &providerv1alpha1.GNMICapabilities{GnmiVersion: "0.10.0", Encodings: []gpb.Encoding{gpb.Encoding_JSON_IETF}, CommitConfirmed: true}
	want.ChangeClasses = []*providerv1alpha1.ChangeClassRule{
		{Path: gnmitest.MustParsePath("/interfaces/interface[name=*]/config/mtu"), Class: providerv1alpha1.ChangeClass_CHANGE_CLASS_INTERFACE_FLAP},
		{Path: gnmitest.MustParsePath("/system"), Class: providerv1alpha1.ChangeClass(99)},
	}
	want.Health = []*providerv1alpha1.HealthRule{{
		Subject:  providerv1alpha1.HealthSubject_HEALTH_SUBJECT_INTERFACE,
		Path:     gnmitest.MustParsePath("/interfaces/interface[name=*]/state/oper-status"),
		UpValues: []*gpb.TypedValue{{Value: &gpb.TypedValue_StringVal{StringVal: "UP"}}, {Value: &gpb.TypedValue_UintVal{UintVal: 1 << 63}}},
	}}
	want.UnusedPort = &providerv1alpha1.UnusedPortConfig{
		PortPath: gnmitest.MustParsePath("/interfaces/interface[name=*]"),
		Payload: &providerv1alpha1.Payload{Transport: providerv1alpha1.TransportGNMI, Body: &providerv1alpha1.Payload_Gnmi{Gnmi: &providerv1alpha1.GNMIPayload{
			SetRequest: &gpb.SetRequest{Replace: []*gpb.Update{{
				Path: &gpb.Path{},
				Val:  &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: []byte(`{"config": {"description": "<unused>", "enabled": false}}`)}},
			}}},
		}}},
	}

	// Published through an API server, which stores the details as an object.
	env := testenv.Start(t)
	createNamespace(t, env)
	platform := testPlatform("platform-1", "provider-1", "router-os")
	if err := env.Client.Create(t.Context(), platform); err != nil {
		t.Fatal(err)
	}
	published, err := publishable(platform, []*providerv1alpha1.Declaration{testDeclaration("switch-os"), want})
	if err != nil {
		t.Fatal(err)
	}
	r := &platformReconciler{client: env.Client, clock: clock.RealClock{}}
	if err := r.publish(t.Context(), platform, published); err != nil {
		t.Fatal(err)
	}
	stored := getPlatform(t, env.Client, "platform-1").Status.Declaration
	if !sameDeclaration(stored, published) {
		t.Errorf("the stored declaration %+v differs from the published one %+v", stored, published)
	}

	details, err := declarationDetails(stored)
	if err != nil {
		t.Fatal(err)
	}
	if len(details.GetHealth()) != 1 || !proto.Equal(details.GetHealth()[0], want.GetHealth()[0]) {
		t.Errorf("health = %v, want %v", details.GetHealth(), want.GetHealth())
	}
	if !proto.Equal(details.GetUnusedPort(), want.GetUnusedPort()) {
		t.Errorf("unused port = %v, want %v", details.GetUnusedPort(), want.GetUnusedPort())
	}
	// The rest, less what the API types.
	rest := proto.CloneOf(want)
	rest.Name, rest.SemanticsVersion, rest.Coverage, rest.OwnablePaths, rest.ChangeClasses = "", "", nil, nil, nil
	if !proto.Equal(details, rest) {
		t.Errorf("details = %v, want %v", details, rest)
	}

	if want := []string{"Interface.spec.mtu"}; !slices.Equal(stored.Coverage, want) {
		t.Errorf("coverage = %v, want %v", stored.Coverage, want)
	}
	if want := []string{"/interfaces/interface[name=*]"}; !slices.Equal(stored.OwnablePaths, want) {
		t.Errorf("ownablePaths = %v, want %v", stored.OwnablePaths, want)
	}
	if want := []cometv1alpha1.PlatformChangeClassRule{
		{Path: "/interfaces/interface[name=*]/config/mtu", Class: cometv1alpha1.PlatformChangeClassInterfaceFlap},
		{Path: "/system", Class: cometv1alpha1.PlatformChangeClassDisruptive},
	}; !slices.Equal(stored.ChangeClasses, want) {
		t.Errorf("changeClasses = %v, want %v", stored.ChangeClasses, want)
	}

	// The API server takes the largest declaration that is not refused. Its
	// coverage costs the most, because the managed fields repeat it.
	large := testDeclaration("router-os")
	for i := range maxDeclarationBytes / 1050 {
		large.Coverage = append(large.Coverage, fmt.Sprintf("Interface.spec.%04d%s", i, strings.Repeat("x", 1024)))
	}
	published, err = publishable(platform, []*providerv1alpha1.Declaration{large})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.publish(t.Context(), getPlatform(t, env.Client, "platform-1"), published); err != nil {
		t.Errorf("publish a declaration of nearly %d bytes: %v", maxDeclarationBytes, err)
	}
}

// A declaration that is not published is logged once per answer, and is no
// error, which would be retried.
func TestDeclarationRefused(t *testing.T) {
	large := testDeclaration("router-os")
	for i := range maxDeclarationBytes / 1000 {
		large.Coverage = append(large.Coverage, fmt.Sprintf("Interface.spec.%04d%s", i, strings.Repeat("x", 1024)))
	}
	other := testDeclaration("router-os")
	other.SemanticsVersion = "2.0.0"
	for name, tc := range map[string]struct {
		provider     string
		declarations []*providerv1alpha1.Declaration
		wantReason   string
	}{
		"oversized":         {"provider-1", []*providerv1alpha1.Declaration{large}, "over the limit of 524288"},
		"undeclared":        {"provider-1", []*providerv1alpha1.Declaration{testDeclaration("switch-os")}, "does not declare platform"},
		"declared twice":    {"provider-1", []*providerv1alpha1.Declaration{testDeclaration("router-os"), testDeclaration("router-os")}, "more than once"},
		"another semantics": {"provider-1", []*providerv1alpha1.Declaration{other}, "semantics version"},
		"no Service name":   {"provider-1.example.com:1/x", nil, errProviderName.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			platform := testPlatform("platform-1", tc.provider, "router-os")
			// What an earlier answer gave goes too.
			platform.Status.Declaration = &cometv1alpha1.PlatformDeclaration{SemanticsVersion: "1.0.0"}
			c := fakeClient(t, platform)
			providers := newProviders(providerFiles{}, 9443, clock.RealClock{})
			providers.workers["provider-1"] = &providerWorker{described: true, declarations: tc.declarations}
			r := &platformReconciler{client: c, providers: providers, namespace: installNamespace, clock: clock.RealClock{}}
			var l logs
			if _, err := r.Reconcile(log.IntoContext(t.Context(), zap.New(zap.WriteTo(&l))), providerRequest(tc.provider)); err != nil {
				t.Errorf("error = %v, want none", err)
			}
			if got := getPlatform(t, c, "platform-1").Status.Declaration; got != nil {
				t.Errorf("declaration has semantics version %q, want no declaration", got.SemanticsVersion)
			}
			if !l.notPublished("platform-1", tc.provider, tc.wantReason) || len(l.lines) != 1 {
				t.Errorf("log = %q, want one line with the platform, the provider and %q", l.lines, tc.wantReason)
			}
			if tc.wantReason == errProviderName.Error() && len(providers.workers) != 1 {
				t.Error("the agent calls a provider whose name is not a Service name")
			}
		})
	}
}

// The agent calls Describe on each new connection.
func TestProviderReconnect(t *testing.T) {
	clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))
	n := newProviderNet(t)
	providers := n.providers(clk)
	c := fakeClient(t, testPlatform("platform-1", "provider-1", "router-os"))
	r := &platformReconciler{client: c, providers: providers, namespace: installNamespace, clock: clk}
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	requests := func(_ context.Context, provider string) []reconcile.Request {
		return []reconcile.Request{providerRequest(provider)}
	}
	if err := providers.source(requests).Start(t.Context(), queue); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = providers.Start(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done; queue.ShutDown() })
	reconciled := func() *cometv1alpha1.Platform {
		t.Helper()
		request, _ := queue.Get()
		defer queue.Done(request)
		if _, err := r.Reconcile(t.Context(), request); err != nil {
			t.Fatal(err)
		}

		return getPlatform(t, c, "platform-1")
	}
	reconnect := func() {
		t.Helper()
		until(t, "the worker waits", clk.HasWaiters)
		clk.Step(2 * backoffMax)
	}

	stop := n.serve(t, "provider-1", "", testDeclaration("router-os", "Interface.spec.mtu"))
	queue.Add(providerRequest("provider-1"))
	if got := reconciled(); got.Status.Declaration != nil {
		t.Errorf("declaration = %+v before the provider answered, want none", got.Status.Declaration)
	}
	first := reconciled()
	if first.Status.Declaration == nil || !slices.Equal(first.Status.Declaration.Coverage, []string{"Interface.spec.mtu"}) {
		t.Fatalf("declaration = %+v, want the provider's", first.Status.Declaration)
	}

	// A provider that is down keeps its declaration.
	stop()
	until(t, "the worker waits", clk.HasWaiters)
	queue.Add(providerRequest("provider-1"))
	if got := reconciled(); got.ResourceVersion != first.ResourceVersion {
		t.Errorf("the platform was written while its provider is down: %+v", got.Status.Declaration)
	}

	// The same content again writes nothing.
	stop = n.serve(t, "provider-1", "", testDeclaration("router-os", "Interface.spec.mtu"))
	reconnect()
	if got := reconciled(); got.ResourceVersion != first.ResourceVersion {
		t.Error("the platform was written with an unchanged declaration")
	}

	stop()
	stop = n.serve(t, "provider-1", "", testDeclaration("router-os", "VLAN.spec.vlanID"))
	reconnect()
	got := reconciled().Status.Declaration
	if got == nil || !slices.Equal(got.Coverage, []string{"VLAN.spec.vlanID"}) || !got.PublishedTime.After(first.Status.Declaration.PublishedTime.Time) {
		t.Errorf("declaration = %+v, want the new one with a new time", got)
	}

	stop()
	other := testDeclaration("router-os")
	other.SemanticsVersion = "2.0.0"
	n.serve(t, "provider-1", "", other)
	reconnect()
	if got := reconciled().Status.Declaration; got != nil {
		t.Errorf("declaration = %+v after the provider moved to another semantics version, want none", got)
	}

	// No platform names the provider any more.
	if err := c.Delete(t.Context(), getPlatform(t, c, "platform-1")); err != nil {
		t.Fatal(err)
	}
	queue.Add(providerRequest("provider-1"))
	request, _ := queue.Get()
	if _, err := r.Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if len(providers.workers) != 0 {
		t.Error("the agent still calls a provider that no platform names")
	}
}

func TestProviderRefused(t *testing.T) {
	n := newProviderNet(t)
	n.serve(t, "provider-1", "", testDeclaration("router-os"))
	n.serve(t, "provider-2", "provider-1."+installNamespace+".svc", testDeclaration("router-os"))
	other, err := gnmitest.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	describe := func(name string, files providerFiles) error {
		p := n.providers(clock.RealClock{})
		p.files = files
		conn, _, err := p.describe(t.Context(), name)
		if err == nil {
			_ = conn.client.Close()
		}

		return err
	}

	if err := describe("provider-1", n.files); err != nil {
		t.Errorf("a provider with a right certificate: %v", err)
	}
	for name, tc := range map[string]struct {
		provider string
		files    providerFiles
		want     string
	}{
		"provider of another CA":         {"provider-1", writeProviderFiles(t, n.ca, other), "unknown authority"},
		"client certificate of other CA": {"provider-1", writeProviderFiles(t, other, n.ca), ""},
		"certificate of another Service": {"provider-2", n.files, "provider-2." + installNamespace + ".svc"},
		"no CA file":                     {"provider-1", providerFiles{cert: n.files.cert, key: n.files.key, ca: n.files.key}, "holds no certificate"},
	} {
		if err := describe(tc.provider, tc.files); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want one with %q", name, err, tc.want)
		}
	}
	if _, _, err := n.providers(clock.RealClock{}).ensure("provider-1.other"); !errors.Is(err, errProviderName) {
		t.Errorf("a name with a dot: error = %v, want errProviderName", err)
	}
}
