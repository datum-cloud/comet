// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command comet-galactic reads Galactic's fabric topology and writes the
// element side of its BGP sessions into comet's intent, as BGPNeighbor and
// BGPPeerGroup objects labeled as its own. It is the only binary that links
// Galactic.
package main

import (
	"os"

	ctrl "sigs.k8s.io/controller-runtime"

	"go.datum.net/comet/internal/buildinfo"
	"go.datum.net/comet/internal/galactic"
	"go.datum.net/comet/internal/manager"
)

// version is set at link time by release builds (-X main.version=...).
var version = ""

func main() {
	var cfg galactic.Config
	setup := func(mgr ctrl.Manager) error { return galactic.Setup(mgr, &cfg) }
	flags := manager.Flags{Add: cfg.BindFlags}
	os.Exit(manager.RunWithFlags("comet-galactic", buildinfo.Version(version), os.Args[1:], os.Stdout, os.Stderr, flags, setup))
}
