// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/providers/reference"
	"go.datum.net/comet/pkg/declaration"
	"go.datum.net/comet/pkg/gnmitest"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

const (
	importElement   = "leaf-1"
	importNamespace = "fabric-1"
)

// Config that the reference provider covers. Nothing refers to the prefix
// set or the policy: the policy's one statement matches every route.
const (
	// importPort is configured away from the unused-port config.
	importPort = `{"name": "eth1", "config": {"name": "eth1", "type": "iana-if-type:ethernetCsmacd", "enabled": true, "mtu": 9000, "description": "uplink"}}`
	// importUnusedPort is at the unused-port config.
	importUnusedPort = `{"name": "eth2", "config": {"name": "eth2", "type": "iana-if-type:ethernetCsmacd", "enabled": false}}`

	importPolicy = `"routing-policy": {
		"defined-sets": {"prefix-sets": {"prefix-set": [{"name": "spare-aggregates", "config": {"name": "spare-aggregates", "mode": "IPV4"},
			"prefixes": {"prefix": [{"ip-prefix": "198.51.100.0/24", "masklength-range": "exact", "config": {"ip-prefix": "198.51.100.0/24", "masklength-range": "exact"}}]}}]}},
		"policy-definitions": {"policy-definition": [{"name": "spare-deny", "config": {"name": "spare-deny"},
			"statements": {"statement": [{"name": "100", "config": {"name": "100"}, "actions": {"config": {"policy-result": "REJECT_ROUTE"}}}]}}]}}`
)

// Leaves outside the reference provider's coverage, and their paths.
const (
	uncoveredPort = `{"name": "eth3", "config": {"name": "eth3", "type": "iana-if-type:ethernetCsmacd", "enabled": true, "loopback-mode": "FACILITY"}}`
	uncoveredLeaf = "/interfaces/interface[name=eth3]/config/loopback-mode"

	uncoveredPortTwice = `{"name": "eth3", "config": {"name": "eth3", "type": "iana-if-type:ethernetCsmacd", "enabled": true, "loopback-mode": "FACILITY"}, "hold-time": {"config": {"up": 100}}}`
	uncoveredSecond    = "/interfaces/interface[name=eth3]/hold-time/config/up"
)

// importConfig is a target's config tree: a chassis, the interfaces, and the
// prefix set and policy.
func importConfig(interfaces ...string) string {
	return fmt.Sprintf(`{"components": {"component": [{"name": "chassis", "state": {"type": "openconfig-platform-types:CHASSIS"}}]},
		"interfaces": {"interface": [%s]}, %s}`, strings.Join(interfaces, ", "), importPolicy)
}

// importFixture is a target that holds config and reports the reference
// provider's OS train, and the arguments that import it by flags.
type importFixture struct {
	*connectFixture
	platformFile string
}

func newImportFixture(t *testing.T, config string) *importFixture {
	t.Helper()
	f := &importFixture{connectFixture: newConnectFixture(t, func(c *gnmitest.Config) {
		c.SoftwareVersion = reference.OSTrain
		c.InitialConfig = []byte(config)
	})}
	socketParent(t)
	noKubeconfig(t)

	resp, err := reference.New().Describe(t.Context(), &providerv1alpha1.DescribeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var owned strings.Builder
	for _, p := range resp.GetDeclarations()[0].GetOwnablePaths() {
		_, _ = fmt.Fprintf(&owned, "    - %s\n", strconv.Quote(declaration.FormatPath(p)))
	}
	f.platformFile = f.write(t, "import-platform.yaml", fmt.Appendf(nil, `apiVersion: comet.datumapis.com/v1alpha1
kind: Platform
metadata:
  name: reference
spec:
  provider: %s
  providerPlatform: %s
  semanticsVersion: %q
  ownedPaths:
%s`, testProvider, referencePlatform, referenceVersion, owned.String()))

	return f
}

// byFlags reaches the fixture's element by flags.
func (f *importFixture) byFlags() Target {
	return Target{Element: importElement, Namespace: importNamespace, Addresses: []string{f.host}, Port: f.port, Serial: testSerial, PlatformFile: f.platformFile}
}

// run runs "comet element import" on the fixture's element with the extra
// arguments, and returns standard output, standard error and the exit code.
func (f *importFixture) run(t *testing.T, extra ...string) (stdout, stderr string, code int) {
	t.Helper()
	args := append([]string{
		"--config", f.configFile, "element", "import", importElement, "--namespace", importNamespace,
		"--address", f.host, "--port", strconv.Itoa(int(f.port)), "--serial", testSerial, "--platform-file", f.platformFile,
	}, extra...)
	var out, errOut bytes.Buffer
	code = Run(args, &out, &errOut, "test")

	return out.String(), errOut.String(), code
}

// readDir returns the content of every file in dir by name.
func readDir(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[e.Name()] = string(raw)
	}

	return files
}

