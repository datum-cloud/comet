// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package galactic

import (
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strings"

	galacticv1alpha1 "go.datum.net/galactic/api/network/v1alpha1"
)

// held decides whether Galactic generates nothing for the topology, and if so
// adds an event for each reason. Galactic's reconciler stops before it writes
// a peer when a router would exceed maxSessionsPerRouter, and when a profile
// or policy that a relationship names does not exist. comet-galactic follows,
// because the node side then stays as it was, and an element side that names
// a policy the node side does not have yet would make the element's config
// depend on a policy the deployment repo may not hold.
func (g *generator) held() (bool, error) {
	over, err := g.overLimit()
	if err != nil {
		return false, err
	}
	if len(over) > 0 {
		g.out.events = append(g.out.events, planEvent{
			topology: g.topology, reason: ReasonTooManySessions,
			note: fmt.Sprintf("More than %d sessions, counting retained ones, on %s. Galactic generates nothing for the topology until that is fixed, so comet-galactic writes no BGPNeighbor for it either",
				g.topology.Spec.MaxSessionsPerRouter, strings.Join(over, ", ")),
		})

		return true, nil
	}

	profiles, policies := g.references()
	held := false
	for _, name := range profiles {
		if g.in.profiles[name] == nil {
			held = true
			g.out.events = append(g.out.events, g.unresolved(ReasonPeerProfileNotFound, "BGPPeerProfile", name))
		}
	}
	for _, name := range policies {
		if !g.in.policies[name] {
			held = true
			g.out.events = append(g.out.events, g.unresolved(ReasonPolicyNotFound, "BGPPolicy", name))
		}
	}

	return held, nil
}

func (g *generator) unresolved(reason, kind, name string) planEvent {
	return planEvent{
		topology: g.topology, reason: reason,
		note: fmt.Sprintf("%s %q, which the topology names, does not exist in namespace %q. Galactic generates nothing for the topology until it does, so comet-galactic writes no BGPNeighbor for it either",
			kind, name, g.topology.Namespace),
	}
}

// references are the peer profiles and the policies that the relationships
// name, sorted.
func (g *generator) references() (profiles, policies []string) {
	add := func(s *galacticv1alpha1.FabricSessionSettings) {
		if s.PeerProfileRef != nil {
			profiles = append(profiles, s.PeerProfileRef.Name)
		}
		for _, f := range s.FamilySettings {
			if f.ImportPolicyRef != nil {
				policies = append(policies, f.ImportPolicyRef.Name)
			}
			if f.ExportPolicyRef != nil {
				policies = append(policies, f.ExportPolicyRef.Name)
			}
		}
	}
	spec := &g.topology.Spec
	for i := range spec.Mesh {
		add(&spec.Mesh[i].Settings)
	}
	for i := range spec.Reflection {
		add(&spec.Reflection[i].Reflector)
		add(&spec.Reflection[i].Client)
	}
	for i := range spec.External {
		add(&spec.External[i].Settings)
	}
	for _, list := range []*[]string{&profiles, &policies} {
		slices.Sort(*list)
		*list = slices.Compact(*list)
	}

	return profiles, policies
}

// A sessionKey is the session a peer configures: its router and remote address.
type sessionKey struct {
	router string
	addr   netip.Addr
}

// overLimit names the member routers that would hold more sessions than the
// topology's limit, as Galactic counts them: every session its relationships
// give a member, the one toward an element included, plus the peers it
// generated earlier and no relationship wants now.
func (g *generator) overLimit() ([]string, error) {
	limit := g.topology.Spec.MaxSessionsPerRouter
	if limit <= 0 {
		return nil, nil
	}
	keys := map[sessionKey]bool{}
	spec := &g.topology.Spec
	for i := range spec.Mesh {
		rel := &spec.Mesh[i]
		endpoints, err := g.matching(&rel.EndpointSelector, rel.Transports)
		if err != nil {
			return nil, fmt.Errorf("mesh %s endpointSelector: %w", rel.Name, err)
		}
		g.addKeys(keys, endpoints, endpoints, rel.Families)
	}
	for i := range spec.Reflection {
		rel := &spec.Reflection[i]
		reflectors, err := g.matching(&rel.ReflectorSelector, rel.Transports)
		if err != nil {
			return nil, fmt.Errorf("reflection %s reflectorSelector: %w", rel.Name, err)
		}
		clients, err := g.matching(&rel.ClientSelector, rel.Transports)
		if err != nil {
			return nil, fmt.Errorf("reflection %s clientSelector: %w", rel.Name, err)
		}
		g.addKeys(keys, reflectors, clients, rel.Families)
		g.addKeys(keys, clients, reflectors, rel.Families)
	}
	for i := range spec.External {
		if err := g.addExternalKeys(keys, &spec.External[i]); err != nil {
			return nil, err
		}
	}
	for i := range g.in.peers {
		peer := &g.in.peers[i]
		if peer.Spec.RouterRef == nil || !generatedBy(g.topology, peer) {
			continue
		}
		if addr, err := netip.ParseAddr(peer.Spec.Address); err == nil {
			keys[sessionKey{peer.Spec.RouterRef.Name, addr}] = true
		}
	}

	count := map[string]int32{}
	for k := range keys {
		count[k.router]++
	}
	var over []string
	for router, n := range count {
		if n > limit {
			over = append(over, router)
		}
	}
	sort.Strings(over)

	return over, nil
}

