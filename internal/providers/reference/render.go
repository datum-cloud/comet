// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package reference

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/openconfig/gnmi/proto/gnmi"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// object is one decoded resource.
type object struct {
	kind, name string
	spec       any
}

func (o object) id() string { return o.kind + "/" + o.name }

// ref names a field of the object, as a refusal does.
func (o object) ref(field string) string { return o.id() + "." + field }

// renderer turns typed config into element leaves. It refuses what the
// schema cannot catch: names used twice, combinations OpenConfig has no form
// for, and never-owned interfaces.
type renderer struct {
	params   parameters
	refusals []*providerv1alpha1.Refusal
	leaves   *leafSet
	// interfaces holds the Interface object that configures each element
	// interface, by the element's name for it.
	interfaces map[string]object
	// taken holds the field that first claimed each path.
	taken map[string]string
	// localInterfaces holds the interface a neighbor's session starts from,
	// by the path of the leaf that names it.
	localInterfaces map[*gnmi.Path]string
	// failed holds the objects with something refused, by kind and name.
	failed map[string]bool
}

func render(params parameters, objects []object) *renderer {
	r := &renderer{
		params:          params,
		leaves:          newLeafSet(),
		interfaces:      map[string]object{},
		taken:           map[string]string{},
		localInterfaces: map[*gnmi.Path]string{},
		failed:          map[string]bool{},
	}
	for _, o := range objects {
		if s, ok := o.spec.(*cometv1alpha1.InterfaceSpec); ok {
			name := string(s.Name)
			if first, dup := r.interfaces[name]; dup {
				r.refuseField(o, "spec.name", fmt.Sprintf("%s already configures interface %s", first.id(), name))
				continue
			}
			r.interfaces[name] = o
		}
	}
	for _, o := range objects {
		switch s := o.spec.(type) {
		case *cometv1alpha1.InterfaceSpec:
			if r.interfaces[string(s.Name)].name == o.name {
				r.renderInterface(o, s)
			}
		case *cometv1alpha1.VLANSpec:
			r.renderVLAN(o, s)
		case *cometv1alpha1.BGPInstanceSpec:
			r.renderBGPInstance(o, s)
		case *cometv1alpha1.BGPNeighborSpec:
			r.renderBGPNeighbor(o, s)
		case *cometv1alpha1.PrefixSetSpec:
			r.renderPrefixSet(o, s)
		case *cometv1alpha1.PolicyDefinitionSpec:
			r.renderPolicy(o, s)
		case *cometv1alpha1.StaticRouteSpec:
			r.renderStaticRoute(o, s)
		}
	}
	return r
}

func (r *renderer) refuseField(o object, field, reason string) {
	r.failed[o.id()] = true
	r.refusals = append(r.refusals, fieldRefusal(o.ref(field), reason))
}

func (r *renderer) refusePath(o object, p *gnmi.Path, reason string) {
	r.failed[o.id()] = true
	r.refusals = append(r.refusals, pathRefusal(p, reason))
}

// claim refuses the object's field if another one already configures p.
func (r *renderer) claim(o object, field string, p *gnmi.Path) bool {
	id := pathString(p)
	if first, dup := r.taken[id]; dup {
		r.refuseField(o, field, fmt.Sprintf("%s already configures %s", first, id))
		return false
	}
	r.taken[id] = o.ref(field)
	return true
}

// set sets the leaf at p to v, which is a string, an integer, a bool or a
// slice of them.
func (r *renderer) set(p *gnmi.Path, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("%s: %v", pathString(p), err)) // v is always a JSON scalar or a slice of them.
	}
	value, err := decodeJSON(raw)
	if err != nil {
		panic(fmt.Sprintf("%s: %v", pathString(p), err))
	}
	e, canon, problem := resolve(p)
	if problem != "" || (!e.IsLeaf() && !e.IsLeafList()) {
		panic(fmt.Sprintf("%s: rendered, but %s", pathString(p), notModeled))
	}
	r.leaves.set(leaf{path: canon, value: canonicalValue(e, value), schema: e, orig: canon, raw: value})
}

// The subtrees the provider renders under.
var (
	interfacesPath     = root("interfaces")
	lacpPath           = root("lacp", "interfaces")
	instancePath       = entry(root("network-instances"), "network-instance", "name", "default")
	vlansPath          = at(instancePath, "vlans")
	bgpProtocolPath    = protocolPath("BGP")
	staticProtocolPath = protocolPath("STATIC")
	bgpPath            = at(bgpProtocolPath, "bgp")
	staticRoutesPath   = at(staticProtocolPath, "static-routes")
	prefixSetsPath     = root("routing-policy", "defined-sets", "prefix-sets")
	policiesPath       = root("routing-policy", "policy-definitions")
)

