// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package platformtest

import (
	"slices"
	"testing"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/protobuf/proto"
)

func TestParsePath(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want *gnmi.Path
	}{
		{"/", &gnmi.Path{}},
		{"/interfaces", &gnmi.Path{Elem: []*gnmi.PathElem{{Name: "interfaces"}}}},
		{"openconfig:/system/aaa", &gnmi.Path{Origin: "openconfig", Elem: []*gnmi.PathElem{{Name: "system"}, {Name: "aaa"}}}},
		{"/a[k=v][j=*]/b", &gnmi.Path{Elem: []*gnmi.PathElem{{Name: "a", Key: map[string]string{"k": "v", "j": "*"}}, {Name: "b"}}}},
		{`/routes/route[prefix=198.51.100.0/24]`, &gnmi.Path{Elem: []*gnmi.PathElem{{Name: "routes"}, {Name: "route", Key: map[string]string{"prefix": "198.51.100.0/24"}}}}},
		{`/a[k=x\]y]/b\/c`, &gnmi.Path{Elem: []*gnmi.PathElem{{Name: "a", Key: map[string]string{"k": "x]y"}}, {Name: "b/c"}}}},
	} {
		t.Run(tc.in, func(t *testing.T) {
			got, err := ParsePath(tc.in)
			if err != nil {
				t.Fatal(err)
			}
			if !proto.Equal(got, tc.want) {
				t.Fatalf("ParsePath(%q) = %v, want %v", tc.in, got, tc.want)
			}
			back, err := ParsePath(formatPath(got))
			if err != nil || !proto.Equal(back, got) {
				t.Fatalf("formatPath %q does not parse back: %v, %v", formatPath(got), back, err)
			}
		})
	}
}

func TestParsePathRefuses(t *testing.T) {
	for _, in := range []string{
		"", "interfaces", "oc:interfaces", "/a/", "//a", "/a[k]", "/a[=v]", "/a[k=v", "/a[k=v]x", "/a[k=v][k=w]", `/a\`, "foo/bar:/x", ":/x", "a[b]:/x",
	} {
		if p, err := ParsePath(in); err == nil {
			t.Errorf("ParsePath(%q) = %v, want an error", in, p)
		}
	}
}

func TestMatching(t *testing.T) {
	p := func(s string) *gnmi.Path { return MustParsePaths(s)[0] }
	for _, tc := range []struct {
		path, pattern      string
		under, overlapping bool
	}{
		{"/interfaces/interface[name=eth0]/config/mtu", "/interfaces/interface[name=*]", true, true},
		{"/interfaces/interface[name=eth0]", "/interfaces/interface[name=eth0]", true, true},
		{"openconfig:/interfaces", "/interfaces", true, true},
		{"/openconfig-interfaces:interfaces", "/interfaces", true, true},
		{"/interfaces/interface[name=eth0]", "/interfaces/interface[name=mgmt0]", false, false},
		{"/interfaces", "/interfaces/interface[name=mgmt0]", false, true},
		{"/interfaces/interface", "/interfaces/interface[name=mgmt0]", false, true},
		{"/system", "/routes", false, false},
		{"native:/interfaces", "/interfaces", false, false},
	} {
		if got := under(p(tc.path), p(tc.pattern)); got != tc.under {
			t.Errorf("under(%s, %s) = %v, want %v", tc.path, tc.pattern, got, tc.under)
		}
		if got := overlaps(p(tc.path), p(tc.pattern)); got != tc.overlapping {
			t.Errorf("overlaps(%s, %s) = %v, want %v", tc.path, tc.pattern, got, tc.overlapping)
		}
	}
}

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
		s = append(s, formatPath(l))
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
		t.Errorf("no leaf of %q is under %s", s, formatPath(rule))
	}
	// A pattern key is matched against the list entry's member of that name.
	if other := MustParsePaths("/interfaces/interface[name=eth9]")[0]; anyUnder(got, other) {
		t.Errorf("a leaf of %q is under %s", s, formatPath(other))
	}
}

func anyUnder(paths []*gnmi.Path, pattern *gnmi.Path) bool {
	return slices.ContainsFunc(paths, func(p *gnmi.Path) bool { return under(p, pattern) })
}

func TestFields(t *testing.T) {
	coverage := []string{"Interface.spec.mtu", "Interface.spec.addresses"}
	if !covered(coverage, "Interface", "spec.addresses.ip") {
		t.Error("an entry does not cover a field under it")
	}
	if covered(coverage, "Interface", "spec.mtuX") || covered(coverage, "Route", "spec.mtu") {
		t.Error("an entry covers a field it does not name")
	}
}
