// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.datum.net/comet/pkg/declaration"
)

// OwnedConfig is what an element holds under a platform's owned paths.
type OwnedConfig struct {
	// Updates hold the config, as one or more updates per owned subtree. Each
	// path is at or under an owned path, with every list key it needs, and
	// not at or under a never-owned one.
	Updates []*gpb.Update

	// Interfaces are the element's interfaces, never-owned ones included,
	// sorted by name.
	Interfaces []Interface
}

// Interface is an entry of the element's /interfaces list. The name is the
// element's own text.
type Interface struct {
	Name string
	// Type is its OpenConfig type without the module prefix, or empty when
	// the element reports none.
	Type string
	// Configured is whether the element holds config for it. An interface can
	// be there in state only.
	Configured bool
}

// interfacePattern matches every entry of the OpenConfig interface list.
var interfacePattern = &gpb.Path{Elem: []*gpb.PathElem{
	{Name: "interfaces"}, {Name: "interface", Key: map[string]string{"name": "*"}},
}}

// ReadOwned reads the config under the owned paths, and the element's
// interfaces. A path that the element does not have holds nothing. It asks for
// no path with a wildcard, because not every element accepts one: it reads the
// container above and leaves out what is not owned.
func (s *Session) ReadOwned(ctx context.Context, owned, never []*gpb.Path) (*OwnedConfig, error) {
	out := &OwnedConfig{}
	interfaces := map[string]*Interface{}
	for _, root := range readRoots(owned) {
		updates, err := s.get(ctx, gpb.GetRequest_CONFIG, root)
		if err != nil {
			return nil, err
		}
		for _, u := range updates {
			for _, pattern := range owned {
				parts, err := within(u, pattern)
				if err != nil {
					return nil, err
				}
				out.Updates = append(out.Updates, slices.DeleteFunc(parts, func(p *gpb.Update) bool {
					return onlyKeys(p, len(pattern.GetElem())) || underAny(p.GetPath(), never)
				})...)
			}
			if err := addInterfaces(interfaces, u, true); err != nil {
				return nil, err
			}
		}
	}

	state, err := s.get(ctx, gpb.GetRequest_STATE, listPath("interfaces"))
	if err != nil {
		return nil, err
	}
	for _, u := range state {
		if err := addInterfaces(interfaces, u, false); err != nil {
			return nil, err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(interfaces)) {
		out.Interfaces = append(out.Interfaces, *interfaces[name])
	}

	return out, nil
}

// addInterfaces takes the interfaces from an update of a config or a state
// read. A type in state wins over one in config.
func addInterfaces(interfaces map[string]*Interface, u *gpb.Update, config bool) error {
	parts, err := within(u, interfacePattern)
	if err != nil {
		return err
	}
	for _, p := range parts {
		name := p.GetPath().GetElem()[1].GetKey()["name"]
		entry := interfaces[name]
		if entry == nil {
			entry = &Interface{Name: name}
			interfaces[name] = entry
		}
		doc, err := nest(&gpb.Update{Path: &gpb.Path{Elem: p.GetPath().GetElem()[2:]}, Val: p.GetVal()})
		if err != nil {
			return err
		}
		entry.Configured = entry.Configured || config && !onlyKeys(p, 2)
		if kind := localName(leaf(doc, "type")); kind != "" && (!config || entry.Type == "") {
			entry.Type = kind
		}
	}

	return nil
}

// onlyKeys reports whether an update of a list entry, whose path has depth
// elements, holds no config: only the entry's keys and operational state.
func onlyKeys(u *gpb.Update, depth int) bool {
	elems := u.GetPath().GetElem()
	if depth == 0 || len(elems[depth-1].GetKey()) == 0 {
		return false
	}
	keys := elems[depth-1].GetKey()
	bare := func(name string) bool {
		_, isKey := keys[localName(name)]

		return isKey || localName(name) == "state"
	}
	if len(elems) > depth {
		return bare(elems[depth].GetName())
	}
	v, err := decode(u.GetVal())
	entry, ok := v.(map[string]any)
	if err != nil || !ok {
		return false
	}
	for name := range entry {
		if !bare(name) {
			return false
		}
	}

	return true
}

// readRoots returns what to read or subscribe to for the owned paths and the
// interface list: each path up to the element with its first wildcard, less
// those at or under another.
func readRoots(owned []*gpb.Path) []*gpb.Path {
	var all []*gpb.Path
	for _, p := range slices.Concat(owned, []*gpb.Path{interfacePattern}) {
		root := &gpb.Path{Origin: p.GetOrigin()}
		for _, elem := range p.GetElem() {
			if elem.GetName() == "*" || slices.Contains(slices.Collect(maps.Values(elem.GetKey())), "*") {
				break
			}
			root.Elem = append(root.Elem, elem)
		}
		all = append(all, root)
	}
	var out []*gpb.Path
	for i, p := range all {
		covered := false
		for j, other := range all {
			// Of two equal paths, the first stays.
			if i != j && declaration.Under(p, other) && (j < i || !declaration.Under(other, p)) {
				covered = true
			}
		}
		if !covered {
			out = append(out, p)
		}
	}

	return out
}

// within returns the parts of an update that are at or under pattern. An
// update above the pattern holds them in its JSON value, and each entry of a
// list that the pattern selects becomes an update of its own.
func within(u *gpb.Update, pattern *gpb.Path) ([]*gpb.Update, error) {
	path := u.GetPath()
	if declaration.Under(path, pattern) {
		return []*gpb.Update{u}, nil
	}
	if !declaration.Overlaps(path, pattern) {
		return nil, nil
	}
	elems, want := path.GetElem(), pattern.GetElem()
	n := len(elems)
	for i, elem := range elems {
		if i < len(want) && len(want[i].GetKey()) > len(elem.GetKey()) && i != n-1 || n > len(want) {
			return nil, errNoKey
		}
	}
	v, err := decode(u.GetVal())
	if err != nil {
		return nil, err
	}

	base := path
	if n > 0 && len(want[n-1].GetKey()) > len(elems[n-1].GetKey()) {
		// The update holds a whole list.
		base = &gpb.Path{Origin: path.GetOrigin(), Elem: elems[:n-1]}
		v = map[string]any{elems[n-1].GetName(): v}
		n--
	}
	var out []*gpb.Update
	err = descend(base, v, want[n:], func(p *gpb.Path, v any) error {
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("%w: Get: the element's JSON cannot be read", ErrRPC)
		}
		val := &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: raw}}
		if _, ok := u.GetVal().GetValue().(*gpb.TypedValue_JsonVal); ok {
			val = &gpb.TypedValue{Value: &gpb.TypedValue_JsonVal{JsonVal: raw}}
		}
		out = append(out, &gpb.Update{Path: p, Val: val})

		return nil
	})

	return out, err
}

