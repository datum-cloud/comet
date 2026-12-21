// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command comet-controller resolves comet intent into revisions and element
// bindings and runs the rollout manager. It refuses to start without
// --leader-elect, because only one replica may promote. The webhooks need the
// --writer-identity flags, and a serving certificate, which controller-runtime
// reads from its default directory.
package main

import (
	"os"

	ctrl "sigs.k8s.io/controller-runtime"

	"go.datum.net/comet/internal/buildinfo"
	"go.datum.net/comet/internal/controller"
	"go.datum.net/comet/internal/manager"
)

// version is set at link time by release builds (-X main.version=...).
var version = ""

func main() {
	var cfg controller.Config
	setup := func(mgr ctrl.Manager) error { return controller.Setup(mgr, &cfg) }
	flags := manager.Flags{Add: cfg.BindFlags, LeaderElectionReason: "two active replicas could promote two deployments at once"}
	os.Exit(manager.RunWithFlags("comet-controller", buildinfo.Version(version), os.Args[1:], os.Stdout, os.Stderr, flags, setup))
}
