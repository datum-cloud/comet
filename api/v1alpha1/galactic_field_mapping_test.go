// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// mappingDoc lists the comet fields that match Galactic fields.
const mappingDoc = "../../docs/api/galactic-field-mapping.md"

// resolveJSONPath follows a JSON path such as spec.familySettings[].afi
// through t's fields by their JSON names, and reports whether it exists.
func resolveJSONPath(t reflect.Type, path string) bool {
	for seg := range strings.SplitSeq(strings.ReplaceAll(path, "[]", ""), ".") {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct {
			return false
		}
		found := false
		for f := range t.Fields() {
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == seg {
				t, found = f.Type, true

				break
			}
		}
		if !found {
			return false
		}
	}

	return true
}

// TestGalacticFieldMapping checks docs/api/galactic-field-mapping.md: it
// pins a full Galactic commit, has a row for each matched field, and every
// comet path it names exists in comet's types.
func TestGalacticFieldMapping(t *testing.T) {
	data, err := os.ReadFile(mappingDoc)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(data)

	if !regexp.MustCompile("(?m)^Galactic revision: `[0-9a-f]{40}`$").MatchString(doc) {
		t.Errorf("%s does not pin a full Galactic commit SHA", mappingDoc)
	}

	kinds := map[string]reflect.Type{}
	for _, obj := range intentObjects() {
		typ := reflect.TypeOf(obj).Elem()
		kinds[typ.Name()] = typ
	}

	row := regexp.MustCompile("(?m)^\\| `([A-Za-z]+)\\.([^`]+)` \\| [^|]*`[^|]+\\| (Copy|Derived|#75 decides) \\|")
	rows := row.FindAllStringSubmatch(doc, -1)
	if len(rows) < 60 {
		t.Fatalf("found %d mapping rows in %s, want at least 60", len(rows), mappingDoc)
	}
	seen := map[string]bool{}
	for _, m := range rows {
		kind, path := m[1], m[2]
		seen[kind] = true
		typ, ok := kinds[kind]
		if !ok {
			t.Errorf("%s.%s: %s is not an intent kind", kind, path, kind)

			continue
		}
		if !resolveJSONPath(typ, path) {
			t.Errorf("%s.%s does not exist in comet's types", kind, path)
		}
	}
	for _, kind := range []string{"BGPNeighbor", "BGPPeerGroup", "BGPInstance", "PolicyDefinition", "PrefixSet", "CommunitySet", "BGPNetwork", "StaticRoute"} {
		if !seen[kind] {
			t.Errorf("%s has no row in %s", kind, mappingDoc)
		}
	}
}

func TestResolveJSONPath(t *testing.T) {
	typ := reflect.TypeFor[BGPNeighbor]()
	for path, want := range map[string]bool{
		"spec.familySettings[].prefixLimit.maximum": true,
		"spec.transport.extendedNextHop":            true,
		"spec.bfd.enabled":                          true,
		"spec.transport.bfdProfile":                 false,
		"spec.authSecretRef":                        false,
		"spec.peerASN.value":                        false,
	} {
		if got := resolveJSONPath(typ, path); got != want {
			t.Errorf("resolveJSONPath(BGPNeighbor, %q) = %t, want %t", path, got, want)
		}
	}
}
