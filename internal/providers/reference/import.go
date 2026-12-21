// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package reference

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// config is element config as a request's notifications give it.
type config struct {
	// element is the target name in the notifications' prefix, if any.
	element string
	leaves  *leafSet
	// deletes are the paths the notifications delete.
	deletes []*gnmi.Path
}

// readConfig splits a request's notifications into leaves, applying them in
// order.
func readConfig(p *providerv1alpha1.Payload) (*config, error) {
	if err := providerv1alpha1.ValidatePayload(p); err != nil {
		return nil, err
	}
	c := &config{leaves: newLeafSet()}
	for _, n := range p.GetGnmi().GetNotifications() {
		switch target := n.GetPrefix().GetTarget(); {
		case target == "":
		case c.element == "":
			c.element = target
		case c.element != target:
			return nil, fmt.Errorf("notifications are for targets %q and %q, not one element", c.element, target)
		}
		for _, d := range n.GetDelete() {
			full := join(n.GetPrefix(), d)
			if _, canon, problem := resolve(full); problem == "" {
				full = canon
			} else {
				full = stripped(full)
			}
			c.leaves.remove(full)
			c.deletes = append(c.deletes, full)
		}
		for _, u := range n.GetUpdate() {
			full := join(n.GetPrefix(), u.GetPath())
			v, err := decodeTyped(u.GetVal())
			if err != nil {
				return nil, fmt.Errorf("%s: %w", pathString(full), err)
			}
			explode(full, v, c.leaves.set)
		}
	}
	return c, nil
}

// decodeTyped returns a gNMI value as encoding/json decodes it with
// UseNumber.
func decodeTyped(v *gnmi.TypedValue) (any, error) {
	switch t := v.GetValue().(type) {
	case *gnmi.TypedValue_JsonIetfVal:
		return decodeJSON(t.JsonIetfVal)
	case *gnmi.TypedValue_JsonVal:
		return decodeJSON(t.JsonVal)
	case *gnmi.TypedValue_StringVal:
		return t.StringVal, nil
	case *gnmi.TypedValue_AsciiVal:
		return t.AsciiVal, nil
	case *gnmi.TypedValue_BoolVal:
		return t.BoolVal, nil
	case *gnmi.TypedValue_IntVal:
		return json.Number(strconv.FormatInt(t.IntVal, 10)), nil
	case *gnmi.TypedValue_UintVal:
		return json.Number(strconv.FormatUint(t.UintVal, 10)), nil
	case *gnmi.TypedValue_LeaflistVal:
		items := make([]any, 0, len(t.LeaflistVal.GetElement()))
		for _, e := range t.LeaflistVal.GetElement() {
			item, err := decodeTyped(e)
			if err != nil {
				return nil, err
			}
			items = append(items, item)
		}
		return items, nil
	default:
		return nil, fmt.Errorf("value type %T is not supported", v.GetValue())
	}
}

// split separates the leaves the schema knows from the ones it does not, and
// gives static route next hops the index Compile would.
func (c *config) split() (known, unknown []leaf) {
	for _, l := range c.leaves.all() {
		if l.schema == nil {
			unknown = append(unknown, l)
		} else {
			known = append(known, l)
		}
	}
	renameNextHops(known)
	return known, unknown
}

// nextHopDepth is the number of elements in the path of a next hop.
var nextHopDepth = len(staticRoutesPath.GetElem()) + 3