// decodeObject reads one YAML document as an object.
func decodeObject(t *testing.T, doc string) *unstructured.Unstructured {
	t.Helper()
	raw, err := yaml.YAMLToJSON([]byte(doc))
	if err != nil {
		t.Fatalf("%v in:\n%s", err, doc)
	}
	obj := &unstructured.Unstructured{}
	if err := obj.UnmarshalJSON(raw); err != nil {
		t.Fatalf("%v in:\n%s", err, doc)
	}

	return obj
}

// wantImported fails unless obj is the kind and name its file name says, in
// the import's namespace, with the writer label and no status.
func wantImported(t *testing.T, file string, obj *unstructured.Unstructured) {
	t.Helper()
	if want := strings.ToLower(obj.GetKind()) + "-" + obj.GetName() + ".yaml"; file != want {
		t.Errorf("%s %s is in %s, want %s", obj.GetKind(), obj.GetName(), file, want)
	}
	if obj.GetAPIVersion() != cometv1alpha1.GroupVersion.String() {
		t.Errorf("%s: apiVersion = %q, want %q", file, obj.GetAPIVersion(), cometv1alpha1.GroupVersion)
	}
	if obj.GetNamespace() != importNamespace {
		t.Errorf("%s: namespace = %q, want %q", file, obj.GetNamespace(), importNamespace)
	}
	if got := obj.GetLabels()[cometv1alpha1.ManagedByLabel]; got != cometv1alpha1.ManagedByDeploymentRepo {
		t.Errorf("%s: label %s = %q, want %q", file, cometv1alpha1.ManagedByLabel, got, cometv1alpha1.ManagedByDeploymentRepo)
	}
	if _, has := obj.Object["status"]; has {
		t.Errorf("%s has a status", file)
	}
}

// The target holds a prefix set and a policy that nothing references, one
// port configured away from the unused-port config and one port at it. The
// import writes one object for each definition and for the configured port,
// and none for the port at the unused-port config. The reference provider
// covers no peer group, so TestImportWritesUnreferencedPeerGroup has that
// part.
func TestElementImportWritesEachDefinition(t *testing.T) {
	f := newImportFixture(t, importConfig(importPort, importUnusedPort))
	dir := filepath.Join(t.TempDir(), "objects")

	stdout, stderr, code := f.run(t, "--output-dir", dir)
	if code != 0 || stdout != "" {
		t.Fatalf("exit %d, stdout %q, stderr %q; want exit 0 and nothing on standard output", code, stdout, stderr)
	}

	files := readDir(t, dir)
	want := []string{
		"interface-" + importElement + "-eth1.yaml",
		"policydefinition-spare-deny.yaml",
		"prefixset-spare-aggregates.yaml",
	}
	if got := slices.Sorted(maps.Keys(files)); !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v: one per definition and configured port, none for the unused port", got, want)
	}
	for name, doc := range files {
		obj := decodeObject(t, doc)
		wantImported(t, name, obj)
		if ref, _, _ := unstructured.NestedString(obj.Object, "spec", "networkElementRef", "name"); ref != importElement {
			t.Errorf("%s: spec.networkElementRef.name = %q, want %q", name, ref, importElement)
		}
	}
	port := decodeObject(t, files[want[0]])
	if name, _, _ := unstructured.NestedString(port.Object, "spec", "name"); name != "eth1" {
		t.Errorf("the Interface is for %q, want eth1", name)
	}
	if mtu, _, _ := unstructured.NestedInt64(port.Object, "spec", "mtu"); mtu != 9000 {
		t.Errorf("the Interface's MTU = %d, want 9000", mtu)
	}
	for name, doc := range files {
		if strings.Contains(doc, "eth2") {
			t.Errorf("%s names eth2, the port at the unused-port config:\n%s", name, doc)
		}
	}
}

// peerGroupProvider returns one BGPPeerGroup, whatever config it is given.
type peerGroupProvider struct {
	requests []*providerv1alpha1.ImportRequest
}

