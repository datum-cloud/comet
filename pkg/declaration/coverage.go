// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package declaration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// ElementRefField is the field of every intent kind that names its network
// element. It is never rendered, so it is not part of coverage: [SpecFields]
// and [Uncovered] leave it and every field under it out.
const ElementRefField = "spec.networkElementRef"

// SpecFields returns every leaf that object, a typed object as JSON, sets
// under spec, sorted. Each is a JSON path from the object's root, such as
// `spec.mtu`. Array items are not indexed: a leaf inside an item of
// `spec.addresses` is `spec.addresses.ip`. An empty object is a leaf. Only
// fields under spec are rendered, so only they are checked against coverage.
func SpecFields(object []byte) ([]string, error) {
	dec := json.NewDecoder(bytes.NewReader(object))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("decode object: %w", err)
	}
	spec, ok := obj["spec"]
	if !ok {
		return nil, nil
	}
	var out []string
	walkFields("spec", spec, &out)
	slices.Sort(out)
	return slices.Compact(out), nil
}

func walkFields(path string, v any, out *[]string) {
	if path == ElementRefField {
		return
	}
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 0 {
			*out = append(*out, path)
		}
		for k, m := range t {
			walkFields(path+"."+k, m, out)
		}
	case []any:
		if !allObjects(t) || len(t) == 0 {
			*out = append(*out, path)
			return
		}
		for _, item := range t {
			walkFields(path, item, out)
		}
	default:
		*out = append(*out, path)
	}
}

func allObjects(items []any) bool {
	for _, item := range items {
		if _, ok := item.(map[string]any); !ok {
			return false
		}
	}
	return true
}

// Covered reports whether a coverage entry, `<Kind>.<json path>`, reaches
// kind's field path. An entry covers its own field and every field under it.
func Covered(coverage []string, kind, path string) bool {
	for _, entry := range coverage {
		k, p, ok := strings.Cut(entry, ".")
		if ok && k == kind && Within(path, p) {
			return true
		}
	}
	return false
}

// Within reports whether field path is at or under field path ancestor.
func Within(path, ancestor string) bool {
	return path == ancestor || strings.HasPrefix(path, ancestor+".")
}

// Uncovered returns the leaves under spec that object, a typed object of
// kind as JSON, sets and coverage does not reach, sorted.
func Uncovered(coverage []string, kind string, object []byte) ([]string, error) {
	fields, err := SpecFields(object)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(fields, func(f string) bool { return Covered(coverage, kind, f) }), nil
}
