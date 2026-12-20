// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build lintfixture

// Package coreimport breaks the depguard rule ssh-tool-inward on purpose.
// task lint-fixtures fails unless golangci-lint reports it; the lintfixture
// tag keeps it out of every other build.
package coreimport

import _ "go.datum.net/comet/api/v1alpha1"
