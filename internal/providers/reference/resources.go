// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package reference

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// newSpec returns an empty spec for each kind the provider covers.
var newSpec = map[string]func() any{
	"Interface":        func() any { return &cometv1alpha1.InterfaceSpec{} },
	"VLAN":             func() any { return &cometv1alpha1.VLANSpec{} },
	"BGPInstance":      func() any { return &cometv1alpha1.BGPInstanceSpec{} },
	"BGPNeighbor":      func() any { return &cometv1alpha1.BGPNeighborSpec{} },
	"PrefixSet":        func() any { return &cometv1alpha1.PrefixSetSpec{} },
	"PolicyDefinition": func() any { return &cometv1alpha1.PolicyDefinitionSpec{} },
	"StaticRoute":      func() any { return &cometv1alpha1.StaticRouteSpec{} },
}

const notCovered = "not covered by " + Platform

// uncovered refuses, by name, every field under spec that the coverage leaves
// out. It reads the raw JSON, so a field the API types do not have is refused
// too.
func uncovered(resources []*providerv1alpha1.Resource) ([]*providerv1alpha1.Refusal, error) {
	var refusals []*providerv1alpha1.Refusal
	for _, res := range resources {
		id := res.GetKind() + "/" + res.GetName()
		doc, err := decodeJSON(res.GetJson())
		if err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
		obj, ok := doc.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: not a JSON object", id)
		}
		known := newSpec[res.GetKind()] != nil && res.GetApiVersion() == cometv1alpha1.GroupVersion.String()
		spec, ok := obj["spec"]
		if !ok {
			if !known {
				refusals = append(refusals, fieldRefusal(id+".spec", notCovered))
			}
			continue
		}
		var fields []string
		fieldNames("spec", spec, &fields)
		for _, f := range fields {
			if !known || !covered(res.GetKind()+"."+f) {
				refusals = append(refusals, fieldRefusal(id+"."+f, notCovered))
			}
		}
	}
	return refusals, nil
}

// fieldNames lists the leaves of v as JSON paths. The items of a list share
// one path.
func fieldNames(path string, v any, out *[]string) {
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 0 {
			*out = append(*out, path)
		}
		for _, k := range slices.Sorted(maps.Keys(t)) {
			fieldNames(path+"."+k, t[k], out)
		}
	case []any:
		if len(t) == 0 {
			*out = append(*out, path)
		}
		for _, item := range t {
			fieldNames(path, item, out)
		}
	default:
		*out = append(*out, path)
	}
}

func covered(field string) bool {
	return slices.ContainsFunc(coverage, func(c string) bool {
		return field == c || strings.HasPrefix(field, c+".")
	})
}

// decodeObjects decodes covered resources into the API types. They must all
// be for one element.
func decodeObjects(resources []*providerv1alpha1.Resource) ([]object, error) {
	objects := make([]object, 0, len(resources))
	element, seen := "", map[string]bool{}
	for i, res := range resources {
		id := res.GetKind() + "/" + res.GetName()
		if seen[id] {
			return nil, fmt.Errorf("%s: is in the request twice", id)
		}
		seen[id] = true
		body := struct {
			Spec any `json:"spec"`
		}{Spec: newSpec[res.GetKind()]()}
		if err := json.Unmarshal(res.GetJson(), &body); err != nil {
			return nil, fmt.Errorf("%s: %w", id, err)
		}
		if body.Spec == nil {
			return nil, fmt.Errorf("%s: spec is null", id)
		}
		switch name := elementOf(body.Spec); {
		case i == 0:
			element = name
		case name != element:
			return nil, fmt.Errorf("%s: is for element %q, but %s/%s is for %q", id, name, resources[0].GetKind(), resources[0].GetName(), element)
		}
		objects = append(objects, object{kind: res.GetKind(), name: res.GetName(), spec: body.Spec})
	}
	// Objects are rendered in the order of their names, so the order of the
	// request changes nothing.
	slices.SortFunc(objects, func(a, b object) int { return strings.Compare(a.kind+"/"+a.name, b.kind+"/"+b.name) })
	return objects, nil
}

func elementOf(spec any) string {
	switch s := spec.(type) {
	case *cometv1alpha1.InterfaceSpec:
		return s.NetworkElementRef.Name
	case *cometv1alpha1.VLANSpec:
		return s.NetworkElementRef.Name
	case *cometv1alpha1.BGPInstanceSpec:
		return s.NetworkElementRef.Name
	case *cometv1alpha1.BGPNeighborSpec:
		return s.NetworkElementRef.Name
	case *cometv1alpha1.PrefixSetSpec:
		return s.NetworkElementRef.Name
	case *cometv1alpha1.PolicyDefinitionSpec:
		return s.NetworkElementRef.Name
	case *cometv1alpha1.StaticRouteSpec:
		return s.NetworkElementRef.Name
	default:
		return ""
	}
}

// encode writes an object as a contract resource.
func encode(o object) (*providerv1alpha1.Resource, error) {
	version := cometv1alpha1.GroupVersion.String()
	raw, err := providerv1alpha1.CanonicalJSON(struct {
		metav1.TypeMeta `json:",inline"`
		Metadata        map[string]string `json:"metadata"`
		Spec            any               `json:"spec"`
	}{metav1.TypeMeta{APIVersion: version, Kind: o.kind}, map[string]string{"name": o.name}, o.spec})
	if err != nil {
		return nil, fmt.Errorf("%s/%s: %w", o.kind, o.name, err)
	}
	return &providerv1alpha1.Resource{ApiVersion: version, Kind: o.kind, Name: o.name, Json: raw}, nil
}