// renameNextHops replaces each next hop's index with the one Compile gives
// it, since an index is any string its writer picks. Of two next hops that are
// the same, one keeps the index it had.
func renameNextHops(leaves []leaf) {
	hopPath := func(l leaf) *gnmi.Path {
		if len(l.path.GetElem()) <= nextHopDepth || !under(l.path, staticRoutesPath) || l.path.GetElem()[nextHopDepth-1].GetName() != "next-hop" {
			return nil
		}
		return &gnmi.Path{Elem: l.path.GetElem()[:nextHopDepth]}
	}
	hops := map[string]*nextHop{}
	paths := map[string]*gnmi.Path{}
	subs := map[string]string{}
	for _, l := range leaves {
		p := hopPath(l)
		if p == nil {
			continue
		}
		id := pathString(p)
		if hops[id] == nil {
			hops[id], paths[id] = &nextHop{}, p
		}
		v := localName(scalarString(l.value))
		switch strings.TrimPrefix(schemaString(l.path), schemaString(p)) {
		case "/config/next-hop":
			if v == "DROP" {
				hops[id].drop = true
			} else {
				hops[id].address = scalarString(l.value)
			}
		case "/interface-ref/config/interface":
			hops[id].iface = scalarString(l.value)
		case "/interface-ref/config/subinterface":
			subs[id] = v
		}
	}
	rename := map[string]string{}
	want := map[string]string{}
	taken := map[string]bool{}
	ids := slices.Sorted(maps.Keys(hops))
	// An index is unique per route, which is the hop's grandparent.
	slot := func(id, index string) string {
		return pathString(parent(parent(paths[id]))) + "\x00" + index
	}
	for _, id := range ids {
		index := paths[id].GetElem()[nextHopDepth-1].GetKey()["index"]
		rename[id], want[id] = index, index
		taken[slot(id, index)] = true
		h := *hops[id]
		if !h.drop && h.address == "" {
			continue
		}
		if s := subs[id]; s != "" && s != "0" && h.iface != "" {
			h.iface += "." + s
		}
		want[id] = h.index()
	}
	// A hop moves to its index once no other hop is there. That frees the one
	// it had, so go round until nothing moves. A hop never moves twice.
	for moved := true; moved; {
		moved = false
		for _, id := range ids {
			if rename[id] == want[id] || taken[slot(id, want[id])] {
				continue
			}
			delete(taken, slot(id, rename[id]))
			rename[id] = want[id]
			taken[slot(id, want[id])] = true
			moved = true
		}
	}
	for i, l := range leaves {
		p := hopPath(l)
		if p == nil {
			continue
		}
		index, ok := rename[pathString(p)]
		if !ok {
			continue
		}
		out := &gnmi.Path{Elem: slices.Clone(l.path.GetElem())}
		out.Elem[nextHopDepth-1] = &gnmi.PathElem{Name: "next-hop", Key: map[string]string{"index": index}}
		leaves[i].path = out
		if name := out.Elem[len(out.Elem)-1].GetName(); name == "index" {
			leaves[i].value = index
		}
	}
}

// Import reads element config into typed resources. It renders what it read
// and refuses every leaf that does not come out the same, so a leaf the
// typed config cannot hold is never dropped.
//
// The element's name is the target of the notifications' prefix. It fills
// spec.networkElementRef and starts the names of the objects. The contract
// has no field for it, so with no target networkElementRef.name is empty, and
// the caller must fill it in.
func (*Provider) Import(_ context.Context, req *providerv1alpha1.ImportRequest) (*providerv1alpha1.ImportResponse, error) {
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

	reasons := map[string]string{}
	for _, b := range bad {
		reasons[pathString(b.leaf.path)] = b.reason
	}
	im := &importer{t: t, element: c.element}
	objects := im.read()
	var r *renderer
	for {
		r = render(parameters{Interfaces: im.unused}, objects)
		if len(r.failed) == 0 {
			break
		}
		// Compile would refuse these, so refuse their leaves instead. Without
		// them another object may fail, such as a subinterface of one.
		objects = slices.DeleteFunc(objects, func(o object) bool { return r.failed[o.id()] })
	}
	r.renderUnnamed()
	back, _, err := newTree(r.leaves.all())
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	resp := &providerv1alpha1.ImportResponse{}
	refusedLeaves := unknown
	for _, l := range known {
		if reason := missingFrom(back, t, l, reasons); reason != "" {
			l.problem = reason
			refusedLeaves = append(refusedLeaves, l)
		}
	}
	slices.SortStableFunc(refusedLeaves, func(a, b leaf) int { return comparePaths(a.orig, b.orig) })
	n := &gnmi.Notification{}
	if c.element != "" {
		n.Prefix = &gnmi.Path{Target: c.element}
	}
	for _, l := range refusedLeaves {
		val, err := typedValue(l.raw)
		if err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		p := stripped(l.orig)
		n.Update = append(n.Update, &gnmi.Update{Path: p, Val: val})
		resp.Refusals = append(resp.Refusals, pathRefusal(p, l.problem))
	}
	if len(n.GetUpdate()) > 0 {
		resp.RefusedLeaves = gnmiPayload(&providerv1alpha1.GNMIPayload{Notifications: []*gnmi.Notification{n}})
	}
	for _, o := range objects {
		res, err := encode(o)
		if err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
		resp.Resources = append(resp.Resources, res)
	}
	return resp, nil
}

const notRepresentable = "has no form in the typed config " + Platform + " covers"

