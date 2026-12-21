// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package platformtest

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"go.datum.net/comet/pkg/platformtest/internal/testprovider"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

const fixtures = "testdata"

func neverOwned() map[string][]*gnmi.Path {
	return map[string][]*gnmi.Path{
		testprovider.Platform: MustParsePaths("/interfaces/interface[name=mgmt0]", "/system/aaa"),
	}
}

// recorder stands in for *testing.T: it records each failure under the
// subtest it happened in instead of failing.
type recorder struct {
	ctx  context.Context
	name string
	log  *failureLog
}

type failureLog struct {
	mu       sync.Mutex
	failures []string // "<subtest path>: <message>"
	ran      []string // every subtest path entered
}

func (r *recorder) Helper()                  {}
func (r *recorder) Context() context.Context { return r.ctx }

func (r *recorder) Errorf(format string, args ...any) {
	r.log.mu.Lock()
	defer r.log.mu.Unlock()
	r.log.failures = append(r.log.failures, r.name+": "+fmt.Sprintf(format, args...))
}

func (r *recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	runtime.Goexit()
}

func (r *recorder) Run(name string, f func(t tb)) bool {
	child := &recorder{ctx: r.ctx, name: strings.TrimPrefix(r.name+"/"+name, "/"), log: r.log}
	r.log.mu.Lock()
	r.log.ran = append(r.log.ran, child.name)
	before := len(r.log.failures)
	r.log.mu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f(child)
	}()
	<-done
	r.log.mu.Lock()
	defer r.log.mu.Unlock()
	return len(r.log.failures) == before
}

// record runs the kit against client and returns its failures.
func record(t *testing.T, client providerv1alpha1.ProviderClient, dir string, never map[string][]*gnmi.Path) *failureLog {
	t.Helper()
	log := &failureLog{}
	root := &recorder{ctx: t.Context(), log: log}
	root.Run("", func(t tb) { run(t, client, dir, never) })
	return log
}