// errNoKey refuses an answer that could be about a never-owned list entry.
var errNoKey = fmt.Errorf("%w: Get: the element returned a list entry without its key", ErrRPC)

// descend calls emit for each node of v, the value at path, that the pattern
// elements in rest select.
func descend(path *gpb.Path, v any, rest []*gpb.PathElem, emit func(*gpb.Path, any) error) error {
	if len(rest) == 0 {
		return emit(path, v)
	}
	object, _ := v.(map[string]any)
	for _, member := range slices.Sorted(maps.Keys(object)) {
		name := localName(member)
		if rest[0].GetName() != "*" && declaration.ElemName(rest[0].GetName()) != name {
			continue
		}
		if len(rest[0].GetKey()) == 0 {
			if err := descend(below(path, name, nil), object[member], rest[1:], emit); err != nil {
				return err
			}

			continue
		}
		list, ok := object[member].([]any)
		if !ok && object[member] != nil {
			return errNoKey
		}
		for _, entry := range list {
			keys, selected := map[string]string{}, true
			for key, want := range rest[0].GetKey() {
				got := leaf(entry, key)
				if got == "" {
					return errNoKey
				}
				keys[key] = got
				selected = selected && (want == "*" || want == got)
			}
			if !selected {
				continue
			}
			if err := descend(below(path, name, keys), entry, rest[1:], emit); err != nil {
				return err
			}
		}
	}

	return nil
}

// below returns path with one more element.
func below(path *gpb.Path, name string, keys map[string]string) *gpb.Path {
	return &gpb.Path{Origin: path.GetOrigin(), Elem: append(slices.Clip(path.GetElem()), &gpb.PathElem{Name: name, Key: keys})}
}

