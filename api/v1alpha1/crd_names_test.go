// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

const (
	// crdDir is where `task generate` writes comet's CRDs.
	crdDir = "../../config/crd/bases"

	// reservedNamesFile lists the names other projects' CRDs use.
	reservedNamesFile = "testdata/reserved-names.yaml"

	// category is the category every comet CRD joins, so that
	// `kubectl get comet` lists every comet object.
	category = "comet"
)

// designShortNames is the kind and short name table in docs/design.md#api,
// which is the source of truth; TestDesignTableMatches fails if they differ.
// A CRD whose kind is missing here, or whose short names differ, fails
// TestCRDNames.
var designShortNames = map[string][]string{
	"NetworkElement":        {"ne"},
	"NetworkElementBinding": {"nebind"},
	"Platform":              {"plat"},
	"Interface":             {"cif"},
	"VLAN":                  {"cvlan"},
	"BGPInstance":           {"bgpi"},
	"BGPNeighbor":           {"bgpn"},
	"BGPPeerGroup":          {"bgppg"},
	"PolicyDefinition":      {"poldef"},
	"PrefixSet":             {"pfxset"},
	"CommunitySet":          {"commset"},
	"BGPNetwork":            {"bgpnet"},
	"StaticRoute":           {"sroute"},
	"ConfigRevision":        {"crev"},
	"ConfigDeployment":      {"cdep"},
	"ActivationJournal":     {"ajournal"},
	"RolloutPolicy":         {"rpol"},
	"ReleaseAuthorization":  {"relauth"},
	"Enrollment":            {"enroll"},
}

// reservedDesignNames are names the design reserves without a CRD. They
// must not clash either.
var reservedDesignNames = map[string][]string{
	"ConfigFragment": {"cfrag"},
}

// reservedNames is the content of reservedNamesFile.
type reservedNames struct {
	Sources []reservedSource `json:"sources"`
}

// reservedSource is one project's CRD names, read at one revision.
type reservedSource struct {
	Project    string             `json:"project"`
	Repository string             `json:"repository"`
	Revision   string             `json:"revision"`
	Paths      []string           `json:"paths"`
	Resources  []reservedResource `json:"resources"`
}

// reservedResource is one CRD's names.
type reservedResource struct {
	Group      string   `json:"group"`
	Kind       string   `json:"kind"`
	Plural     string   `json:"plural"`
	Singular   string   `json:"singular"`
	ShortNames []string `json:"shortNames"`
}

// reservedUse says where a reserved name comes from.
type reservedUse struct {
	source   *reservedSource
	resource reservedResource
	field    string
}

func (u reservedUse) String() string {
	return fmt.Sprintf("%s (%s@%s) as the %s of %s/%s",
		u.source.Project, u.source.Repository, u.source.Revision, u.field, u.resource.Group, u.resource.Kind)
}

// reservedIndex maps a lowercase name to every use of it.
type reservedIndex map[string][]reservedUse

func loadReservedNames(t *testing.T) (*reservedNames, reservedIndex) {
	t.Helper()

	data, err := os.ReadFile(reservedNamesFile)
	if err != nil {
		t.Fatal(err)
	}
	var names reservedNames
	if err := yaml.UnmarshalStrict(data, &names); err != nil {
		t.Fatalf("parse %s: %v", reservedNamesFile, err)
	}

	index := reservedIndex{}
	add := func(name string, use reservedUse) {
		key := strings.ToLower(name)
		index[key] = append(index[key], use)
	}
	for i := range names.Sources {
		src := &names.Sources[i]
		for _, r := range src.Resources {
			add(r.Kind, reservedUse{src, r, "kind"})
			add(r.Plural, reservedUse{src, r, "plural"})
			add(r.Singular, reservedUse{src, r, "singular"})
			for _, s := range r.ShortNames {
				add(s, reservedUse{src, r, "short name"})
			}
		}
	}

	return &names, index
}

