// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package platformtest

import (
	"slices"
	"testing"

	"github.com/openconfig/gnmi/proto/gnmi"

	"go.datum.net/comet/pkg/declaration"
)

func TestLeaves(t *testing.T) {
	val := &gnmi.TypedValue{Value: &gnmi.TypedValue_JsonIetfVal{JsonIetfVal: []byte(
		`{"openconfig-interfaces:interface":[{"name":"eth0","config":{"mtu":9000}}],"tags":["a","b"],"empty":{}}`,
	)}}
	got, err := leaves(MustParsePaths("/interfaces")[0], val)
	if err != nil {
		t.Fatal(err)
	}
	var s []string
	for _, l := range got {
		s = append(s, declaration.FormatPath(l))
	}
	want := map[string]bool{
		"/interfaces/openconfig-interfaces:interface[name=eth0]/name":       true,
		"/interfaces/openconfig-interfaces:interface[name=eth0]/config/mtu": true,
		"/interfaces/tags":  true,
		"/interfaces/empty": true,
	}
	if len(s) != len(want) {
		t.Fatalf("leaves = %q, want %d leaves", s, len(want))
	}
	for _, l := range s {
		if !want[l] {
			t.Errorf("unexpected leaf %s; leaves %q", l, s)
		}
	}
	rule := MustParsePaths("/interfaces/interface[name=*]/config")[0]
	if !anyUnder(got, rule) {
		t.Errorf("no leaf of %q is under %s", s, declaration.FormatPath(rule))
	}
	// A pattern key is matched against the list entry's member of that name.
	if other := MustParsePaths("/interfaces/interface[name=eth9]")[0]; anyUnder(got, other) {
		t.Errorf("a leaf of %q is under %s", s, declaration.FormatPath(other))
	}
}

func anyUnder(paths []*gnmi.Path, pattern *gnmi.Path) bool {
	return slices.ContainsFunc(paths, func(p *gnmi.Path) bool { return declaration.Under(p, pattern) })
}
