// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build !linux && !darwin

package cli

import "os"

// newSocketDir makes a private directory in the temporary directory. This
// system has no lock to tell a directory in use from one left behind.
func newSocketDir() (dir string, unlock func(), err error) {
	dir, err = os.MkdirTemp("", "comet-provider-")

	return dir, func() {}, err
}

// removeStaleSocketDirs does nothing on this system.
func removeStaleSocketDirs() {}