// loadCRDs reads every CustomResourceDefinition in the YAML files in dir. A
// missing directory holds none.
func loadCRDs(dir string) ([]apiextensionsv1.CustomResourceDefinition, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	var crds []apiextensionsv1.CustomResourceDefinition
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		reader := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))
		for {
			doc, err := reader.Read()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("%s: %w", file, err)
			}
			if len(bytes.TrimSpace(doc)) == 0 {
				continue
			}
			var crd apiextensionsv1.CustomResourceDefinition
			if err := yaml.Unmarshal(doc, &crd); err != nil {
				return nil, fmt.Errorf("%s: %w", file, err)
			}
			if crd.Kind != "CustomResourceDefinition" {
				continue
			}
			crds = append(crds, crd)
		}
	}

	return crds, nil
}

// checkCRD returns every way crd breaks comet's naming rules: the API group,
// namespaced scope, the comet category, the design's short names, and no
// name used by Galactic, network-services-operator or Fleet.
func checkCRD(crd *apiextensionsv1.CustomResourceDefinition, reserved reservedIndex) []error {
	var errs []error
	names := crd.Spec.Names

	if crd.Spec.Group != GroupVersion.Group {
		errs = append(errs, fmt.Errorf("group is %q, want %q", crd.Spec.Group, GroupVersion.Group))
	}
	if crd.Spec.Scope != apiextensionsv1.NamespaceScoped {
		errs = append(errs, fmt.Errorf("scope is %q, want %q", crd.Spec.Scope, apiextensionsv1.NamespaceScoped))
	}
	if !slices.Contains(names.Categories, category) {
		errs = append(errs, fmt.Errorf("categories %q do not include %q", names.Categories, category))
	}

	want, ok := designShortNames[names.Kind]
	switch {
	case !ok:
		errs = append(errs, fmt.Errorf("kind %s is not in the design's kind table", names.Kind))
	case !slices.Equal(names.ShortNames, want):
		errs = append(errs, fmt.Errorf("short names are %q, want %q from the design", names.ShortNames, want))
	}

	check := func(field, name string) {
		for _, use := range reserved[strings.ToLower(name)] {
			errs = append(errs, fmt.Errorf("%s %q is used by %s", field, name, use))
		}
	}
	check("kind", names.Kind)
	check("plural", names.Plural)
	check("singular", names.Singular)
	for _, s := range names.ShortNames {
		check("short name", s)
	}

	return errs
}

// TestCRDNames checks every CRD that `task generate` wrote. It passes with
// none only while the package registers no kinds.
func TestCRDNames(t *testing.T) {
	_, reserved := loadReservedNames(t)
	crds, err := loadCRDs(crdDir)
	if err != nil {
		t.Fatal(err)
	}
	kinds, err := registeredKinds()
	if err != nil {
		t.Fatal(err)
	}
	if err := checkCRDsLoaded(kinds, len(crds)); err != nil {
		t.Fatal(err)
	}
	for i := range crds {
		crd := &crds[i]
		t.Run(crd.Name, func(t *testing.T) {
			for _, err := range checkCRD(crd, reserved) {
				t.Error(err)
			}
		})
	}
}

// pkgMarker gives this package's import path, which the API's own kinds
// share. The meta/v1 options and WatchEvent types that AddToGroupVersion
// registers come from another package.
type pkgMarker struct{}

// registeredKinds returns the kinds this package adds to a scheme, sorted.
func registeredKinds() ([]string, error) {
	s := runtime.NewScheme()
	if err := AddToScheme(s); err != nil {
		return nil, err
	}

	return packageKinds(s), nil
}

// packageKinds returns the kinds in s under GroupVersion whose Go types are
// in this package, sorted.
func packageKinds(s *runtime.Scheme) []string {
	pkg := reflect.TypeFor[pkgMarker]().PkgPath()
	var kinds []string
	for kind, typ := range s.KnownTypes(GroupVersion) {
		if typ.PkgPath() == pkg {
			kinds = append(kinds, kind)
		}
	}
	slices.Sort(kinds)

	return kinds
}

