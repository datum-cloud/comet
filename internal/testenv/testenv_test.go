// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package testenv

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// TestStart starts envtest with the repository's CRDs and lists namespaces
// through the returned client.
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

// TestStartIgnoresExistingCluster checks that USE_EXISTING_CLUSTER=true
// cannot point the tests at the kubeconfig's cluster. The kubeconfig here
// names an unreachable documentation address, so a regression fails the
// host check instead of touching a real cluster.
func TestStartIgnoresExistingCluster(t *testing.T) {
	home := t.TempDir()
	kubeconfig := filepath.Join(home, "kubeconfig")
	const cfg = `apiVersion: v1
kind: Config
clusters:
- name: remote
  cluster:
    server: https://192.0.2.1:6443
contexts:
- name: remote
  context:
    cluster: remote
    user: remote
users:
- name: remote
  user:
    token: not-a-secret
current-context: remote
`
	if err := os.WriteFile(kubeconfig, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("KUBECONFIG", kubeconfig)
	t.Setenv("USE_EXISTING_CLUSTER", "true")

	env := Start(t)

	u, err := url.Parse(env.Config.Host)
	if err != nil {
		t.Fatalf("parse API server host %q: %v", env.Config.Host, err)
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		t.Fatalf("API server host is %q, want a loopback address", env.Config.Host)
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

// TestWebhooks checks that the webhook manifests are installed only with
// WithWebhooks. A test that serves no webhook could otherwise write nothing
// they match.
func TestWebhooks(t *testing.T) {
	for name, tc := range map[string]struct {
		opts []Option
		want bool
	}{
		"by default":        {nil, false},
		"with WithWebhooks": {[]Option{WithWebhooks()}, true},
	} {
		t.Run(name, func(t *testing.T) {
			env := Start(t, tc.opts...)

			var configs admissionregistrationv1.ValidatingWebhookConfigurationList
			if err := env.Client.List(t.Context(), &configs); err != nil {
				t.Fatal(err)
			}
			if got := len(configs.Items) > 0; got != tc.want {
				t.Errorf("webhooks installed = %t, want %t", got, tc.want)
			}
		})
	}
}
