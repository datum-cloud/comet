// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmitest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
)

// A tree is a decoded JSON document: map[string]any for containers, []any for
// lists, and json.Number, string, bool or nil for leaves. A keyed path element
// selects the list entry whose key leaves equal the key values.

// decodeJSON decodes b into a tree value, keeping numbers as json.Number.
func decodeJSON(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("trailing data after JSON value")
	}
	return v, nil
}

// deepCopy returns a copy of v that shares nothing with it.
func deepCopy(v any) any {
	switch v := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(v))
		for k, e := range v {
			m[k] = deepCopy(e)
		}
		return m
	case []any:
		l := make([]any, len(v))
		for i, e := range v {
			l[i] = deepCopy(e)
		}
		return l
	default:
		return v
	}
}

// keyMatches reports whether list entry e has every key leaf in keys.
func keyMatches(e any, keys map[string]string) bool {
	m, ok := e.(map[string]any)
	if !ok {
		return false
	}
	for k, want := range keys {
		got, ok := m[k]
		if !ok || !keyEqual(got, want) {
			return false
		}
	}
	return true
}

// identity is a module-prefixed identity, such as module:BGP. An IPv6 address
// or a name such as eth0:1 does not match.
var identity = regexp.MustCompile(`^[A-Za-z_][\w.-]*:[A-Za-z_][\w.-]*$`)

// keyEqual reports whether a key leaf holds the key a path names. The tree has
// no schema, so it cannot tell an identity from a string: it takes a key that
// differs only in a module prefix, such as BGP for module:BGP, as the same
// key, the way elements commonly accept identities in paths. Only one side
// may carry the prefix, so two identities of different modules differ.
func keyEqual(got any, want string) bool {
	s := leafString(got)
	if s == want {
		return true
	}
	bare := func(prefixed, other string) bool {
		_, name, _ := strings.Cut(prefixed, ":")
		return identity.MatchString(prefixed) && !identity.MatchString(other) && name == other
	}
	return bare(s, want) || bare(want, s)
}

// leafString renders a leaf the way it appears in a path key.
func leafString(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	default:
		return fmt.Sprint(v)
	}
}

// lookup returns the value at elems under root, and whether it exists.
func lookup(root any, elems []*gpb.PathElem) (any, bool) {
	cur := root
	for _, e := range elems {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, ok := m[e.GetName()]
		if !ok {
			return nil, false
		}
		if len(e.GetKey()) > 0 {
			list, ok := next.([]any)
			if !ok {
				return nil, false
			}
			found := false
			for _, entry := range list {
				if keyMatches(entry, e.GetKey()) {
					next, found = entry, true
					break
				}
			}
			if !found {
				return nil, false
			}
		}
		cur = next
	}
	return cur, true
}

// parent walks to the container holding the last element of elems, creating
// containers and list entries on the way when create is set. It returns nil
// when the parent does not exist and create is false.
func parent(root map[string]any, elems []*gpb.PathElem, create bool) (map[string]any, error) {
	cur := root
	for _, e := range elems[:len(elems)-1] {
		child, err := child(cur, e, create)
		if err != nil || child == nil {
			return nil, err
		}
		cur = child
	}
	return cur, nil
}

// child returns the container that e selects in m, creating it when create is
// set.
func child(m map[string]any, e *gpb.PathElem, create bool) (map[string]any, error) {
	next, ok := m[e.GetName()]
	if len(e.GetKey()) == 0 {
		if !ok {
			if !create {
				return nil, nil
			}
			c := map[string]any{}
			m[e.GetName()] = c
			return c, nil
		}
		c, ok := next.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s is not a container", e.GetName())
		}
		return c, nil
	}
	var list []any
	if ok {
		if list, ok = next.([]any); !ok {
			return nil, fmt.Errorf("%s is not a list", e.GetName())
		}
	}
	for _, entry := range list {
		if keyMatches(entry, e.GetKey()) {
			return entry.(map[string]any), nil
		}
	}
	if !create {
		return nil, nil
	}
	entry := map[string]any{}
	for k, v := range e.GetKey() {
		entry[k] = v
	}
	m[e.GetName()] = append(list, entry)
	return entry, nil
}

