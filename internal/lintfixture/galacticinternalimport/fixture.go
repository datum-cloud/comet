// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build lintfixture

// Package galacticinternalimport breaks the depguard rule galactic on
// purpose, through the internal package that wraps Galactic. task
// lint-fixtures fails unless golangci-lint reports it; the lintfixture tag
// keeps it out of every other build.
package galacticinternalimport

import _ "go.datum.net/comet/internal/galactic"
