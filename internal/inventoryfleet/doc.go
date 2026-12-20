// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package inventoryfleet holds comet-inventory-fleet, the Fleet sync, which
// copies Fleet's network devices into each site's NetworkElement objects.
// Only this package and cmd/comet-inventory-fleet may import Fleet modules
// (enforced by depguard in .golangci.yaml).
package inventoryfleet