// replaceAt sets the value at elems to v, creating parents as needed.
func replaceAt(root map[string]any, elems []*gpb.PathElem, v any) (map[string]any, error) {
	if len(elems) == 0 {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("the root must be a JSON object")
		}
		return m, nil
	}
	p, err := parent(root, elems, true)
	if err != nil {
		return nil, err
	}
	last := elems[len(elems)-1]
	if len(last.GetKey()) == 0 {
		p[last.GetName()] = v
		return root, nil
	}
	entry, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("list entry %s must be a JSON object", last.GetName())
	}
	if err := setKeys(entry, last.GetKey()); err != nil {
		return nil, err
	}
	var list []any
	if cur, ok := p[last.GetName()]; ok {
		if list, ok = cur.([]any); !ok {
			return nil, fmt.Errorf("%s is not a list", last.GetName())
		}
	}
	for i, e := range list {
		if keyMatches(e, last.GetKey()) {
			list[i] = entry
			return root, nil
		}
	}
	p[last.GetName()] = append(list, entry)
	return root, nil
}

// carryState copies the operational state of from into into, as a target
// keeps read-only state that a config write does not touch: a state container
// beside a config container in both. Only nodes that into holds get state, so
// a list entry or container that into drops loses its state with it. A list
// entry matches the entry of from with the same top-level leaves, which in
// OpenConfig are its keys. With current set, into takes from's state as it
// is, none included; without it, a state container into brings is kept.
// carryState changes into in place and returns it.
func carryState(from, into any, current bool) any {
	switch in := into.(type) {
	case map[string]any:
		fm, ok := from.(map[string]any)
		if !ok {
			return into
		}
		_, fromConfig := fm["config"]
		_, intoConfig := in["config"]
		if fromConfig && intoConfig {
			state, hasState := fm["state"]
			_, brings := in["state"]
			switch {
			case hasState && (current || !brings):
				in["state"] = deepCopy(state)
			case !hasState && current:
				delete(in, "state")
			}
		}
		for k, v := range in {
			if f, ok := fm[k]; ok && k != "state" {
				in[k] = carryState(f, v, current)
			}
		}
	case []any:
		fl, ok := from.([]any)
		if !ok {
			return into
		}
		for i, e := range in {
			if j := slices.IndexFunc(fl, func(f any) bool { return sameEntry(f, e) }); j >= 0 {
				in[i] = carryState(fl[j], e, current)
			}
		}
	}
	return into
}

// sameEntry reports whether two list entries agree on their top-level
// leaves, the keys of an OpenConfig list entry: every such leaf of one is in
// the other with the same value, so a value that carries one more leaf beside
// the keys still matches. An entry without any is no match.
func sameEntry(a, b any) bool {
	leaves := func(v any) map[string]any {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		out := map[string]any{}
		for k, e := range m {
			switch e.(type) {
			case map[string]any, []any:
			default:
				out[k] = e
			}
		}
		return out
	}
	la, lb := leaves(a), leaves(b)
	if len(la) > len(lb) {
		la, lb = lb, la
	}
	if len(la) == 0 {
		return false
	}
	for k, v := range la {
		w, ok := lb[k]
		if !ok || !keyEqual(w, leafString(v)) {
			return false
		}
	}
	return true
}

// setKeys adds the path's key leaves to a list entry, and refuses an entry
// whose key leaves contradict the path.
func setKeys(entry map[string]any, keys map[string]string) error {
	for k, want := range keys {
		if got, ok := entry[k]; ok {
			if !keyEqual(got, want) {
				return fmt.Errorf("key %s is %q in the path but %q in the value", k, want, leafString(got))
			}
			continue
		}
		entry[k] = want
	}
	return nil
}