// missingFrom says why a leaf of the element's config is not in what the
// imported resources render to, or returns "" if it is.
func missingFrom(back, t *tree, l leaf, bad map[string]string) string {
	id := pathString(l.path)
	if reason, ok := bad[id]; ok {
		return reason
	}
	got, rendered := back.leaves.get(id)
	want, set := t.leaves.get(id)
	if set {
		if rendered && sameValue(got.value, want.value) {
			return ""
		}
		return notRepresentable
	}
	// The leaf is at its default. That is what leaving it out means, as
	// long as the list entry it is in is there.
	for i := len(l.path.GetElem()) - 1; i >= 0; i-- {
		if len(l.path.GetElem()[i].GetKey()) == 0 {
			continue
		}
		p := &gnmi.Path{Elem: l.path.GetElem()[:i+1]}
		if t.hasEntry(p) && !back.hasEntry(p) {
			return notRepresentable
		}
		break
	}
	return ""
}

func sameValue(a, b any) bool {
	ra, errA := providerv1alpha1.CanonicalJSON(a)
	rb, errB := providerv1alpha1.CanonicalJSON(b)
	return errA == nil && errB == nil && string(ra) == string(rb)
}

// importer reads typed objects from a tree. It leaves out whatever it cannot
// read exactly, and Import refuses the leaves of that.
type importer struct {
	t       *tree
	element string
	// unused lists the ports at the unused-port config. No Interface names
	// such a port.
	unused  []elementInterface
	objects []object
	// base holds the name each object in objects would have on its own.
	base []string
}

func (im *importer) read() []object {
	im.readInterfaces()
	im.readVLANs()
	im.readBGP()
	im.readPrefixSets()
	im.readPolicies()
	im.readStaticRoutes()
	im.nameObjects()
	return im.objects
}

func (im *importer) ref() cometv1alpha1.NetworkElementRef {
	return cometv1alpha1.NetworkElementRef{Name: im.element}
}

// add adds an object named after the element and what it configures.
func (im *importer) add(kind, base string, spec any) {
	if im.element != "" {
		base = im.element + "-" + base
	}
	im.objects = append(im.objects, object{kind: kind, spec: spec})
	im.base = append(im.base, base)
}

// addNamed adds an object whose name is what the element calls it.
func (im *importer) addNamed(kind, name string, spec any) {
	im.objects = append(im.objects, object{kind: kind, name: name, spec: spec})
	im.base = append(im.base, name)
}

// nameObjects gives each object a valid name. A hash of the original keeps
// names apart where two become the same, such as eth1/1 and eth1-1.
func (im *importer) nameObjects() {
	count := map[string]int{}
	for i, o := range im.objects {
		count[o.kind+"/"+objectName(im.base[i])]++
	}
	for i := range im.objects {
		o := &im.objects[i]
		if o.name != "" {
			continue
		}
		o.name = objectName(im.base[i])
		if count[o.kind+"/"+o.name] > 1 || len(o.name) > validation.DNS1123SubdomainMaxLength {
			sum := sha256.Sum256([]byte(im.base[i]))
			o.name = strings.TrimRight(o.name[:min(len(o.name), 240)], "-.") + "-" + hex.EncodeToString(sum[:4])
		}
	}
}

// objectName turns s into a Kubernetes object name: lower case, with a dash
// for each run of other characters.
func objectName(s string) string {
	var b strings.Builder
	dash := false
	for _, c := range strings.ToLower(s) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			dash = false
			b.WriteRune(c)
			continue
		}
		dash = true
	}
	if b.Len() == 0 {
		return "x"
	}
	return b.String()
}

// The typed fields are narrower than the leaves in places. A value the API
// would refuse is read as not set, so Import refuses its leaf rather than
// return an object nobody can create. These limits are the ones in
// api/v1alpha1.

func between(n *int64, low, high int64) *int32 {
	if n == nil || *n < low || *n > high {
		return nil
	}
	v := int32(*n) //nolint:gosec // G115: every caller's limits fit an int32.
	return &v
}

func text(s string, longest int) string {
	if utf8.RuneCountInString(s) > longest || strings.ContainsAny(s, "\r\n") {
		return ""
	}
	return s
}

var (
	interfaceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./:-]{0,63}$`)
	vlanName      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,31}$`)
)

func vlanOf(n *int64) *cometv1alpha1.VLANID {
	v := between(n, 1, 4094)
	if v == nil {
		return nil
	}
	id := cometv1alpha1.VLANID(*v)
	return &id
}