func protocolPath(protocol string) *gnmi.Path {
	return listEntry(at(instancePath, "protocols"), "protocol", map[string]string{"identifier": protocol, "name": protocol})
}

func interfacePath(name string) *gnmi.Path {
	return entry(interfacesPath, "interface", "name", name)
}

func subinterfacePath(name string, index int64) *gnmi.Path {
	return entry(at(interfacePath(name), "subinterfaces"), "subinterface", "index", strconv.FormatInt(index, 10))
}

// interfaceTypes maps each interface type to its IANA identity. A
// Subinterface is part of its parent, so it has none.
var interfaceTypes = map[cometv1alpha1.InterfaceType]string{
	cometv1alpha1.InterfaceTypeEthernet:  "iana-if-type:ethernetCsmacd",
	cometv1alpha1.InterfaceTypeAggregate: "iana-if-type:ieee8023adLag",
	cometv1alpha1.InterfaceTypeLoopback:  "iana-if-type:softwareLoopback",
}

func (r *renderer) neverOwned(o object, name string) bool {
	if name != r.params.ManagementInterface {
		return false
	}
	r.refusePath(o, interfacePath(name), "the management interface is never owned")
	return true
}

func (r *renderer) renderInterface(o object, s *cometv1alpha1.InterfaceSpec) {
	name := string(s.Name)
	if name == "" {
		r.refuseField(o, "spec.name", "is required")
		return
	}
	if r.neverOwned(o, name) {
		return
	}
	for _, f := range []struct {
		field string
		set   bool
		types []cometv1alpha1.InterfaceType
	}{
		{"spec.aggregate", s.Aggregate != nil, []cometv1alpha1.InterfaceType{cometv1alpha1.InterfaceTypeAggregate}},
		{"spec.subinterface", s.Subinterface != nil, []cometv1alpha1.InterfaceType{cometv1alpha1.InterfaceTypeSubinterface}},
		{"spec.switchport", s.Switchport != nil, []cometv1alpha1.InterfaceType{cometv1alpha1.InterfaceTypeEthernet, cometv1alpha1.InterfaceTypeAggregate}},
		{"spec.mtu", s.MTU != nil, []cometv1alpha1.InterfaceType{cometv1alpha1.InterfaceTypeEthernet, cometv1alpha1.InterfaceTypeAggregate, cometv1alpha1.InterfaceTypeLoopback}},
	} {
		if f.set && !slices.Contains(f.types, s.Type) {
			r.refuseField(o, f.field, fmt.Sprintf("has no form in OpenConfig on an interface of type %s", s.Type))
			return
		}
	}

	if s.Type == cometv1alpha1.InterfaceTypeSubinterface {
		r.renderSubinterface(o, s)
		return
	}
	ianaType, ok := interfaceTypes[s.Type]
	if !ok {
		r.refuseField(o, "spec.type", fmt.Sprintf("%q is not an interface type", s.Type))
		return
	}
	p := interfacePath(name)
	r.set(at(p, "config", "name"), name)
	r.set(at(p, "config", "type"), ianaType)
	r.renderAdminState(o, s, p)
	if s.Description != "" {
		r.set(at(p, "config", "description"), s.Description)
	}
	if s.MTU != nil {
		r.set(at(p, "config", "mtu"), *s.MTU)
	}
	if len(s.Addresses) > 0 || isTrue(s.IPv6LinkLocalOnly) {
		sub := subinterfacePath(name, 0)
		r.set(at(sub, "config", "index"), 0)
		r.renderAddresses(o, s, sub)
	}
	container := "ethernet"
	if s.Type == cometv1alpha1.InterfaceTypeAggregate {
		container = "aggregation"
		r.renderAggregate(o, s.Aggregate, name)
	}
	if s.Switchport != nil {
		r.renderSwitchport(o, s.Switchport, at(p, container, "switched-vlan", "config"))
	}
}

func isTrue(b *bool) bool { return b != nil && *b }

