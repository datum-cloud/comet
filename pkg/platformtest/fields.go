// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package platformtest

import (
	"fmt"
	"slices"
	"strings"

	"go.datum.net/comet/pkg/declaration"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// A field is one leaf a resource sets, as a path [declaration.SpecFields]
// returns, or a field above one.
type field struct {
	res  *providerv1alpha1.Resource
	path string
}

func (f field) String() string {
	return fmt.Sprintf("%s/%s.%s", f.res.GetKind(), f.res.GetName(), f.path)
}

// uncoveredFields returns every spec field of resources that the coverage
// does not reach.
func uncoveredFields(coverage []string, resources []*providerv1alpha1.Resource) ([]field, error) {
	var out []field
	for _, res := range resources {
		paths, err := declaration.Uncovered(coverage, res.GetKind(), res.GetJson())
		if err != nil {
			return nil, fmt.Errorf("%s/%s: %w", res.GetKind(), res.GetName(), err)
		}
		for _, p := range paths {
			out = append(out, field{res: res, path: p})
		}
	}
	return out, nil
}

// isElementRef reports whether field path is the reference to the network
// element, or a field under it. Coverage leaves it out.
func isElementRef(path string) bool {
	return declaration.Within(path, declaration.ElementRefField)
}

// coversKind reports whether the coverage has an entry for kind other than
// the element reference, which has no effect.
func coversKind(coverage []string, kind string) bool {
	return slices.ContainsFunc(coverage, func(entry string) bool {
		k, p, ok := strings.Cut(entry, ".")
		return ok && k == kind && !isElementRef(p)
	})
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
