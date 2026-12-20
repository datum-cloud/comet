// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package testenv starts a local Kubernetes API server with envtest for
// tests. It installs comet's CRDs from config/crd/bases and, when they exist,
// the webhook manifests in config/webhook, and returns a client whose scheme
// holds the Kubernetes built-in kinds and api/v1alpha1.
//
// envtest needs the kube-apiserver and etcd binaries in the directory that
// KUBEBUILDER_ASSETS names; `task test` installs them and sets it. Without
// it, Start skips the test, unless COMET_REQUIRE_ENVTEST=1 is set, in which
// case Start fails it. `task test` sets that too, so it cannot pass by
// skipping.
package testenv

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

const (
	// AssetsEnv names the directory holding the envtest binaries.
	AssetsEnv = "KUBEBUILDER_ASSETS"

	// RequireEnv, set to 1, turns a missing AssetsEnv into a failure.
	RequireEnv = "COMET_REQUIRE_ENVTEST"
)

// ErrNoAssets is returned by New when AssetsEnv is unset and RequireEnv is
// not 1. Callers skip their tests on it.
var ErrNoAssets = errors.New(AssetsEnv + " is unset; run the tests with `task test`")

// Env is a running envtest API server and a client for it.
type Env struct {
	// Client reads and writes through the API server with Scheme.
	Client client.Client

	// Config is the API server's REST config, for building other clients
	// or a manager.
	Config *rest.Config

	// Scheme holds the Kubernetes built-in kinds and api/v1alpha1.
	Scheme *runtime.Scheme

	// Environment is the underlying envtest environment.
	Environment *envtest.Environment
}

// Start starts an Env for one test and stops it when the test ends. It skips
// the test when the envtest binaries are not configured, as New describes.
func Start(tb testing.TB) *Env {
	tb.Helper()

	env, err := New()
	if errors.Is(err, ErrNoAssets) {
		tb.Skip(err)

		return nil
	}
	if err != nil {
		tb.Fatalf("start envtest: %v", err)

		return nil
	}
	tb.Cleanup(func() {
		if err := env.Stop(); err != nil {
			tb.Errorf("stop envtest: %v", err)
		}
	})

	return env
}

// New starts an Env. The caller stops it with Stop; TestMain uses this, and
// a single test uses Start. New returns ErrNoAssets when AssetsEnv is unset
// and RequireEnv is not 1, and a different error when RequireEnv is 1.
func New() (*Env, error) {
	if os.Getenv(AssetsEnv) == "" {
		if os.Getenv(RequireEnv) == "1" {
			return nil, fmt.Errorf("%s=1 but %s is unset", RequireEnv, AssetsEnv)
		}

		return nil, ErrNoAssets
	}

	root, err := moduleRoot()
	if err != nil {
		return nil, err
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("add Kubernetes kinds to scheme: %w", err)
	}
	if err := cometv1alpha1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("add %s to scheme: %w", cometv1alpha1.GroupVersion, err)
	}

	environment := &envtest.Environment{
		// Always start a local API server. Left nil, envtest reads
		// USE_EXISTING_CLUSTER and would run the tests, and install comet's
		// CRDs and webhooks, on the current kubeconfig context.
		UseExistingCluster: ptr.To(false),
		Scheme:             scheme,
		CRDInstallOptions: envtest.CRDInstallOptions{
			Paths:              []string{filepath.Join(root, "config", "crd", "bases")},
			ErrorIfPathMissing: false,
		},
	}
	webhookDir := filepath.Join(root, "config", "webhook")
	hasWebhooks, err := hasManifests(webhookDir)
	if err != nil {
		return nil, err
	}
	if hasWebhooks {
		environment.WebhookInstallOptions = envtest.WebhookInstallOptions{
			Paths:                    []string{webhookDir},
			IgnoreErrorIfPathMissing: false,
		}
	}

	cfg, err := environment.Start()
	if err != nil {
		return nil, fmt.Errorf("start API server: %w", err)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, errors.Join(fmt.Errorf("create client: %w", err), environment.Stop())
	}

	return &Env{Client: c, Config: cfg, Scheme: scheme, Environment: environment}, nil
}

// Stop stops the API server and etcd.
func (e *Env) Stop() error {
	return e.Environment.Stop()
}

// moduleRoot returns the nearest directory at or above the working directory
// that holds go.mod. go test runs each package in its own directory, so this
// finds the repository root from any package.
func moduleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("find module root: %w", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("find module root: no go.mod above the working directory")
		}
		dir = parent
	}
}

// hasManifests reports whether dir exists and holds at least one YAML file.
// envtest reads only the webhook configurations among them and skips other
// kinds, such as a kustomization.yaml.
func hasManifests(dir string) (bool, error) {
	for _, pattern := range []string{"*.yaml", "*.yml"} {
		matches, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil {
			return false, fmt.Errorf("list %s: %w", dir, err)
		}
		if len(matches) > 0 {
			return true, nil
		}
	}

	return false, nil
}
