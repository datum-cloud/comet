// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package buildinfo reports the version a comet binary was built at.
package buildinfo

import "runtime/debug"

// Version returns linkTime when it is set, as release builds do with
// -X main.version=..., otherwise the module version that "go install
// <package>@<version>" records, otherwise "dev".
func Version(linkTime string) string {
	if linkTime != "" {
		return linkTime
	}
	if bi, ok := debug.ReadBuildInfo(); ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}

	return "dev"
}
