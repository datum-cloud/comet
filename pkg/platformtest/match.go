// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package platformtest

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/openconfig/gnmi/proto/gnmi"

	"go.datum.net/comet/pkg/declaration"
)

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
		return nil, fmt.Errorf("value at %s: %w", declaration.FormatPath(path), err)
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
			keys[declaration.ElemName(k)] = s
		case json.Number:
			keys[declaration.ElemName(k)] = s.String()
		case bool:
			keys[declaration.ElemName(k)] = fmt.Sprint(s)
		}
	}
	return keys
}