func (im *importer) readInterfaces() {
	members := map[string][]cometv1alpha1.InterfaceName{}
	ports := im.t.entries(interfacesPath, "interface")
	for _, p := range ports {
		if id := im.t.raw(at(p, "ethernet", "config", "aggregate-id")); id != "" {
			members[id] = append(members[id], cometv1alpha1.InterfaceName(p.GetElem()[1].GetKey()["name"]))
		}
	}
	for _, p := range ports {
		name := p.GetElem()[1].GetKey()["name"]
		s := &cometv1alpha1.InterfaceSpec{NetworkElementRef: im.ref(), Name: cometv1alpha1.InterfaceName(name)}
		for t, iana := range interfaceTypes {
			if im.t.text(at(p, "config", "type")) == localName(iana) {
				s.Type = t
			}
		}
		if s.Type == "" || !interfaceName.MatchString(name) {
			continue
		}
		if im.isUnused(p, name) {
			im.unused = append(im.unused, elementInterface{Name: name, Type: s.Type})
			continue
		}
		im.readCommon(p, s)
		s.MTU = between(im.t.number(at(p, "config", "mtu")), 68, math.MaxUint16)
		im.readAddresses(subinterfacePath(name, 0), s)
		container := "ethernet"
		if s.Type == cometv1alpha1.InterfaceTypeAggregate {
			container = "aggregation"
			if s.Aggregate = im.readAggregate(p, name, members[name]); s.Aggregate == nil {
				continue
			}
		}
		if s.Type != cometv1alpha1.InterfaceTypeLoopback && len(s.Addresses) == 0 {
			s.Switchport = im.readSwitchport(at(p, container, "switched-vlan", "config"))
		}
		im.add("Interface", name, s)
		for _, sp := range im.t.entries(at(p, "subinterfaces"), "subinterface") {
			im.readSubinterface(sp, name)
		}
	}
}

// isUnused reports whether the port's config is exactly the unused-port
// config.
func (im *importer) isUnused(p *gnmi.Path, name string) bool {
	r := &renderer{leaves: newLeafSet()}
	for _, l := range unusedPortLeaves(name) {
		r.set(l.path, l.raw)
	}
	n := 0
	for _, l := range im.t.leaves.all() {
		if !under(l.path, p) || pathString(l.path) == pathString(at(p, "name")) {
			continue
		}
		want, ok := r.leaves.get(pathString(l.path))
		if !ok || !sameValue(want.value, l.value) {
			return false
		}
		n++
	}
	return n == len(r.leaves.keys)
}

// readCommon reads what an interface and a subinterface share.
func (im *importer) readCommon(p *gnmi.Path, s *cometv1alpha1.InterfaceSpec) {
	s.AdminState = cometv1alpha1.AdminStateUp
	if e := im.t.flag(at(p, "config", "enabled")); e != nil && !*e {
		s.AdminState = cometv1alpha1.AdminStateDown
	}
	s.Description = text(im.t.raw(at(p, "config", "description")), 240)
}

func (im *importer) readSubinterface(p *gnmi.Path, parentName string) {
	index, err := strconv.ParseInt(p.GetElem()[3].GetKey()["index"], 10, 64)
	if err != nil || index == 0 {
		return // readInterfaces reads index 0 as the interface's own.
	}
	name := subinterfaceName(parentName, index)
	if !interfaceName.MatchString(name) {
		return
	}
	s := &cometv1alpha1.InterfaceSpec{
		NetworkElementRef: im.ref(),
		Name:              cometv1alpha1.InterfaceName(name),
		Type:              cometv1alpha1.InterfaceTypeSubinterface,
		Subinterface: &cometv1alpha1.InterfaceSubinterface{
			Parent: cometv1alpha1.InterfaceName(parentName),
			Index:  index,
			VLANID: vlanOf(im.t.number(at(p, "vlan", "match", "single-tagged", "config", "vlan-id"))),
		},
	}
	im.readCommon(p, s)
	im.readAddresses(p, s)
	im.add("Interface", name, s)
}

