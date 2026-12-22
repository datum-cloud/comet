// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/protobuf/proto"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/internal/revisions"
	"go.datum.net/comet/pkg/declaration"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// peer is a BGP session of the element's config: two unnumbered sessions with
// the same link-local address on different interfaces are two peers.
type peer struct {
	address, iface string
}

func (p peer) String() string {
	if p.iface == "" {
		return p.address
	}

	return p.address + " on interface " + p.iface
}

// canonicalAddress is the form the agent compares peer addresses in.
func canonicalAddress(s string) string {
	if a, err := netip.ParseAddr(s); err == nil {
		return a.String()
	}

	return s
}

// revisionPeers are the BGP sessions of the revision, in its order.
func revisionPeers(revision *cometv1alpha1.ConfigRevision) ([]peer, error) {
	neighbors, err := revisions.Specs[cometv1alpha1.BGPNeighborSpec](revision, "BGPNeighbor")
	if err != nil {
		return nil, err
	}
	var peers []peer
	for _, n := range neighbors {
		p := peer{address: canonicalAddress(n.Spec.Address)}
		if n.Spec.Interface != nil {
			p.iface = string(*n.Spec.Interface)
		}
		if !slices.Contains(peers, p) {
			peers = append(peers, p)
		}
	}

	return peers, nil
}

// requiredPeers are the peers whose address is one of required. The
// activation names peers by address only, so it requires every session of a
// link-local address it names.
func requiredPeers(peers []peer, required []string) []peer {
	want := map[string]bool{}
	for _, a := range required {
		want[canonicalAddress(a)] = true
	}
	var out []peer
	for _, p := range peers {
		if want[p.address] {
			out = append(out, p)
		}
	}

	return out
}

// healthWatch is one leaf that a health rule names for one peer or interface.
type healthWatch struct {
	path *gpb.Path
	key  string
	// up are the canonical JSON values that mean up.
	up []string
	// address is the peer address of a peer rule's watch.
	address string
}

// healthJudge judges an element's health from Subscribe events, by the
// platform's declared health table: every required peer Established, every
// required interface up and no change to the owned config but the agent's.
// It holds no timer. The caller decides how long health must hold, so the
// same judge serves the stabilization window and the watch after a commit.
//
// A peer of the config is required only once it has been Established: in an
// earlier activation, as the journal's establishedPeers records, or during
// the window. A peer Established just before this activation's Set, as the
// applier seeds it, may go down and come back during the window, since a Set
// that touches a neighbor can reset its session; the window ends healthy only
// at a moment when each seeded peer is Established.
// The health table keys peers by address, so the sessions of one link-local
// address on several interfaces share one state.
type healthJudge struct {
	// broken says why the table cannot judge what is required. The element
	// is then never healthy.
	broken string

	peers      []peer
	interfaces []string
	// peerWatch and interfaceWatch index watches by address and by name:
	// every rule for a subject gives it a watch, and it is up only when all
	// of them are.
	peerWatch      map[string][]int
	interfaceWatch map[string][]int
	watches        []healthWatch

	// state holds the last value of each watched leaf, by key; a missing key
	// means the element reported none.
	state       map[string]string
	established map[peer]bool
	// fixed keeps established to the journal's list: a judge after the
	// commit requires no peer it first sees Established, so its verdict is
	// the same after an agent restart.
	fixed bool
	// seeding is true while the applier reads the peers Established before
	// the Set: observe then marks no peer Established.
	seeding bool
	// seeded are the peers Established before the Set. The window does not
	// require them while it runs, only when it ends.
	seeded  map[peer]bool
	synced  bool
	changed string
}

