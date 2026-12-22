// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command comet-agent holds the element sessions for a site: it stages,
// applies, watches, commits and recovers element configuration.
// So far it holds the sessions, reports each element's identity and whether it
// is managed out of band, and publishes the platform providers' declarations.
package main

import (
	"os"

	"go.datum.net/comet/internal/agent"
	"go.datum.net/comet/internal/buildinfo"
	"go.datum.net/comet/internal/manager"
)

// version is set at link time by release builds (-X main.version=...).
var version = ""

func main() {
	opts := agent.Options{Version: buildinfo.Version(version)}
	flags := manager.Flags{Add: opts.AddFlags, Check: opts.Check}
	os.Exit(manager.RunWithFlags("comet-agent", opts.Version, os.Args[1:], os.Stdout, os.Stderr, flags, opts.Setup))
}
