// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package inventory

import (
	"reflect"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	inv, err := Parse([]byte(`
devices:
  - name: core1
    host: 192.0.2.1
    platform: router-os
    groups: [site-a, edge]
    port: 2222
    username: ops
    ssh_key: ~/.ssh/id_ed25519
  - host: 192.0.2.2
    platform: switch-os
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}

	want := []Device{
		{Name: "core1", Host: "192.0.2.1", Platform: "router-os", Groups: []string{"site-a", "edge"}, Port: 2222, Username: "ops", SSHKey: "~/.ssh/id_ed25519"},
		{Name: "192.0.2.2", Host: "192.0.2.2", Platform: "switch-os"},
	}

	if len(inv.Devices) != len(want) {
		t.Fatalf("got %d devices, want %d", len(inv.Devices), len(want))
	}

	for i := range want {
		if !reflect.DeepEqual(inv.Devices[i], want[i]) {
			t.Errorf("device %d = %+v, want %+v", i, inv.Devices[i], want[i])
		}
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]struct{ doc, want string }{
		"empty":             {"devices: []", "no devices"},
		"empty file":        {"", "inventory is empty"},
		"comments only":     {"# nothing here\n", "inventory is empty"},
		"port too high":     {"devices: [{host: 192.0.2.1, platform: switch-os, port: 65536}]", "between 1 and 65535"},
		"negative port":     {"devices: [{host: 192.0.2.1, platform: switch-os, port: -1}]", "between 1 and 65535"},
		"two documents":     {"devices: [{host: 192.0.2.1, platform: switch-os}]\n---\ndevices: []\n", "single YAML document"},
		"control in name":   {"devices: [{name: \"a\\x1bb\", host: 192.0.2.1, platform: switch-os}]", "control characters"},
		"missing host":      {"devices: [{name: a, platform: switch-os}]", "host is required"},
		"missing platform":  {"devices: [{host: 192.0.2.1}]", "platform is required"},
		"empty group":       {"devices: [{host: 192.0.2.1, platform: switch-os, groups: [site-a, \"\"]}]", "a group is empty"},
		"control in group":  {"devices: [{host: 192.0.2.1, platform: switch-os, groups: [\"a\\x1bb\"]}]", "group \"a\\x1bb\" contains control characters"},
		"groups not a list": {"devices: [{host: 192.0.2.1, platform: switch-os, groups: site-a}]", "parsing inventory"},
		"unknown field":     {"devices: [{host: 192.0.2.1, platform: switch-os, pasword: x}]", "pasword"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.doc))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Parse error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

// exportedInventory is the golden file that "comet element export" must write
// for its test's fixture elements. The export's own test compares its output
// with this file, and this test loads it, so the two tools agree on the
// format without sharing code.
const exportedInventory = "testdata/exported.golden.yaml"

func TestLoadExportedInventory(t *testing.T) {
	inv, err := Load(exportedInventory)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	want := []Device{
		{Name: "edge1", Host: "192.0.2.11", Platform: "router-os", Groups: []string{"site-a", "edge", "pair-1"}},
		{Name: "tor1", Host: "192.0.2.21", Platform: "switch-os", Groups: []string{"site-b", "tor"}},
	}
	if !reflect.DeepEqual(inv.Devices, want) {
		t.Errorf("devices = %+v, want %+v", inv.Devices, want)
	}
}
