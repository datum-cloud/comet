// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build lintfixture

// Package internalimport breaks the depguard rule public on purpose.
// task lint-fixtures fails unless golangci-lint reports it; the lintfixture
// tag keeps it out of every other build.
package internalimport

import _ "go.datum.net/comet/internal/buildinfo"
