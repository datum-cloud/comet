// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package bundle

import (
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

const (
	namespace = "comet-system"
	configDir = "../../config"
	// providerName is what the tests substitute for ${PROVIDER_NAME}.
	providerName = "reference"
)

// rendered is the output of one kustomization directory.
type rendered []*unstructured.Unstructured

// render builds a directory of config/ as Flux does: with no load
// restriction, so that a directory may name files in its siblings.
func render(t *testing.T, dir string) rendered {
	t.Helper()
	opts := krusty.MakeDefaultOptions()
	opts.LoadRestrictions = 0 // LoadRestrictionsNone
	m, err := krusty.MakeKustomizer(opts).Run(filesys.MakeFsOnDisk(), filepath.Join(configDir, dir))
	if err != nil {
		t.Fatalf("kustomize build %s: %v", dir, err)
	}
	out, err := m.AsYaml()
	if err != nil {
		t.Fatalf("encode %s: %v", dir, err)
	}
	// The provider template names itself with ${PROVIDER_NAME}, which Flux
	// substitutes after the build. Any other variable is a mistake.
	text := strings.ReplaceAll(string(out), "${PROVIDER_NAME}", providerName)
	if i := strings.Index(text, "${"); i >= 0 {
		t.Fatalf("%s renders an unexpected variable near %q", dir, text[i:min(i+30, len(text))])
	}
	var objs rendered
	dec := yaml.NewYAMLOrJSONDecoder(strings.NewReader(text), 4096)
	for {
		u := &unstructured.Unstructured{}
		if err := dec.Decode(&u.Object); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decode %s: %v", dir, err)
		}
		if len(u.Object) > 0 {
			objs = append(objs, u)
		}
	}
	return objs
}

// of returns the objects of a kind.
func (r rendered) of(kind string) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, u := range r {
		if u.GetKind() == kind {
			out = append(out, u)
		}
	}
	return out
}

// get returns the one object of a kind and name, or fails.
func get[T any](t *testing.T, r rendered, kind, name string) *T {
	t.Helper()
	for _, u := range r.of(kind) {
		if u.GetName() == name {
			var v T
			if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &v); err != nil {
				t.Fatalf("convert %s %s: %v", kind, name, err)
			}
			return &v
		}
	}
	t.Fatalf("no %s named %s in the rendered bundle", kind, name)
	return nil
}

// all converts every object of a kind.
func all[T any](t *testing.T, r rendered, kind string) []T {
	t.Helper()
	var out []T
	for _, u := range r.of(kind) {
		var v T
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &v); err != nil {
			t.Fatalf("convert %s %s: %v", kind, u.GetName(), err)
		}
		out = append(out, v)
	}
	return out
}

// TestEveryDirectoryBuilds renders each kustomization under config/.
func TestEveryDirectoryBuilds(t *testing.T) {
	var dirs []string
	err := filepath.WalkDir(configDir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == "kustomization.yaml" {
			rel, _ := filepath.Rel(configDir, filepath.Dir(p))
			dirs = append(dirs, rel)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"base", "crd", "webhook-install", "provider", "monitoring", "examples/overlay"} {
		found := false
		for _, d := range dirs {
			found = found || d == want
		}
		if !found {
			t.Errorf("config/%s has no kustomization.yaml", want)
		}
	}
	for _, d := range dirs {
		t.Run(d, func(t *testing.T) {
			if len(render(t, d)) == 0 {
				t.Errorf("config/%s renders nothing", d)
			}
		})
	}
}

// TestCRDsAllListed fails when a generated CRD is missing from
// config/crd/kustomization.yaml, which lists them by hand.
func TestCRDsAllListed(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(configDir, "crd", "bases", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no CRDs in config/crd/bases: %v", err)
	}
	got := render(t, "base").of("CustomResourceDefinition")
	if len(got) != len(files) {
		t.Errorf("the base installs %d CRDs, config/crd/bases has %d files", len(got), len(files))
	}
	for _, u := range got {
		if !strings.HasSuffix(u.GetName(), ".comet.datumapis.com") {
			t.Errorf("CRD %s is not in the comet group", u.GetName())
		}
	}
}
