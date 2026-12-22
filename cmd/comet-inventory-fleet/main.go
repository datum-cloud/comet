// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command comet-inventory-fleet copies Fleet's network devices into each
// site's NetworkElement objects. It watches Fleet, writes each site's
// elements to that site's cluster with a credential for that cluster, and
// marks an element whose device is gone as not synced. It refuses to start
// on a configuration that is incomplete or names a site twice.
package main

import (
	"os"

	ctrl "sigs.k8s.io/controller-runtime"

	"go.datum.net/comet/internal/buildinfo"
	"go.datum.net/comet/internal/inventoryfleet"
	"go.datum.net/comet/internal/manager"
)

// version is set at link time by release builds (-X main.version=...).
var version = ""

func main() {
	var (
		options  inventoryfleet.Options
		settings *inventoryfleet.Settings
	)
	flags := manager.Flags{
		Add: options.BindFlags,
		Check: func() (err error) {
			settings, err = options.Load()

			return err
		},
	}
	setup := func(mgr ctrl.Manager) error { return inventoryfleet.Setup(mgr, settings) }
	os.Exit(manager.RunWithFlags("comet-inventory-fleet", buildinfo.Version(version), os.Args[1:], os.Stdout, os.Stderr, flags, setup))
}
