// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package cli implements the commands of the comet command line that read
// the cluster. It imports nothing from the SSH tool: the inventory file that
// "comet element export" writes is the only thing the two share.
package cli

import (
	"github.com/spf13/cobra"
)

// NewElementCommand returns the "element" command group. Its commands read
// NetworkElement objects from the cluster that the kubeconfig names.
func NewElementCommand() *cobra.Command {
	var cluster clusterOptions

	cmd := &cobra.Command{
		Use:   "element",
		Short: "Work with network elements",
		Args:  cobra.NoArgs,
		// Runnable, so that Args rejects an unknown command instead of
		// cobra printing help and exiting 0.
		RunE: func(c *cobra.Command, _ []string) error { return c.Help() },
	}
	cluster.addFlags(cmd.PersistentFlags())
	cmd.AddCommand(newElementExportCommand(&cluster))

	return cmd
}
