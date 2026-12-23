// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package galactic

import (
	"net/netip"
	"sort"

	galacticv1alpha1 "go.datum.net/galactic/api/network/v1alpha1"
)

// An endpointState is one endpoint record as the topologies of its namespace
// see it.
type endpointState struct {
	endpoint *galacticv1alpha1.FabricEndpoint

	// usable is true when topologies may peer over the record.
	usable bool

	ipv4, ipv6 netip.Addr
}

// address is the endpoint's address in family f, if it has one.
func (s *endpointState) address(f galacticv1alpha1.FabricSessionFamily) (netip.Addr, bool) {
	a := s.ipv4
	if f == galacticv1alpha1.FabricSessionFamilyIPv6 {
		a = s.ipv6
	}

	return a, a.IsValid()
}

// sortedStates are the states by endpoint name.
func sortedStates(states map[string]*endpointState) []*endpointState {
	out := make([]*endpointState, 0, len(states))
	for _, s := range states {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].endpoint.Name < out[j].endpoint.Name })

	return out
}

// analyze decides which endpoint records are usable, as Galactic does, so
// that comet writes a session only where Galactic's generator writes the
// other end of it. A record is unusable if it names an interface (Galactic
// generates no session over one yet), or loses a conflict: of two records for
// the same router on the same transport, or holding one address on the same
// transport of a routing domain, the one whose name sorts first keeps it. A
// record of a cell that a topology of the namespace generates for also needs
// its router to exist, with the record's ASN. localCells are those cells.
func analyze(endpoints []galacticv1alpha1.FabricEndpoint, localCells map[string]bool, routers map[string]*galacticv1alpha1.BGPRouter) map[string]*endpointState {
	ordered := make([]*galacticv1alpha1.FabricEndpoint, 0, len(endpoints))
	for i := range endpoints {
		ordered = append(ordered, &endpoints[i])
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Name < ordered[j].Name })

	type identity struct{ domain, cell, router, transport string }
	type claim struct {
		domain, transport string
		addr              netip.Addr
	}
	identities := map[identity]bool{}
	addresses := map[claim]bool{}
	out := make(map[string]*endpointState, len(ordered))
	for _, ep := range ordered {
		s := &endpointState{endpoint: ep}
		s.ipv4 = parseAddress(ep.Spec.Addresses.IPv4, true)
		s.ipv6 = parseAddress(ep.Spec.Addresses.IPv6, false)
		out[ep.Name] = s

		id := identity{ep.Spec.RoutingDomain, ep.Spec.Cell, ep.Spec.RouterRef.Name, ep.Spec.Transport}
		if identities[id] {
			continue
		}
		identities[id] = true
		conflict := false
		for _, a := range []netip.Addr{s.ipv4, s.ipv6} {
			if a.IsValid() && addresses[claim{ep.Spec.RoutingDomain, ep.Spec.Transport, a}] {
				conflict = true
			}
		}
		if conflict {
			continue
		}
		for _, a := range []netip.Addr{s.ipv4, s.ipv6} {
			if a.IsValid() {
				addresses[claim{ep.Spec.RoutingDomain, ep.Spec.Transport, a}] = true
			}
		}
		s.usable = ready(ep, localCells[ep.Spec.Cell], routers)
	}

	return out
}

// ready is Galactic's check that a record that is not in conflict may be
// peered over.
func ready(ep *galacticv1alpha1.FabricEndpoint, local bool, routers map[string]*galacticv1alpha1.BGPRouter) bool {
	if ep.Spec.Interface != nil {
		return false
	}
	if !local {
		return true
	}
	router := routers[ep.Spec.RouterRef.Name]

	return router != nil && router.Spec.LocalASN == ep.Spec.ASN
}

func parseAddress(s *string, v4 bool) netip.Addr {
	if s == nil {
		return netip.Addr{}
	}
	a, err := netip.ParseAddr(*s)
	if err != nil || a.Is4() != v4 {
		return netip.Addr{}
	}

	return a
}