// probeKind is a test-only kind in this package, standing in for the first
// real kind.
type probeKind struct {
	metav1.TypeMeta `json:",inline"`
}

func (p *probeKind) DeepCopyObject() runtime.Object { c := *p; return &c }

// TestPackageKindsCountsOwnKinds checks that a kind from this package is
// counted next to the meta/v1 types, so checkCRDsLoaded sees it. The scheme
// holds only the meta/v1 types and the probe, whatever kinds the package
// registers.
func TestPackageKindsCountsOwnKinds(t *testing.T) {
	s := runtime.NewScheme()
	metav1.AddToGroupVersion(s, GroupVersion)
	s.AddKnownTypes(GroupVersion, &probeKind{})
	if got, want := packageKinds(s), []string{"probeKind"}; !slices.Equal(got, want) {
		t.Errorf("packageKinds() = %v, want %v", got, want)
	}
	if err := checkCRDsLoaded(packageKinds(s), 0); err == nil {
		t.Error("checkCRDsLoaded with a registered kind and no CRDs returned nil")
	}
}

// checkCRDsLoaded fails when the package registers kinds but no CRDs load,
// so a moved CRD output path cannot turn the name check off unnoticed.
func checkCRDsLoaded(kinds []string, crds int) error {
	if len(kinds) > 0 && crds == 0 {
		return fmt.Errorf("%s registers kinds %v but no CRDs load from %s", GroupVersion, kinds, crdDir)
	}

	return nil
}

func TestCheckCRDsLoaded(t *testing.T) {
	tests := []struct {
		name    string
		kinds   []string
		crds    int
		wantErr bool
	}{
		{name: "no kinds and no CRDs", kinds: nil, crds: 0, wantErr: false},
		{name: "kinds and no CRDs", kinds: []string{"NetworkElement"}, crds: 0, wantErr: true},
		{name: "kinds and CRDs", kinds: []string{"NetworkElement"}, crds: 1, wantErr: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkCRDsLoaded(tt.kinds, tt.crds)
			if (err != nil) != tt.wantErr {
				t.Errorf("checkCRDsLoaded(%v, %d) = %v, want error %t", tt.kinds, tt.crds, err, tt.wantErr)
			}
		})
	}
}

// TestRegisteredKindsSkipsMetaTypes checks that the meta/v1 types
// AddToGroupVersion adds do not count as kinds: every registered kind, less
// its List suffix, must be in the design's kind table.
func TestRegisteredKindsSkipsMetaTypes(t *testing.T) {
	kinds, err := registeredKinds()
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range kinds {
		if _, ok := designShortNames[strings.TrimSuffix(kind, "List")]; !ok {
			t.Errorf("registeredKinds() includes %s, which is not in the design's kind table", kind)
		}
	}
}

// TestDesignNamesNotReserved checks the design's kinds and short names, and
// its reserved ConfigFragment, before their CRDs exist.
func TestDesignNamesNotReserved(t *testing.T) {
	_, reserved := loadReservedNames(t)
	for _, table := range []map[string][]string{designShortNames, reservedDesignNames} {
		for kind, shortNames := range table {
			for _, name := range append([]string{kind}, shortNames...) {
				for _, use := range reserved[strings.ToLower(name)] {
					t.Errorf("%s: %q is used by %s", kind, name, use)
				}
			}
		}
	}
}

