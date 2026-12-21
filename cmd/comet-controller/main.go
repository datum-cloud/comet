// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command comet-controller resolves comet intent into revisions and element
// bindings and runs the rollout manager.
// So far it resolves element bindings, and checks platforms and intent against
// the provider's declaration. Its webhooks need a serving certificate, which
// controller-runtime reads from its default directory.
package main

import (
	"os"

	"go.datum.net/comet/internal/buildinfo"
	"go.datum.net/comet/internal/controller"
	"go.datum.net/comet/internal/manager"
)

// version is set at link time by release builds (-X main.version=...).
var version = ""

func main() {
	os.Exit(manager.Run("comet-controller", buildinfo.Version(version), os.Args[1:], os.Stdout, os.Stderr, controller.Setup))
}