func (im *importer) readAddresses(sub *gnmi.Path, s *cometv1alpha1.InterfaceSpec) {
	ipv6 := isTrue(im.t.flag(at(sub, "ipv6", "config", "enabled")))
	var found []netip.Prefix
	for _, family := range []string{"ipv4", "ipv6"} {
		if family == "ipv6" && !ipv6 {
			continue // Addresses on a disabled family are not in use.
		}
		for _, a := range im.t.entries(at(sub, family, "addresses"), "address") {
			ip, err := netip.ParseAddr(im.t.raw(at(a, "ip")))
			length := im.t.number(at(a, "config", "prefix-length"))
			if err != nil || length == nil {
				continue
			}
			found = append(found, netip.PrefixFrom(ip, int(*length)))
		}
	}
	slices.SortFunc(found, func(a, b netip.Prefix) int { return a.Addr().Compare(b.Addr()) })
	for _, a := range found[:min(len(found), 32)] {
		s.Addresses = append(s.Addresses, cometv1alpha1.IPPrefix(a.String()))
	}
	if ipv6 && !slices.ContainsFunc(found, func(a netip.Prefix) bool { return a.Addr().Is6() }) {
		s.IPv6LinkLocalOnly = &ipv6
	}
}

func (im *importer) readAggregate(p *gnmi.Path, name string, members []cometv1alpha1.InterfaceName) *cometv1alpha1.InterfaceAggregate {
	if len(members) == 0 || len(members) > 64 {
		return nil
	}
	a := &cometv1alpha1.InterfaceAggregate{Members: members, MinLinks: between(im.t.number(at(p, "aggregation", "config", "min-links")), 1, int64(len(members)))}
	switch im.t.text(at(p, "aggregation", "config", "lag-type")) {
	case "STATIC":
		a.LACPMode = cometv1alpha1.LACPModeStatic
	case "LACP":
		lacp := at(entry(lacpPath, "interface", "name", name), "config")
		a.LACPMode = cometv1alpha1.LACPModeActive
		if im.t.text(at(lacp, "lacp-mode")) == "PASSIVE" {
			a.LACPMode = cometv1alpha1.LACPModePassive
		}
		if im.t.text(at(lacp, "interval")) == "FAST" {
			fast := cometv1alpha1.LACPRateFast
			a.LACPRate = &fast
		}
	default:
		return nil
	}
	return a
}

func (im *importer) readSwitchport(p *gnmi.Path) *cometv1alpha1.InterfaceSwitchport {
	switch im.t.text(at(p, "interface-mode")) {
	case "ACCESS":
		if id := vlanOf(im.t.number(at(p, "access-vlan"))); id != nil {
			return &cometv1alpha1.InterfaceSwitchport{Mode: cometv1alpha1.SwitchportModeAccess, AccessVLAN: id}
		}
	case "TRUNK":
		s := &cometv1alpha1.InterfaceSwitchport{Mode: cometv1alpha1.SwitchportModeTrunk, NativeVLAN: vlanOf(im.t.number(at(p, "native-vlan")))}
		l, _ := im.t.leaves.get(pathString(at(p, "trunk-vlans")))
		ids, _ := l.value.([]any)
		for _, v := range ids {
			id, err := strconv.ParseInt(scalarString(v), 10, 32)
			if err != nil {
				return nil
			}
			s.TrunkVLANs = append(s.TrunkVLANs, cometv1alpha1.VLANID(id))
		}
		if len(s.TrunkVLANs) > 0 {
			return s
		}
	}
	return nil
}

func (im *importer) readVLANs() {
	for _, p := range im.t.entries(vlansPath, "vlan") {
		id := vlanOf(im.t.number(at(p, "config", "vlan-id")))
		if id == nil {
			continue
		}
		s := &cometv1alpha1.VLANSpec{NetworkElementRef: im.ref(), VLANID: *id}
		if name := im.t.raw(at(p, "config", "name")); vlanName.MatchString(name) {
			s.Name = name
		}
		im.add("VLAN", fmt.Sprintf("vlan-%d", *id), s)
	}
}

func (im *importer) readFamilies(p *gnmi.Path) map[cometv1alpha1.AddressFamily]familyPaths {
	active := map[cometv1alpha1.AddressFamily]familyPaths{}
	for _, f := range families {
		fp := familyPath(p, f.identity)
		if isTrue(im.t.flag(at(fp, "config", "enabled"))) {
			active[f.family] = familyPaths{entry: fp, settings: at(fp, f.container)}
		}
	}
	return active
}

