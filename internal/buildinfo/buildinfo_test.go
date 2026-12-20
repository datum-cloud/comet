// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package buildinfo

import "testing"

func TestVersion(t *testing.T) {
	if got := Version("v1.2.3"); got != "v1.2.3" {
		t.Errorf("Version(%q) = %q, want the link-time version", "v1.2.3", got)
	}
	if got := Version(""); got == "" {
		t.Error("Version(\"\") is empty, want the module version or \"dev\"")
	}
}
