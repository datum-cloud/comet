// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package cli holds the comet command line: its config file, the runner that
// starts a platform provider binary on the workstation, and Connect, which
// the element commands call to reach one element over gNMI.
//
// It speaks to elements over gNMI only, and does not import internal/agent:
// the agent's tests call into this package. It imports nothing from the SSH
// tool either: the inventory file that "comet element export" writes is the
// only thing the two share.
package cli
