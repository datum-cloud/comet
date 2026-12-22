// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package galactic holds comet-galactic, which reads Galactic's fabric
// topology and writes the element side of its BGP sessions as BGPNeighbor
// objects, with the BGPPeerGroup a session's peer profile maps to. Only this
// package and cmd/comet-galactic may import Galactic modules (enforced by
// depguard in .golangci.yaml).
//
// plan.go decides what to write, as pure functions of the Galactic objects
// of one namespace. It follows what Galactic's own generator writes for a
// cell's routers, so that the two ends of a session are generated from the
// same records and the same relationship. mapping.go maps the fields. The
// reconciler in reconciler.go writes the result and reports on it; it never
// deletes an object, and its objects carry no owner reference and no
// finalizer, so they stay when the module stops.
package galactic