func underAny(p *gpb.Path, patterns []*gpb.Path) bool {
	return slices.ContainsFunc(patterns, func(pattern *gpb.Path) bool { return declaration.Under(p, pattern) })
}

// WatchOwned subscribes to the owned paths and the interface list with
// ON_CHANGE, until ctx or the subscription ends. It always returns an error,
// whose text is fit for a status.
//
// It calls synced once, when the subscription is in place. From then on it
// calls changed for every notification of a change to owned config or to the
// set of interfaces. A change that a read misses is therefore reported, if the
// read starts after synced. It leaves out never-owned paths and operational
// state, such as counters.
func (s *Session) WatchOwned(ctx context.Context, owned, never []*gpb.Path, synced, changed func()) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	list := &gpb.SubscriptionList{Mode: gpb.SubscriptionList_STREAM, Encoding: s.enc, UpdatesOnly: true}
	for _, root := range readRoots(owned) {
		list.Subscription = append(list.Subscription, &gpb.Subscription{Path: root, Mode: gpb.SubscriptionMode_ON_CHANGE})
	}
	stream, err := s.client.Subscribe(ctx)
	if err != nil {
		return s.rpcError("Subscribe", err)
	}
	// After a failed Send, Recv has the reason.
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: list}}); err != nil && !errors.Is(err, io.EOF) {
		return s.rpcError("Subscribe", err)
	}

	inSync := false
	for {
		resp, err := stream.Recv()
		if err != nil {
			return s.watchError(err, inSync)
		}
		switch r := resp.GetResponse().(type) {
		case *gpb.SubscribeResponse_SyncResponse:
			if !inSync {
				inSync = true
				synced()
			}
		case *gpb.SubscribeResponse_Update:
			// An element can send its current config first. The read that
			// follows synced covers it.
			if inSync && changesOwned(r.Update, owned, never) {
				changed()
			}
		}
	}
}

func (s *Session) watchError(err error, inSync bool) error {
	if errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: Subscribe: the element ended the subscription", ErrRPC)
	}
	switch code := status.Code(err); code {
	case codes.Unavailable, codes.Canceled, codes.DeadlineExceeded:
	default:
		if !inSync {
			return fmt.Errorf("%w: Subscribe: the element refused the ON_CHANGE subscription: code %s", ErrRPC, code)
		}
	}

	return s.rpcError("Subscribe", err)
}

// changesOwned reports whether a notification can be about owned config or
// the set of interfaces.
func changesOwned(n *gpb.Notification, owned, never []*gpb.Path) bool {
	owned = slices.Concat(owned, []*gpb.Path{interfacePattern})
	paths := slices.Clone(n.GetDelete())
	for _, u := range n.GetUpdate() {
		paths = append(paths, u.GetPath())
	}
	if n.GetAtomic() {
		// It replaces everything under the prefix.
		paths = append(paths, &gpb.Path{})
	}
	for _, p := range paths {
		full := &gpb.Path{
			Origin: cmp.Or(p.GetOrigin(), n.GetPrefix().GetOrigin()),
			Elem:   slices.Concat(n.GetPrefix().GetElem(), p.GetElem()),
		}
		origins := []string{full.Origin}
		if full.Origin == "" {
			// An element may leave out the origin it was asked for.
			for _, o := range owned {
				origins = append(origins, o.GetOrigin())
			}
		}
		for _, origin := range origins {
			full.Origin = origin
			if !underAny(full, never) && !operational(full) &&
				slices.ContainsFunc(owned, func(o *gpb.Path) bool { return declaration.Overlaps(full, o) }) {
				return true
			}
		}
	}

	return false
}

// operational reports whether p is at or below an OpenConfig state container,
// which holds no config. An interface's state is the exception where p can
// change its name or type, since they say which interfaces the element has.
func operational(p *gpb.Path) bool {
	if p.GetOrigin() != "" && p.GetOrigin() != "openconfig" {
		return false
	}
	elems := p.GetElem()
	i := slices.IndexFunc(elems, func(e *gpb.PathElem) bool { return localName(e.GetName()) == "state" })
	if i < 0 {
		return false
	}
	if i != 2 || !declaration.Under(p, interfacePattern) {
		return true
	}
	if i == len(elems)-1 {
		return false
	}
	name := localName(elems[i+1].GetName())

	return name != "name" && name != "type"
}