func (r *renderer) renderAdminState(o object, s *cometv1alpha1.InterfaceSpec, p *gnmi.Path) {
	switch s.AdminState {
	case "", cometv1alpha1.AdminStateUp:
		r.set(at(p, "config", "enabled"), true)
	case cometv1alpha1.AdminStateDown:
		r.set(at(p, "config", "enabled"), false)
	default:
		r.refuseField(o, "spec.adminState", fmt.Sprintf("%q is not an administrative state", s.AdminState))
	}
}

// subinterfaceName is the name of a subinterface. OpenConfig identifies one
// by its parent and index only, so its name follows from them.
func subinterfaceName(parent string, index int64) string {
	return parent + "." + strconv.FormatInt(index, 10)
}

func (r *renderer) renderSubinterface(o object, s *cometv1alpha1.InterfaceSpec) {
	if s.Subinterface == nil {
		r.refuseField(o, "spec.subinterface", "is required with type Subinterface")
		return
	}
	parentName, index := string(s.Subinterface.Parent), s.Subinterface.Index
	if index == 0 {
		r.refuseField(o, "spec.subinterface.index", "0 holds the parent interface's own addresses")
		return
	}
	if want := subinterfaceName(parentName, index); string(s.Name) != want {
		r.refuseField(o, "spec.name", "OpenConfig names a subinterface by its parent and index, so the name must be "+want)
		return
	}
	if r.neverOwned(o, parentName) {
		return
	}
	above, ok := r.interfaces[parentName]
	if !ok || above.spec.(*cometv1alpha1.InterfaceSpec).Type == cometv1alpha1.InterfaceTypeSubinterface {
		r.refusePath(o, interfacePath(parentName), fmt.Sprintf("%s is on interface %s, which no Interface configures", o.ref("spec.subinterface.parent"), parentName))
		return
	}
	p := subinterfacePath(parentName, index)
	r.set(at(p, "config", "index"), index)
	r.renderAdminState(o, s, p)
	if s.Description != "" {
		r.set(at(p, "config", "description"), s.Description)
	}
	if id := s.Subinterface.VLANID; id != nil {
		r.set(at(p, "vlan", "match", "single-tagged", "config", "vlan-id"), *id)
	}
	r.renderAddresses(o, s, p)
}

func (r *renderer) renderAddresses(o object, s *cometv1alpha1.InterfaceSpec, sub *gnmi.Path) {
	ipv6 := isTrue(s.IPv6LinkLocalOnly)
	for _, a := range s.Addresses {
		prefix, err := netip.ParsePrefix(string(a))
		if err != nil {
			r.refuseField(o, "spec.addresses", fmt.Sprintf("%q is not an address with a prefix length", a))
			continue
		}
		family := "ipv4"
		if prefix.Addr().Is6() {
			if isTrue(s.IPv6LinkLocalOnly) {
				r.refuseField(o, "spec.ipv6LinkLocalOnly", "excludes IPv6 addresses")
				continue
			}
			family, ipv6 = "ipv6", true
		}
		ip := prefix.Addr().String()
		p := entry(at(sub, family, "addresses"), "address", "ip", ip)
		if !r.claim(o, "spec.addresses", p) {
			continue
		}
		r.set(at(p, "config", "ip"), ip)
		r.set(at(p, "config", "prefix-length"), prefix.Bits())
	}
	if ipv6 {
		r.set(at(sub, "ipv6", "config", "enabled"), true)
	}
}

func (r *renderer) renderAggregate(o object, s *cometv1alpha1.InterfaceAggregate, name string) {
	if s == nil {
		r.refuseField(o, "spec.aggregate", "is required with type Aggregate")
		return
	}
	p := at(interfacePath(name), "aggregation", "config")
	lacp := entry(lacpPath, "interface", "name", name)
	mode := s.LACPMode
	if mode == "" {
		mode = cometv1alpha1.LACPModeActive
	}
	switch mode {
	case cometv1alpha1.LACPModeStatic:
		r.set(at(p, "lag-type"), "STATIC")
		if s.LACPRate != nil {
			r.refuseField(o, "spec.aggregate.lacpRate", "has no meaning with lacpMode Static")
		}
	case cometv1alpha1.LACPModeActive, cometv1alpha1.LACPModePassive:
		r.set(at(p, "lag-type"), "LACP")
		r.set(at(lacp, "config", "name"), name)
		r.set(at(lacp, "config", "lacp-mode"), map[cometv1alpha1.LACPMode]string{
			cometv1alpha1.LACPModeActive: "ACTIVE", cometv1alpha1.LACPModePassive: "PASSIVE",
		}[mode])
		if s.LACPRate != nil {
			interval, ok := map[cometv1alpha1.LACPRate]string{cometv1alpha1.LACPRateFast: "FAST", cometv1alpha1.LACPRateSlow: "SLOW"}[*s.LACPRate]
			if !ok {
				r.refuseField(o, "spec.aggregate.lacpRate", fmt.Sprintf("%q is not a LACP rate", *s.LACPRate))
				break
			}
			r.set(at(lacp, "config", "interval"), interval)
		}
	default:
		r.refuseField(o, "spec.aggregate.lacpMode", fmt.Sprintf("%q is not a LACP mode", mode))
	}
	if s.MinLinks != nil {
		r.set(at(p, "min-links"), *s.MinLinks)
	}
	if len(s.Members) == 0 {
		r.refuseField(o, "spec.aggregate.members", "is required")
	}
	for _, m := range s.Members {
		r.renderMember(o, string(m), name)
	}
}

