// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package testenv

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// TestStart starts envtest with whatever CRDs and webhooks the repository
// has, none before the first kind lands, and lists namespaces through the
// returned client.
func TestStart(t *testing.T) {
	env := Start(t)

	var namespaces corev1.NamespaceList
	if err := env.Client.List(t.Context(), &namespaces); err != nil {
		t.Fatalf("list namespaces: %v", err)
	}
	found := false
	for _, ns := range namespaces.Items {
		if ns.Name == "default" {
			found = true
		}
	}
	if !found {
		t.Errorf("namespace default not listed; got %d namespaces", len(namespaces.Items))
	}
	if !env.Scheme.IsVersionRegistered(cometv1alpha1.GroupVersion) {
		t.Errorf("%s is not registered in the scheme", cometv1alpha1.GroupVersion)
	}
}

// fakeTB records Skip and Fatal instead of stopping the goroutine, so the
// test can check which one Start called.
type fakeTB struct {
	testing.TB

	skipped bool
	failed  string
}

func (f *fakeTB) Helper()                           {}
func (f *fakeTB) Skip(args ...any)                  { f.skipped = true }
func (f *fakeTB) Fatalf(format string, args ...any) { f.failed = fmt.Sprintf(format, args...) }

func TestStartWithoutAssets(t *testing.T) {
	tests := []struct {
		name     string
		require  string
		wantSkip bool
	}{
		{name: "plain go test skips", require: "", wantSkip: true},
		{name: "task test fails", require: "1", wantSkip: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(AssetsEnv, "")
			t.Setenv(RequireEnv, tt.require)

			_, err := New()
			if got := errors.Is(err, ErrNoAssets); got != tt.wantSkip {
				t.Errorf("New() error = %v, errors.Is(ErrNoAssets) = %t, want %t", err, got, tt.wantSkip)
			}

			tb := &fakeTB{TB: t}
			if env := Start(tb); env != nil {
				t.Fatalf("Start returned an Env without envtest binaries")
			}
			if tb.skipped != tt.wantSkip {
				t.Errorf("skipped = %t, want %t", tb.skipped, tt.wantSkip)
			}
			if failed := tb.failed != ""; failed == tt.wantSkip {
				t.Errorf("failed = %t (%q), want %t", failed, tb.failed, !tt.wantSkip)
			}
		})
	}
}

func TestHasManifests(t *testing.T) {
	dir := t.TempDir()
	if got, err := hasManifests(filepath.Join(dir, "missing")); err != nil || got {
		t.Errorf("missing directory: got %t, %v; want false, nil", got, err)
	}
	if got, err := hasManifests(dir); err != nil || got {
		t.Errorf("empty directory: got %t, %v; want false, nil", got, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifests.yaml"), []byte("---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := hasManifests(dir); err != nil || !got {
		t.Errorf("directory with a manifest: got %t, %v; want true, nil", got, err)
	}
}