// TestReservedNamesProvenance checks that every source in reservedNamesFile
// names its repository and the full commit it was read at.
func TestReservedNamesProvenance(t *testing.T) {
	names, _ := loadReservedNames(t)
	if len(names.Sources) == 0 {
		t.Fatalf("%s has no sources", reservedNamesFile)
	}
	commit := regexp.MustCompile(`^[0-9a-f]{40}$`)
	for i, src := range names.Sources {
		if src.Project == "" {
			t.Errorf("source %d: no project", i)
		}
		if src.Repository == "" {
			t.Errorf("source %d (%s): no repository", i, src.Project)
		}
		if !commit.MatchString(src.Revision) {
			t.Errorf("source %d (%s): revision %q is not a full commit SHA", i, src.Project, src.Revision)
		}
		if len(src.Paths) == 0 {
			t.Errorf("source %d (%s): no paths", i, src.Project)
		}
		if len(src.Resources) == 0 {
			t.Errorf("source %d (%s): no resources", i, src.Project)
		}
		for _, r := range src.Resources {
			if r.Group == "" || r.Kind == "" || r.Plural == "" || r.Singular == "" {
				t.Errorf("source %d (%s): incomplete resource %+v", i, src.Project, r)
			}
		}
	}
}

// fixtureCRD returns a CRD manifest that follows every naming rule; each test
// case changes one thing.
func fixtureCRD() apiextensionsv1.CustomResourceDefinition {
	crd := apiextensionsv1.CustomResourceDefinition{
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: GroupVersion.Group,
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Kind:       "NetworkElement",
				ListKind:   "NetworkElementList",
				Plural:     "networkelements",
				Singular:   "networkelement",
				ShortNames: []string{"ne"},
				Categories: []string{category},
			},
			Scope: apiextensionsv1.NamespaceScoped,
		},
	}
	crd.APIVersion = apiextensionsv1.SchemeGroupVersion.String()
	crd.Kind = "CustomResourceDefinition"
	crd.Name = "networkelements." + GroupVersion.Group

	return crd
}

func TestCheckCRDFixtures(t *testing.T) {
	names, reserved := loadReservedNames(t)

	// Take a short name from the file, so the case follows its content.
	var src *reservedSource
	var clash string
	for i := range names.Sources {
		for _, r := range names.Sources[i].Resources {
			if src == nil && len(r.ShortNames) > 0 {
				src, clash = &names.Sources[i], r.ShortNames[0]
			}
		}
	}
	if src == nil {
		t.Fatalf("%s has no short names", reservedNamesFile)
	}

	tests := []struct {
		name   string
		mutate func(*apiextensionsv1.CustomResourceDefinition)
		// want lists substrings that one returned error must all contain;
		// empty means the fixture passes.
		want []string
	}{
		{
			name:   "conforming",
			mutate: func(*apiextensionsv1.CustomResourceDefinition) {},
		},
		{
			name: "reserved short name",
			mutate: func(c *apiextensionsv1.CustomResourceDefinition) {
				c.Spec.Names.ShortNames = []string{clash}
			},
			want: []string{fmt.Sprintf("short name %q", clash), src.Project, src.Repository, src.Revision},
		},
		{
			name: "reserved kind",
			mutate: func(c *apiextensionsv1.CustomResourceDefinition) {
				c.Spec.Names.Kind, c.Spec.Names.Plural, c.Spec.Names.Singular = "Device", "devices", "device"
			},
			want: []string{`kind "Device"`, "Fleet"},
		},
		{
			name: "outside the comet category",
			mutate: func(c *apiextensionsv1.CustomResourceDefinition) {
				c.Spec.Names.Categories = []string{"all"}
			},
			want: []string{`do not include "comet"`},
		},
		{
			name: "cluster-scoped",
			mutate: func(c *apiextensionsv1.CustomResourceDefinition) {
				c.Spec.Scope = apiextensionsv1.ClusterScoped
			},
			want: []string{`scope is "Cluster"`},
		},
		{
			name: "other group",
			mutate: func(c *apiextensionsv1.CustomResourceDefinition) {
				c.Spec.Group = "example.com"
			},
			want: []string{`group is "example.com"`},
		},
		{
			name: "short name not in the design",
			mutate: func(c *apiextensionsv1.CustomResourceDefinition) {
				c.Spec.Names.ShortNames = []string{"nel"}
			},
			want: []string{`short names are ["nel"], want ["ne"]`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			crd := fixtureCRD()
			tt.mutate(&crd)
			data, err := yaml.Marshal(crd)
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "fixture.yaml"), append([]byte("---\n"), data...), 0o600); err != nil {
				t.Fatal(err)
			}

			crds, err := loadCRDs(dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(crds) != 1 {
				t.Fatalf("loaded %d CRDs from the fixture, want 1", len(crds))
			}
			errs := checkCRD(&crds[0], reserved)

			if len(tt.want) == 0 {
				for _, err := range errs {
					t.Errorf("unexpected error: %v", err)
				}

				return
			}
			for _, err := range errs {
				if containsAll(err.Error(), tt.want) {
					return
				}
			}
			t.Errorf("no error contains all of %q; got:\n%v", tt.want, errors.Join(errs...))
		})
	}
}