// renderMember puts a port in an aggregate. The aggregate names the port, so
// the port is in use even where no Interface of its own configures it.
func (r *renderer) renderMember(o object, port, aggregate string) {
	if r.neverOwned(o, port) {
		return
	}
	member, ok := r.interfaces[port]
	if ok && member.spec.(*cometv1alpha1.InterfaceSpec).Type != cometv1alpha1.InterfaceTypeEthernet {
		r.refuseField(o, "spec.aggregate.members", fmt.Sprintf("%s is not an Ethernet interface", port))
		return
	}
	p := interfacePath(port)
	id := at(p, "ethernet", "config", "aggregate-id")
	if !r.claim(o, "spec.aggregate.members", id) {
		return
	}
	r.set(at(p, "config", "name"), port)
	r.set(at(p, "config", "type"), interfaceTypes[cometv1alpha1.InterfaceTypeEthernet])
	r.set(id, aggregate)
}

func (r *renderer) renderSwitchport(o object, s *cometv1alpha1.InterfaceSwitchport, p *gnmi.Path) {
	switch s.Mode {
	case cometv1alpha1.SwitchportModeAccess:
		if s.AccessVLAN == nil || s.NativeVLAN != nil || len(s.TrunkVLANs) > 0 {
			r.refuseField(o, "spec.switchport", "an Access port sets accessVLAN only")
			return
		}
		r.set(at(p, "interface-mode"), "ACCESS")
		r.set(at(p, "access-vlan"), *s.AccessVLAN)
	case cometv1alpha1.SwitchportModeTrunk:
		if s.AccessVLAN != nil {
			r.refuseField(o, "spec.switchport", "a Trunk port sets no accessVLAN")
			return
		}
		if len(s.TrunkVLANs) == 0 {
			r.refuseField(o, "spec.switchport.trunkVLANs", "is required, since a trunk with no list carries every VLAN in OpenConfig")
			return
		}
		r.set(at(p, "interface-mode"), "TRUNK")
		r.set(at(p, "trunk-vlans"), s.TrunkVLANs)
		if s.NativeVLAN != nil {
			r.set(at(p, "native-vlan"), *s.NativeVLAN)
		}
	default:
		r.refuseField(o, "spec.switchport.mode", fmt.Sprintf("%q is not a switchport mode", s.Mode))
	}
}

func (r *renderer) renderVLAN(o object, s *cometv1alpha1.VLANSpec) {
	p := entry(vlansPath, "vlan", "vlan-id", strconv.Itoa(int(s.VLANID)))
	if !r.claim(o, "spec.vlanID", p) {
		return
	}
	r.set(at(p, "config", "vlan-id"), s.VLANID)
	if s.Name != "" {
		r.set(at(p, "config", "name"), s.Name)
	}
}

// familyMapping is an address family's OpenConfig identity, and the container
// that holds its own settings.
type familyMapping struct {
	family              cometv1alpha1.AddressFamily
	identity, container string
}

var families = []familyMapping{
	{cometv1alpha1.AddressFamily{AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIUnicast}, "IPV4_UNICAST", "ipv4-unicast"},
	{cometv1alpha1.AddressFamily{AFI: cometv1alpha1.AFIIPv6, SAFI: cometv1alpha1.SAFIUnicast}, "IPV6_UNICAST", "ipv6-unicast"},
	{cometv1alpha1.AddressFamily{AFI: cometv1alpha1.AFIL2VPN, SAFI: cometv1alpha1.SAFIEVPN}, "L2VPN_EVPN", "l2vpn-evpn"},
}