func (im *importer) readBGP() {
	global := at(bgpPath, "global")
	asn, routerID := im.t.number(at(global, "config", "as")), im.t.raw(at(global, "config", "router-id"))
	if active := im.readFamilies(global); asn != nil && *asn > 0 && routerID != "" && len(active) > 0 {
		s := &cometv1alpha1.BGPInstanceSpec{
			NetworkElementRef: im.ref(),
			NetworkInstance:   cometv1alpha1.NetworkInstanceDefault,
			LocalASN:          *asn,
			RouterID:          routerID,
		}
		for _, f := range families {
			fp, ok := active[f.family]
			if !ok {
				continue
			}
			s.AddressFamilies = append(s.AddressFamilies, f.family)
			mp := at(fp.entry, "use-multiple-paths")
			if f.family.SAFI != cometv1alpha1.SAFIUnicast || !isTrue(im.t.flag(at(mp, "config", "enabled"))) {
				continue
			}
			// The typed config has one limit for eBGP and iBGP paths.
			ebgp, ibgp := im.maximumPaths(at(mp, "ebgp")), im.maximumPaths(at(mp, "ibgp"))
			if ebgp != nil && ibgp != nil && *ebgp == *ibgp {
				s.FamilySettings = append(s.FamilySettings, cometv1alpha1.BGPInstanceFamilySettings{AFI: f.family.AFI, SAFI: f.family.SAFI, MaximumPaths: ebgp})
			}
		}
		im.add("BGPInstance", string(cometv1alpha1.NetworkInstanceDefault), s)
	}
	for _, p := range im.t.entries(at(bgpPath, "neighbors"), "neighbor") {
		im.readNeighbor(p)
	}
}

// maximumPaths returns a path limit, which the schema defaults to one.
func (im *importer) maximumPaths(p *gnmi.Path) *int32 {
	if n := im.t.number(at(p, "config", "maximum-paths")); n != nil {
		return between(n, 1, 512)
	}
	one := int32(1)
	return &one
}

func (im *importer) readNeighbor(p *gnmi.Path) {
	addr, err := netip.ParseAddr(im.t.raw(at(p, "neighbor-address")))
	asn, active := im.t.number(at(p, "config", "peer-as")), im.readFamilies(p)
	if err != nil || (addr.Is6() && addr.IsLinkLocalUnicast()) || asn == nil || *asn == 0 || len(active) == 0 {
		return
	}
	s := &cometv1alpha1.BGPNeighborSpec{
		NetworkElementRef: im.ref(),
		PeerASN:           *asn,
		Address:           addr.String(),
		Description:       text(im.t.raw(at(p, "config", "description")), 80),
		HoldTime:          seconds(im.t.number(at(p, "timers", "config", "hold-time")), 3, math.MaxUint16),
		KeepaliveTime:     seconds(im.t.number(at(p, "timers", "config", "keepalive-interval")), 1, 21845),
	}
	if h, k := s.HoldTime, s.KeepaliveTime; h != nil && k != nil && h.Duration != 0 && k.Duration >= h.Duration {
		s.KeepaliveTime = nil
	}
	bfd := at(p, "enable-bfd", "config")
	if e := im.t.flag(at(bfd, "enabled")); e != nil {
		s.BFD = &cometv1alpha1.BGPBFD{
			Enabled:                      *e,
			DetectMultiplier:             between(im.t.number(at(bfd, "detection-multiplier")), 2, 255),
			ReceiveIntervalMilliseconds:  milliseconds(im.t.number(at(bfd, "required-minimum-receive"))),
			TransmitIntervalMilliseconds: milliseconds(im.t.number(at(bfd, "desired-minimum-tx-interval"))),
		}
	}
	tr := cometv1alpha1.BGPTransport{
		AdvertisementIntervalSeconds: between(im.t.number(at(p, "timers", "config", "minimum-advertisement-interval")), 0, 600),
		ConnectRetrySeconds:          between(im.t.number(at(p, "timers", "config", "connect-retry")), 1, math.MaxUint16),
	}
	if isTrue(im.t.flag(at(p, "ebgp-multihop", "config", "enabled"))) {
		tr.EBGPMultihopTTL = between(im.t.number(at(p, "ebgp-multihop", "config", "multihop-ttl")), 1, 255)
	}
	if local := im.t.raw(at(p, "transport", "config", "local-address")); isAddress(local) || interfaceName.MatchString(local) {
		tr.LocalAddress = &local
	}
	for _, f := range families {
		fp, ok := active[f.family]
		if !ok {
			continue
		}
		s.AddressFamilies = append(s.AddressFamilies, f.family)
		if next := im.t.flag(at(fp.settings, "config", "extended-next-hop-encoding")); isTrue(next) {
			tr.ExtendedNextHop = next
		}
		if set, ok := im.readFamilySettings(f.family, fp); ok {
			s.FamilySettings = append(s.FamilySettings, set)
		}
	}
	if tr != (cometv1alpha1.BGPTransport{}) {
		s.Transport = &tr
	}
	im.add("BGPNeighbor", addr.String(), s)
}

