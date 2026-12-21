// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package reference

import (
	"cmp"
	"encoding/json"
	"maps"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/goyang/pkg/yang"

	"go.datum.net/comet/internal/providers/reference/openconfig"
)

// leaf is one leaf or leaf-list of element config.
type leaf struct {
	// path is the leaf's path in canonical form, and value its canonical
	// value, as encoding/json decodes it with UseNumber.
	path  *gnmi.Path
	value any
	// schema is the leaf's schema entry, or nil for a leaf the platform's
	// schema does not have.
	schema *yang.Entry
	// orig and raw are the path and value as the element gave them. A
	// refusal reports these.
	orig *gnmi.Path
	raw  any
	// problem says why a leaf with no schema entry was not recognized.
	problem string
}

// leafSet is element config as leaves, in the order they were first set. The
// order matters only for lists that are ordered by user.
type leafSet struct {
	keys []string
	byID map[string]leaf
}

func newLeafSet() *leafSet {
	return &leafSet{byID: map[string]leaf{}}
}

func (s *leafSet) set(l leaf) {
	id := pathString(l.path)
	if _, ok := s.byID[id]; !ok {
		s.keys = append(s.keys, id)
	}
	s.byID[id] = l
}

// remove drops every leaf at or under p.
func (s *leafSet) remove(p *gnmi.Path) {
	s.keys = slices.DeleteFunc(s.keys, func(id string) bool {
		if !under(s.byID[id].path, p) {
			return false
		}
		delete(s.byID, id)
		return true
	})
}

func (s *leafSet) get(id string) (leaf, bool) {
	l, ok := s.byID[id]
	return l, ok
}

// all returns the leaves in the order they were set.
func (s *leafSet) all() []leaf {
	out := make([]leaf, len(s.keys))
	for i, id := range s.keys {
		out[i] = s.byID[id]
	}
	return out
}

// rootSchema is the schema entry of the tree root.
func rootSchema() *yang.Entry {
	return openconfig.SchemaTree["Device"]
}

// explode splits the value v at path p into leaves, following the schema.
// Operational state is not config, so `state` containers are skipped. Anything else the schema does not have becomes leaves with
// no schema entry.
func explode(p *gnmi.Path, v any, emit func(leaf)) {
	e, canon, problem := resolve(p)
	switch {
	case problem == operational:
		return
	case problem != "":
		explodeUnknown(p, v, problem, emit)
	default:
		explodeKnown(e, canon, p, v, emit)
	}
}

// operational is the problem resolve reports for a path under a `state`
// container.
const operational = "operational state"

const notModeled = "not modeled by " + Platform

// resolve finds p's schema entry and canonical form, or says why it has
// none.
func resolve(p *gnmi.Path) (*yang.Entry, *gnmi.Path, string) {
	if o := p.GetOrigin(); o != "" && o != "openconfig" {
		return nil, nil, "origin " + strconv.Quote(o) + " is not modeled by " + Platform
	}
	e := rootSchema()
	canon := &gnmi.Path{}
	for i, el := range p.GetElem() {
		name := localName(el.GetName())
		if isState(e, name) {
			return nil, nil, operational
		}
		c := e.Dir[name]
		if c == nil {
			return nil, nil, notModeled
		}
		keys, problem := canonicalKeys(c, el.GetKey())
		// The last element may name a whole list, with no keys.
		if problem != "" && (i != len(p.GetElem())-1 || len(el.GetKey()) > 0) {
			return nil, nil, problem
		}
		canon.Elem = append(canon.Elem, &gnmi.PathElem{Name: name, Key: keys})
		e = c
	}
	return e, canon, ""
}

func canonicalKeys(e *yang.Entry, keys map[string]string) (map[string]string, string) {
	if !e.IsList() {
		if len(keys) > 0 {
			return nil, e.Name + " is not a list"
		}
		return nil, ""
	}
	names := strings.Fields(e.Key)
	out := map[string]string{}
	for _, k := range names {
		v, ok := keys[k]
		if !ok {
			return nil, "list key " + k + " is missing"
		}
		out[k] = canonicalKey(k, v)
	}
	if len(keys) != len(names) {
		return nil, e.Name + " has a key the schema does not"
	}
	return out, ""
}