func familyPath(above *gnmi.Path, identity string) *gnmi.Path {
	return entry(at(above, "afi-safis"), "afi-safi", "afi-safi-name", identity)
}

// familyPaths are the paths of an active family's list entry and of the
// container that holds its own settings.
type familyPaths struct {
	entry, settings *gnmi.Path
}

type activeFamilies map[cometv1alpha1.AddressFamily]familyPaths

// renderFamilies activates the families under p.
func (r *renderer) renderFamilies(o object, list []cometv1alpha1.AddressFamily, p *gnmi.Path) activeFamilies {
	active := activeFamilies{}
	for _, f := range list {
		i := slices.IndexFunc(families, func(m familyMapping) bool { return m.family == f })
		if i < 0 {
			r.refuseField(o, "spec.addressFamilies", fmt.Sprintf("%s/%s is not an address family", f.AFI, f.SAFI))
			continue
		}
		fp := familyPath(p, families[i].identity)
		r.set(at(fp, "config", "afi-safi-name"), "openconfig-bgp-types:"+families[i].identity)
		r.set(at(fp, "config", "enabled"), true)
		active[f] = familyPaths{entry: fp, settings: at(fp, families[i].container)}
	}
	return active
}

func (r *renderer) renderProtocol(p *gnmi.Path, name string) {
	r.set(at(p, "config", "identifier"), "openconfig-policy-types:"+name)
	r.set(at(p, "config", "name"), name)
}

func (r *renderer) renderBGPInstance(o object, s *cometv1alpha1.BGPInstanceSpec) {
	if s.NetworkInstance != "" && s.NetworkInstance != cometv1alpha1.NetworkInstanceDefault {
		r.refuseField(o, "spec.networkInstance", "only the default network instance is modeled")
		return
	}
	p := at(bgpPath, "global")
	if !r.claim(o, "spec", p) {
		return
	}
	r.renderProtocol(bgpProtocolPath, "BGP")
	if s.LocalASN != 0 {
		r.set(at(p, "config", "as"), s.LocalASN)
	}
	if s.RouterID != "" {
		r.set(at(p, "config", "router-id"), s.RouterID)
	}
	active := r.renderFamilies(o, s.AddressFamilies, p)
	for _, f := range s.FamilySettings {
		fp, ok := active[cometv1alpha1.AddressFamily{AFI: f.AFI, SAFI: f.SAFI}]
		if !ok {
			r.refuseField(o, "spec.familySettings.afi", fmt.Sprintf("%s/%s is not one of addressFamilies", f.AFI, f.SAFI))
			continue
		}
		if f.MaximumPaths != nil {
			mp := at(fp.entry, "use-multiple-paths")
			r.set(at(mp, "config", "enabled"), true)
			r.set(at(mp, "ebgp", "config", "maximum-paths"), *f.MaximumPaths)
			r.set(at(mp, "ibgp", "config", "maximum-paths"), *f.MaximumPaths)
		}
	}
}

