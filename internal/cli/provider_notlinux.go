// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !linux

package cli

import "os/exec"

// dieWithParent does nothing: only Linux has a parent-death signal. A
// provider outlives a process that is killed here.
func dieWithParent(*exec.Cmd) {}
