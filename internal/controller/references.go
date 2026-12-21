// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"fmt"
	"net/netip"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// intentItem is one intent object and its kind, which objects read from the
// API do not carry.
type intentItem struct {
	kind string
	obj  cometv1alpha1.IntentObject
}

// String is the item as <Kind>/<name>.
func (i intentItem) String() string { return i.kind + "/" + i.obj.GetName() }

// danglingReferences names every reference in items, one element's intent,
// whose target is not in items too. It follows the order of items.
//
// Some references name an object, and others an interface by the element's
// own name for it. Those match the spec.name of an Interface.
func danglingReferences(items []intentItem) []string {
	objects := map[string]bool{}
	interfaces := map[string]bool{}
	for _, item := range items {
		objects[item.String()] = true
		if i, ok := item.obj.(*cometv1alpha1.Interface); ok {
			interfaces[string(i.Spec.Name)] = true
		}
	}

	var out []string
	for _, item := range items {
		c := referenceChecker{
			object: func(field, kind string, ref *cometv1alpha1.LocalObjectRef) {
				if ref != nil && !objects[kind+"/"+ref.Name] {
					out = append(out, fmt.Sprintf("%s %s: the element has no %s %s", item, field, kind, ref.Name))
				}
			},
			iface: func(field, name string) {
				if !interfaces[name] {
					out = append(out, fmt.Sprintf("%s %s: the element has no Interface with spec.name %s", item, field, name))
				}
			},
		}
		c.check(item.obj)
	}

	return out
}

// referenceChecker is called with each reference an object holds.
type referenceChecker struct {
	object func(field, kind string, ref *cometv1alpha1.LocalObjectRef)
	iface  func(field, name string)
}

func (c referenceChecker) check(obj cometv1alpha1.IntentObject) {
	switch o := obj.(type) {
	case *cometv1alpha1.Interface:
		if o.Spec.Aggregate != nil {
			for i, member := range o.Spec.Aggregate.Members {
				c.iface(fmt.Sprintf("spec.aggregate.members[%d]", i), string(member))
			}
		}
		if o.Spec.Subinterface != nil {
			c.iface("spec.subinterface.parent", string(o.Spec.Subinterface.Parent))
		}
	case *cometv1alpha1.VLAN:
		c.object("spec.sviInterfaceRef", "Interface", o.Spec.SVIInterfaceRef)
	case *cometv1alpha1.BGPNeighbor:
		c.object("spec.peerGroupRef", "BGPPeerGroup", o.Spec.PeerGroupRef)
		if o.Spec.Interface != nil {
			c.iface("spec.interface", string(*o.Spec.Interface))
		}
		c.transport(o.Spec.Transport)
		c.families("spec.familySettings", o.Spec.FamilySettings)
	case *cometv1alpha1.BGPPeerGroup:
		c.transport(o.Spec.Transport)
		c.families("spec.addressFamilies", o.Spec.AddressFamilies)
	case *cometv1alpha1.BGPNetwork:
		c.object("spec.policyRef", "PolicyDefinition", o.Spec.PolicyRef)
	case *cometv1alpha1.PolicyDefinition:
		for i := range o.Spec.Terms {
			c.term(fmt.Sprintf("spec.terms[%d]", i), &o.Spec.Terms[i])
		}
	case *cometv1alpha1.StaticRoute:
		if o.Spec.Interface != nil {
			c.iface("spec.interface", string(*o.Spec.Interface))
		}
	}
}

// transport checks a localAddress that names an interface, not an address.
func (c referenceChecker) transport(t *cometv1alpha1.BGPTransport) {
	if t == nil || t.LocalAddress == nil {
		return
	}
	if _, err := netip.ParseAddr(*t.LocalAddress); err != nil {
		c.iface("spec.transport.localAddress", *t.LocalAddress)
	}
}

func (c referenceChecker) families(field string, families []cometv1alpha1.BGPFamilySettings) {
	for i, f := range families {
		c.object(fmt.Sprintf("%s[%d].importPolicyRef", field, i), "PolicyDefinition", f.ImportPolicyRef)
		c.object(fmt.Sprintf("%s[%d].exportPolicyRef", field, i), "PolicyDefinition", f.ExportPolicyRef)
	}
}

func (c referenceChecker) term(field string, term *cometv1alpha1.PolicyTerm) {
	c.object(field+".match.prefixSetRef", "PrefixSet", term.Match.PrefixSetRef)
	c.object(field+".match.communitySetRef", "CommunitySet", term.Match.CommunitySetRef)
	c.object(field+".match.largeCommunitySetRef", "CommunitySet", term.Match.LargeCommunitySetRef)
	if term.Set != nil {
		c.object(field+".set.deleteCommunitySetRef", "CommunitySet", term.Set.DeleteCommunitySetRef)
		c.object(field+".set.deleteLargeCommunitySetRef", "CommunitySet", term.Set.DeleteLargeCommunitySetRef)
	}
}
