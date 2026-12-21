// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package reference

import (
	"cmp"
	"context"
	"slices"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// Normalize returns config in canonical form, as one notification with no
// timestamp:
//
//   - one JSON_IETF update per leaf, sorted by path, so how the element split
//     its updates and ordered its lists does not show;
//   - no leaf that is at its schema default;
//   - one spelling of each address, no VLAN ranges, and the index Compile
//     gives a static route's next hop;
//   - the statements of a policy as one update, since their order matters and
//     a path per leaf would lose it;
//   - no operational state.
//
// Leaves the schema does not have are kept, so a change to one still shows.
//
// The request should hold the whole of each subtree it compares, not only
// what changed: a leaf set back to its default is left out, not deleted. A
// path the request deletes, and does not set again, is deleted in the result.
func (*Provider) Normalize(_ context.Context, req *providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error) {
	if err := checkTarget(req.GetTarget()); err != nil {
		return nil, err
	}
	c, err := readConfig(req.GetPayload())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	known, unknown := c.split()
	t, bad, err := newTree(known)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	for _, b := range bad {
		unknown = append(unknown, b.leaf)
	}

	n := &gnmi.Notification{}
	if c.element != "" {
		n.Prefix = &gnmi.Path{Target: c.element}
	}
	add := func(p *gnmi.Path, v any) error {
		val, err := typedValue(v)
		if err != nil {
			return status.Error(codes.InvalidArgument, err.Error())
		}
		n.Update = append(n.Update, &gnmi.Update{Path: p, Val: val})
		return nil
	}
	ordered := entry(policiesPath, "policy-definition", "name", "*")
	ordered = at(ordered, "statements")
	done := map[string]bool{}
	// A list entry's key may be wrong or missing in its config, where the
	// tree has the right one. The result shows what the element has.
	for _, l := range unknown {
		done[pathString(l.path)] = true
	}
	for _, l := range t.leaves.all() {
		p, v := l.path, l.value
		if done[pathString(p)] {
			continue
		}
		if under(p, ordered) {
			p = &gnmi.Path{Elem: p.GetElem()[:len(ordered.GetElem())]}
			if done[pathString(p)] {
				continue
			}
			done[pathString(p)] = true
			if v, err = subtreeJSON(t, p); err != nil {
				return nil, status.Error(codes.Internal, err.Error())
			}
		}
		if err := add(p, v); err != nil {
			return nil, err
		}
	}
	for _, l := range unknown {
		if err := add(l.path, l.value); err != nil {
			return nil, err
		}
	}
	slices.SortStableFunc(n.Update, func(a, b *gnmi.Update) int { return comparePaths(a.GetPath(), b.GetPath()) })

	for _, d := range c.deletes {
		if !slices.ContainsFunc(n.GetUpdate(), func(u *gnmi.Update) bool { return pathString(u.GetPath()) == pathString(d) }) {
			n.Delete = append(n.Delete, d)
		}
	}
	slices.SortFunc(n.Delete, comparePaths)
	n.Delete = slices.CompactFunc(n.Delete, func(a, b *gnmi.Path) bool { return cmp.Compare(pathString(a), pathString(b)) == 0 })
	return &providerv1alpha1.NormalizeResponse{Payload: gnmiPayload(&providerv1alpha1.GNMIPayload{Notifications: []*gnmi.Notification{n}})}, nil
}