func TestLoadCRDsMissingDir(t *testing.T) {
	crds, err := loadCRDs(filepath.Join(t.TempDir(), "missing"))
	if err != nil || len(crds) != 0 {
		t.Errorf("loadCRDs(missing) = %d CRDs, %v; want 0, nil", len(crds), err)
	}
}

// TestDesignTableMatches keeps designShortNames and reservedDesignNames in
// step with the kind table in docs/design.md, which is the source of truth.
func TestDesignTableMatches(t *testing.T) {
	data, err := os.ReadFile("../../docs/design.md")
	if err != nil {
		t.Fatal(err)
	}
	// A table row: | `Kind` | `short` | OpenConfig term | Group | Written by |
	row := regexp.MustCompile("^\\| `([A-Za-z]+)` \\| `([a-z]+)` \\|[^|]*\\| ([^|]*?) \\|")
	kinds := map[string][]string{}
	reserved := map[string][]string{}
	for line := range strings.SplitSeq(string(data), "\n") {
		m := row.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if strings.HasPrefix(m[3], "Reserved") {
			reserved[m[1]] = []string{m[2]}
		} else {
			kinds[m[1]] = []string{m[2]}
		}
	}
	if len(kinds) == 0 {
		t.Fatal("found no kind table rows in docs/design.md")
	}
	if !mapsEqual(kinds, designShortNames) {
		t.Errorf("docs/design.md kinds %v, designShortNames %v", kinds, designShortNames)
	}
	if !mapsEqual(reserved, reservedDesignNames) {
		t.Errorf("docs/design.md reserved names %v, reservedDesignNames %v", reserved, reservedDesignNames)
	}
}

func mapsEqual(a, b map[string][]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if !slices.Equal(v, b[k]) {
			return false
		}
	}

	return true
}

// TestLoadCRDsMultiDocument checks that every CRD in a multi-document file
// loads and is checked, and that other kinds are skipped.
func TestLoadCRDsMultiDocument(t *testing.T) {
	_, reserved := loadReservedNames(t)

	good := fixtureCRD()
	bad := fixtureCRD()
	bad.Spec.Scope = apiextensionsv1.ClusterScoped
	var buf bytes.Buffer
	for _, doc := range []any{good, map[string]string{"apiVersion": "v1", "kind": "ConfigMap"}, bad} {
		data, err := yaml.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		buf.WriteString("---\n")
		buf.Write(data)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "crds.yaml"), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	crds, err := loadCRDs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(crds) != 2 {
		t.Fatalf("loaded %d CRDs, want 2", len(crds))
	}
	if errs := checkCRD(&crds[0], reserved); len(errs) != 0 {
		t.Errorf("first CRD: unexpected errors %v", errs)
	}
	if errs := checkCRD(&crds[1], reserved); len(errs) != 1 || !strings.Contains(errs[0].Error(), `scope is "Cluster"`) {
		t.Errorf("second CRD: got %v, want one scope error", errs)
	}
}

func containsAll(s string, subs []string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}

	return true
}
