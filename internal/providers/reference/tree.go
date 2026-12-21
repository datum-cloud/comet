// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package reference

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/goyang/pkg/yang"
	"github.com/openconfig/ygot/ygot"
	"github.com/openconfig/ygot/ytypes"

	"go.datum.net/comet/internal/providers/reference/openconfig"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// tree is element config that fits the schema.
type tree struct {
	device *openconfig.Device
	// leaves is the config's leaves in canonical form: identities with their
	// module, and no leaf that is at its schema default.
	leaves *leafSet
	// lists holds the path of each list entry, by the path of its list.
	lists map[string][]*gnmi.Path
}

// entries returns the path of every entry of the list name under p.
func (t *tree) entries(p *gnmi.Path, name string) []*gnmi.Path {
	return t.lists[pathString(at(p, name))]
}

func (t *tree) hasEntry(p *gnmi.Path) bool {
	last := p.GetElem()[len(p.GetElem())-1].GetName()
	return slices.ContainsFunc(t.entries(parent(p), last), func(e *gnmi.Path) bool { return pathString(e) == pathString(p) })
}

// text returns the value of a string, enumeration or identity leaf, without
// an identity's module, or "" for a leaf that is not set.
func (t *tree) text(p *gnmi.Path) string {
	l, _ := t.leaves.get(pathString(p))
	return localName(scalarString(l.value))
}

// raw returns a string leaf as it is.
func (t *tree) raw(p *gnmi.Path) string {
	l, _ := t.leaves.get(pathString(p))
	return scalarString(l.value)
}

// number returns the value of an integer leaf, or nil when it is not set.
func (t *tree) number(p *gnmi.Path) *int64 {
	l, _ := t.leaves.get(pathString(p))
	n, ok := l.value.(json.Number)
	if !ok {
		return nil
	}
	i, err := n.Int64()
	if err != nil {
		return nil
	}
	return &i
}

// flag returns the value of a boolean leaf, or nil when it is not set.
func (t *tree) flag(p *gnmi.Path) *bool {
	l, _ := t.leaves.get(pathString(p))
	if b, ok := l.value.(bool); ok {
		return &b
	}
	return nil
}

// badLeaf is a leaf whose value the schema refuses.
type badLeaf struct {
	leaf   leaf
	reason string
}

// newTree checks each leaf against the schema and builds a tree of the ones
// that fit. Every leaf must have a schema entry.
func newTree(leaves []leaf) (*tree, []badLeaf, error) {
	var bad []badLeaf
	var fit []leaf
	for _, l := range leaves {
		val, err := typedValue(l.value)
		if err != nil {
			return nil, nil, err
		}
		// Each value is tried on an empty tree, so a refused one leaves
		// nothing behind.
		if err := setLeaf(&openconfig.Device{}, l, val); err != nil {
			bad = append(bad, badLeaf{leaf: l, reason: valueReason(l.schema, err)})
		} else if isListKey(l.path) || !isDefault(l.schema, l.value) {
			fit = append(fit, l)
		}
	}
	fit, badKeys := withListKeys(fit)
	fit = slices.DeleteFunc(fit, func(l leaf) bool {
		i := slices.IndexFunc(badKeys, func(k badLeaf) bool { return under(l.path, k.leaf.path) })
		if i < 0 {
			return false
		}
		if l.orig != nil { // Not one withListKeys added.
			bad = append(bad, badLeaf{leaf: l, reason: "the list entry's key is refused: " + badKeys[i].reason})
		}
		return true
	})
	t := &tree{device: &openconfig.Device{}, leaves: newLeafSet(), lists: map[string][]*gnmi.Path{}}
	for _, l := range pruneSubinterfaces(fit) {
		val, err := typedValue(l.value)
		if err != nil {
			return nil, nil, err
		}
		if err := ytypes.SetNode(rootSchema(), t.device, l.path, val, &ytypes.InitMissingElements{}); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", pathString(l.path), err)
		}
	}
	doc, err := ietfJSON(t.device)
	if err != nil {
		return nil, nil, err
	}
	explode(root(), doc, t.leaves.set)
	seen := map[string]bool{}
	for _, l := range t.leaves.all() {
		for i, el := range l.path.GetElem() {
			if len(el.GetKey()) == 0 {
				continue
			}
			p := &gnmi.Path{Elem: l.path.GetElem()[:i+1]}
			if id := pathString(p); !seen[id] {
				seen[id] = true
				list := pathString(at(parent(p), el.GetName()))
				t.lists[list] = append(t.lists[list], p)
			}
		}
	}
	return t, bad, nil
}

