// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command comet-ssh runs CLI commands against network devices and collects
// their configurations over SSH.
package main

import (
	"os"

	"go.datum.net/comet/internal/buildinfo"
	"go.datum.net/comet/internal/sshtool/cli"

	// Registered transports.
	_ "go.datum.net/comet/internal/sshtool/driver/ssh"
)

// version is set at link time by release builds (-X main.version=...).
var version = ""

func main() {
	os.Exit(cli.Execute(buildinfo.Version(version)))
}
