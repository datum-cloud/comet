// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The runner starts the reference provider, built as a binary, and reads its
// declaration. After Stop the process has exited and the socket directory is
// gone.
func TestStartProvider(t *testing.T) {
	binary := referenceBinary(t)
	parent := socketParent(t)

	p, err := StartProvider(t.Context(), binary)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()

	var names []string
	for _, d := range p.Declarations {
		names = append(names, d.GetName()+"@"+d.GetSemanticsVersion())
	}
	if want := referencePlatform + "@" + referenceVersion; len(names) != 1 || names[0] != want {
		t.Errorf("declarations = %v, want [%s]", names, want)
	}
	info, err := os.Stat(p.dir)
	if err != nil {
		t.Fatalf("socket directory: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Errorf("socket directory mode = %o, want 700", perm)
	}
	if err := syscall.Kill(p.Pid(), 0); err != nil {
		t.Fatalf("provider process is not running: %v", err)
	}

	p.Stop()
	p.Stop() // A second Stop does nothing.
	wantExited(t, p.Pid())
	wantNoSocketDir(t, parent)
}

// A provider whose context ends is stopped without a call to Stop.
func TestStartProviderStopsWithContext(t *testing.T) {
	binary := referenceBinary(t)
	parent := socketParent(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p, err := StartProvider(ctx, binary)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Stop()

	cancel()
	wantExited(t, p.Pid())
	p.Stop() // Returns once the directory is removed.
	wantNoSocketDir(t, parent)
}

// A context that ends while the provider starts is reported as that, and not
// as a provider that exited.
func TestStartProviderCanceledWhileStarting(t *testing.T) {
	binary := neverServes(t)
	parent := socketParent(t)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(200*time.Millisecond, cancel)

	_, err := StartProvider(ctx, binary)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	wantNoSocketDir(t, parent)
}

// neverServes returns a provider binary that runs until it is signalled
// without ever creating its socket.
func neverServes(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "never-serves")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	return path
}

// A helper process that runs the runner is sent an interrupt. The provider
// process has exited and the socket directory is gone.
func TestSignalStopsProvider(t *testing.T) {
	for name, sig := range map[string]syscall.Signal{"interrupt": syscall.SIGINT, "termination": syscall.SIGTERM} {
		t.Run(name, func(t *testing.T) {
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
			if _, err := os.Stat(dir); err != nil {
				t.Fatalf("socket directory before the signal: %v", err)
			}
			if err := syscall.Kill(pid, 0); err != nil {
				t.Fatalf("provider process before the signal: %v", err)
			}

			if err := helper.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- helper.Wait() }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("helper: %v (stderr %q)", err, stderr.String())
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the helper did not exit after the signal")
			}

			wantExited(t, pid)
			wantNoSocketDir(t, parent)
		})
	}
}

// A binary that exits before serving fails with its exit status and leaves no
// socket directory.
func TestStartProviderExitsBeforeServing(t *testing.T) {
	parent := socketParent(t)
	t.Setenv(helperEnv, helperExit)

	_, err := StartProvider(t.Context(), os.Args[0])
	if err == nil {
		t.Fatal("StartProvider succeeded for a binary that exits")
	}
	for _, want := range []string{"exited before serving", "exit status 3", "refusing to serve"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to hold %q", err, want)
		}
	}
	wantNoSocketDir(t, parent)
}

// A binary that cannot be started leaves no socket directory either.
func TestStartProviderMissingBinary(t *testing.T) {
	parent := socketParent(t)

	_, err := StartProvider(t.Context(), "/nonexistent/comet-provider")
	if err == nil || !strings.Contains(err.Error(), "/nonexistent/comet-provider") {
		t.Fatalf("error = %v, want it to name the binary", err)
	}
	wantNoSocketDir(t, parent)
}