func (r *renderer) renderBGPNeighbor(o object, s *cometv1alpha1.BGPNeighborSpec) {
	addr, err := netip.ParseAddr(s.Address)
	if err != nil || addr.Zone() != "" {
		r.refuseField(o, "spec.address", fmt.Sprintf("%q is not an IP address", s.Address))
		return
	}
	if addr.IsLinkLocalUnicast() && addr.Is6() {
		r.refuseField(o, "spec.address", "a link-local address needs an interface, which "+Platform+" does not cover")
		return
	}
	p := entry(at(bgpPath, "neighbors"), "neighbor", "neighbor-address", addr.String())
	if !r.claim(o, "spec.address", p) {
		return
	}
	r.renderProtocol(bgpProtocolPath, "BGP")
	r.set(at(p, "config", "neighbor-address"), addr.String())
	if s.PeerASN != 0 {
		r.set(at(p, "config", "peer-as"), s.PeerASN)
	}
	if s.Description != "" {
		r.set(at(p, "config", "description"), s.Description)
	}
	r.renderSeconds(o, "spec.holdTime", s.HoldTime, at(p, "timers", "config", "hold-time"))
	r.renderSeconds(o, "spec.keepaliveTime", s.KeepaliveTime, at(p, "timers", "config", "keepalive-interval"))
	if b := s.BFD; b != nil {
		bfd := at(p, "enable-bfd", "config")
		r.set(at(bfd, "enabled"), b.Enabled)
		if b.DetectMultiplier != nil {
			r.set(at(bfd, "detection-multiplier"), *b.DetectMultiplier)
		}
		// OpenConfig counts these in microseconds.
		if b.ReceiveIntervalMilliseconds != nil {
			r.set(at(bfd, "required-minimum-receive"), int64(*b.ReceiveIntervalMilliseconds)*1000)
		}
		if b.TransmitIntervalMilliseconds != nil {
			r.set(at(bfd, "desired-minimum-tx-interval"), int64(*b.TransmitIntervalMilliseconds)*1000)
		}
	}
	active := r.renderFamilies(o, s.AddressFamilies, p)
	if s.Transport != nil {
		r.renderTransport(o, s.Transport, p, active)
	}
	for _, f := range s.FamilySettings {
		fp, ok := active[cometv1alpha1.AddressFamily{AFI: f.AFI, SAFI: f.SAFI}]
		if !ok {
			r.refuseField(o, "spec.familySettings.afi", fmt.Sprintf("%s/%s is not one of addressFamilies", f.AFI, f.SAFI))
			continue
		}
		if f.SendCommunity != nil {
			types, ok := sendCommunity[*f.SendCommunity]
			if !ok {
				r.refuseField(o, "spec.familySettings.sendCommunity", fmt.Sprintf("%q is not a community type", *f.SendCommunity))
				continue
			}
			r.set(at(fp.entry, "config", "send-community-type"), types)
		}
		if l := f.PrefixLimit; l != nil {
			limit := at(fp.settings, "prefix-limit", "config")
			switch l.Action {
			case cometv1alpha1.BGPPrefixLimitWarnOnly:
				r.set(at(limit, "prevent-teardown"), true)
			case cometv1alpha1.BGPPrefixLimitShutdown:
				r.set(at(limit, "prevent-teardown"), false)
			default:
				r.refuseField(o, "spec.familySettings.prefixLimit.action", fmt.Sprintf("%q has no form in OpenConfig", l.Action))
				continue
			}
			r.set(at(limit, "max-prefixes"), l.Maximum)
			if l.WarningThresholdPercent != nil {
				r.set(at(limit, "warning-threshold-pct"), *l.WarningThresholdPercent)
			}
		}
	}
}

// sendCommunity maps each send-community type to OpenConfig's list. BOTH is
// deprecated there in favor of listing the two.
var sendCommunity = map[cometv1alpha1.SendCommunityType][]string{
	cometv1alpha1.SendCommunityStandard: {"STANDARD"},
	cometv1alpha1.SendCommunityExtended: {"EXTENDED"},
	cometv1alpha1.SendCommunityLarge:    {"LARGE"},
	cometv1alpha1.SendCommunityBoth:     {"EXTENDED", "STANDARD"},
}

func (r *renderer) renderTransport(o object, s *cometv1alpha1.BGPTransport, p *gnmi.Path, active activeFamilies) {
	if s.EBGPMultihopTTL != nil {
		r.set(at(p, "ebgp-multihop", "config", "enabled"), true)
		r.set(at(p, "ebgp-multihop", "config", "multihop-ttl"), *s.EBGPMultihopTTL)
	}
	if s.AdvertisementIntervalSeconds != nil {
		r.set(at(p, "timers", "config", "minimum-advertisement-interval"), *s.AdvertisementIntervalSeconds)
	}
	if s.ConnectRetrySeconds != nil {
		r.set(at(p, "timers", "config", "connect-retry"), *s.ConnectRetrySeconds)
	}
	if isTrue(s.ExtendedNextHop) {
		if fp, ok := active[families[0].family]; ok {
			r.set(at(fp.settings, "config", "extended-next-hop-encoding"), true)
		} else {
			r.refuseField(o, "spec.transport.extendedNextHop", "OpenConfig sets it on the ipv4/unicast family, which is not one of addressFamilies")
		}
	}
	if s.LocalAddress != nil {
		local := at(p, "transport", "config", "local-address")
		if _, err := netip.ParseAddr(*s.LocalAddress); err != nil {
			r.localInterfaces[local] = *s.LocalAddress
		}
		r.set(local, *s.LocalAddress)
	}
}

