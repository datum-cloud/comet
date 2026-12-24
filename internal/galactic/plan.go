// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package galactic

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/utils/ptr"

	galacticv1alpha1 "go.datum.net/galactic/api/network/v1alpha1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// ElementAnnotation marks a FabricEndpoint as a network element's, and its
// value is the NetworkElement's name.
const ElementAnnotation = "comet.datumapis.com/network-element"

const (
	// maxNameLength is a Kubernetes object name's limit.
	maxNameLength = 253

	// nameHashLength is how many hex digits of a hash a name ends with.
	nameHashLength = 10

	relationshipMesh       = "mesh"
	relationshipReflection = "reflection"
)

// namespaceInput is the Galactic objects of one namespace, which is the scope
// of a topology's records.
type namespaceInput struct {
	topologies []galacticv1alpha1.FabricTopology
	routers    map[string]*galacticv1alpha1.BGPRouter
	endpoints  []galacticv1alpha1.FabricEndpoint
	profiles   map[string]*galacticv1alpha1.BGPPeerProfile
	policies   map[string]bool
	peers      []galacticv1alpha1.BGPPeer
}

// A session is the element side of one session between a member router and
// an element: the neighbor to write, and the peer group it names, if any.
type session struct {
	topology     *galacticv1alpha1.FabricTopology
	relationship string
	endpoint     string
	neighbor     *cometv1alpha1.BGPNeighbor
	group        *cometv1alpha1.BGPPeerGroup

	// nodeSide is the value of AnnotationNodeSide.
	nodeSide string
}

// A planEvent is something to tell the operator about a topology that the
// plan could not use, or only in part.
type planEvent struct {
	topology *galacticv1alpha1.FabricTopology
	reason   string
	note     string
}

// plan is what the topologies of one namespace want written.
type plan struct {
	sessions []*session
	events   []planEvent
}

// planNamespace computes the sessions of every topology in the namespace, in
// order of topology name, then relationship order: mesh, then reflection,
// each in the order the topology lists them.
//
// A topology that Galactic holds yields nothing, whatever the reason: a
// selector that does not parse, a peer profile or policy that a relationship
// names and the namespace lacks, or a router that would hold more sessions
// than maxSessionsPerRouter allows. Galactic then leaves the node side as it
// was, and an element side generated meanwhile would name policies and
// profiles that the node side does not have yet.
//
// A session pairs an endpoint record that carries ElementAnnotation with the
// record of a member router on the same transport. Galactic's generator writes
// the member's side from the same records, so the two sides agree. External
// relationships pair members with addresses, not with records, so they yield
// nothing here.
func planNamespace(in *namespaceInput) plan {
	cells := map[string]bool{}
	for i := range in.topologies {
		cells[in.topologies[i].Spec.Cell] = true
	}
	states := analyze(in.endpoints, cells, in.routers)
	topologies := make([]*galacticv1alpha1.FabricTopology, 0, len(in.topologies))
	for i := range in.topologies {
		topologies = append(topologies, &in.topologies[i])
	}
	sort.Slice(topologies, func(i, j int) bool { return topologies[i].Name < topologies[j].Name })

	var out plan
	for _, topology := range topologies {
		g := &generator{topology: topology, in: in, states: states, out: &out}
		if err := g.run(); err != nil {
			out.events = append(out.events, planEvent{
				topology: topology, reason: ReasonInvalidTopology,
				note: fmt.Sprintf("The topology generates no BGPNeighbor, because %v", err),
			})
		}
	}

	return out
}

type generator struct {
	topology *galacticv1alpha1.FabricTopology
	in       *namespaceInput
	states   map[string]*endpointState
	out      *plan

	members map[string]*galacticv1alpha1.BGPRouter
}

func (g *generator) run() error {
	members, err := selectMembers(g.topology.Spec.Members, g.in.routers)
	if err != nil {
		return fmt.Errorf("spec.members: %w", err)
	}
	g.members = members
	if held, err := g.held(); err != nil || held {
		return err
	}
	spec := &g.topology.Spec
	for i := range spec.Mesh {
		if err := g.mesh(&spec.Mesh[i]); err != nil {
			return err
		}
	}
	for i := range spec.Reflection {
		if err := g.reflection(&spec.Reflection[i]); err != nil {
			return err
		}
	}

	return nil
}