// isListKey reports whether p is the config leaf that repeats its list
// entry's key.
func isListKey(p *gnmi.Path) bool {
	n := len(p.GetElem())
	if n < 3 || p.GetElem()[n-2].GetName() != "config" {
		return false
	}
	_, ok := p.GetElem()[n-3].GetKey()[p.GetElem()[n-1].GetName()]
	return ok
}

// withListKeys adds the config leaf of each list entry's keys where it is
// not set. An element that sends one update per leaf may leave it out, since
// the path says as much. It also returns the path of each entry whose key the
// schema refuses, and why.
func withListKeys(leaves []leaf) ([]leaf, []badLeaf) {
	var bad []badLeaf
	present := map[string]bool{}
	for _, l := range leaves {
		present[pathString(l.path)] = true
	}
	for _, l := range slices.Clone(leaves) {
		e := rootSchema()
		for i, el := range l.path.GetElem() {
			e = e.Dir[el.GetName()]
			config := e.Dir["config"]
			if config == nil {
				continue
			}
			for _, k := range slices.Sorted(maps.Keys(el.GetKey())) {
				p := at(&gnmi.Path{Elem: l.path.GetElem()[:i+1]}, "config", k)
				if config.Dir[k] == nil || present[pathString(p)] {
					continue
				}
				present[pathString(p)] = true
				key := leaf{path: p, schema: config.Dir[k], value: keyValue(e, k, el.GetKey()[k])}
				val, err := typedValue(key.value)
				if err == nil {
					err = setLeaf(&openconfig.Device{}, key, val)
				}
				if err != nil {
					entry := &gnmi.Path{Elem: l.path.GetElem()[:i+1]}
					bad = append(bad, badLeaf{leaf: leaf{path: entry}, reason: valueReason(key.schema, err)})
					continue
				}
				leaves = append(leaves, key)
			}
		}
	}
	return leaves, bad
}

func typedValue(v any) (*gnmi.TypedValue, error) {
	raw, err := providerv1alpha1.CanonicalJSON(v)
	if err != nil {
		return nil, err
	}
	return &gnmi.TypedValue{Value: &gnmi.TypedValue_JsonIetfVal{JsonIetfVal: raw}}, nil
}

// setLeaf sets the leaf and checks its value.
func setLeaf(d *openconfig.Device, l leaf, val *gnmi.TypedValue) error {
	// SetNode would drop the fraction. No leaf of the platform is a decimal.
	if n, ok := l.value.(json.Number); ok && strings.ContainsAny(n.String(), ".eE") {
		return fmt.Errorf("%s is not an integer", n)
	}
	if err := ytypes.SetNode(rootSchema(), d, l.path, val, &ytypes.InitMissingElements{}); err != nil {
		return err
	}
	// SetNode checks the value's type only. Validate checks its range,
	// length and pattern, which these types do not have. danglingRefs follows
	// references.
	switch l.schema.Type.Kind {
	case yang.Ybool, yang.Yenum, yang.Yidentityref, yang.Yleafref:
		return nil
	}
	nodes, err := ytypes.GetNode(rootSchema(), d, l.path)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if errs := ytypes.Validate(n.Schema, n.Data); len(errs) > 0 {
			return errs
		}
	}
	return nil
}

// valueReason is the schema's reason for refusing a leaf's value.
func valueReason(e *yang.Entry, err error) string {
	reason := schemaReason(err)
	// The last part says what is wrong with the value. The ones before it
	// name ygot's own types.
	if i := strings.LastIndex(reason, "; "); i >= 0 {
		reason = reason[i+2:]
	}
	if r := e.Type.Range; len(r) > 0 {
		reason += fmt.Sprintf(" (%s takes %s)", e.Name, r)
	}
	return reason
}

// schemaReason writes an error from ygot on one line.
func schemaReason(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}

// isDefault reports whether v is what the schema gives a leaf that is not
// set.
func isDefault(e *yang.Entry, v any) bool {
	if e.IsLeafList() {
		return false
	}
	def, ok := e.SingleDefaultValue()
	return ok && localName(def) == localName(scalarString(v))
}

// pruneSubinterfaces drops subinterface 0 where nothing but its index is set.
// An element may show it on every interface.
func pruneSubinterfaces(leaves []leaf) []leaf {
	zero := entry(at(entry(root("interfaces"), "interface", "name", "*"), "subinterfaces"), "subinterface", "index", "0")
	entryOf := func(l leaf) string {
		if !under(l.path, zero) {
			return ""
		}
		return pathString(&gnmi.Path{Elem: l.path.GetElem()[:len(zero.GetElem())]})
	}
	used := map[string]bool{}
	for _, l := range leaves {
		if l.path.GetElem()[len(l.path.GetElem())-1].GetName() != "index" {
			used[entryOf(l)] = true
		}
	}
	return slices.DeleteFunc(leaves, func(l leaf) bool {
		id := entryOf(l)
		return id != "" && !used[id]
	})
}

