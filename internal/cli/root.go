// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"errors"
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

	return runCommand(ctx, newRootCommand(version), args, stdout, stderr)
}

// runCommand runs cmd with args and returns the exit code: 0, or 1 for an
// error, or the code of an exitError.
func runCommand(ctx context.Context, cmd *cobra.Command, args []string, stdout, stderr io.Writer) int {
	cmd.SetArgs(args)
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	err := cmd.ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	code := 1
	if exit, ok := errors.AsType[*exitError](err); ok {
		code, err = exit.code, exit.err
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "Error:", err)
	}

	return code
}

// exitError ends a command with an exit code of its own. A nil err prints
// nothing: the code alone is the answer, as with a diff that found changes.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string {
	if e.err == nil {
		return fmt.Sprintf("exit status %d", e.code)
	}

	return e.err.Error()
}

func (e *exitError) Unwrap() error { return e.err }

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
