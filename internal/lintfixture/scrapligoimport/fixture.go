// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build lintfixture

// Package scrapligoimport breaks the depguard rule ssh-tool on purpose.
// task lint-fixtures fails unless golangci-lint reports it; the lintfixture
// tag keeps it out of every other build.
package scrapligoimport

import _ "github.com/scrapli/scrapligo/driver/generic"
