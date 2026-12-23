// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "rule.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExtractWritesTheGroups(t *testing.T) {
	out, err := extract("../../config/monitoring/rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(out), "groups:\n") || !strings.Contains(string(out), "alert: CometAgentHeartbeatStale") {
		t.Errorf("unexpected output:\n%s", out)
	}
}

func TestExtractRefusesOtherKinds(t *testing.T) {
	if _, err := extract(write(t, "kind: PodMonitor\nspec:\n  groups: [{}]\n")); err == nil {
		t.Error("a PodMonitor was accepted")
	}
	if _, err := extract(write(t, "kind: PrometheusRule\nspec: {}\n")); err == nil {
		t.Error("a rule with no groups was accepted")
	}
}
