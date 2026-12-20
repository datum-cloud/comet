// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package manager

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunVersion(t *testing.T) {
	isolateKubeconfig(t)
	var stdout, stderr bytes.Buffer
	if code := Run("comet-test", "v1.2.3", []string{"--version"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	if got, want := stdout.String(), "comet-test version v1.2.3\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

func TestRunBadArguments(t *testing.T) {
	isolateKubeconfig(t)
	tests := map[string][]string{
		"unknown flag":        {"--bogus"},
		"positional argument": {"bogus"},
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := Run("comet-test", "v1.2.3", args, &stdout, &stderr); code != 2 {
				t.Errorf("exit code = %d, want 2", code)
			}
			if stderr.Len() == 0 {
				t.Error("stderr is empty, want the reason")
			}
		})
	}
}

// Without a kubeconfig the manager fails before it starts.
func TestRunNoKubeconfig(t *testing.T) {
	isolateKubeconfig(t)
	var stdout, stderr bytes.Buffer
	if code := Run("comet-test", "v1.2.3", nil, &stdout, &stderr); code != 1 {
		t.Fatalf("exit code = %d, want 1 (stderr %q)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "load kubeconfig") {
		t.Errorf("stderr = %q, want the kubeconfig error", stderr.String())
	}
}

// isolateKubeconfig points every kubeconfig source the manager reads at
// nothing, so a test can never reach a developer's cluster: KUBECONFIG names
// a missing file, HOME is empty, and the in-cluster variables are unset.
func isolateKubeconfig(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("KUBECONFIG", filepath.Join(home, "missing-kubeconfig"))
	for _, name := range []string{"KUBERNETES_SERVICE_HOST", "KUBERNETES_SERVICE_PORT"} {
		t.Setenv(name, "") // restores the original value after the test
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("unset %s: %v", name, err)
		}
	}
}
