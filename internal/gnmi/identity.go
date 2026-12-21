// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Identity is what an element says it is. A value the element does not report
// is empty, and each is at most 256 bytes.
type Identity struct {
	Serial    string
	Model     string
	OSVersion string
}

// Identity reads the element's identity: the serial and model from the
// component whose state/type is CHASSIS, and the OS version from
// /system/state/software-version. An element that reports several chassis has
// no single serial, so both the serial and the model are left empty.
func (s *Session) Identity(ctx context.Context) (Identity, error) {
	// The whole container is read, because not every element accepts a
	// wildcard key.
	components, err := s.read(ctx, "components")
	if err != nil {
		return Identity{}, err
	}
	system, err := s.read(ctx, "system", "state", "software-version")
	if err != nil {
		return Identity{}, err
	}

	var id Identity
	found := leaves{}
	for _, u := range components {
		if err := found.add(u); err != nil {
			return Identity{}, err
		}
	}
	var chassis []map[string]string
	for _, state := range found {
		if localName(state["type"]) == "CHASSIS" {
			chassis = append(chassis, state)
		}
	}
	if len(chassis) == 1 {
		id.Serial = bound(chassis[0]["serial-no"])
		id.Model = bound(chassis[0]["model-name"])
	}
	for _, u := range system {
		v, err := decode(u.GetVal())
		if err != nil {
			return Identity{}, err
		}
		if version, ok := v.(string); ok {
			id.OSVersion = bound(version)
		}
	}

	return id, nil
}

// read gets the state at one path, as updates with full paths. A path the
// element does not have gives none.
func (s *Session) read(ctx context.Context, names ...string) ([]*gpb.Update, error) {
	path := &gpb.Path{}
	for _, name := range names {
		path.Elem = append(path.Elem, &gpb.PathElem{Name: name})
	}

	return s.get(ctx, gpb.GetRequest_STATE, path)
}

// get is read for any path and data type. An update that names no origin gets
// the requested one.
func (s *Session) get(ctx context.Context, dataType gpb.GetRequest_DataType, path *gpb.Path) ([]*gpb.Update, error) {
	resp, err := s.client.Get(ctx, &gpb.GetRequest{Path: []*gpb.Path{path}, Type: dataType, Encoding: s.enc})
	if status.Code(err) == codes.NotFound {
		return nil, nil
	}
	if err != nil {
		var names strings.Builder
		for _, elem := range path.GetElem() {
			names.WriteString("/" + elem.GetName())
		}

		return nil, s.rpcError("Get "+names.String(), err)
	}

	var updates []*gpb.Update
	for _, n := range resp.GetNotification() {
		for _, u := range n.GetUpdate() {
			elems := slices.Concat(n.GetPrefix().GetElem(), u.GetPath().GetElem())
			origin := cmp.Or(u.GetPath().GetOrigin(), n.GetPrefix().GetOrigin(), path.GetOrigin())
			updates = append(updates, &gpb.Update{Path: &gpb.Path{Origin: origin, Elem: elems}, Val: u.GetVal()})
		}
	}

	return updates, nil
}

// leaves holds the string leaves in each component's state container, by
// component name.
type leaves map[string]map[string]string

// add takes the leaves from an update for any path at or under /components.
// An element may answer with one value for the container, one per component
// or one per leaf.
func (l leaves) add(u *gpb.Update) error {
	v, err := nest(u)
	if err != nil {
		return err
	}

	for i, entry := range entries(child(v, "components"), "component") {
		name, ok := child(entry, "name").(string)
		if !ok {
			name = fmt.Sprintf("#%d", i)
		}
		state, _ := child(entry, "state").(map[string]any)
		for leaf, value := range state {
			if text, ok := value.(string); ok {
				if l[name] == nil {
					l[name] = map[string]string{}
				}
				l[name][localName(leaf)] = text
			}
		}
	}

	return nil
}

// nest returns an update's value as the JSON document that holds it at the
// update's path. So one value for a container, one per list entry and one per
// leaf all give the same shape. A path's keys become members of the entry. It
// returns nil when a keyed path has a value that is not a list entry.
func nest(u *gpb.Update) (any, error) {
	v, err := decode(u.GetVal())
	if err != nil {
		return nil, err
	}
	elems := u.GetPath().GetElem()
	for i := len(elems) - 1; i >= 0; i-- {
		if keys := elems[i].GetKey(); len(keys) > 0 {
			entry, ok := v.(map[string]any)
			if !ok || entry == nil {
				return nil, nil
			}
			for name, key := range keys {
				entry[localName(name)] = key
			}
			v = []any{entry}
		}
		v = map[string]any{localName(elems[i].GetName()): v}
	}

	return v, nil
}

// entries returns the entries of the list with this name in the object v.
func entries(v any, name string) []any {
	list, _ := child(v, name).([]any)

	return list
}

// child returns the member of the object v with this name, whatever its
// module prefix, or nil.
func child(v any, name string) any {
	object, _ := v.(map[string]any)
	for key, value := range object {
		if localName(key) == name {
			return value
		}
	}

	return nil
}

// localName drops a YANG module prefix.
func localName(name string) string {
	return name[strings.LastIndex(name, ":")+1:]
}

func decode(val *gpb.TypedValue) (any, error) {
	var raw []byte
	switch v := val.GetValue().(type) {
	case *gpb.TypedValue_JsonIetfVal:
		raw = v.JsonIetfVal
	case *gpb.TypedValue_JsonVal:
		raw = v.JsonVal
	case *gpb.TypedValue_StringVal:
		return v.StringVal, nil
	case *gpb.TypedValue_AsciiVal:
		return v.AsciiVal, nil
	case *gpb.TypedValue_UintVal:
		return json.Number(strconv.FormatUint(v.UintVal, 10)), nil
	default:
		// Not a type that a leaf comet reads as text has. Where the leaf is a
		// list key, its value is in the path too.
		return nil, nil
	}
	var out any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("%w: Get: the element's JSON cannot be read", ErrRPC)
	}

	return out, nil
}
