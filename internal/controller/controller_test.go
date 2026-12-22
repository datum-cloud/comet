// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/testenv"
)

// controllerEnv is an API server with comet-controller running against it.
type controllerEnv struct {
	*testenv.Env
	*identities

	// cached reads through the controller's cache.
	cached client.Client

	// stop stops the controller.
	stop func()

	// clock replaces the release reconciler's clock, and is nil for the real
	// one.
	clock clock.PassiveClock

	// t is the test that started the API server, which outlives a restart.
	t *testing.T
}

// startController runs comet-controller's reconcilers and webhooks, as Setup
// registers them and under its own identity, against a new API server until
// the test ends.
func startController(t *testing.T) *controllerEnv {
	t.Helper()

	return startControllerOn(t, nil)
}

// startControllerOn is startController with the release reconciler on this
// clock, which the test steps.
func startControllerOn(t *testing.T, clk clock.PassiveClock) *controllerEnv {
	t.Helper()
	env := testenv.Start(t, testenv.WithWebhooks())
	c := &controllerEnv{Env: env, identities: newIdentities(t, env), clock: clk, t: t}
	c.run(t)

	return c
}

// restart stops the controller and starts a new one against the same API
// server, as a new leader takes over. It forgets everything it held in memory.
func (c *controllerEnv) restart(t *testing.T) {
	t.Helper()
	c.stop()
	c.run(t)
}

func (c *controllerEnv) run(t *testing.T) {
	t.Helper()
	mgr, err := ctrl.NewManager(c.configs[cometController], ctrl.Options{
		Scheme:        c.Scheme,
		Metrics:       metricsserver.Options{BindAddress: "0"},
		WebhookServer: c.WebhookServer(),
		// Controller names are unique per process, and more than one test
		// runs them.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := testConfig()
	cfg.clock = c.clock
	if err := Setup(mgr, cfg); err != nil {
		t.Fatal(err)
	}
	// Not t.Context(), which ends before the cleanups that delete objects
	// through the webhooks.
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	var once sync.Once
	c.stop = func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				c.t.Errorf("manager: %v", err)
			}
		})
	}
	// Runs before the cleanup that stops the API server, also after a restart
	// in a subtest.
	c.t.Cleanup(c.stop)
	started := mgr.GetWebhookServer().StartedChecker()
	eventually(t, func() error { return started(nil) })
	c.cached = mgr.GetClient()
}

// fixture writes one case's objects as the deployment repo.
type fixture struct {
	client.Client
	ns string

	// agent writes as comet-agent.
	agent client.Client

	// clients write as each writer, by managed-by value.
	clients map[string]client.Client

	// cached reads through the controller's cache.
	cached client.Client
}

// newFixture returns a fixture for the installation namespace. Every case
// shares it, so they cannot run in parallel. When the case ends, its objects
// are deleted and gone from the controller's cache.
func newFixture(t *testing.T, env *controllerEnv) *fixture {
	t.Helper()
	t.Cleanup(func() {
		ctx := context.Background()
		eventually(t, func() error {
			// Again each time, because the controller creates a deployment
			// that is deleted before its enrollment.
			if err := env.deleteAll(ctx); err != nil {
				return err
			}
			for kind := range writersByKind {
				list, err := newList(env.Scheme, kind)
				if err != nil {
					return err
				}
				if err := env.cached.List(ctx, list); err != nil {
					return err
				}
				if n := meta.LenList(list); n > 0 {
					return fmt.Errorf("%d %s objects left", n, kind)
				}
			}

			return nil
		})
	})

	return &fixture{Client: authoringClient{env.clients[deploymentRepo]}, ns: testNamespace, agent: env.clients[cometAgent], clients: env.clients, cached: env.cached}
}

func newList(scheme *runtime.Scheme, kind string) (client.ObjectList, error) {
	obj, err := scheme.New(cometv1alpha1.GroupVersion.WithKind(kind + "List"))
	if err != nil {
		return nil, err
	}
	list, ok := obj.(client.ObjectList)
	if !ok {
		return nil, fmt.Errorf("%T is not a list", obj)
	}

	return list, nil
}

// eventually calls check until it returns nil, and fails with its last error
// after 20 seconds.
func eventually(t *testing.T, check func() error) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