// newHealthJudge expands each rule of the table per required peer and
// interface, because an element is never asked for a wildcard path. peers are
// the required peers of the config, and established the journal's list.
func newHealthJudge(table []*providerv1alpha1.HealthRule, interfaces []string, peers []peer, established []cometv1alpha1.EstablishedPeer) *healthJudge {
	j := &healthJudge{
		peers: peers, interfaces: interfaces,
		peerWatch: map[string][]int{}, interfaceWatch: map[string][]int{},
		state: map[string]string{}, established: map[peer]bool{}, seeded: map[peer]bool{},
	}
	for _, e := range established {
		p := peer{address: canonicalAddress(e.Address), iface: e.Interface}
		if slices.Contains(peers, p) {
			j.established[p] = true
		}
	}
	var subjects = map[providerv1alpha1.HealthSubject][]string{}
	for _, p := range peers {
		if !slices.Contains(subjects[providerv1alpha1.HealthSubject_HEALTH_SUBJECT_PEER], p.address) {
			subjects[providerv1alpha1.HealthSubject_HEALTH_SUBJECT_PEER] = append(subjects[providerv1alpha1.HealthSubject_HEALTH_SUBJECT_PEER], p.address)
		}
	}
	subjects[providerv1alpha1.HealthSubject_HEALTH_SUBJECT_INTERFACE] = interfaces
	ruled := map[providerv1alpha1.HealthSubject]bool{}
	for i, rule := range table {
		if !rule.GetSubject().Known() {
			j.broken = fmt.Sprintf("health rule %d of the platform's declaration has subject %s, which the agent cannot judge", i+1, rule.GetSubject())

			return j
		}
		var up []string
		for _, v := range rule.GetUpValues() {
			s, ok := scalarJSON(v)
			if !ok {
				j.broken = fmt.Sprintf("health rule %d of the platform's declaration has an up value the agent cannot read", i+1)

				return j
			}
			up = append(up, s)
		}
		ruled[rule.GetSubject()] = true
		for _, subject := range subjects[rule.GetSubject()] {
			path, ok := expandRule(rule.GetPath(), subject)
			if !ok {
				j.broken = fmt.Sprintf("health rule %d of the platform's declaration, %s, does not name each %s by one key", i+1,
					declaration.FormatPath(rule.GetPath()), subjectName(rule.GetSubject()))

				return j
			}
			w := healthWatch{path: path, key: watchKey(path), up: up}
			if rule.GetSubject() == providerv1alpha1.HealthSubject_HEALTH_SUBJECT_PEER {
				w.address = subject
				j.watches = append(j.watches, w)
				j.peerWatch[subject] = append(j.peerWatch[subject], len(j.watches)-1)
			} else {
				j.watches = append(j.watches, w)
				j.interfaceWatch[subject] = append(j.interfaceWatch[subject], len(j.watches)-1)
			}
		}
	}
	for subject, names := range subjects {
		if len(names) > 0 && !ruled[subject] {
			j.broken = fmt.Sprintf("the platform's declaration has no %s health rule, and the activation requires %s",
				subjectName(subject), strings.Join(names, ", "))
		}
	}

	return j
}

func subjectName(s providerv1alpha1.HealthSubject) string {
	if s == providerv1alpha1.HealthSubject_HEALTH_SUBJECT_PEER {
		return "peer"
	}

	return "interface"
}

// expandRule replaces the one key value `*` in a rule's path with subject. A
// path with no such key, more than one, or an element named `*` cannot be
// expanded.
func expandRule(p *gpb.Path, subject string) (*gpb.Path, bool) {
	out := proto.Clone(p).(*gpb.Path)
	n := 0
	for _, e := range out.GetElem() {
		if e.GetName() == "*" {
			return nil, false
		}
		for k, v := range e.GetKey() {
			if v == "*" {
				e.Key[k] = subject
				n++
			}
		}
	}

	return out, n == 1
}

// scalarJSON is a scalar value as canonical JSON, so that a JSON-encoded
// leaf and a typed one compare equal.
func scalarJSON(v *gpb.TypedValue) (string, bool) {
	var x any
	switch t := v.GetValue().(type) {
	case *gpb.TypedValue_StringVal:
		x = t.StringVal
	case *gpb.TypedValue_BoolVal:
		x = t.BoolVal
	case *gpb.TypedValue_IntVal:
		x = t.IntVal
	case *gpb.TypedValue_UintVal:
		x = t.UintVal
	case *gpb.TypedValue_JsonIetfVal, *gpb.TypedValue_JsonVal:
		raw := v.GetJsonIetfVal()
		if raw == nil {
			raw = v.GetJsonVal()
		}
		if err := json.Unmarshal(raw, &x); err != nil {
			return "", false
		}
	default:
		return "", false
	}
	raw, err := providerv1alpha1.CanonicalJSON(x)
	if err != nil {
		return "", false
	}

	return string(raw), true
}

// paths are the leaves to subscribe to.
func (j *healthJudge) paths() []*gpb.Path {
	paths := make([]*gpb.Path, 0, len(j.watches))
	for _, w := range j.watches {
		paths = append(paths, w.path)
	}

	return paths
}

// peerPaths are the leaves of the peer rules: what says whether each peer is
// Established.
func (j *healthJudge) peerPaths() []*gpb.Path {
	var paths []*gpb.Path
	for _, w := range j.watches {
		if w.address != "" {
			paths = append(paths, w.path)
		}
	}

	return paths
}

// restart forgets what a subscription reported, for a new one. Peers that
// were Established stay so.
func (j *healthJudge) restart() {
	j.state = map[string]string{}
	j.synced = false
	j.changed = ""
}