// selectMembers returns the fabric-class routers, not being deleted, that m
// names or selects.
func selectMembers(m galacticv1alpha1.FabricTopologyMembers, routers map[string]*galacticv1alpha1.BGPRouter) (map[string]*galacticv1alpha1.BGPRouter, error) {
	var selector labels.Selector
	if m.RouterSelector != nil {
		s, err := metav1.LabelSelectorAsSelector(m.RouterSelector)
		if err != nil {
			return nil, err
		}
		selector = s
	}
	named := map[string]bool{}
	for _, r := range m.Routers {
		named[r.Name] = true
	}
	out := map[string]*galacticv1alpha1.BGPRouter{}
	for name, r := range routers {
		if r.Spec.RouterClassName == nil || !r.DeletionTimestamp.IsZero() {
			continue
		}
		if named[name] || (selector != nil && selector.Matches(labels.Set(r.Labels))) {
			out[name] = r
		}
	}

	return out, nil
}

// isMember is true for the endpoint of a member router in the topology's cell.
func (g *generator) isMember(s *endpointState) bool {
	spec := &s.endpoint.Spec

	return spec.Cell == g.topology.Spec.Cell && g.members[spec.RouterRef.Name] != nil
}

// isElement is true for a usable endpoint that carries the annotation, and is
// no member router's.
func (g *generator) isElement(s *endpointState) bool {
	return s.endpoint.Annotations[ElementAnnotation] != "" && !g.isMember(s)
}

// matching are the usable endpoints of the topology's routing domain, on one
// of transports, that selector selects, by name. Like Galactic's generator, it
// leaves out an endpoint of the topology's own cell whose router is not a
// member.
func (g *generator) matching(selector *metav1.LabelSelector, transports []string) ([]*endpointState, error) {
	s, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		return nil, err
	}
	var out []*endpointState
	for _, e := range sortedStates(g.states) {
		spec := &e.endpoint.Spec
		if !e.usable || spec.RoutingDomain != g.topology.Spec.RoutingDomain || !slices.Contains(transports, spec.Transport) {
			continue
		}
		if spec.Cell == g.topology.Spec.Cell && g.members[spec.RouterRef.Name] == nil {
			continue
		}
		if s.Matches(labels.Set(e.endpoint.Labels)) {
			out = append(out, e)
		}
	}

	return out, nil
}

func (g *generator) mesh(rel *galacticv1alpha1.FabricMeshRelationship) error {
	endpoints, err := g.matching(&rel.EndpointSelector, rel.Transports)
	if err != nil {
		return fmt.Errorf("mesh %s endpointSelector: %w", rel.Name, err)
	}
	g.pairs(relationshipMesh+"/"+rel.Name, endpoints, endpoints, rel.Families, rel.UpdateSource, &rel.Settings, false)

	return nil
}

func (g *generator) reflection(rel *galacticv1alpha1.FabricReflectionRelationship) error {
	reflectors, err := g.matching(&rel.ReflectorSelector, rel.Transports)
	if err != nil {
		return fmt.Errorf("reflection %s reflectorSelector: %w", rel.Name, err)
	}
	clients, err := g.matching(&rel.ClientSelector, rel.Transports)
	if err != nil {
		return fmt.Errorf("reflection %s clientSelector: %w", rel.Name, err)
	}
	name := relationshipReflection + "/" + rel.Name
	// An element that is a reflector peers with clients, and takes the
	// reflector's settings; Galactic's generator marks every one of those
	// sessions' families as a route reflector client.
	g.pairs(name, reflectors, clients, rel.Families, rel.UpdateSource, &rel.Reflector, true)
	g.pairs(name, clients, reflectors, rel.Families, rel.UpdateSource, &rel.Client, false)

	return nil
}

