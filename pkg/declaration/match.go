// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package declaration

import (
	"maps"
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

// ElemName drops a YANG module prefix, so `openconfig-interfaces:interfaces`
// and `interfaces` are the same element.
func ElemName(name string) string {
	if _, after, ok := strings.Cut(name, ":"); ok {
		return after
	}
	return name
}

// Under reports whether path p is at or under pattern. A pattern element
// named `*`, or a pattern key whose value is `*`, matches any value. A key
// the pattern names must be present in p.
func Under(p, pattern *gnmi.Path) bool {
	if origin(p) != origin(pattern) || len(pattern.GetElem()) > len(p.GetElem()) {
		return false
	}
	for i, pe := range pattern.GetElem() {
		e := p.GetElem()[i]
		if pe.GetName() != "*" && ElemName(pe.GetName()) != ElemName(e.GetName()) {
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

// Overlaps reports whether paths a and b can name a common node, that is
// whether one is at, under or above the other. Keys either side leaves out,
// and `*` on either side, match anything.
func Overlaps(a, b *gnmi.Path) bool {
	if origin(a) != origin(b) {
		return false
	}
	n := min(len(a.GetElem()), len(b.GetElem()))
	for i := range n {
		ea, eb := a.GetElem()[i], b.GetElem()[i]
		if ea.GetName() != "*" && eb.GetName() != "*" && ElemName(ea.GetName()) != ElemName(eb.GetName()) {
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

// SamePath reports whether a and b name the same node, ignoring YANG module
// prefixes on element names as Under and Overlaps do.
func SamePath(a, b *gnmi.Path) bool {
	if origin(a) != origin(b) || len(a.GetElem()) != len(b.GetElem()) {
		return false
	}
	for i, ea := range a.GetElem() {
		eb := b.GetElem()[i]
		if ElemName(ea.GetName()) != ElemName(eb.GetName()) || !maps.Equal(ea.GetKey(), eb.GetKey()) {
			return false
		}
	}
	return true
}