// addKeys adds the sessions of every member in from toward the endpoints in
// to, on the same transport, in each family both carry.
func (g *generator) addKeys(keys map[sessionKey]bool, from, to []*endpointState, families []galacticv1alpha1.FabricSessionFamily) {
	for _, l := range from {
		if !g.isMember(l) {
			continue
		}
		for _, e := range to {
			if e.endpoint.Spec.Transport != l.endpoint.Spec.Transport || sameRouter(l, e) {
				continue
			}
			for _, f := range sortedFamilies(families) {
				_, ok1 := l.address(f)
				remote, ok2 := e.address(f)
				if ok1 && ok2 {
					keys[sessionKey{l.endpoint.Spec.RouterRef.Name, remote}] = true
				}
			}
		}
	}
}

func sameRouter(a, b *endpointState) bool {
	return a.endpoint.Spec.Cell == b.endpoint.Spec.Cell && a.endpoint.Spec.RouterRef.Name == b.endpoint.Spec.RouterRef.Name
}

// addExternalKeys adds the sessions of an external relationship: one toward
// each peer address, from each member it names, as long as a member that is to
// source from its endpoint address has one on the transport in the peer's
// family.
func (g *generator) addExternalKeys(keys map[sessionKey]bool, rel *galacticv1alpha1.FabricExternalRelationship) error {
	routers, err := selectMembers(rel.Routers, g.in.routers)
	if err != nil {
		return fmt.Errorf("external %s routers: %w", rel.Name, err)
	}
	for router := range routers {
		if g.members[router] == nil {
			continue
		}
		for _, p := range rel.Peers {
			remote, err := netip.ParseAddr(p.Address)
			if err != nil {
				continue
			}
			family := galacticv1alpha1.FabricSessionFamilyIPv6
			if remote.Is4() {
				family = galacticv1alpha1.FabricSessionFamilyIPv4
			}
			if rel.UpdateSource != galacticv1alpha1.FabricUpdateSourceNone && !g.hasLocalAddress(router, rel.Transport, family) {
				continue
			}
			keys[sessionKey{router, remote}] = true
		}
	}

	return nil
}

// hasLocalAddress is true if the member has a usable endpoint on the transport
// with an address in the family.
func (g *generator) hasLocalAddress(router string, transport *string, family galacticv1alpha1.FabricSessionFamily) bool {
	if transport == nil {
		return false
	}
	for _, s := range sortedStates(g.states) {
		spec := &s.endpoint.Spec
		if !s.usable || spec.RoutingDomain != g.topology.Spec.RoutingDomain || !g.isMember(s) ||
			spec.RouterRef.Name != router || spec.Transport != *transport {
			continue
		}
		if _, ok := s.address(family); ok {
			return true
		}

		// Galactic takes the first such endpoint, whether or not it has the
		// family.
		return false
	}

	return false
}

// generatedBy is true for a peer that the topology generated: it carries the
// generated labels and the topology's UID, or, for a peer of an earlier
// version of Galactic's controller, a controller reference to the topology.
func generatedBy(topology *galacticv1alpha1.FabricTopology, peer *galacticv1alpha1.BGPPeer) bool {
	if peer.Labels[galacticv1alpha1.LabelManagedBy] != galacticv1alpha1.ManagedByFabricTopology ||
		peer.Labels[galacticv1alpha1.LabelFabricTopology] != topology.Name {
		return false
	}
	if uid, ok := peer.Annotations[galacticv1alpha1.AnnotationFabricTopologyUID]; ok {
		return uid == string(topology.UID)
	}
	for _, ref := range peer.OwnerReferences {
		if ref.Controller != nil && *ref.Controller && ref.UID == topology.UID {
			return true
		}
	}

	return false
}
