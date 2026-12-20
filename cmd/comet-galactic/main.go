// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command comet-galactic reads Galactic's fabric topology and writes the
// element side of its BGP sessions into comet's intent.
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
	os.Exit(manager.Run("comet-galactic", buildinfo.Version(version), os.Args[1:], os.Stdout, os.Stderr))
}
