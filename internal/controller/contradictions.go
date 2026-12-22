// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// contradictions names every pair or group of objects in items, one element's
// intent, that are each valid but contradict each other. It follows the order
// of items, and expects every reference in items to resolve: run it after
// danglingReferences.
func contradictions(items []intentItem) []string {
	groups := map[string]intentItem{}
	setTypes := map[string]cometv1alpha1.CommunitySetType{}
	interfaces := newDuplicates[cometv1alpha1.InterfaceName]()
	vlans := newDuplicates[cometv1alpha1.VLANID]()
	for _, item := range items {
		switch o := item.obj.(type) {
		case *cometv1alpha1.BGPPeerGroup:
			groups[o.Name] = item
		case *cometv1alpha1.CommunitySet:
			setTypes[o.Name] = o.Spec.Type
		case *cometv1alpha1.Interface:
			interfaces.add(o.Spec.Name, item)
		case *cometv1alpha1.VLAN:
			vlans.add(o.Spec.VLANID, item)
		}
	}

	var out []string
	for _, item := range items {
		if n, isNeighbor := item.obj.(*cometv1alpha1.BGPNeighbor); isNeighbor && n.Spec.PeerGroupRef != nil {
			if group, ok := groups[n.Spec.PeerGroupRef.Name]; ok {
				if message := timerContradiction(item, group); message != "" {
					out = append(out, message)
				}
			}
		}
		if _, ok := item.obj.(*cometv1alpha1.PolicyDefinition); ok {
			out = append(out, setTypeContradictions(item, setTypes)...)
		}
	}
	out = append(out, interfaces.report("spec.name")...)
	out = append(out, vlans.report("spec.vlanID")...)

	return out
}

// timerContradiction reports a neighbor whose keepalive is not less than a
// non-zero hold time when one of the two comes from its peer group. CEL
// already refuses the case where both come from one object. A value unset on
// both objects leaves the platform's default, which is unknown, so it is not
// checked.
func timerContradiction(neighbor, group intentItem) string {
	n, ok := neighbor.obj.(*cometv1alpha1.BGPNeighbor)
	if !ok {
		return ""
	}
	g, ok := group.obj.(*cometv1alpha1.BGPPeerGroup)
	if !ok {
		return ""
	}
	keepalive, keepaliveFrom := inherit(n.Spec.KeepaliveTime, g.Spec.KeepaliveTime, neighbor, group)
	hold, holdFrom := inherit(n.Spec.HoldTime, g.Spec.HoldTime, neighbor, group)
	if keepalive == nil || hold == nil || hold.Duration == 0 || keepaliveFrom == holdFrom || keepalive.Duration < hold.Duration {
		return ""
	}

	return fmt.Sprintf("%s spec.keepaliveTime %s from %s is not less than spec.holdTime %s from %s",
		neighbor, keepalive.Duration, keepaliveFrom, hold.Duration, holdFrom)
}

// inherit returns the neighbor's value if it is set, else the group's, and
// the object it came from.
func inherit(own, inherited *metav1.Duration, neighbor, group intentItem) (*metav1.Duration, intentItem) {
	if own != nil {
		return own, neighbor
	}

	return inherited, group
}

// setTypeContradictions reports each reference in a policy to a community set
// of the wrong type. A reference whose field names large communities needs a
// large set, and every other a standard one.
func setTypeContradictions(policy intentItem, setTypes map[string]cometv1alpha1.CommunitySetType) []string {
	var out []string
	c := referenceChecker{
		object: func(field, kind string, ref *cometv1alpha1.LocalObjectRef) {
			if ref == nil || kind != "CommunitySet" {
				return
			}
			want := cometv1alpha1.CommunitySetTypeStandard
			// The field is largeCommunitySetRef or deleteLargeCommunitySetRef.
			if strings.Contains(strings.ToLower(field), "large") {
				want = cometv1alpha1.CommunitySetTypeLarge
			}
			if got, ok := setTypes[ref.Name]; ok && got != want {
				out = append(out, fmt.Sprintf("%s %s: CommunitySet/%s has spec.type %s, want %s", policy, field, ref.Name, got, want))
			}
		},
		iface: func(string, string) {},
	}
	c.check(policy.obj)

	return out
}

// duplicates groups objects by a value that must be unique on an element, in
// the order the values first appear.
type duplicates[K comparable] struct {
	order []K
	items map[K][]intentItem
}

func newDuplicates[K comparable]() *duplicates[K] {
	return &duplicates[K]{items: map[K][]intentItem{}}
}

func (d *duplicates[K]) add(key K, item intentItem) {
	if _, ok := d.items[key]; !ok {
		d.order = append(d.order, key)
	}
	d.items[key] = append(d.items[key], item)
}

func (d *duplicates[K]) report(field string) []string {
	var out []string
	for _, key := range d.order {
		items := d.items[key]
		if len(items) < 2 {
			continue
		}
		names := make([]string, len(items))
		for i, item := range items {
			names[i] = item.String()
		}
		out = append(out, fmt.Sprintf("%s have the same %s %v", strings.Join(names, ", "), field, key))
	}

	return out
}
