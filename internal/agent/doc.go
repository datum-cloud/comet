// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package agent holds comet-agent, the only component that holds element
// credentials. It holds every element session for its site, and stages,
// activates, watches, commits and recovers revisions over gNMI, with a
// provider rendering each one.
package agent
