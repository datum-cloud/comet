// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"os/exec"
	"syscall"
)

// dieWithParent makes the kernel kill the process cmd starts when the thread
// that starts it ends, which a kill of this process does to every thread.
// SIGKILL, because nothing is left to wait for a provider that takes its time
// over SIGTERM.
func dieWithParent(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
