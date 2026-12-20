// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

// The SSH commands fail with a pointer to comet-ssh, whatever follows them.
func TestMovedCommands(t *testing.T) {
	tests := map[string]struct {
		args []string
		want string
	}{
		"exec":            {[]string{"exec"}, "comet-ssh exec"},
		"exec with flags": {[]string{"exec", "--host", "192.0.2.1", "-c", "show version"}, "comet-ssh exec"},
		"config":          {[]string{"config"}, "comet-ssh config"},
		"config get":      {[]string{"config", "get", "-o", "configs"}, "comet-ssh config"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(tt.args, &stdout, &stderr, "v1.2.3"); code == 0 {
				t.Fatalf("exit code = 0, want non-zero")
			}
			if !strings.Contains(stderr.String(), tt.want) {
				t.Errorf("stderr = %q, want it to name %q", stderr.String(), tt.want)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want empty", stdout.String())
			}
		})
	}
}

func TestVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--version"}, &stdout, &stderr, "v1.2.3"); code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "v1.2.3") {
		t.Errorf("stdout = %q, want the version", stdout.String())
	}
}

func TestUnknownArgument(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"bogus"}, &stdout, &stderr, "v1.2.3"); code == 0 {
		t.Fatalf("exit code = 0, want non-zero")
	}
}

// comet links neither the SSH tool nor scrapligo.
func TestNoSSHDependencies(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("go not found on PATH: %v", err)
	}
	out, err := exec.Command(gobin, "list", "-deps", ".").Output()
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}
	for _, pkg := range strings.Fields(string(out)) {
		for _, banned := range []string{"github.com/scrapli/scrapligo", "go.datum.net/comet/internal/sshtool"} {
			if pkg == banned || strings.HasPrefix(pkg, banned+"/") {
				t.Errorf("cmd/comet depends on %s", pkg)
			}
		}
	}
}
