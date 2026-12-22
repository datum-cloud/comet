// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package testenv starts a local Kubernetes API server with envtest for
// tests. It installs comet's CRDs from config/crd/bases, and any others that
// WithCRDPaths names, and returns a client whose scheme holds the Kubernetes
// built-in kinds and api/v1alpha1. A test that serves the webhooks also
// installs config/webhook, with WithWebhooks.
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
	"sigs.k8s.io/controller-runtime/pkg/webhook"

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

// An Option changes what New and Start install.
type Option func(*options)

type options struct {
	webhooks bool
	crdPaths []string
}

// WithCRDPaths installs the CRDs in the given files or directories besides
// comet's, such as a pinned copy of another API's definitions.
func WithCRDPaths(paths ...string) Option {
	return func(o *options) { o.crdPaths = append(o.crdPaths, paths...) }
}

// WithWebhooks installs the webhook manifests in config/webhook. The API
// server then calls them, and refuses the writes they match while nothing
// serves them, so the test must run a manager with Env.WebhookServer.
func WithWebhooks() Option {
	return func(o *options) { o.webhooks = true }
}

// Start starts an Env for one test and stops it when the test ends. It skips
// the test when the envtest binaries are not configured, as New describes.
func Start(tb testing.TB, opts ...Option) *Env {
	tb.Helper()

	env, err := New(opts...)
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
func New(opts ...Option) (*Env, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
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
			Paths:              append([]string{filepath.Join(root, "config", "crd", "bases")}, o.crdPaths...),
			ErrorIfPathMissing: false,
		},
	}
	if o.webhooks {
		environment.WebhookInstallOptions = envtest.WebhookInstallOptions{
			Paths:                    []string{filepath.Join(root, "config", "webhook")},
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

// WebhookServer returns a webhook server that listens where the API server
// calls the webhooks WithWebhooks installed, with the certificate it expects.
func (e *Env) WebhookServer() webhook.Server {
	o := &e.Environment.WebhookInstallOptions

	return webhook.NewServer(webhook.Options{
		Host:    o.LocalServingHost,
		Port:    o.LocalServingPort,
		CertDir: o.LocalServingCertDir,
	})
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