// danglingLocalInterfaces refuses each session source that names an interface
// nothing configures. The schema types that leaf as a string, so danglingRefs
// does not see it as a reference.
func (r *renderer) danglingLocalInterfaces() []*providerv1alpha1.Refusal {
	var refusals []*providerv1alpha1.Refusal
	for p, name := range r.localInterfaces {
		if _, ok := r.interfaces[name]; !ok {
			refusals = append(refusals, pathRefusal(p, fmt.Sprintf("names interface %s, which no Interface configures", name)))
		}
	}
	return refusals
}

func (r *renderer) renderSeconds(o object, field string, d *metav1.Duration, p *gnmi.Path) {
	if d == nil {
		return
	}
	if d.Duration%time.Second != 0 {
		r.refuseField(o, field, "OpenConfig counts it in whole seconds")
		return
	}
	r.set(p, int64(d.Duration/time.Second))
}

func (r *renderer) renderPrefixSet(o object, s *cometv1alpha1.PrefixSetSpec) {
	p := entry(prefixSetsPath, "prefix-set", "name", o.name)
	if !r.claim(o, "spec", p) {
		return
	}
	r.set(at(p, "config", "name"), o.name)
	mode, ok := prefixSetModes[s.Mode]
	if !ok {
		r.refuseField(o, "spec.mode", fmt.Sprintf("%q is not a prefix set mode", s.Mode))
		return
	}
	r.set(at(p, "config", "mode"), mode)
	for _, e := range s.Prefixes {
		prefix, err := netip.ParsePrefix(string(e.Prefix))
		if err != nil {
			r.refuseField(o, "spec.prefixes", fmt.Sprintf("%q is not a prefix", e.Prefix))
			continue
		}
		lengths := maskLengths(prefix, e.GE, e.LE)
		ep := listEntry(at(p, "prefixes"), "prefix", map[string]string{"ip-prefix": prefix.String(), "masklength-range": lengths})
		if !r.claim(o, "spec.prefixes", ep) {
			continue
		}
		r.set(at(ep, "config", "ip-prefix"), prefix.String())
		r.set(at(ep, "config", "masklength-range"), lengths)
	}
}

var prefixSetModes = map[cometv1alpha1.PrefixSetMode]string{
	cometv1alpha1.PrefixSetModeIPv4:  "IPV4",
	cometv1alpha1.PrefixSetModeIPv6:  "IPV6",
	cometv1alpha1.PrefixSetModeMixed: "MIXED",
}

// maskLengths writes the range of prefix lengths an entry matches. An unset
// ge is the prefix's own length, and an unset le the longest there is.
func maskLengths(p netip.Prefix, ge, le *int32) string {
	if ge == nil && le == nil {
		return "exact"
	}
	low, high := p.Bits(), p.Addr().BitLen()
	if ge != nil {
		low = int(*ge)
	}
	if le != nil {
		high = int(*le)
	}
	return fmt.Sprintf("%d..%d", low, high)
}

func (r *renderer) renderPolicy(o object, s *cometv1alpha1.PolicyDefinitionSpec) {
	p := entry(policiesPath, "policy-definition", "name", o.name)
	if !r.claim(o, "spec", p) {
		return
	}
	r.set(at(p, "config", "name"), o.name)
	terms := slices.Clone(s.Terms)
	slices.SortStableFunc(terms, func(a, b cometv1alpha1.PolicyTerm) int { return int(a.Sequence) - int(b.Sequence) })
	for _, t := range terms {
		name := strconv.Itoa(int(t.Sequence))
		sp := entry(at(p, "statements"), "statement", "name", name)
		if !r.claim(o, "spec.terms.sequence", sp) {
			continue
		}
		r.set(at(sp, "config", "name"), name)
		switch t.Action {
		case cometv1alpha1.PolicyActionPermit:
			r.set(at(sp, "actions", "config", "policy-result"), "ACCEPT_ROUTE")
		case cometv1alpha1.PolicyActionDeny:
			r.set(at(sp, "actions", "config", "policy-result"), "REJECT_ROUTE")
		default:
			r.refuseField(o, "spec.terms.action", fmt.Sprintf("%q is not a policy action", t.Action))
		}
		if ref := t.Match.PrefixSetRef; ref != nil {
			if isTrue(t.Match.Any) {
				r.refuseField(o, "spec.terms.match.any", "excludes every other match condition")
				continue
			}
			match := at(sp, "conditions", "match-prefix-set", "config")
			r.set(at(match, "prefix-set"), ref.Name)
			r.set(at(match, "match-set-options"), "ANY")
		} else if !isTrue(t.Match.Any) {
			r.refuseField(o, "spec.terms.match", "set any or prefixSetRef")
		}
	}
}