func (im *importer) readFamilySettings(f cometv1alpha1.AddressFamily, fp familyPaths) (cometv1alpha1.BGPFamilySettings, bool) {
	s := cometv1alpha1.BGPFamilySettings{AFI: f.AFI, SAFI: f.SAFI}
	if l, ok := im.t.leaves.get(pathString(at(fp.entry, "config", "send-community-type"))); ok {
		for _, name := range []cometv1alpha1.SendCommunityType{
			cometv1alpha1.SendCommunityStandard, cometv1alpha1.SendCommunityExtended,
			cometv1alpha1.SendCommunityLarge, cometv1alpha1.SendCommunityBoth,
		} {
			if sameValue(l.value, sendCommunity[name]) {
				s.SendCommunity = &name
			}
		}
	}
	limit := at(fp.settings, "prefix-limit", "config")
	if most := im.t.number(at(limit, "max-prefixes")); most != nil && *most > 0 {
		s.PrefixLimit = &cometv1alpha1.BGPPrefixLimit{
			Maximum:                 *most,
			WarningThresholdPercent: between(im.t.number(at(limit, "warning-threshold-pct")), 1, 100),
			Action:                  cometv1alpha1.BGPPrefixLimitShutdown,
		}
		if isTrue(im.t.flag(at(limit, "prevent-teardown"))) {
			s.PrefixLimit.Action = cometv1alpha1.BGPPrefixLimitWarnOnly
		}
	}
	return s, s.SendCommunity != nil || s.PrefixLimit != nil
}

func isAddress(s string) bool {
	_, err := netip.ParseAddr(s)
	return err == nil
}

// seconds reads a timer, which is 0 when off, or between two limits.
func seconds(n *int64, low, high int64) *metav1.Duration {
	if n == nil || (*n != 0 && between(n, low, high) == nil) {
		return nil
	}
	return &metav1.Duration{Duration: time.Duration(*n) * time.Second}
}

// milliseconds converts microseconds, or returns nil where that would round.
func milliseconds(n *int64) *int32 {
	if n == nil || *n%1000 != 0 {
		return nil
	}
	ms := *n / 1000
	return between(&ms, 10, 60000)
}

func (im *importer) readPrefixSets() {
	for _, p := range im.t.entries(prefixSetsPath, "prefix-set") {
		name := im.t.raw(at(p, "name"))
		s := &cometv1alpha1.PrefixSetSpec{NetworkElementRef: im.ref()}
		for mode, oc := range prefixSetModes {
			if im.t.text(at(p, "config", "mode")) == oc {
				s.Mode = mode
			}
		}
		for _, ep := range im.t.entries(at(p, "prefixes"), "prefix") {
			if e, ok := readPrefix(im.t.raw(at(ep, "ip-prefix")), im.t.raw(at(ep, "masklength-range"))); ok && (s.Mode == cometv1alpha1.PrefixSetModeMixed || prefixMode(e) == s.Mode) {
				s.Prefixes = append(s.Prefixes, e)
			}
		}
		if isObjectName(name) && s.Mode != "" && len(s.Prefixes) > 0 && len(s.Prefixes) <= 1024 {
			im.addNamed("PrefixSet", name, s)
		}
	}
}

// isObjectName reports whether an object can have the name. The API has no
// other field for what the element calls a prefix set or a policy.
func isObjectName(name string) bool {
	return len(validation.IsDNS1123Subdomain(name)) == 0
}

func prefixMode(e cometv1alpha1.PrefixSetEntry) cometv1alpha1.PrefixSetMode {
	if strings.Contains(string(e.Prefix), ":") {
		return cometv1alpha1.PrefixSetModeIPv6
	}
	return cometv1alpha1.PrefixSetModeIPv4
}

func readPrefix(s, lengths string) (cometv1alpha1.PrefixSetEntry, bool) {
	e := cometv1alpha1.PrefixSetEntry{Prefix: cometv1alpha1.IPPrefix(s)}
	prefix, err := netip.ParsePrefix(s)
	if err != nil || prefix != prefix.Masked() {
		return e, false
	}
	if lengths == "exact" {
		return e, true
	}
	lo, hi, _ := strings.Cut(lengths, "..")
	low, errLow := strconv.ParseInt(lo, 10, 32)
	high, errHigh := strconv.ParseInt(hi, 10, 32)
	if errLow != nil || errHigh != nil || low < int64(prefix.Bits()) || high < low || high > int64(prefix.Addr().BitLen()) {
		return e, false
	}
	ge, le := int32(low), int32(high)
	e.GE, e.LE = &ge, &le
	return e, true
}

