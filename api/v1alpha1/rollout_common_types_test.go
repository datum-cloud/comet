// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import "testing"

func TestChangeClassRank(t *testing.T) {
	order := []ChangeClass{
		ChangeClassNoChange, ChangeClassNonDisruptive, ChangeClassSessionReset, ChangeClassInterfaceFlap, ChangeClassDisruptive,
		"SomethingNew",
	}
	for i, c := range order {
		if got := c.Rank(); got != i {
			t.Errorf("%s ranks %d, want %d", c, got, i)
		}
		for j, other := range order {
			if got, want := c.AtLeast(other), i >= j; got != want {
				t.Errorf("%s.AtLeast(%s) = %t, want %t", c, other, got, want)
			}
		}
	}
}