// watchKey identifies a leaf by its elements: an element may leave out the
// origin it was asked for.
func watchKey(p *gpb.Path) string { return declaration.FormatPath(&gpb.Path{Elem: p.GetElem()}) }

// observe takes one leaf a subscription reported.
func (j *healthJudge) observe(l gnmi.Leaf) {
	if l.Value == nil {
		// A delete may name the leaf or a node above it, such as the
		// neighbor's list entry or the whole list: every watched leaf under
		// it is missing, so not up.
		for _, w := range j.watches {
			if deletes(l.Path, w.path) {
				delete(j.state, w.key)
			}
		}
		return
	}
	key := watchKey(l.Path)
	if !slices.ContainsFunc(j.watches, func(w healthWatch) bool { return w.key == key }) {
		return
	}
	if s, ok := scalarJSON(l.Value); ok {
		j.state[key] = s
	} else {
		// A value the agent cannot read is not up.
		j.state[key] = ""
	}
	if j.fixed || j.seeding {
		return
	}
	// A peer is Established once every rule for it says so. A seeded peer
	// stays seeded, since a Set can reset it more than once: the window
	// requires it only when it ends.
	for _, w := range j.watches {
		if w.key != key || w.address == "" || !j.allUp(j.peerWatch[w.address]) {
			continue
		}
		for _, p := range j.peers {
			if p.address == w.address && !j.seeded[p] {
				j.established[p] = true
			}
		}
	}
}

// seed records the peers that the synced subscription reports Established,
// before the Set, and that the judge does not require yet.
func (j *healthJudge) seed() {
	for _, p := range j.peers {
		if !j.established[p] && j.allUp(j.peerWatch[p.address]) {
			j.seeded[p] = true
		}
	}
}

// awaited are the seeded peers that are not Established now, in the config's
// order. The window cannot end healthy while there are any.
func (j *healthJudge) awaited() []peer {
	var out []peer
	for _, p := range j.peers {
		if j.seeded[p] && !j.allUp(j.peerWatch[p.address]) {
			out = append(out, p)
		}
	}

	return out
}

// deletes reports whether a delete of path removes the leaf at watched: path
// names watched or a node above it. A path element without keys names every
// entry of its list.
func deletes(path, watched *gpb.Path) bool {
	del, w := path.GetElem(), watched.GetElem()
	if len(del) > len(w) {
		return false
	}
	for i, e := range del {
		if e.GetName() != w[i].GetName() {
			return false
		}
		for k, v := range e.GetKey() {
			if w[i].GetKey()[k] != v {
				return false
			}
		}
	}

	return true
}

// allUp reports whether every watch of a subject is up. A subject with no
// watch is never up.
func (j *healthJudge) allUp(watches []int) bool {
	if len(watches) == 0 {
		return false
	}
	for _, i := range watches {
		v, ok := j.state[j.watches[i].key]
		if !ok || !slices.Contains(j.watches[i].up, v) {
			return false
		}
	}

	return true
}

// sync marks the subscription as in place: everything it reports from now on
// is a change.
func (j *healthJudge) sync() { j.synced = true }

// configChanged records a change to the owned config that the agent did not
// make.
func (j *healthJudge) configChanged(why string) { j.changed = why }

// verdict says whether the element is healthy now. pending is true until the
// subscription is in place, and then why is "".
func (j *healthJudge) verdict() (pending bool, why string) {
	switch {
	case j.broken != "":
		return false, j.broken
	case j.changed != "":
		return false, j.changed
	case !j.synced:
		return true, ""
	}
	for _, name := range j.interfaces {
		if !j.allUp(j.interfaceWatch[name]) {
			return false, fmt.Sprintf("required interface %s is not up", name)
		}
	}
	for _, p := range j.peers {
		if j.established[p] && !j.allUp(j.peerWatch[p.address]) {
			return false, fmt.Sprintf("required peer %s is not Established", p)
		}
	}

	return false, ""
}

// establishedPeers is the journal's list after this activation: the peers of
// the config that have been Established, before or now. A peer that left the
// config is dropped. kept are the journal's entries for peers this activation
// does not require, which stay while the config has them.
func (j *healthJudge) establishedPeers(configured []peer, previous []cometv1alpha1.EstablishedPeer) []cometv1alpha1.EstablishedPeer {
	var out []cometv1alpha1.EstablishedPeer
	add := func(p peer) {
		e := cometv1alpha1.EstablishedPeer{Address: p.address, Interface: p.iface}
		if !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	for _, e := range previous {
		p := peer{address: canonicalAddress(e.Address), iface: e.Interface}
		if slices.Contains(configured, p) {
			add(p)
		}
	}
	for _, p := range j.peers {
		if j.established[p] || j.seeded[p] {
			add(p)
		}
	}

	return out
}
