// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package declaration

import (
	"slices"
	"testing"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/protobuf/proto"
)

func mustParse(t *testing.T, s string) *gnmi.Path {
	t.Helper()
	p, err := ParsePath(s)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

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
			back, err := ParsePath(FormatPath(got))
			if err != nil || !proto.Equal(back, got) {
				t.Fatalf("formatPath %q does not parse back: %v, %v", FormatPath(got), back, err)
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
	p := func(s string) *gnmi.Path { return mustParse(t, s) }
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
		if got := Under(p(tc.path), p(tc.pattern)); got != tc.under {
			t.Errorf("Under(%s, %s) = %v, want %v", tc.path, tc.pattern, got, tc.under)
		}
		if got := Overlaps(p(tc.path), p(tc.pattern)); got != tc.overlapping {
			t.Errorf("Overlaps(%s, %s) = %v, want %v", tc.path, tc.pattern, got, tc.overlapping)
		}
	}
}

func TestFields(t *testing.T) {
	coverage := []string{"Interface.spec.mtu", "Interface.spec.addresses"}
	if !Covered(coverage, "Interface", "spec.addresses.ip") {
		t.Error("an entry does not cover a field under it")
	}
	if Covered(coverage, "Interface", "spec.mtuX") || Covered(coverage, "Route", "spec.mtu") {
		t.Error("an entry covers a field it does not name")
	}
}

// TestUncoveredIgnoresElementRef checks that the reference to the network
// element is never uncovered, and that nothing else is left out with it.
func TestUncoveredIgnoresElementRef(t *testing.T) {
	coverage := []string{"VLAN.spec.vlanID"}
	for name, tc := range map[string]struct {
		object string
		want   []string
	}{
		"only the element reference is not listed": {`{"spec":{"networkElementRef":{"name":"leaf1"},"vlanID":10}}`, nil},
		"another field is not listed":              {`{"spec":{"networkElementRef":{"name":"leaf1"},"vlanID":10,"name":"servers"}}`, []string{"spec.name"}},
		"a field whose name only starts the same":  {`{"spec":{"networkElementRefs":["leaf1"],"vlanID":10}}`, []string{"spec.networkElementRefs"}},
		"the same name deeper in spec":             {`{"spec":{"vlanID":10,"peer":{"networkElementRef":{"name":"leaf1"}}}}`, []string{"spec.peer.networkElementRef.name"}},
		"an empty object":                          {`{"spec":{"vlanID":10,"options":{}}}`, []string{"spec.options"}},
		"no spec":                                  {`{"metadata":{"name":"v"}}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Uncovered(coverage, "VLAN", []byte(tc.object))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("Uncovered = %q, want %q", got, tc.want)
			}
		})
	}
	if _, err := Uncovered(coverage, "VLAN", []byte(`{`)); err == nil {
		t.Error("Uncovered accepted an object that is not JSON")
	}
}

func TestNeverOwnedConflict(t *testing.T) {
	for _, tc := range []struct {
		name, owned, never string
		want               bool
	}{
		{"owned at never-owned", "/system/aaa", "/system/aaa", true},
		{"owned under never-owned", "/system/aaa/authentication", "/system/aaa", true},
		{"owned entry under a never-owned wildcard", "/interfaces/interface[name=eth0]", "/interfaces/interface[name=*]", true},
		{"both every entry", "/interfaces/interface[name=*]", "/interfaces/interface[name=*]", true},
		{"never-owned deeper than owned", "/system", "/system/aaa", true},
		{"root owned", "/", "/system/aaa", true},
		{"the same path with an origin and a module prefix", "openconfig:/openconfig-system:system", "/system/aaa", true},
		{"never-owned wildcard under an owned entry", "/interfaces/interface[name=eth0]", "/interfaces/interface[name=*]/state", true},
		{"owned names the whole list", "/interfaces/interface", "/interfaces/interface[name=mgmt0]", true},
		{"never-owned inside an entry of an owned wildcard", "/interfaces/interface[name=*]", "/interfaces/interface[name=mgmt0]/config", true},
		{"owned names a whole list inside each entry", "/interfaces/interface[name=*]/units/unit", "/interfaces/interface[name=mgmt0]/units/unit[index=0]", true},
		{"owned leaves out one of the entry's keys", "/protocols/protocol[identifier=*]", "/protocols/protocol[identifier=BGP][name=main]", true},

		{"never-owned excludes an entry", "/interfaces/interface[name=*]", "/interfaces/interface[name=mgmt0]", false},
		{"never-owned excludes an entry above owned", "/interfaces/interface[name=*]/config", "/interfaces/interface[name=mgmt0]", false},
		{"never-owned excludes a nested entry", "/interfaces/interface[name=*]/units/unit[index=*]", "/interfaces/interface[name=mgmt0]/units/unit[index=0]", false},
		{"another entry", "/interfaces/interface[name=eth0]", "/interfaces/interface[name=mgmt0]", false},
		{"another subtree", "/vlans", "/system/aaa", false},
		{"another origin", "native:/system", "/system/aaa", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := NeverOwnedConflict(mustParse(t, tc.owned), mustParse(t, tc.never)); got != tc.want {
				t.Errorf("NeverOwnedConflict(%s, %s) = %v, want %v", tc.owned, tc.never, got, tc.want)
			}
		})
	}
}
