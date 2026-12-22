// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package manager runs the controller-runtime manager that each comet
// component binary is built around. Each binary passes the Setup functions
// that register its reconcilers and webhooks.
package manager

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// LeaseDuration is how long a leader's lease lasts without a renewal, which
// is controller-runtime's default made explicit. A leader that loses the
// lease has stopped by then, so the agent waits that long past another
// agent's apply before it takes the apply as stopped.
const LeaseDuration = 15 * time.Second

// A Setup registers a component's reconcilers or webhooks with its manager.
type Setup func(ctrl.Manager) error

// Run parses args as the flags of the component called name, then runs its
// manager until the process is signalled. It calls each setup, in order,
// before it starts the manager. With --version it prints
// "<name> version <version>" to stdout and returns 0 without reading a
// kubeconfig. It returns the process exit code: 2 for bad flags, 1 for any
// other failure.
func Run(name, version string, args []string, stdout, stderr io.Writer, setups ...Setup) int {
	return RunWithFlags(name, version, args, stdout, stderr, Flags{}, setups...)
}

// Flags are a component's own command-line flags and what it asks of the
// manager's. Every field is optional.
type Flags struct {
	// Add defines the flags on the component's flag set.
	Add func(*flag.FlagSet)

	// Check validates the parsed values. Its error is a usage error.
	Check func() error

	// LeaderElectionReason is why the component must not run without leader
	// election. If it is set, a start without --leader-elect is a usage error.
	LeaderElectionReason string
}

// RunWithFlags is Run for a component with flags of its own. They are checked
// before any setup runs, and not at all with --version.
func RunWithFlags(name, version string, args []string, stdout, stderr io.Writer, flags Flags, setups ...Setup) int {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	if flags.Add != nil {
		flags.Add(fs)
	}
	showVersion := fs.Bool("version", false, "Print the version and exit.")
	metricsAddr := fs.String("metrics-bind-address", "0", `The address the metrics endpoint binds to, or "0" to disable it.`)
	probeAddr := fs.String("health-probe-bind-address", ":8081", "The address the health probe endpoint binds to.")
	leaderElect := fs.Bool("leader-elect", false, "Enable leader election, so that only one replica is active.")
	zapOpts := zap.Options{}
	zapOpts.BindFlags(fs)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}

		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "Error: unexpected argument %q\n", fs.Arg(0))

		return 2
	}
	if *showVersion {
		_, _ = fmt.Fprintf(stdout, "%s version %s\n", name, version)

		return 0
	}

	if flags.LeaderElectionReason != "" && !*leaderElect {
		_, _ = fmt.Fprintf(stderr, "Error: %s needs --leader-elect: %s\n", name, flags.LeaderElectionReason)

		return 2
	}
	if flags.Check != nil {
		if err := flags.Check(); err != nil {
			_, _ = fmt.Fprintf(stderr, "Error: %v\n", err)

			return 2
		}
	}

	zapOpts.DestWriter = stderr
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))
	log := ctrl.Log.WithName(name)

	if err := start(name, *metricsAddr, *probeAddr, *leaderElect, setups); err != nil {
		log.Error(err, "manager failed")

		return 1
	}

	return 0
}

// start builds the manager and runs it until the process is signalled.
func start(name, metricsAddr, probeAddr string, leaderElect bool, setups []Setup) error {
	cfg, err := config.GetConfig()
	if err != nil {
		return fmt.Errorf("load kubeconfig: %w", err)
	}
	scheme, err := newScheme()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         leaderElect,
		LeaderElectionID:       name + ".comet.datumapis.com",
		LeaseDuration:          ptr.To(LeaseDuration),
	})
	if err != nil {
		return fmt.Errorf("create manager: %w", err)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return fmt.Errorf("add health check: %w", err)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return fmt.Errorf("add ready check: %w", err)
	}
	for _, setup := range setups {
		if err := setup(mgr); err != nil {
			return fmt.Errorf("set up %s: %w", name, err)
		}
	}

	return mgr.Start(ctrl.SetupSignalHandler())
}

// newScheme returns a scheme holding the Kubernetes built-in kinds and
// comet's own.
func newScheme() (*runtime.Scheme, error) {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		return nil, fmt.Errorf("add Kubernetes kinds to scheme: %w", err)
	}
	if err := cometv1alpha1.AddToScheme(s); err != nil {
		return nil, fmt.Errorf("add comet kinds to scheme: %w", err)
	}

	return s, nil
}
