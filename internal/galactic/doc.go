// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package galactic holds comet-galactic, which reads Galactic's fabric
// topology and writes the element side of its BGP sessions as BGPNeighbor
// objects. Only this package and cmd/comet-galactic may import Galactic
// modules (enforced by depguard in .golangci.yaml).
package galactic