func explodeKnown(e *yang.Entry, canon, orig *gnmi.Path, v any, emit func(leaf)) {
	switch {
	case v == nil:
		explodeUnknown(orig, v, "has no value", emit)
	case (e.IsLeaf() || e.IsLeafList()) && !agreesWithKey(canon, v):
		explodeUnknown(orig, v, keyMismatch, emit)
	case e.IsLeaf() || e.IsLeafList():
		emit(leaf{path: canon, value: canonicalValue(e, v), schema: e, orig: orig, raw: v})
	case e.IsList() && len(canon.GetElem()[len(canon.GetElem())-1].GetKey()) == 0:
		explodeList(e, parent(canon), parent(orig), v, emit)
	default:
		obj, ok := v.(map[string]any)
		if !ok {
			explodeUnknown(orig, v, "not a JSON object", emit)
			return
		}
		if e.IsList() {
			explodeKeys(e, canon, orig, obj, emit)
		}
		for _, m := range slices.Sorted(maps.Keys(obj)) {
			name := localName(m)
			child := e.Dir[name]
			switch {
			case isState(e, name):
			case child == nil:
				explodeMember(orig, m, obj[m], notModeled, emit)
			case child.IsList():
				explodeList(child, canon, orig, obj[m], emit)
			case e.IsList() && child.IsLeaf() && slices.Contains(strings.Fields(e.Key), name):
				// explodeKeys emits the entry's keys.
			default:
				explodeKnown(child, at(canon, name), at(orig, name), obj[m], emit)
			}
		}
	}
}

const keyMismatch = "differs from the list entry's key"

// agreesWithKey reports whether v is the value of the key it repeats, for a
// list entry's key leaf and the config leaf behind it. It is true for any
// other leaf.
func agreesWithKey(p *gnmi.Path, v any) bool {
	n := len(p.GetElem())
	name := p.GetElem()[n-1].GetName()
	above := n - 2
	if above > 0 && p.GetElem()[above].GetName() == "config" {
		above--
	}
	if above < 0 {
		return true
	}
	key, ok := p.GetElem()[above].GetKey()[name]
	return !ok || canonicalKey(name, scalarString(v)) == key
}

// explodeKeys emits the key leaves of the list entry at canon, so an entry
// with nothing else in it is still there.
func explodeKeys(e *yang.Entry, canon, orig *gnmi.Path, obj map[string]any, emit func(leaf)) {
	last := len(canon.GetElem()) - 1
	for _, k := range strings.Fields(e.Key) {
		key := canon.GetElem()[last].GetKey()[k]
		raw, ok := member(obj, k)
		if ok && canonicalKey(k, scalarString(raw)) != key {
			explodeUnknown(at(orig, k), raw, keyMismatch, emit)
			continue
		}
		value := keyValue(e, k, key)
		switch {
		case !ok:
			raw = value
		case value == localName(scalarString(raw)):
			value = raw // An identity, which keeps its module here.
		}
		emit(leaf{path: at(canon, k), value: value, schema: e.Dir[k], orig: at(orig, k), raw: raw})
	}
}

// keyValue is a path key as the JSON value of its leaf. A key leaf is a
// reference to the leaf of the same name in the entry's config container,
// which has the type.
func keyValue(e *yang.Entry, name, key string) any {
	if config := e.Dir["config"]; config != nil && config.Dir[name] != nil {
		switch config.Dir[name].Type.Kind {
		case yang.Yuint8, yang.Yuint16, yang.Yuint32:
			if n, err := strconv.ParseUint(key, 10, 32); err == nil {
				return json.Number(strconv.FormatUint(n, 10))
			}
		}
	}
	return key
}

func explodeList(e *yang.Entry, canon, orig *gnmi.Path, v any, emit func(leaf)) {
	entries, ok := v.([]any)
	if !ok {
		explodeUnknown(at(orig, e.Name), v, "not a JSON array", emit)
		return
	}
	for _, entry := range entries {
		obj, ok := entry.(map[string]any)
		if !ok {
			explodeUnknown(at(orig, e.Name), entry, "not a JSON object", emit)
			continue
		}
		raw := map[string]string{}
		for _, k := range strings.Fields(e.Key) {
			if kv, ok := member(obj, k); ok {
				raw[k] = scalarString(kv)
			}
		}
		keys, problem := canonicalKeys(e, raw)
		if problem != "" {
			explodeUnknown(listEntry(orig, e.Name, scalarMembers(obj)), obj, problem, emit)
			continue
		}
		explodeKnown(e, listEntry(canon, e.Name, keys), listEntry(orig, e.Name, raw), obj, emit)
	}
}

// explodeUnknown splits a value the schema has no entry for into leaves. A
// list entry in it is keyed by its scalar members, since nothing says which
// of them are its keys.
func explodeUnknown(p *gnmi.Path, v any, problem string, emit func(leaf)) {
	obj, ok := v.(map[string]any)
	if !ok || len(obj) == 0 {
		emit(leaf{path: stripped(p), value: v, orig: p, raw: v, problem: problem})
		return
	}
	for _, m := range slices.Sorted(maps.Keys(obj)) {
		explodeMember(p, m, obj[m], problem, emit)
	}
}

