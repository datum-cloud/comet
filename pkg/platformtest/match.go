// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package platformtest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/openconfig/gnmi/proto/gnmi"
)

// A path with no origin is an OpenConfig path, as in the gNMI specification.
const defaultOrigin = "openconfig"

func origin(p *gnmi.Path) string {
	if p.GetOrigin() == "" {
		return defaultOrigin
	}
	return p.GetOrigin()
}

// elemName drops a YANG module prefix, so `openconfig-interfaces:interfaces`
// and `interfaces` are the same element.
func elemName(name string) string {
	if _, after, ok := strings.Cut(name, ":"); ok {
		return after
	}
	return name
}

// join returns path p relative to prefix, as a SetRequest or Notification
// gives it, as one absolute path.
func join(prefix, p *gnmi.Path) *gnmi.Path {
	out := &gnmi.Path{Origin: p.GetOrigin()}
	if prefix.GetOrigin() != "" {
		out.Origin = prefix.GetOrigin()
	}
	out.Elem = append(out.Elem, prefix.GetElem()...)
	out.Elem = append(out.Elem, p.GetElem()...)
	return out
}

// under reports whether path p is at or under pattern. A pattern element
// named `*`, or a pattern key whose value is `*`, matches any value. A key
// the pattern names must be present in p.
func under(p, pattern *gnmi.Path) bool {
	if origin(p) != origin(pattern) || len(pattern.GetElem()) > len(p.GetElem()) {
		return false
	}
	for i, pe := range pattern.GetElem() {
		e := p.GetElem()[i]
		if pe.GetName() != "*" && elemName(pe.GetName()) != elemName(e.GetName()) {
			return false
		}
		for k, v := range pe.GetKey() {
			got, ok := e.GetKey()[k]
			if !ok || (v != "*" && v != got) {
				return false
			}
		}
	}
	return true
}

// overlaps reports whether paths a and b can name a common node, that is
// whether one is at, under or above the other. Keys either side leaves out,
// and `*` on either side, match anything.
func overlaps(a, b *gnmi.Path) bool {
	if origin(a) != origin(b) {
		return false
	}
	n := min(len(a.GetElem()), len(b.GetElem()))
	for i := range n {
		ea, eb := a.GetElem()[i], b.GetElem()[i]
		if ea.GetName() != "*" && eb.GetName() != "*" && elemName(ea.GetName()) != elemName(eb.GetName()) {
			return false
		}
		for k, va := range ea.GetKey() {
			vb, ok := eb.GetKey()[k]
			if ok && va != "*" && vb != "*" && va != vb {
				return false
			}
		}
	}
	return true
}

// leaves returns the path of every leaf in an update's value, rooted at
// path. A JSON or JSON_IETF object is walked member by member. An array of
// objects is a YANG list: each entry is an element named for the member,
// keyed by the entry's scalar members, since the kit has no schema to say
// which of them are the list's keys. Any other value is one leaf at path.
func leaves(path *gnmi.Path, val *gnmi.TypedValue) ([]*gnmi.Path, error) {
	var raw []byte
	switch v := val.GetValue().(type) {
	case *gnmi.TypedValue_JsonIetfVal:
		raw = v.JsonIetfVal
	case *gnmi.TypedValue_JsonVal:
		raw = v.JsonVal
	default:
		return []*gnmi.Path{path}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("value at %s: %w", formatPath(path), err)
	}
	var out []*gnmi.Path
	walkLeaves(path, doc, &out)
	return out, nil
}

func walkLeaves(path *gnmi.Path, v any, out *[]*gnmi.Path) {
	obj, ok := v.(map[string]any)
	if !ok || len(obj) == 0 {
		*out = append(*out, path)
		return
	}
	for name, member := range obj {
		entries, isList := member.([]any)
		if isList && len(entries) > 0 && allObjects(entries) {
			for _, entry := range entries {
				e := entry.(map[string]any)
				walkLeaves(child(path, &gnmi.PathElem{Name: name, Key: scalarMembers(e)}), e, out)
			}
			continue
		}
		walkLeaves(child(path, &gnmi.PathElem{Name: name}), member, out)
	}
}

func child(p *gnmi.Path, e *gnmi.PathElem) *gnmi.Path {
	out := &gnmi.Path{Origin: p.GetOrigin(), Elem: make([]*gnmi.PathElem, 0, len(p.GetElem())+1)}
	out.Elem = append(out.Elem, p.GetElem()...)
	out.Elem = append(out.Elem, e)
	return out
}

func allObjects(entries []any) bool {
	for _, e := range entries {
		if _, ok := e.(map[string]any); !ok {
			return false
		}
	}
	return true
}

func scalarMembers(obj map[string]any) map[string]string {
	keys := map[string]string{}
	for k, v := range obj {
		switch s := v.(type) {
		case string:
			keys[elemName(k)] = s
		case json.Number:
			keys[elemName(k)] = s.String()
		case bool:
			keys[elemName(k)] = fmt.Sprint(s)
		}
	}
	return keys
}