// readPolicies reads each policy whose statements are all in the order of
// their sequence numbers. Compile writes statements in that order, so a
// policy in any other would change meaning.
func (im *importer) readPolicies() {
	for _, p := range im.t.entries(policiesPath, "policy-definition") {
		s := &cometv1alpha1.PolicyDefinitionSpec{NetworkElementRef: im.ref()}
		exact := true
		last := int64(0)
		for _, sp := range im.t.entries(at(p, "statements"), "statement") {
			term, ok := im.readTerm(sp)
			exact = exact && ok && int64(term.Sequence) > last
			last = int64(term.Sequence)
			s.Terms = append(s.Terms, term)
		}
		if name := im.t.raw(at(p, "name")); exact && len(s.Terms) > 0 && len(s.Terms) <= 32 && isObjectName(name) {
			im.addNamed("PolicyDefinition", name, s)
		}
	}
}

func (im *importer) readTerm(p *gnmi.Path) (cometv1alpha1.PolicyTerm, bool) {
	var term cometv1alpha1.PolicyTerm
	name := im.t.raw(at(p, "name"))
	sequence, err := strconv.ParseInt(name, 10, 32)
	if err != nil || sequence < 1 || sequence > math.MaxUint16 || strconv.FormatInt(sequence, 10) != name {
		return term, false
	}
	term.Sequence = int32(sequence)
	switch im.t.text(at(p, "actions", "config", "policy-result")) {
	case "ACCEPT_ROUTE":
		term.Action = cometv1alpha1.PolicyActionPermit
	case "REJECT_ROUTE":
		term.Action = cometv1alpha1.PolicyActionDeny
	default:
		return term, false
	}
	if set := im.t.raw(at(p, "conditions", "match-prefix-set", "config", "prefix-set")); set != "" {
		term.Match.PrefixSetRef = &cometv1alpha1.LocalObjectRef{Name: set}
	} else {
		all := true
		term.Match.Any = &all
	}
	return term, true
}

func (im *importer) readStaticRoutes() {
	for _, p := range im.t.entries(staticRoutesPath, "static") {
		dest, err := netip.ParsePrefix(im.t.raw(at(p, "prefix")))
		if err != nil || dest != dest.Masked() {
			continue
		}
		for _, hp := range im.t.entries(at(p, "next-hops"), "next-hop") {
			im.readNextHop(dest, hp)
		}
	}
}

func (im *importer) readNextHop(dest netip.Prefix, p *gnmi.Path) {
	s := &cometv1alpha1.StaticRouteSpec{
		NetworkElementRef: im.ref(),
		AddressFamily:     unicastFamily(dest.Addr()),
		Destination:       cometv1alpha1.IPPrefix(dest.String()),
		Preference:        between(im.t.number(at(p, "config", "preference")), 1, 255),
	}
	name := "route-" + dest.String()
	hop := im.t.raw(at(p, "config", "next-hop"))
	if addr, err := netip.ParseAddr(hop); err == nil {
		s.Action, s.NextHop = cometv1alpha1.StaticRouteNextHop, &hop
		name += "-via-" + addr.String()
		if i := im.t.raw(at(p, "interface-ref", "config", "interface")); i != "" {
			if sub := im.t.number(at(p, "interface-ref", "config", "subinterface")); sub != nil && *sub != 0 {
				i = subinterfaceName(i, *sub)
			}
			iface := cometv1alpha1.InterfaceName(i)
			s.Interface = &iface
			name += "-" + i
		} else if addr.IsLinkLocalUnicast() {
			return
		}
	} else if localName(hop) == "DROP" {
		s.Action = cometv1alpha1.StaticRouteDiscard
	} else {
		return
	}
	if p.GetElem()[nextHopDepth-1].GetKey()["index"] != nextHopOf(s).index() {
		return // A repeat of a next hop that is already read.
	}
	im.add("StaticRoute", name, s)
}

func nextHopOf(s *cometv1alpha1.StaticRouteSpec) nextHop {
	if s.NextHop == nil {
		return nextHop{drop: true}
	}
	h := nextHop{address: *s.NextHop}
	if s.Interface != nil {
		h.iface = string(*s.Interface)
	}
	return h
}