// pairs generates the sessions of every element in from toward the member
// routers in to, on the same transport.
func (g *generator) pairs(
	relationship string, from, to []*endpointState, families []galacticv1alpha1.FabricSessionFamily,
	source galacticv1alpha1.FabricUpdateSource, settings *galacticv1alpha1.FabricSessionSettings, reflectorSide bool,
) {
	for _, element := range from {
		if !g.isElement(element) {
			continue
		}
		for _, member := range to {
			if !g.isMember(member) || member.endpoint.Spec.Transport != element.endpoint.Spec.Transport {
				continue
			}
			for _, family := range sortedFamilies(families) {
				g.pair(relationship, element, member, family, source, settings, reflectorSide)
			}
		}
	}
}

// pair generates the session of the element's endpoint toward the member's,
// in one address family both carry.
func (g *generator) pair(
	relationship string, element, member *endpointState, family galacticv1alpha1.FabricSessionFamily,
	updateSource galacticv1alpha1.FabricUpdateSource, settings *galacticv1alpha1.FabricSessionSettings, reflectorSide bool,
) {
	local, ok1 := element.address(family)
	remote, ok2 := member.address(family)
	if !ok1 || !ok2 {
		return
	}
	var profile *galacticv1alpha1.BGPPeerProfile
	if ref := settings.PeerProfileRef; ref != nil {
		// held has checked that the profile exists.
		if profile = g.in.profiles[ref.Name]; profile == nil {
			return
		}
	}

	name := element.endpoint.Annotations[ElementAnnotation]
	neighbor := &cometv1alpha1.BGPNeighbor{}
	neighbor.Name = objectName(name, addressToken(remote))
	spec := &neighbor.Spec
	spec.NetworkElementRef = cometv1alpha1.NetworkElementRef{Name: name}
	spec.PeerASN = member.endpoint.Spec.ASN
	spec.Address = remote.String()
	var localAddress *string
	if updateSource != galacticv1alpha1.FabricUpdateSourceNone {
		localAddress = ptr.To(local.String())
	}
	spec.Transport = mapTransport(settings.Transport, localAddress)
	spec.BFD = mapBFD(settings.Transport)

	unicast := galacticv1alpha1.AddressFamily{AFI: galacticv1alpha1.AFI(family), SAFI: galacticv1alpha1.SAFIUnicast}
	active := []galacticv1alpha1.AddressFamily{unicast}
	var familySettings []galacticv1alpha1.BGPPeerFamilySettings
	for i := range settings.FamilySettings {
		familySettings = append(familySettings, *settings.FamilySettings[i].DeepCopy())
	}
	var out *session
	if profile != nil {
		if len(profile.Spec.AddressFamilies) > 0 {
			active = active[:0]
			for _, f := range profile.Spec.AddressFamilies {
				active = append(active, galacticv1alpha1.AddressFamily{AFI: f.AFI, SAFI: f.SAFI})
			}
		}
		group := peerGroup(name, g.topology.Namespace, profile)
		spec.PeerGroupRef = &cometv1alpha1.LocalObjectRef{Name: group.Name}
		out = &session{group: group}
	} else {
		spec.AddressFamilies = []cometv1alpha1.AddressFamily{{AFI: cometv1alpha1.AFI(unicast.AFI), SAFI: cometv1alpha1.SAFI(unicast.SAFI)}}
		// Only the settings of the family the session carries apply.
		familySettings = slices.DeleteFunc(familySettings, func(f galacticv1alpha1.BGPPeerFamilySettings) bool {
			return f.AFI != unicast.AFI || f.SAFI != unicast.SAFI
		})
		out = &session{}
	}
	if reflectorSide {
		for _, af := range active {
			familySetting(&familySettings, af).RouteReflectorClient = ptr.To(true)
		}
	}
	sort.Slice(familySettings, func(i, j int) bool {
		a, b := familySettings[i], familySettings[j]
		if a.AFI != b.AFI {
			return a.AFI < b.AFI
		}

		return a.SAFI < b.SAFI
	})
	spec.FamilySettings = mapFamilySettings(familySettings)

	out.topology, out.relationship, out.endpoint, out.neighbor = g.topology, relationship, element.endpoint.Name, neighbor
	out.nodeSide = nodeSideValue(g.topology.Namespace, member.endpoint.Spec.RouterRef.Name, local)
	g.out.sessions = append(g.out.sessions, out)
}