// ietfJSON encodes s as JSON_IETF, decoded with UseNumber. Identities carry
// their module. Member names do not, since every name is unique under its
// parent and a target accepts them without.
func ietfJSON(s ygot.GoStruct) (any, error) {
	m, err := ygot.ConstructIETFJSON(s, &ygot.RFC7951JSONConfig{PrependModuleNameIdentityref: true})
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return decodeJSON(raw)
}

func decodeJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("trailing data after the JSON value")
	}
	return v, nil
}

// missingLeaves lists the mandatory leaves the config lacks, given every leaf
// that was set, whether or not its value fits.
func missingLeaves(set []leaf) []*gnmi.Path {
	present := map[string]bool{}
	for _, l := range set {
		present[pathString(l.path)] = true
	}
	var missing []*gnmi.Path
	seen := map[string]bool{}
	var visit func(e *yang.Entry, p *gnmi.Path)
	visit = func(e *yang.Entry, p *gnmi.Path) {
		id := pathString(p)
		if seen[id] {
			return
		}
		seen[id] = true
		for _, name := range slices.Sorted(maps.Keys(e.Dir)) {
			child := e.Dir[name]
			switch {
			case child.IsLeaf() && child.Mandatory == yang.TSTrue && !present[pathString(at(p, name))]:
				missing = append(missing, at(p, name))
			case child.IsContainer() && name != "bgp" && !isState(e, name):
				// A container is there whenever its parent is, except bgp,
				// which has a `when` on the protocol's identifier.
				visit(child, at(p, name))
			}
		}
	}
	for _, l := range set {
		e := rootSchema()
		for i, el := range l.path.GetElem() {
			e = e.Dir[el.GetName()]
			if i > 0 && e.IsDir() {
				visit(e, &gnmi.Path{Elem: l.path.GetElem()[:i+1]})
			}
		}
	}
	return missing
}

// danglingRef is a leaf that names something the config does not have.
type danglingRef struct {
	leaf   leaf
	target string
}

// danglingRefs follows every leafref in the config.
func danglingRefs(t *tree) []danglingRef {
	bySchema := map[string][]leaf{}
	for _, l := range t.leaves.all() {
		s := schemaString(l.path)
		bySchema[s] = append(bySchema[s], l)
	}
	var out []danglingRef
	for _, l := range t.leaves.all() {
		if l.schema.Type.Kind != yang.Yleafref {
			continue
		}
		target := refTarget(t, l)
		found := slices.ContainsFunc(bySchema[schemaString(target)], func(c leaf) bool {
			if !under(c.path, target) {
				return false
			}
			got, want := scalarString(c.value), scalarString(l.value)
			return got == want || (c.schema.Type.Kind == yang.Yidentityref && localName(got) == localName(want))
		})
		if !found {
			out = append(out, danglingRef{leaf: l, target: pathString(target)})
		}
	}
	return out
}

// refTarget resolves the path of l's leafref against l. It reads the subset
// of XPath YANG allows in a leafref: steps, `..`, and predicates of the form
// `[key=current()/<relative path>]`.
func refTarget(t *tree, l leaf) *gnmi.Path {
	return followRef(t, l.path, l.schema.Type.Path)
}

func followRef(t *tree, from *gnmi.Path, ref string) *gnmi.Path {
	p := from
	if strings.HasPrefix(ref, "/") {
		p = &gnmi.Path{}
	}
	for _, step := range refSteps(ref) {
		name, preds, _ := strings.Cut(step, "[")
		if name == ".." {
			p = parent(p)
			continue
		}
		p = at(p, localName(strings.TrimSpace(name)))
		if preds == "" {
			continue
		}
		keys := map[string]string{}
		for _, pred := range strings.Split(strings.TrimSuffix(preds, "]"), "][") {
			key, value, _ := strings.Cut(pred, "=")
			other := followRef(t, from, strings.TrimPrefix(strings.TrimSpace(value), "current()/"))
			target, _ := t.leaves.get(pathString(other))
			keys[localName(strings.TrimSpace(key))] = scalarString(target.value)
		}
		p.Elem[len(p.Elem)-1].Key = keys
	}
	return p
}

// refSteps splits a leafref path on the slashes outside its predicates.
func refSteps(ref string) []string {
	var steps []string
	depth, start := 0, 0
	for i, c := range ref + "/" {
		switch c {
		case '[':
			depth++
		case ']':
			depth--
		case '/':
			if depth == 0 {
				if i > start {
					steps = append(steps, ref[start:i])
				}
				start = i + 1
			}
		}
	}
	return steps
}
