// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

// Run executes the comet command line with args and returns the process exit
// code. version is what --version reports.
func Run(args []string, stdout, stderr io.Writer, version string) int {
	ctx, stop := SignalContext(context.Background())
	defer stop()

	cmd := newRootCommand(version)
	cmd.SetArgs(args)
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	if err := cmd.ExecuteContext(ctx); err != nil {
		_, _ = fmt.Fprintln(stderr, "Error:", err)

		return 1
	}

	return 0
}

// SignalContext returns a context that ends on SIGINT or SIGTERM. A command
// that returns when it ends runs its deferred cleanup, which is how a
// provider that [StartProvider] started is stopped on a signal. After the
// first signal the default handling is back, so a second one ends a cleanup
// that hangs.
func SignalContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)

	return ctx, stop
}

// configFlag is the persistent flag that names the config file.
const configFlag = "config"

// ConfigFromCommand loads the config file for a command under the root
// command: the one --config names, else COMET_CONFIG, else the default path.
func ConfigFromCommand(cmd *cobra.Command) (*Config, error) {
	path, err := cmd.Flags().GetString(configFlag)
	if err != nil {
		return nil, err
	}

	return LoadConfig(path)
}

// newRootCommand returns the comet root command.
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
	cmd.PersistentFlags().String(configFlag, "", fmt.Sprintf("Config file (default: $%s, then comet/config.yaml under the user config directory)", ConfigEnv))
	cmd.AddCommand(NewElementCommand(), movedCommand("exec"), movedCommand("config"))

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