// peerGroup is the element's peer group for a peer profile of a Galactic
// namespace. The name holds the namespace, because every group is written to
// the installation namespace and two Galactic namespaces can hold profiles of
// one name with different content.
func peerGroup(element, namespace string, profile *galacticv1alpha1.BGPPeerProfile) *cometv1alpha1.BGPPeerGroup {
	group := &cometv1alpha1.BGPPeerGroup{}
	group.Name = objectName(element, namespace, profile.Name)
	spec := &group.Spec
	spec.NetworkElementRef = cometv1alpha1.NetworkElementRef{Name: element}
	spec.PeerASN = copyPtr(profile.Spec.PeerASN)
	spec.Transport = mapTransport(profile.Spec.Transport, nil)
	spec.BFD = mapBFD(profile.Spec.Transport)
	spec.AddressFamilies = mapFamilySettings(profile.Spec.AddressFamilies)

	return group
}

// dedupe picks the sessions to write: the first session of each peer group
// name and of each neighbor name, in order. A later session that generates
// the same object with other content loses it and gets an event for its
// topology; one that generates identical content is the same session again
// and gets none.
func dedupe(sessions []*session) (groups, neighbors []*session, events []planEvent) {
	groupSeen, neighborSeen := map[string]*session{}, map[string]*session{}
	lost := func(s, first *session, kind, name string) {
		events = append(events, planEvent{
			topology: s.topology, reason: ReasonDuplicateObject,
			note: fmt.Sprintf("The topology generates %s %s with other content than topology %s/%s does, which keeps it, so comet-galactic did not write this one",
				kind, name, first.topology.Namespace, first.topology.Name),
		})
	}
	for _, s := range sessions {
		if s.group == nil {
			continue
		}
		first := groupSeen[s.group.Name]
		if first == nil {
			groupSeen[s.group.Name] = s
			groups = append(groups, s)
		} else if !equality.Semantic.DeepEqual(first.group.Spec, s.group.Spec) {
			lost(s, first, "BGPPeerGroup", s.group.Name)
		}
	}
	for _, s := range sessions {
		first := neighborSeen[s.neighbor.Name]
		if first == nil {
			neighborSeen[s.neighbor.Name] = s
			neighbors = append(neighbors, s)
		} else if !equality.Semantic.DeepEqual(first.neighbor.Spec, s.neighbor.Spec) {
			lost(s, first, "BGPNeighbor", s.neighbor.Name)
		}
	}

	return groups, neighbors, events
}

// familySetting returns the entry for af in list, adding it if missing.
func familySetting(list *[]galacticv1alpha1.BGPPeerFamilySettings, af galacticv1alpha1.AddressFamily) *galacticv1alpha1.BGPPeerFamilySettings {
	for i := range *list {
		if (*list)[i].AFI == af.AFI && (*list)[i].SAFI == af.SAFI {
			return &(*list)[i]
		}
	}
	*list = append(*list, galacticv1alpha1.BGPPeerFamilySettings{AFI: af.AFI, SAFI: af.SAFI})

	return &(*list)[len(*list)-1]
}

func sortedFamilies(in []galacticv1alpha1.FabricSessionFamily) []galacticv1alpha1.FabricSessionFamily {
	out := slices.Clone(in)
	slices.Sort(out)

	return slices.Compact(out)
}

// addressToken spells an address as a name segment.
func addressToken(a netip.Addr) string {
	return strings.Trim(strings.NewReplacer(":", "-", ".", "-").Replace(a.String()), "-")
}

// objectName is a name that reads as its parts and ends with a hash of them,
// kept apart, so that no two lists of parts share one name even though a part
// can hold a dash. It depends on the element and the peer, never on the
// relationship or record that produced the session, so renaming either keeps
// the object.
func objectName(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	hash := hex.EncodeToString(sum[:])[:nameHashLength]
	readable := strings.Join(parts, "-")
	if limit := maxNameLength - nameHashLength - 1; len(readable) > limit {
		readable = strings.TrimRight(readable[:limit], "-.")
	}

	return readable + "-" + hash
}
