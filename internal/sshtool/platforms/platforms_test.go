// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package platforms

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.datum.net/comet/internal/sshtool/inventory"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "relative.yaml"), "relative definition")

	abs := filepath.Join(t.TempDir(), "absolute.yaml")
	writeFile(t, abs, "absolute definition")

	path := filepath.Join(dir, "platforms.yaml")
	writeFile(t, path, `
platforms:
  - name: builtin-os
    ssh: {scrapli_platform: some_platform, config_command: show config}
  - name: relative-os
    ssh: {scrapli_definition: relative.yaml, config_command: show running}
  - name: absolute-os
    ssh: {scrapli_definition: `+abs+`, config_command: show running}
`)

	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if len(got) != 3 {
		t.Fatalf("got %d platforms, want 3", len(got))
	}

	b := got["builtin-os"]
	if b.Name != "builtin-os" || b.SSH.ScrapliPlatform != "some_platform" || b.SSH.ScrapliDefinition != nil || b.SSH.ConfigCommand != "show config" {
		t.Errorf("builtin-os = %+v", b.SSH)
	}

	if d := string(got["relative-os"].SSH.ScrapliDefinition); d != "relative definition" {
		t.Errorf("relative-os definition = %q, want the file next to the platforms file", d)
	}

	if d := string(got["absolute-os"].SSH.ScrapliDefinition); d != "absolute definition" {
		t.Errorf("absolute-os definition = %q", d)
	}
}

func TestParseErrors(t *testing.T) {
	const ssh = "ssh: {scrapli_platform: p, config_command: c}"

	cases := map[string]struct{ doc, want string }{
		"empty":             {"", "empty"},
		"two documents":     {"platforms: [{name: a, " + ssh + "}]\n---\nplatforms: []\n", "single YAML document"},
		"no platforms":      {"platforms: []", "defines no platforms"},
		"unknown field":     {"platforms: [{name: a, " + ssh + ", vendor: x}]", "vendor"},
		"unknown ssh field": {"platforms: [{name: a, ssh: {scrapli_platform: p, config_command: c, port: 22}}]", "port"},
		"missing name":      {"platforms: [{" + ssh + "}]", "name is required"},
		"name with space":   {"platforms: [{name: a b, " + ssh + "}]", "whitespace"},
		"duplicate name":    {"platforms: [{name: a, " + ssh + "}, {name: a, " + ssh + "}]", `duplicate platform name "a"`},
		"no ssh":            {"platforms: [{name: a}]", "ssh settings are required"},
		"no config command": {"platforms: [{name: a, ssh: {scrapli_platform: p}}]", "config_command is required"},
		"control in config": {`platforms: [{name: a, ssh: {scrapli_platform: p, config_command: "show\nrun"}}]`, "control characters"},
		"both sources":      {"platforms: [{name: a, ssh: {scrapli_platform: p, scrapli_definition: d.yaml, config_command: c}}]", "exactly one"},
		"neither source":    {"platforms: [{name: a, ssh: {config_command: c}}]", "exactly one"},
		"missing definition": {
			"platforms: [{name: a, ssh: {scrapli_definition: missing.yaml, config_command: c}}]",
			"missing.yaml",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.doc), t.TempDir())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

// A definition path that is not a regular file, or is too large, fails the
// load without hanging or reading it whole.
func TestParseRejectsUnusableDefinitionFiles(t *testing.T) {
	dir := t.TempDir()

	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}

	writeFile(t, filepath.Join(dir, "big.yaml"), strings.Repeat("#", maxDefinitionBytes+1))

	cases := map[string]string{
		"subdir":   "is not a regular file",
		"big.yaml": "is larger than",
	}

	for def, want := range cases {
		t.Run(def, func(t *testing.T) {
			doc := "platforms: [{name: a, ssh: {scrapli_definition: " + def + ", config_command: c}}]"

			_, err := Parse([]byte(doc), dir)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("error = %v, want containing %q", err, want)
			}
		})
	}
}

// The example platforms file loads, and defines every platform the example
// inventory uses.
func TestExamples(t *testing.T) {
	defined, err := Load("../../../examples/platforms.example.yaml")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	inv, err := inventory.Load("../../../examples/inventory.example.yaml")
	if err != nil {
		t.Fatalf("inventory.Load: %v", err)
	}

	for _, d := range inv.Devices {
		if _, ok := defined[d.Platform]; !ok {
			t.Errorf("device %q: platform %q is not in the example platforms file", d.Name, d.Platform)
		}
	}
}