// failedChecks returns the top-level check of each failure, sorted and
// without repeats.
func (l *failureLog) failedChecks() []string {
	var out []string
	for _, f := range l.failures {
		name, _, _ := strings.Cut(f, ":")
		check, _, _ := strings.Cut(name, "/")
		out = append(out, check)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// bufconnClient serves p in process and returns a client for it.
func bufconnClient(t *testing.T, p providerv1alpha1.ProviderServer) providerv1alpha1.ProviderClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	providerv1alpha1.RegisterProviderServer(srv, p)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return providerv1alpha1.NewClient(conn)
}

// unixClient serves p with providerv1alpha1.Serve on a Unix socket, as a
// provider binary would, and dials it.
func unixClient(t *testing.T, p providerv1alpha1.ProviderServer) providerv1alpha1.ProviderClient {
	t.Helper()
	dir, err := os.MkdirTemp("", "platformtest")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "provider.sock")
	lis, err := providerv1alpha1.ListenUnix(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- providerv1alpha1.Serve(ctx, lis, p, nil) }()
	t.Cleanup(func() {
		cancel()
		if err := <-served; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	client, err := providerv1alpha1.Dial("unix://"+sock, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// TestConformingProvider runs the kit through its public entry point
// against the conforming test provider, served on a Unix socket.
func TestConformingProvider(t *testing.T) {
	Run(t, unixClient(t, testprovider.New(testprovider.Conforming)), fixtures, neverOwned())
}

// TestConformingProviderRunsEveryCheck checks that the conforming provider
// passes because every check ran, not because one was skipped.
func TestConformingProviderRunsEveryCheck(t *testing.T) {
	log := record(t, bufconnClient(t, testprovider.New(testprovider.Conforming)), fixtures, neverOwned())
	if len(log.failures) > 0 {
		t.Fatalf("conforming provider failed:\n%s", strings.Join(log.failures, "\n"))
	}
	want := []string{
		"ImportCompileParity/router-os/1.0/basic",
		"UncoveredFieldRefusal/router-os/1.0/speed",
		"NeverOwnedPathRefusal/router-os/1.0/management",
		"NeverOwnedPathRefusal/router-os/1.0/valid/basic",
		"NormalizeIdempotence/router-os/1.0/valid/basic",
		"NormalizeIdempotence/router-os/1.0/normalize/unsorted",
		"Determinism/router-os/1.0/Describe",
		"Determinism/router-os/1.0/basic",
		"SchemaRefusal/router-os/1.0/out-of-range/mtu",
		"SchemaRefusal/router-os/1.0/missing-mandatory/prefix",
		"SchemaRefusal/router-os/1.0/dangling-reference/interface",
		"DeclarationConsistency/router-os/1.0/valid/basic",
		"DeclarationConsistency/router-os/1.0/coverage",
		"DeclarationConsistency/router-os/1.0/uncovered/speed",
		"ImportRefusal/router-os/1.0/unmodelled",
	}
	for _, w := range want {
		if !slices.Contains(log.ran, w) {
			t.Errorf("subtest %s did not run; ran %q", w, log.ran)
		}
	}
	var top []string
	for _, r := range log.ran {
		if r != "" && !strings.Contains(r, "/") {
			top = append(top, r)
		}
	}
	if !slices.Equal(top, Checks()) {
		t.Errorf("top-level subtests are %q, want %q", top, Checks())
	}
}

// TestBrokenVariants checks that each broken provider fails exactly the
// check it breaks, under that check's name.
func TestBrokenVariants(t *testing.T) {
	for _, tc := range []struct {
		name string
		brk  testprovider.Break
		// dir returns the fixture directory; nil means the committed one.
		dir  func(t *testing.T) string
		want string
	}{
		{name: "parity", brk: testprovider.BreakParity, want: CheckImportCompileParity},
		{name: "uncovered field dropped", brk: testprovider.BreakUncovered, want: CheckUncoveredFieldRefusal},
		{name: "never-owned path emitted", brk: testprovider.BreakNeverOwned, want: CheckNeverOwnedPathRefusal},
		{name: "never-owned refused by a covered field", brk: testprovider.BreakNeverOwnedFieldRefusal, want: CheckNeverOwnedPathRefusal},
		{name: "never-owned refused by a field of an absent resource", brk: testprovider.BreakNeverOwnedStrayRefusal, want: CheckNeverOwnedPathRefusal},
		{name: "normalize not idempotent", brk: testprovider.BreakNormalize, want: CheckNormalizeIdempotence},
		{name: "map order", brk: testprovider.BreakDeterminism, want: CheckDeterminism},
		{name: "out-of-range value accepted", brk: testprovider.BreakSchema, want: CheckSchemaRefusal},
		{name: "leaf missing from change-class table", brk: testprovider.BreakChangeClass, want: CheckDeclarationConsistency},
		// The parity break drops descriptions, so fixtures that set none
		// hide it from parity. The coverage entry they leave unset fails.
		{name: "covered field dropped and unset by fixtures", brk: testprovider.BreakParity, dir: withoutDescriptions, want: CheckDeclarationConsistency},
		{name: "fixtures leave a covered field unset", brk: testprovider.Conforming, dir: withoutDescriptions, want: CheckDeclarationConsistency},
		{name: "unmodelled leaf dropped on import", brk: testprovider.BreakImportRefusal, want: CheckImportRefusal},
		{name: "element reference of a covered kind refused", brk: testprovider.BreakElementRef, want: CheckDeclarationConsistency},
		// Without import-refusal cases the check fails rather than pass
		// with nothing to check.
		{name: "no import-refusal fixtures", brk: testprovider.Conforming, dir: withoutImportRefusal, want: CheckImportRefusal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := fixtures
			if tc.dir != nil {
				dir = tc.dir(t)
			}
			log := record(t, bufconnClient(t, testprovider.New(tc.brk)), dir, neverOwned())
			if got := log.failedChecks(); !slices.Equal(got, []string{tc.want}) {
				t.Fatalf("failed checks %q, want only %q; failures:\n%s", got, tc.want, strings.Join(log.failures, "\n"))
			}
			t.Logf("failures:\n%s", strings.Join(log.failures, "\n"))
		})
	}
}

// TestElementRefInDeclaration checks that a provider passes when its coverage
// lists the reference to the network element, and when it refuses the
// reference on a kind it does not cover.
func TestElementRefInDeclaration(t *testing.T) {
	provider := testprovider.New(testprovider.Conforming).WithCoverage("Interface.spec.networkElementRef", "Tunnel.spec.networkElementRef")
	refuse := func(resp *providerv1alpha1.CompileResponse) {
		resp.Refusals = append(resp.Refusals, &providerv1alpha1.Refusal{
			Target: &providerv1alpha1.Refusal_Field{Field: "Tunnel/tun0.spec.networkElementRef.name"},
			Reason: "not covered by router-os",
		})
	}
	log := record(t, bufconnClient(t, &elementRefRefuser{ProviderServer: provider, refuse: refuse}), withUncoveredKind(t), neverOwned())
	if len(log.failures) > 0 {
		t.Fatalf("failures:\n%s", strings.Join(log.failures, "\n"))
	}
	if want := "DeclarationConsistency/router-os/1.0/uncovered/tunnel"; !slices.Contains(log.ran, want) {
		t.Errorf("subtest %s did not run", want)
	}
}

// elementRefRefuser adds a refusal to Compile's response to a request that
// holds a Tunnel.
type elementRefRefuser struct {
	providerv1alpha1.ProviderServer
	refuse func(*providerv1alpha1.CompileResponse)
}

func (p *elementRefRefuser) Compile(ctx context.Context, req *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
	resp, err := p.ProviderServer.Compile(ctx, req)
	if err == nil && slices.ContainsFunc(req.GetResources(), func(r *providerv1alpha1.Resource) bool { return r.GetKind() == "Tunnel" }) {
		p.refuse(resp)
	}
	return resp, err
}

// withUncoveredKind copies the fixtures and adds an uncovered case of a kind
// the provider does not cover.
func withUncoveredKind(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(fixtures)); err != nil {
		t.Fatal(err)
	}
	tunnel := `[{"apiVersion": "comet.datumapis.com/v1alpha1", "kind": "Tunnel", "metadata": {"name": "tun0"}, "spec": {"networkElementRef": {"name": "leaf1"}, "mode": "gre"}}]`
	if err := os.WriteFile(filepath.Join(dir, testprovider.Platform, dirUncovered, "tunnel.json"), []byte(tunnel), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// withoutDescriptions copies the fixtures with a valid case that sets no
// interface description, which the declared coverage includes.
func withoutDescriptions(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(fixtures)); err != nil {
		t.Fatal(err)
	}
	basic := `[
  {"path": "/interfaces/interface[name=eth0]", "value": {"name": "eth0", "config": {"name": "eth0", "mtu": 9000}}},
  {"path": "/interfaces/interface[name=eth1]", "value": {"name": "eth1", "config": {"name": "eth1", "mtu": 1500}}},
  {"path": "/routes/route[name=default]", "value": {"name": "default", "config": {"name": "default", "prefix": "198.51.100.0/24", "interface": "eth0"}}}
]`
	if err := os.WriteFile(filepath.Join(dir, testprovider.Platform, dirValid, "basic.json"), []byte(basic), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// withoutImportRefusal copies the fixtures without the import-refusal
// cases.
func withoutImportRefusal(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(fixtures)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(dir, testprovider.Platform, dirImportRefusal)); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestEmptyFixturesFailEveryCheck checks that a platform with no fixture
// cases fails every check instead of passing.
func TestEmptyFixturesFailEveryCheck(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, testprovider.Platform), 0o750); err != nil {
		t.Fatal(err)
	}
	log := record(t, bufconnClient(t, testprovider.New(testprovider.Conforming)), dir, neverOwned())
	if got := log.failedChecks(); !slices.Equal(got, sortedChecks()) {
		t.Fatalf("failed checks %q, want all of %q", got, sortedChecks())
	}
}

func sortedChecks() []string {
	c := Checks()
	slices.Sort(c)
	return c
}

// TestSetupRefusals checks that Run fails before any check when the
// provider, the fixtures and the never-owned paths disagree.
func TestSetupRefusals(t *testing.T) {
	other := t.TempDir()
	if err := os.Mkdir(filepath.Join(other, "switch-os"), 0o750); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		dir   string
		never map[string][]*gnmi.Path
		want  string
	}{
		{"platform directory mismatch", other, neverOwned(), "but the provider declares"},
		{"missing fixture directory", filepath.Join(other, "absent"), neverOwned(), "fixtures:"},
		{"no never-owned paths", fixtures, nil, "no never-owned paths"},
		{"never-owned for unknown platform", fixtures, map[string][]*gnmi.Path{
			testprovider.Platform: MustParsePaths("/system"),
			"switch-os":           MustParsePaths("/system"),
		}, "does not declare"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := record(t, bufconnClient(t, testprovider.New(testprovider.Conforming)), tc.dir, tc.never)
			if len(log.failures) != 1 || !strings.Contains(log.failures[0], tc.want) {
				t.Fatalf("failures %q, want one containing %q", log.failures, tc.want)
			}
			for _, r := range log.ran {
				if r != "" {
					t.Fatalf("subtest %s ran after a setup failure", r)
				}
			}
		})
	}
}

// rewriting wraps a client and rewrites each Compile and Import response, to
// model a provider that breaks a rule the test provider has no option for.
// A nil rewrite leaves its responses as they are.
type rewriting struct {
	providerv1alpha1.ProviderClient
	rewrite       func(req *providerv1alpha1.CompileRequest, resp *providerv1alpha1.CompileResponse)
	rewriteImport func(resp *providerv1alpha1.ImportResponse)
}

func (r rewriting) Compile(ctx context.Context, req *providerv1alpha1.CompileRequest, opts ...grpc.CallOption) (*providerv1alpha1.CompileResponse, error) {
	resp, err := r.ProviderClient.Compile(ctx, req, opts...)
	if err == nil && r.rewrite != nil {
		r.rewrite(req, resp)
	}
	return resp, err
}

func (r rewriting) Import(ctx context.Context, req *providerv1alpha1.ImportRequest, opts ...grpc.CallOption) (*providerv1alpha1.ImportResponse, error) {
	resp, err := r.ProviderClient.Import(ctx, req, opts...)
	if err == nil && r.rewriteImport != nil {
		r.rewriteImport(resp)
	}
	return resp, err
}

func names(req *providerv1alpha1.CompileRequest) string {
	var n []string
	for _, r := range req.GetResources() {
		n = append(n, r.GetKind()+"/"+r.GetName())
	}
	return strings.Join(n, ",")
}

// TestRewrittenResponses checks rules that need a response the test
// provider cannot give: each rewrite fails exactly the named checks.
func TestRewrittenResponses(t *testing.T) {
	var calls int
	var mu sync.Mutex
	for _, tc := range []struct {
		name          string
		rewrite       func(*providerv1alpha1.CompileRequest, *providerv1alpha1.CompileResponse)
		rewriteImport func(*providerv1alpha1.ImportResponse)
		want          []string
	}{{
		name: "refusal of an ancestor that holds a covered field",
		rewrite: func(req *providerv1alpha1.CompileRequest, resp *providerv1alpha1.CompileResponse) {
			if names(req) == "Interface/eth1" {
				resp.Refusals = []*providerv1alpha1.Refusal{{Target: &providerv1alpha1.Refusal_Field{Field: "Interface/eth1.spec"}}}
			}
		},
		want: []string{CheckDeclarationConsistency},
	}, {
		name: "path refusal in an uncovered case",
		rewrite: func(req *providerv1alpha1.CompileRequest, resp *providerv1alpha1.CompileResponse) {
			if names(req) == "Interface/eth1" {
				resp.Refusals = append(resp.Refusals, &providerv1alpha1.Refusal{Target: &providerv1alpha1.Refusal_Path{Path: MustParsePaths("/system/clock")[0]}})
			}
		},
		want: []string{CheckDeclarationConsistency},
	}, {
		name: "never-owned case refused for another reason",
		rewrite: func(req *providerv1alpha1.CompileRequest, resp *providerv1alpha1.CompileResponse) {
			if names(req) == "Interface/mgmt0" {
				resp.Refusals = []*providerv1alpha1.Refusal{{Target: &providerv1alpha1.Refusal_Path{Path: MustParsePaths("/routes/route[name=r1]")[0]}}}
			}
		},
		want: []string{CheckNeverOwnedPathRefusal},
	}, {
		name: "refusals that differ between calls",
		rewrite: func(_ *providerv1alpha1.CompileRequest, resp *providerv1alpha1.CompileResponse) {
			mu.Lock()
			defer mu.Unlock()
			calls++
			for _, r := range resp.GetRefusals() {
				r.Reason = fmt.Sprint(calls)
			}
		},
		want: []string{CheckDeterminism},
	}, {
		name: "schema refusal path with a module prefix",
		rewrite: func(_ *providerv1alpha1.CompileRequest, resp *providerv1alpha1.CompileResponse) {
			for _, r := range resp.GetRefusals() {
				if p := r.GetPath(); p != nil && p.GetElem()[0].GetName() == "routes" {
					p.Elem[0].Name = "example-routes:routes"
				}
			}
		},
		want: nil,
	}, {
		name: "refused leaves without their values",
		rewriteImport: func(resp *providerv1alpha1.ImportResponse) {
			for _, n := range resp.GetRefusedLeaves().GetGnmi().GetNotifications() {
				for _, u := range n.GetUpdate() {
					u.Val = nil
				}
			}
		},
		want: []string{CheckImportRefusal},
	}, {
		name: "refused leaf kept in the typed resources",
		rewrite: func(req *providerv1alpha1.CompileRequest, resp *providerv1alpha1.CompileResponse) {
			if names(req) != "Interface/eth0" {
				return
			}
			for _, u := range resp.GetPayload().GetGnmi().GetSetRequest().GetReplace() {
				u.Val = &gnmi.TypedValue{Value: &gnmi.TypedValue_JsonIetfVal{JsonIetfVal: []byte(`{"config":{"mtu":1500,"name":"eth0","speed":"fast"},"name":"eth0"}`)}}
			}
		},
		want: []string{CheckImportRefusal},
	}} {
		t.Run(tc.name, func(t *testing.T) {
			client := rewriting{bufconnClient(t, testprovider.New(testprovider.Conforming)), tc.rewrite, tc.rewriteImport}
			log := record(t, client, fixtures, neverOwned())
			if got := log.failedChecks(); !slices.Equal(got, tc.want) {
				t.Fatalf("failed checks %q, want %q; failures:\n%s", got, tc.want, strings.Join(log.failures, "\n"))
			}
		})
	}
}