// updateAt merges v into the value at elems: containers merge recursively, and
// anything else, lists included, is replaced.
func updateAt(root map[string]any, elems []*gpb.PathElem, v any) (map[string]any, error) {
	cur, ok := lookup(root, elems)
	if !ok {
		return replaceAt(root, elems, v)
	}
	if len(elems) > 0 && len(elems[len(elems)-1].GetKey()) > 0 {
		entry, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("list entry %s must be a JSON object", elems[len(elems)-1].GetName())
		}
		if err := setKeys(entry, elems[len(elems)-1].GetKey()); err != nil {
			return nil, err
		}
	}
	dst, dok := cur.(map[string]any)
	src, sok := v.(map[string]any)
	if !dok || !sok {
		return replaceAt(root, elems, v)
	}
	merge(dst, src)
	return root, nil
}

func merge(dst, src map[string]any) {
	for k, v := range src {
		d, dok := dst[k].(map[string]any)
		s, sok := v.(map[string]any)
		if dok && sok {
			merge(d, s)
			continue
		}
		dst[k] = v
	}
}

// deleteAt removes the value at elems. Deleting a path that does not exist is
// not an error, and deleting the root empties the tree.
func deleteAt(root map[string]any, elems []*gpb.PathElem) map[string]any {
	if len(elems) == 0 {
		return map[string]any{}
	}
	p, err := parent(root, elems, false)
	if err != nil || p == nil {
		// A path through a leaf, or a missing parent, holds nothing to delete.
		return root
	}
	last := elems[len(elems)-1]
	if len(last.GetKey()) == 0 {
		delete(p, last.GetName())
		return root
	}
	list, ok := p[last.GetName()].([]any)
	if !ok {
		return root
	}
	kept := list[:0:0]
	for _, e := range list {
		if !keyMatches(e, last.GetKey()) {
			kept = append(kept, e)
		}
	}
	p[last.GetName()] = kept
	return root
}

// ParsePath parses a path such as /components/component[name=chassis]/state
// into a gNMI path. A backslash escapes the next character inside a key value.
func ParsePath(s string) (*gpb.Path, error) {
	p := &gpb.Path{}
	s = strings.TrimPrefix(s, "/")
	for s != "" {
		var e *gpb.PathElem
		var err error
		e, s, err = parseElem(s)
		if err != nil {
			return nil, err
		}
		p.Elem = append(p.Elem, e)
	}
	return p, nil
}

func parseElem(s string) (*gpb.PathElem, string, error) {
	i := strings.IndexAny(s, "/[")
	if i < 0 {
		return &gpb.PathElem{Name: s}, "", nil
	}
	e := &gpb.PathElem{Name: s[:i]}
	if e.Name == "" {
		return nil, "", fmt.Errorf("empty path element")
	}
	s = s[i:]
	for strings.HasPrefix(s, "[") {
		eq := strings.IndexByte(s, '=')
		if eq < 0 {
			return nil, "", fmt.Errorf("key in %s has no '='", e.Name)
		}
		name := s[1:eq]
		var val strings.Builder
		j := eq + 1
		for ; j < len(s) && s[j] != ']'; j++ {
			if s[j] == '\\' && j+1 < len(s) {
				j++
			}
			val.WriteByte(s[j])
		}
		if j == len(s) {
			return nil, "", fmt.Errorf("key %s in %s has no ']'", name, e.Name)
		}
		if e.Key == nil {
			e.Key = map[string]string{}
		}
		e.Key[name] = val.String()
		s = s[j+1:]
	}
	if s != "" && s[0] != '/' {
		return nil, "", fmt.Errorf("unexpected %q after %s", s, e.Name)
	}
	return e, strings.TrimPrefix(s, "/"), nil
}

// MustParsePath is ParsePath for literal paths in tests. It panics on error.
func MustParsePath(s string) *gpb.Path {
	p, err := ParsePath(s)
	if err != nil {
		panic(err)
	}
	return p
}

// pathString renders a path for error messages.
func pathString(elems []*gpb.PathElem) string {
	if len(elems) == 0 {
		return "/"
	}
	var b strings.Builder
	for _, e := range elems {
		b.WriteByte('/')
		b.WriteString(e.GetName())
		for _, k := range slices.Sorted(maps.Keys(e.GetKey())) {
			fmt.Fprintf(&b, "[%s=%s]", k, e.GetKey()[k])
		}
	}
	return b.String()
}
