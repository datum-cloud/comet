// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmitest

import (
	"maps"
	"slices"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
)

// leaf is one leaf of a subtree: its full path and its value. A leaf-list,
// and a list whose keys are unknown, counts as one leaf holding the array.
type leaf struct {
	elems []*gpb.PathElem
	value any
}

// leaves flattens the value v found at elems into its leaves, keyed by
// pathString. listKeys names the key leaves of a list by its name; a list it
// does not name is keyed by name when every entry has one.
func leaves(elems []*gpb.PathElem, v any, listKeys map[string][]string) map[string]leaf {
	out := map[string]leaf{}
	n := len(elems)
	if list, ok := v.([]any); ok && n > 0 && len(elems[n-1].GetKey()) == 0 {
		flattenList(out, elems[:n-1], elems[n-1].GetName(), list, listKeys)
		return out
	}
	flatten(out, elems, v, listKeys)
	return out
}

func flatten(out map[string]leaf, base []*gpb.PathElem, v any, listKeys map[string][]string) {
	m, ok := v.(map[string]any)
	if !ok {
		out[pathString(base)] = leaf{elems: base, value: v}
		return
	}
	for k, c := range m {
		if list, ok := c.([]any); ok {
			flattenList(out, base, k, list, listKeys)
			continue
		}
		flatten(out, appendElem(base, &gpb.PathElem{Name: k}), c, listKeys)
	}
}

func flattenList(out map[string]leaf, base []*gpb.PathElem, name string, list []any, listKeys map[string][]string) {
	if len(list) == 0 {
		// An empty list or leaf-list holds no leaves.
		return
	}
	keys := keyNames(name, list, listKeys)
	if keys == nil {
		p := appendElem(base, &gpb.PathElem{Name: name})
		out[pathString(p)] = leaf{elems: p, value: list}
		return
	}
	for _, e := range list {
		entry := e.(map[string]any)
		key := make(map[string]string, len(keys))
		for _, k := range keys {
			key[k] = leafString(entry[k])
		}
		flatten(out, appendElem(base, &gpb.PathElem{Name: name, Key: key}), entry, listKeys)
	}
}

// keyNames returns the key leaves of list, or nil when they are unknown or
// an entry lacks one, so the list is treated as a single leaf.
func keyNames(name string, list []any, listKeys map[string][]string) []string {
	keys, ok := listKeys[name]
	if !ok {
		keys = []string{"name"}
	}
	for _, e := range list {
		entry, ok := e.(map[string]any)
		if !ok {
			return nil
		}
		for _, k := range keys {
			if _, ok := entry[k]; !ok {
				return nil
			}
		}
	}
	return keys
}

func appendElem(base []*gpb.PathElem, e *gpb.PathElem) []*gpb.PathElem {
	return append(slices.Clip(base), e)
}

// sortedKeys returns m's keys in order, so notifications list leaves
// deterministically.
func sortedKeys(m map[string]leaf) []string {
	return slices.Sorted(maps.Keys(m))
}
