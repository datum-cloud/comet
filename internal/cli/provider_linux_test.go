// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Linux only: no other system the CLI is built for has a parent-death signal,
// so there a provider outlives a CLI that is killed, as the README says.

package cli

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A helper process that runs the runner is killed, so it cleans up nothing.
// The provider process has exited, and the next run removes the socket
// directory the helper left behind.
func TestKillStopsProvider(t *testing.T) {
	binary := referenceBinary(t)
	parent := socketParent(t)

	helper := exec.Command(os.Args[0])
	helper.Env = append(os.Environ(), helperEnv+"="+helperRunner, helperBinaryEnv+"="+binary)
	var stderr strings.Builder
	helper.Stderr = &stderr
	stdout, err := helper.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := helper.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = helper.Process.Kill() }()

	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		_ = helper.Wait()
		t.Fatalf("read the helper's report: %v (stderr %q)", err, stderr.String())
	}
	var pid int
	var dir string
	if _, err := fmt.Sscanf(line, "%d %s", &pid, &dir); err != nil {
		t.Fatalf("helper reported %q: %v", line, err)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("provider process before the kill: %v", err)
	}

	// A run beside the helper's leaves the directory the helper holds.
	other, err := StartProvider(t.Context(), binary)
	if err != nil {
		t.Fatal(err)
	}
	other.Stop()
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("a second run removed the socket directory of a running one: %v", err)
	}

	if err := helper.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	if err := helper.Wait(); !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("helper: %v, want it killed (stderr %q)", err, stderr.String())
	}

	wantGone(t, pid)
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("socket directory after the kill, which nothing has removed yet: %v", err)
	}

	next, err := StartProvider(t.Context(), binary)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Stop()
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the next run left %s behind (stat: %v)", dir, err)
	}
	if _, err := os.Stat(next.dir); err != nil {
		t.Errorf("the next run's own socket directory: %v", err)
	}
	next.Stop()
	wantNoSocketDir(t, parent)
}

// wantGone fails unless the process pid, which is not this process's child,
// has exited. Its new parent may not have reaped it yet, so a zombie counts.
func wantGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		state := "gone"
		if stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); err == nil {
			// The state follows the command name, which is in parentheses.
			fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
			if len(fields) > 0 {
				state = fields[0]
			}
		}
		if state == "gone" || state == "Z" || state == "X" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d is still running (state %s)", pid, state)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
