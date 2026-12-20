// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command comet is the comet operator command line. It has no commands yet;
// the SSH tool that used to live here is now comet-ssh.
package main

import (
	"fmt"
	"io"
	"os"
	"runtime/debug"

	"github.com/spf13/cobra"
)

// version is set at link time by release builds (-X main.version=...).
var version = ""

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, buildVersion()))
}

// run executes the root command with args and returns the process exit code.
func run(args []string, stdout, stderr io.Writer, version string) int {
	cmd := newRootCommand(version)
	cmd.SetArgs(args)
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	if err := cmd.Execute(); err != nil {
		_, _ = fmt.Fprintln(stderr, "Error:", err)

		return 1
	}

	return 0
}

// newRootCommand returns the comet root command, which reports version for
// --version.
func newRootCommand(version string) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "comet",
		Short:         "Manage network element configuration",
		Version:       version,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		// Runnable, so that Args rejects an unknown command instead of
		// cobra printing help and exiting 0.
		RunE: func(c *cobra.Command, _ []string) error { return c.Help() },
	}
	cmd.AddCommand(movedCommand("exec"), movedCommand("config"))

	return cmd
}

// movedCommand returns a hidden command that fails with a pointer to the
// comet-ssh command of the same name, whatever arguments follow it.
func movedCommand(name string) *cobra.Command {
	return &cobra.Command{
		Use:                name,
		Hidden:             true,
		DisableFlagParsing: true,
		Args:               cobra.ArbitraryArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return fmt.Errorf("%q has moved to %q", "comet "+name, "comet-ssh "+name)
		},
	}
}

// buildVersion returns the link-time version, or the module version recorded
// by "go install go.datum.net/comet/cmd/comet@<version>", or "dev" for local
// builds.
func buildVersion() string {
	if version != "" {
		return version
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}

	return "dev"
}
