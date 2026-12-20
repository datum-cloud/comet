// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command comet-agent holds the element sessions for a site: it stages,
// applies, watches, commits and recovers element configuration.
// It registers no reconcilers yet.
package main

import (
	"os"

	"go.datum.net/comet/internal/buildinfo"
	"go.datum.net/comet/internal/manager"
)

// version is set at link time by release builds (-X main.version=...).
var version = ""

func main() {
	os.Exit(manager.Run("comet-agent", buildinfo.Version(version), os.Args[1:], os.Stdout, os.Stderr))
}
