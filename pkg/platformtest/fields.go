// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package platformtest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// A field is one leaf a typed object sets, as a JSON path from the object's
// root such as `spec.mtu`. Array items are not indexed: a leaf inside an item
// of `spec.addresses` is `spec.addresses.ip`. Only fields under `spec` are
// rendered, so only they are checked against coverage.
type field struct {
	res  *providerv1alpha1.Resource
	path string
}

func (f field) String() string {
	return fmt.Sprintf("%s/%s.%s", f.res.GetKind(), f.res.GetName(), f.path)
}

// specFields returns every leaf under spec that res sets, sorted.
func specFields(res *providerv1alpha1.Resource) ([]string, error) {
	dec := json.NewDecoder(bytes.NewReader(res.GetJson()))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("%s/%s: %w", res.GetKind(), res.GetName(), err)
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

// covered reports whether a coverage entry reaches kind's field path: an
// entry covers its own field and every field under it.
func covered(coverage []string, kind, path string) bool {
	for _, entry := range coverage {
		k, p, ok := strings.Cut(entry, ".")
		if ok && k == kind && within(path, p) {
			return true
		}
	}
	return false
}

// within reports whether field path is at or under field path ancestor.
func within(path, ancestor string) bool {
	return path == ancestor || strings.HasPrefix(path, ancestor+".")
}

// uncoveredFields returns every spec field of resources that the coverage
// does not reach.
func uncoveredFields(coverage []string, resources []*providerv1alpha1.Resource) ([]field, error) {
	var out []field
	for _, res := range resources {
		paths, err := specFields(res)
		if err != nil {
			return nil, err
		}
		for _, p := range paths {
			if !covered(coverage, res.GetKind(), p) {
				out = append(out, field{res: res, path: p})
			}
		}
	}
	return out, nil
}

// refusedField resolves a refusal's `<Kind>/<name>.<json path>` against the
// resources in the request. A name may hold dots, so the longest matching
// `<Kind>/<name>.` prefix wins.
func refusedField(s string, resources []*providerv1alpha1.Resource) (field, bool) {
	var best field
	found := false
	for _, res := range resources {
		prefix := res.GetKind() + "/" + res.GetName() + "."
		if strings.HasPrefix(s, prefix) && len(s) > len(prefix) && (!found || len(prefix) > len(best.res.GetKind())+len(best.res.GetName())+2) {
			best, found = field{res: res, path: s[len(prefix):]}, true
		}
	}
	return best, found
}
