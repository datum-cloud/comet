// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package providerv1alpha1

import (
	"bytes"
	"testing"
)

func TestCanonicalJSONKeyOrder(t *testing.T) {
	keys := []string{"mtu", "description", "enabled", "name", "addresses", "zeta", "alpha"}
	build := func(order []int) map[string]any {
		m := map[string]any{}
		for _, i := range order {
			m[keys[i]] = map[string]any{"value": i, "nested": map[string]any{"b": 2, "a": 1}}
		}
		return m
	}
	want, err := CanonicalJSON(build([]int{0, 1, 2, 3, 4, 5, 6}))
	if err != nil {
		t.Fatal(err)
	}
	for _, order := range [][]int{
		{6, 5, 4, 3, 2, 1, 0},
		{3, 0, 6, 1, 5, 2, 4},
		{2, 4, 6, 0, 1, 3, 5},
	} {
		// Go randomizes map iteration, so run each order many times.
		for range 50 {
			got, err := CanonicalJSON(build(order))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("order %v gave\n%s\nwant\n%s", order, got, want)
			}
		}
	}
}

func TestCanonicalJSONDifferentValues(t *testing.T) {
	values := []any{
		map[string]any{"mtu": 1500},
		map[string]any{"mtu": 9000},
		map[string]any{"MTU": 1500},
		map[string]any{"mtu": "1500"},
		map[string]any{"mtu": []any{1500}},
		map[string]any{"mtu": 1500, "enabled": true},
		map[string]any{"mtu": 1500, "enabled": false},
		map[string]any{"mtu": nil},
		map[string]any{},
	}
	seen := map[string]int{}
	for i, v := range values {
		got, err := CanonicalJSON(v)
		if err != nil {
			t.Fatal(err)
		}
		if j, dup := seen[string(got)]; dup {
			t.Errorf("values %d and %d both encode as %s", j, i, got)
		}
		seen[string(got)] = i
	}
}

func TestCanonicalize(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{`{ "b" : 1 , "a" : [ 1, 2 ] }`, `{"a":[1,2],"b":1}`},
		{`{"html":"<a&b>"}`, `{"html":"<a&b>"}`},
		{`{"n":1.0}`, `{"n":1}`},
		{`{"n":-0}`, `{"n":0}`},
		{`{"n":1.5e0}`, `{"n":1.5}`},
		{`{"n":-0.0}`, `{"n":0}`},
		{`{"n":1e19}`, `{"n":10000000000000000000}`},
		{`{"n":10000000000000000000}`, `{"n":10000000000000000000}`},
		{`{"n":1e21}`, `{"n":1e+21}`},
		{`{"n":0.1}`, `{"n":0.1}`},
		{`{"n":123456789012345678901234567890}`, `{"n":123456789012345678901234567890}`},
		{`{"é":1,"e":2,"z":3}`, `{"e":2,"z":3,"é":1}`},
		{`"tab\there"`, `"tab\there"`},
		{`null`, `null`},
	} {
		got, err := Canonicalize([]byte(tc.in))
		if err != nil {
			t.Errorf("Canonicalize(%s): %v", tc.in, err)
			continue
		}
		if string(got) != tc.want {
			t.Errorf("Canonicalize(%s) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

func TestCanonicalizeRefuses(t *testing.T) {
	for _, in := range []string{
		`{"a":1,"a":2}`,
		`{"a":1} {"b":2}`,
		`{"a":`,
		`{"n":1e999}`,
		``,
	} {
		if got, err := Canonicalize([]byte(in)); err == nil {
			t.Errorf("Canonicalize(%q) = %s, want an error", in, got)
		}
	}
}