func (p *peerGroupProvider) Import(_ context.Context, in *providerv1alpha1.ImportRequest, _ ...grpc.CallOption) (*providerv1alpha1.ImportResponse, error) {
	p.requests = append(p.requests, in)
	version := cometv1alpha1.GroupVersion.String()

	return &providerv1alpha1.ImportResponse{Resources: []*providerv1alpha1.Resource{{
		ApiVersion: version, Kind: "BGPPeerGroup", Name: "spare-peers",
		Json: fmt.Appendf(nil, `{"apiVersion":%q,"kind":"BGPPeerGroup","metadata":{"name":"spare-peers"},"spec":{"networkElementRef":{"name":%q},"peerASN":4200000000},"status":{"conditions":[]}}`, version, importElement),
	}}}, nil
}

// A peer group that nothing references is written like any other object. The
// reference provider covers no peer group, so the provider here is a fake
// that returns one: the import and the output are the command's own.
func TestImportWritesUnreferencedPeerGroup(t *testing.T) {
	f := newImportFixture(t, importConfig(importPort))
	conn, cleanup, err := Connect(t.Context(), f.config(t), f.byFlags())
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	provider := &peerGroupProvider{}

	result, err := Import(t.Context(), ImportSource{
		Session: conn.Session, Provider: provider, Platform: conn.Platform, Element: importElement, Namespace: importNamespace,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Refusals) != 0 || len(result.Objects) != 1 {
		t.Fatalf("objects = %v, refusals = %v, want the one peer group", result.Objects, result.Refusals)
	}
	// The provider was asked for the element's own OS version and config.
	if len(provider.requests) != 1 {
		t.Fatalf("the provider got %d requests, want 1", len(provider.requests))
	}
	req := provider.requests[0]
	if req.GetTarget().GetPlatform() != referencePlatform || req.GetTarget().GetOsTrain() != reference.OSTrain {
		t.Errorf("target = %v, want platform %s and OS train %s", req.GetTarget(), referencePlatform, reference.OSTrain)
	}
	notifications := req.GetPayload().GetGnmi().GetNotifications()
	if len(notifications) != 1 || notifications[0].GetPrefix().GetTarget() != importElement || len(notifications[0].GetUpdate()) == 0 {
		t.Errorf("payload = %v, want the owned config in one notification for %s", notifications, importElement)
	}

	dir := filepath.Join(t.TempDir(), "objects")
	if err := emitImport(result.Objects, dir, nil); err != nil {
		t.Fatal(err)
	}
	files := readDir(t, dir)
	const file = "bgppeergroup-spare-peers.yaml"
	if len(files) != 1 || files[file] == "" {
		t.Fatalf("files = %v, want only %s", slices.Sorted(maps.Keys(files)), file)
	}
	obj := decodeObject(t, files[file])
	wantImported(t, file, obj)
	if obj.GetKind() != "BGPPeerGroup" || obj.GetName() != "spare-peers" {
		t.Errorf("object = %s %s, want BGPPeerGroup spare-peers", obj.GetKind(), obj.GetName())
	}
	// A four-byte AS number stays an integer.
	if !strings.Contains(files[file], "peerASN: 4200000000\n") {
		t.Errorf("%s does not hold peerASN: 4200000000:\n%s", file, files[file])
	}
}

// With a leaf outside the provider's coverage the command exits 1, standard
// error names that leaf's path, standard output is empty and the output
// directory holds no new file. With two such leaves, both are named.
func TestElementImportRefusesUncoveredLeaves(t *testing.T) {
	for name, tc := range map[string]struct {
		port   string
		leaves []string
	}{
		"one leaf":   {uncoveredPort, []string{uncoveredLeaf}},
		"two leaves": {uncoveredPortTwice, []string{uncoveredLeaf, uncoveredSecond}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newImportFixture(t, importConfig(importPort, tc.port))
			dir := t.TempDir()
			const kept = "interface-" + importElement + "-eth1.yaml"
			if err := os.WriteFile(filepath.Join(dir, kept), []byte("earlier import\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			missing := filepath.Join(t.TempDir(), "not-created")

			for mode, extra := range map[string][]string{
				"existing directory": {"--output-dir", dir},
				"new directory":      {"--output-dir", missing},
				"standard output":    nil,
			} {
				stdout, stderr, code := f.run(t, extra...)
				if code != 1 {
					t.Errorf("%s: exit %d, want 1", mode, code)
				}
				if stdout != "" {
					t.Errorf("%s: standard output = %q, want nothing", mode, stdout)
				}
				lines := strings.Split(strings.TrimSpace(stderr), "\n")
				if len(lines) != len(tc.leaves)+1 {
					t.Fatalf("%s: standard error = %q, want a line per refused leaf and the error", mode, stderr)
				}
				for i, leaf := range tc.leaves {
					if !strings.HasPrefix(lines[i], leaf+": ") || len(lines[i]) == len(leaf)+2 {
						t.Errorf("%s: line %d of standard error = %q, want %q and its reason, in path order", mode, i+1, lines[i], leaf)
					}
				}
				if last := lines[len(lines)-1]; !strings.HasPrefix(last, "Error: ") || !strings.Contains(last, "nothing written") {
					t.Errorf("%s: last line of standard error = %q, want the error", mode, last)
				}
			}

			if got := readDir(t, dir); len(got) != 1 || got[kept] != "earlier import\n" {
				t.Errorf("the output directory holds %v, want only %s as it was", got, kept)
			}
			if _, err := os.Stat(missing); !os.IsNotExist(err) {
				t.Errorf("the output directory was created (stat: %v)", err)
			}
		})
	}
}

// Importing the same target twice gives identical bytes, on standard output
// and in the files.
func TestElementImportTwiceSameBytes(t *testing.T) {
	f := newImportFixture(t, importConfig(importPort, importUnusedPort))

	first, stderr, code := f.run(t)
	if code != 0 || first == "" {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, first, stderr)
	}
	second, stderr, code := f.run(t)
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if first != second {
		t.Errorf("two imports differ:\n%s\n---- and ----\n%s", first, second)
	}

	dirs := []string{t.TempDir(), t.TempDir()}
	for _, dir := range dirs {
		if _, stderr, code := f.run(t, "--output-dir", dir); code != 0 {
			t.Fatalf("exit %d, stderr %q", code, stderr)
		}
	}
	a, b := readDir(t, dirs[0]), readDir(t, dirs[1])
	if len(a) == 0 || !maps.Equal(a, b) {
		t.Errorf("two imports wrote different files:\n%v\n---- and ----\n%v", a, b)
	}
	// The stream is the files in name order of kind and then name.
	var stream strings.Builder
	for _, name := range []string{
		"interface-" + importElement + "-eth1.yaml", "policydefinition-spare-deny.yaml", "prefixset-spare-aggregates.yaml",
	} {
		stream.WriteString("---\n" + a[name])
	}
	if first != stream.String() {
		t.Errorf("standard output is not the files in order of kind and name:\n%s\n---- files ----\n%s", first, stream.String())
	}
}

// One run of the command end to end: the runner starts the reference
// provider's binary, the command reads the fake target and writes the stream,
// and nothing of the provider is left behind.
func TestElementImportCommand(t *testing.T) {
	f := newImportFixture(t, importConfig(importPort, importUnusedPort))
	parent := socketParent(t)

	stdout, stderr, code := f.run(t)
	if code != 0 || stderr != "" {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	docs := strings.Split(strings.TrimPrefix(stdout, "---\n"), "---\n")
	var got []string
	for _, doc := range docs {
		obj := decodeObject(t, doc)
		wantImported(t, strings.ToLower(obj.GetKind())+"-"+obj.GetName()+".yaml", obj)
		got = append(got, obj.GetKind()+"/"+obj.GetName())
	}
	want := []string{"Interface/" + importElement + "-eth1", "PolicyDefinition/spare-deny", "PrefixSet/spare-aggregates"}
	if !slices.Equal(got, want) {
		t.Errorf("objects = %v, want %v in that order", got, want)
	}
	if got := f.target.Connections(); got != 0 {
		t.Errorf("target connections = %d after the command, want none", got)
	}
	if got := len(f.target.SetRequests()); got != 0 {
		t.Errorf("the import sent %d Sets, want none", got)
	}
	wantNoSocketDir(t, parent)
}

// The objects are written for a namespace, so by flags it must be given.
func TestElementImportByFlagsNeedsNamespace(t *testing.T) {
	f := newImportFixture(t, importConfig(importPort))
	var out, errOut bytes.Buffer
	code := Run([]string{
		"--config", f.configFile, "element", "import", importElement,
		"--address", f.host, "--port", strconv.Itoa(int(f.port)), "--serial", testSerial, "--platform-file", f.platformFile,
	}, &out, &errOut, "test")
	if code != 1 || out.Len() != 0 || !strings.Contains(errOut.String(), "--namespace") {
		t.Errorf("exit %d, stdout %q, stderr %q; want exit 1 naming --namespace", code, out.String(), errOut.String())
	}
	if got := f.target.Connections(); got != 0 {
		t.Errorf("target connections = %d, want none", got)
	}
}

// An element whose ports are all at the unused-port config, with no
// definition, imports to no object. The command says so and writes nothing.
func TestElementImportNothingToWrite(t *testing.T) {
	f := newImportFixture(t, strings.TrimSuffix(chassisConfig, "}")+`, "interfaces": {"interface": [`+importUnusedPort+`]}}`)
	dir := filepath.Join(t.TempDir(), "not-created")
	for mode, extra := range map[string][]string{"directory": {"--output-dir", dir}, "standard output": nil} {
		stdout, stderr, code := f.run(t, extra...)
		if code != 0 || stdout != "" || !strings.Contains(stderr, "nothing written") || !strings.Contains(stderr, importElement) {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want exit 0 and a note that names the element", mode, code, stdout, stderr)
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("the output directory was created (stat: %v)", err)
	}
}

// Of the metadata a provider returns, only labels and annotations are kept.
func TestImportedObjectMetadata(t *testing.T) {
	obj, err := importedObject(&providerv1alpha1.Resource{
		ApiVersion: cometv1alpha1.GroupVersion.String(), Kind: "Interface", Name: "leaf-1-eth1",
		Json: []byte(`{"apiVersion":"other/v1","kind":"Other","metadata":{"name":"other","namespace":"elsewhere","uid":"1234","resourceVersion":"7",
			"ownerReferences":[{"name":"owner"}],"labels":{"role":"uplink","comet.datumapis.com/managed-by":"comet-agent"},"annotations":{"note":"kept"}},
			"spec":{"name":"eth1"},"status":{"conditions":[]}}`),
	}, importNamespace)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"apiVersion": cometv1alpha1.GroupVersion.String(),
		"kind":       "Interface",
		"metadata": map[string]any{
			"name": "leaf-1-eth1", "namespace": importNamespace,
			"labels":      map[string]any{"role": "uplink", cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByDeploymentRepo},
			"annotations": map[string]any{"note": "kept"},
		},
		"spec": map[string]any{"name": "eth1"},
	}
	if !reflect.DeepEqual(obj.Object, want) {
		t.Errorf("object = %v\nwant     %v", obj.Object, want)
	}
}

// A name too long for a file is refused before any file is written.
func TestEmitImportRefusesLongName(t *testing.T) {
	short := &unstructured.Unstructured{Object: map[string]any{"kind": "Interface", "metadata": map[string]any{"name": "a"}}}
	long := &unstructured.Unstructured{Object: map[string]any{"kind": "Interface", "metadata": map[string]any{"name": strings.Repeat("b", 240)}}}
	dir := t.TempDir()
	if err := emitImport([]*unstructured.Unstructured{short, long}, dir, nil); err == nil {
		t.Error("emitImport wrote an object whose file name is too long")
	}
	if got := readDir(t, dir); len(got) != 0 {
		t.Errorf("the directory holds %v, want nothing", slices.Sorted(maps.Keys(got)))
	}
}

func TestImportedObjectRefuses(t *testing.T) {
	version := cometv1alpha1.GroupVersion.String()
	for name, res := range map[string]*providerv1alpha1.Resource{
		"a path as the name": {ApiVersion: version, Kind: "Interface", Name: "../eth1", Json: []byte(`{}`)},
		"a path as the kind": {ApiVersion: version, Kind: "../Interface", Name: "eth1", Json: []byte(`{}`)},
		"no API version":     {Kind: "Interface", Name: "eth1", Json: []byte(`{}`)},
		"no JSON":            {ApiVersion: version, Kind: "Interface", Name: "eth1"},
		"JSON null":          {ApiVersion: version, Kind: "Interface", Name: "eth1", Json: []byte(`null`)},
	} {
		t.Run(name, func(t *testing.T) {
			if obj, err := importedObject(res, importNamespace); err == nil {
				t.Errorf("importedObject returned %v, want a refusal", obj.Object)
			}
		})
	}
}

func TestEscapeControls(t *testing.T) {
	if got, want := escapeControls("/a[name=x\x1b[2K\n\u202e]/b"), `/a[name=x\u001b[2K\u000a\u202e]/b`; got != want {
		t.Errorf("escapeControls = %q, want %q", got, want)
	}
}

// The enrollment guide holds the four steps and importing again to keep a
// hands-on change, and the README links to it.
func TestEnrollmentGuide(t *testing.T) {
	guide, err := os.ReadFile("../../docs/enrollment.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, heading := range []string{
		"## 1. Baseline", "## 2. Import", "## 3. Shadow", "## 4. The first NoChange release", "## Keeping a hands-on change",
	} {
		if !strings.Contains(string(guide), "\n"+heading+"\n") {
			t.Errorf("docs/enrollment.md has no heading %q", heading)
		}
	}
	if !strings.Contains(string(guide), "comet element import") {
		t.Error("docs/enrollment.md does not name the import command")
	}
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readme), "(docs/enrollment.md)") {
		t.Error("README.md does not link to docs/enrollment.md")
	}
}
