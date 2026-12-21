// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package declaration reads what a platform provider declares: its path
// patterns and its coverage. comet-controller and the conformance kit
// (pkg/platformtest) share it, so that admission refuses what the kit makes a
// provider refuse.
//
// It imports neither testing nor anything under comet's internal/, so other
// modules can import it.
package declaration
