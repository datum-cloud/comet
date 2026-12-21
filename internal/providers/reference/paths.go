// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package reference

import (
	"maps"
	"slices"
	"strings"

	"github.com/openconfig/gnmi/proto/gnmi"
)

// at returns p with the named elements added.
func at(p *gnmi.Path, names ...string) *gnmi.Path {
	out := &gnmi.Path{Origin: p.GetOrigin(), Elem: slices.Clone(p.GetElem())}
	for _, n := range names {
		out.Elem = append(out.Elem, &gnmi.PathElem{Name: n})
	}
	return out
}

// listEntry returns p with an element for one entry of the list name.
func listEntry(p *gnmi.Path, name string, keys map[string]string) *gnmi.Path {
	out := at(p, name)
	out.Elem[len(out.Elem)-1].Key = keys
	return out
}

// entry is listEntry for a list with one key.
func entry(p *gnmi.Path, name, key, value string) *gnmi.Path {
	return listEntry(p, name, map[string]string{key: value})
}

func parent(p *gnmi.Path) *gnmi.Path {
	return &gnmi.Path{Origin: p.GetOrigin(), Elem: p.GetElem()[:len(p.GetElem())-1]}
}

func root(names ...string) *gnmi.Path {
	return at(&gnmi.Path{}, names...)
}

// join returns the absolute path of p in a message with the given prefix.
func join(prefix, p *gnmi.Path) *gnmi.Path {
	out := &gnmi.Path{Origin: p.GetOrigin(), Elem: slices.Concat(prefix.GetElem(), p.GetElem())}
	if out.Origin == "" {
		out.Origin = prefix.GetOrigin()
	}
	return out
}

// stripped returns p without YANG module prefixes on its element names, and
// without the default origin.
func stripped(p *gnmi.Path) *gnmi.Path {
	out := &gnmi.Path{Origin: p.GetOrigin()}
	if out.Origin == "openconfig" {
		out.Origin = ""
	}
	for _, e := range p.GetElem() {
		out.Elem = append(out.Elem, &gnmi.PathElem{Name: localName(e.GetName()), Key: e.GetKey()})
	}
	return out
}

// under reports whether p is at or under ancestor. A key ancestor leaves
// out, or gives as `*`, matches any value.
func under(p, ancestor *gnmi.Path) bool {
	if p.GetOrigin() != ancestor.GetOrigin() || len(ancestor.GetElem()) > len(p.GetElem()) {
		return false
	}
	for i, a := range ancestor.GetElem() {
		e := p.GetElem()[i]
		if a.GetName() != "*" && a.GetName() != e.GetName() {
			return false
		}
		for k, v := range a.GetKey() {
			if got, ok := e.GetKey()[k]; !ok || (v != "*" && v != got) {
				return false
			}
		}
	}
	return true
}

var pathEscaper = strings.NewReplacer(`\`, `\\`, `]`, `\]`)

// pathString writes p in the usual `/elem[key=value]` form, with keys sorted.
func pathString(p *gnmi.Path) string {
	var b strings.Builder
	if p.GetOrigin() != "" {
		b.WriteString(p.GetOrigin() + ":")
	}
	if len(p.GetElem()) == 0 {
		b.WriteByte('/')
	}
	for _, e := range p.GetElem() {
		b.WriteString("/" + e.GetName())
		for _, k := range slices.Sorted(maps.Keys(e.GetKey())) {
			b.WriteString("[" + k + "=" + pathEscaper.Replace(e.GetKey()[k]) + "]")
		}
	}
	return b.String()
}

// schemaString writes p's element names only, so it is the same for every
// entry of a list.
func schemaString(p *gnmi.Path) string {
	var b strings.Builder
	for _, e := range p.GetElem() {
		b.WriteString("/" + e.GetName())
	}
	return b.String()
}
