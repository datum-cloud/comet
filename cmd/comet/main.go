// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command comet is the comet operator command line, which internal/cli
// holds. The SSH tool that used to live here is now comet-ssh.
package main

import (
	"io"
	"os"

	"go.datum.net/comet/internal/buildinfo"
	"go.datum.net/comet/internal/cli"
)

// version is set at link time by release builds (-X main.version=...).
var version = ""

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, buildinfo.Version(version)))
}

// run executes the root command with args and returns the process exit code.
func run(args []string, stdout, stderr io.Writer, version string) int {
	return cli.Run(args, stdout, stderr, version)
}