func explodeMember(p *gnmi.Path, name string, v any, problem string, emit func(leaf)) {
	entries, ok := v.([]any)
	if ok && len(entries) > 0 && !slices.ContainsFunc(entries, func(e any) bool { _, isObj := e.(map[string]any); return !isObj }) {
		for _, e := range entries {
			obj := e.(map[string]any)
			explodeUnknown(listEntry(p, localName(name), scalarMembers(obj)), obj, problem, emit)
		}
		return
	}
	explodeUnknown(at(p, localName(name)), v, problem, emit)
}

// isState reports whether name is the operational state container beside e's
// config container.
func isState(e *yang.Entry, name string) bool {
	return name == "state" && e.Dir["config"] != nil
}

func member(obj map[string]any, name string) (any, bool) {
	for _, m := range slices.Sorted(maps.Keys(obj)) {
		if localName(m) == name {
			return obj[m], true
		}
	}
	return nil, false
}

func scalarMembers(obj map[string]any) map[string]string {
	keys := map[string]string{}
	for k, v := range obj {
		if s := scalarString(v); s != "" {
			keys[localName(k)] = s
		}
	}
	return keys
}

// scalarString writes a JSON scalar as a path key value, or returns "" for
// anything else.
func scalarString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case json.Number:
		return t.String()
	case bool:
		return strconv.FormatBool(t)
	default:
		return ""
	}
}

// localName drops a YANG module prefix from a node or identity name.
func localName(name string) string {
	return name[strings.LastIndex(name, ":")+1:]
}

// The leaves, by name, whose value is an IP address or prefix. An element
// may write one in more than one way.
var addressLeaves = []string{"ip", "neighbor-address", "router-id", "local-address", "next-hop", "prefix", "ip-prefix"}

func canonicalAddress(s string) string {
	if a, err := netip.ParseAddr(s); err == nil {
		return a.String()
	}
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.String()
	}
	return s
}

func canonicalKey(name, v string) string {
	switch {
	case slices.Contains(addressLeaves, name):
		return canonicalAddress(v)
	case name == "identifier" || name == "afi-safi-name":
		return localName(v)
	default:
		return v
	}
}

// canonicalValue writes a leaf's value in canonical form: one spelling of an
// address, and a leaf-list sorted with no duplicates and no VLAN ranges.
func canonicalValue(e *yang.Entry, v any) any {
	if s, ok := v.(string); ok && slices.Contains(addressLeaves, e.Name) {
		return canonicalAddress(s)
	}
	if n, ok := v.(json.Number); ok {
		// 1500.0 is the integer 1500.
		if f, err := n.Float64(); err == nil && f == math.Trunc(f) && math.Abs(f) < 1<<53 {
			return json.Number(strconv.FormatFloat(f, 'f', -1, 64))
		}
	}
	items, ok := v.([]any)
	if !ok || !e.IsLeafList() {
		return v
	}
	out := []any{}
	for _, item := range items {
		if s, ok := item.(string); ok && e.Name == "trunk-vlans" {
			if vlans, ok := expandVLANRange(s); ok {
				out = append(out, vlans...)
				continue
			}
		}
		out = append(out, item)
	}
	slices.SortFunc(out, compareScalars)
	return slices.CompactFunc(out, func(a, b any) bool { return compareScalars(a, b) == 0 })
}

func compareScalars(a, b any) int {
	na, aNum := a.(json.Number)
	nb, bNum := b.(json.Number)
	if aNum && bNum {
		ia, errA := na.Int64()
		ib, errB := nb.Int64()
		if errA == nil && errB == nil {
			return cmp.Compare(ia, ib)
		}
	}
	return cmp.Compare(scalarString(a), scalarString(b))
}

// expandVLANRange lists the VLANs of a range written `low..high`.
func expandVLANRange(s string) ([]any, bool) {
	lo, hi, ok := strings.Cut(s, "..")
	if !ok {
		return nil, false
	}
	low, errLow := strconv.ParseUint(lo, 10, 16)
	high, errHigh := strconv.ParseUint(hi, 10, 16)
	if errLow != nil || errHigh != nil || low == 0 || high > 4094 || low > high {
		return nil, false
	}
	var out []any
	for id := low; id <= high; id++ {
		out = append(out, json.Number(strconv.FormatUint(id, 10)))
	}
	return out, true
}
