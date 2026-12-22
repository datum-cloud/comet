// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build lintfixture

// Package galacticimport breaks the depguard rule galactic on purpose.
// task lint-fixtures fails unless golangci-lint reports it; the lintfixture
// tag keeps it out of every other build.
package galacticimport

import _ "go.datum.net/galactic/api/network/v1alpha1"
