// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	"slices"
	"testing"
)

// TestInventoryKindsRegistered checks that AddToScheme registers each
// inventory kind and its list.
func TestInventoryKindsRegistered(t *testing.T) {
	kinds, err := registeredKinds()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"NetworkElement", "NetworkElementList",
		"NetworkElementBinding", "NetworkElementBindingList",
		"Platform", "PlatformList",
	} {
		if !slices.Contains(kinds, want) {
			t.Errorf("registeredKinds() = %v, missing %s", kinds, want)
		}
	}
}
