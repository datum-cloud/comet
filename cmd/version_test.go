// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package cmd_test builds every comet binary and checks that each reports
// its version, and that comet-controller refuses to run without leader
// election.
package cmd_test

import (
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// testVersion is linked into every binary the way release builds link theirs.
const testVersion = "v0.0.0-versiontest"

// binaries lists every command under cmd/. TestVersion fails when a command
// is added or removed without updating it.
var binaries = []string{
	"comet",
	"comet-agent",
	"comet-controller",
	"comet-galactic",
	"comet-gnmitest",
	"comet-inventory-fleet",
	"comet-provider-reference",
	"comet-ssh",
}

func TestVersion(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("go not found on PATH: %v", err)
	}

	listed := mainPackages(t, gobin)
	if !slices.Equal(listed, binaries) {
		t.Fatalf("commands under cmd/ = %v, want %v", listed, binaries)
	}

	dir := t.TempDir()
	build := exec.Command(gobin, "build", "-ldflags", "-X main.version="+testVersion, "-o", dir+string(filepath.Separator), "./...")
	if msg, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, msg)
	}

	for _, name := range binaries {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command(filepath.Join(dir, name), "--version")
			var stderr strings.Builder
			cmd.Stderr = &stderr
			stdout, err := cmd.Output()
			if err != nil {
				t.Fatalf("%s --version: %v (stderr %q)", name, err, stderr.String())
			}
			line, _, _ := strings.Cut(string(stdout), "\n")
			if want := name + " version " + testVersion; line != want {
				t.Errorf("version line = %q, want %q", line, want)
			}
		})
	}

	// Two active replicas could promote two deployments at once.
	t.Run("comet-controller without leader election", func(t *testing.T) {
		out, err := exec.Command(filepath.Join(dir, "comet-controller")).CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 || !strings.Contains(string(out), "comet-controller needs --leader-elect: ") {
			t.Errorf("start = %v with output %q, want exit code 2 and the missing flag", err, out)
		}
	})
}

// mainPackages returns the names of the main packages under cmd/, sorted.
func mainPackages(t *testing.T, gobin string) []string {
	t.Helper()
	out, err := exec.Command(gobin, "list", "-f", `{{if eq .Name "main"}}{{.ImportPath}}{{end}}`, "./...").Output()
	if err != nil {
		t.Fatalf("go list ./...: %v", err)
	}
	var names []string
	for _, pkg := range strings.Fields(string(out)) {
		names = append(names, pkg[strings.LastIndex(pkg, "/")+1:])
	}
	slices.Sort(names)

	return names
}