func (r *renderer) renderStaticRoute(o object, s *cometv1alpha1.StaticRouteSpec) {
	dest, err := netip.ParsePrefix(string(s.Destination))
	if err != nil {
		r.refuseField(o, "spec.destination", fmt.Sprintf("%q is not a prefix", s.Destination))
		return
	}
	if want := unicastFamily(dest.Addr()); s.AddressFamily != want {
		r.refuseField(o, "spec.addressFamily", fmt.Sprintf("%q is not the family of destination %s", s.AddressFamily, dest))
		return
	}
	hop := nextHop{drop: true}
	switch s.Action {
	case cometv1alpha1.StaticRouteDiscard:
		if s.NextHop != nil || s.Interface != nil {
			r.refuseField(o, "spec.action", "Discard has no nextHop and no interface")
			return
		}
	case cometv1alpha1.StaticRouteNextHop:
		if s.NextHop == nil {
			r.refuseField(o, "spec.nextHop", "is required with action NextHop")
			return
		}
		addr, err := netip.ParseAddr(*s.NextHop)
		if err != nil || addr.Zone() != "" || unicastFamily(addr) != s.AddressFamily {
			r.refuseField(o, "spec.nextHop", fmt.Sprintf("%q is not an %s address", *s.NextHop, s.AddressFamily))
			return
		}
		hop = nextHop{address: addr.String()}
		if s.Interface != nil {
			hop.iface = string(*s.Interface)
		}
	default:
		r.refuseField(o, "spec.action", fmt.Sprintf("%q is not a static route action", s.Action))
		return
	}

	p := entry(at(staticRoutesPath), "static", "prefix", dest.String())
	index := hop.index()
	np := entry(at(p, "next-hops"), "next-hop", "index", index)
	if !r.claim(o, "spec.destination", np) {
		return
	}
	r.renderProtocol(staticProtocolPath, "STATIC")
	r.set(at(p, "config", "prefix"), dest.String())
	r.set(at(np, "config", "index"), index)
	if hop.drop {
		r.set(at(np, "config", "next-hop"), "openconfig-local-routing:DROP")
	} else {
		r.set(at(np, "config", "next-hop"), hop.address)
	}
	if s.Preference != nil {
		r.set(at(np, "config", "preference"), *s.Preference)
	}
	if hop.iface == "" {
		return
	}
	ref := at(np, "interface-ref", "config")
	name := hop.iface
	if i, ok := r.interfaces[name]; ok {
		if sub := i.spec.(*cometv1alpha1.InterfaceSpec).Subinterface; sub != nil {
			name = string(sub.Parent)
			r.set(at(ref, "subinterface"), sub.Index)
		}
	}
	r.set(at(ref, "interface"), name)
}

func unicastFamily(a netip.Addr) cometv1alpha1.UnicastFamily {
	if a.Is4() {
		return cometv1alpha1.UnicastFamilyIPv4
	}
	return cometv1alpha1.UnicastFamilyIPv6
}

// nextHop is what a static route's next hop is.
type nextHop struct {
	drop           bool
	address, iface string
}

// index names a next hop. OpenConfig lets the writer pick any string, so it
// is made from the next hop itself: it does not depend on the route's other
// next hops, and Normalize can compute it for one an element named.
func (h nextHop) index() string {
	switch {
	case h.drop:
		return "drop"
	case h.iface != "":
		return h.address + "@" + h.iface
	default:
		return h.address
	}
}

// renderUnnamed adds what the caller says the element has and no
// Interface names: the unused-port config for a physical port. It returns
// the paths of the logical interfaces to delete.
func (r *renderer) renderUnnamed() []*gnmi.Path {
	var deletes []*gnmi.Path
	for _, i := range r.params.Interfaces {
		p := interfacePath(i.Name)
		if i.Name == r.params.ManagementInterface {
			continue
		}
		if _, named := r.leaves.get(pathString(at(p, "config", "name"))); named {
			continue
		}
		if i.Type != cometv1alpha1.InterfaceTypeEthernet {
			deletes = append(deletes, p)
			continue
		}
		for _, l := range unusedPortLeaves(i.Name) {
			r.set(l.path, l.raw)
		}
	}
	return deletes
}
