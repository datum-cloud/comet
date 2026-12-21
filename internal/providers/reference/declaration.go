// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package reference

import (
	"slices"

	"github.com/openconfig/gnmi/proto/gnmi"

	"go.datum.net/comet/internal/providers/reference/openconfig"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

const (
	// Platform is the platform the provider serves.
	Platform = "reference-os"

	// OSTrain is the platform's one OS train.
	OSTrain = "1.0"

	// SemanticsVersion changes whenever the provider's output changes for the
	// same input (docs/provider-contract.md). The declaration and conformance
	// fixtures show when it must.
	SemanticsVersion = "1.0.0"
)

// coverage lists every typed field the provider renders. A field that is not
// here is refused by name. The ones left out have no form in OpenConfig's
// models, or none that keeps their meaning:
//
//   - VLAN.spec.sviInterfaceRef: OpenConfig sets a VLAN's routed interface on
//     that interface, whose type (l3ipvlan) Interface.spec.type does not have.
//   - BGPNeighbor.spec.interface: a neighbor's key is an address with no zone.
//   - BGPNeighbor.spec.familySettings: softReconfigurationInbound, nextHopMode
//     and prefixLimit.restartMinutes have no leaf. allowASIn and
//     routeReflectorClient are set per neighbor, not per family.
//   - BGPNeighbor's peerGroupRef, importPolicyRef and exportPolicyRef name
//     kinds or fields the platform does not cover.
//   - PolicyDefinition: only the match on a prefix set is covered.
var coverage = []string{
	"BGPInstance.spec.addressFamilies",
	"BGPInstance.spec.familySettings.afi",
	"BGPInstance.spec.familySettings.maximumPaths",
	"BGPInstance.spec.familySettings.safi",
	"BGPInstance.spec.localASN",
	"BGPInstance.spec.networkElementRef",
	"BGPInstance.spec.networkInstance",
	"BGPInstance.spec.routerID",
	"BGPNeighbor.spec.address",
	"BGPNeighbor.spec.addressFamilies",
	"BGPNeighbor.spec.bfd.detectMultiplier",
	"BGPNeighbor.spec.bfd.enabled",
	"BGPNeighbor.spec.bfd.receiveIntervalMilliseconds",
	"BGPNeighbor.spec.bfd.transmitIntervalMilliseconds",
	"BGPNeighbor.spec.description",
	"BGPNeighbor.spec.familySettings.afi",
	"BGPNeighbor.spec.familySettings.prefixLimit.action",
	"BGPNeighbor.spec.familySettings.prefixLimit.maximum",
	"BGPNeighbor.spec.familySettings.prefixLimit.warningThresholdPercent",
	"BGPNeighbor.spec.familySettings.safi",
	"BGPNeighbor.spec.familySettings.sendCommunity",
	"BGPNeighbor.spec.holdTime",
	"BGPNeighbor.spec.keepaliveTime",
	"BGPNeighbor.spec.networkElementRef",
	"BGPNeighbor.spec.peerASN",
	"BGPNeighbor.spec.transport.advertisementIntervalSeconds",
	"BGPNeighbor.spec.transport.connectRetrySeconds",
	"BGPNeighbor.spec.transport.ebgpMultihopTTL",
	"BGPNeighbor.spec.transport.extendedNextHop",
	"BGPNeighbor.spec.transport.localAddress",
	"Interface.spec.addresses",
	"Interface.spec.adminState",
	"Interface.spec.aggregate.lacpMode",
	"Interface.spec.aggregate.lacpRate",
	"Interface.spec.aggregate.members",
	"Interface.spec.aggregate.minLinks",
	"Interface.spec.description",
	"Interface.spec.ipv6LinkLocalOnly",
	"Interface.spec.mtu",
	"Interface.spec.name",
	"Interface.spec.networkElementRef",
	"Interface.spec.subinterface.index",
	"Interface.spec.subinterface.parent",
	"Interface.spec.subinterface.vlanID",
	"Interface.spec.switchport.accessVLAN",
	"Interface.spec.switchport.mode",
	"Interface.spec.switchport.nativeVLAN",
	"Interface.spec.switchport.trunkVLANs",
	"Interface.spec.type",
	"PolicyDefinition.spec.networkElementRef",
	"PolicyDefinition.spec.terms.action",
	"PolicyDefinition.spec.terms.match.any",
	"PolicyDefinition.spec.terms.match.prefixSetRef",
	"PolicyDefinition.spec.terms.sequence",
	"PrefixSet.spec.mode",
	"PrefixSet.spec.networkElementRef",
	"PrefixSet.spec.prefixes",
	"StaticRoute.spec.action",
	"StaticRoute.spec.addressFamily",
	"StaticRoute.spec.destination",
	"StaticRoute.spec.interface",
	"StaticRoute.spec.networkElementRef",
	"StaticRoute.spec.nextHop",
	"StaticRoute.spec.preference",
	"VLAN.spec.name",
	"VLAN.spec.networkElementRef",
	"VLAN.spec.vlanID",
}

// models are the OpenConfig modules the provider renders. Their versions come
// from the generated bindings, so they follow the pinned revision.
var models = []string{
	"openconfig-if-aggregate",
	"openconfig-if-ethernet",
	"openconfig-if-ip",
	"openconfig-interfaces",
	"openconfig-lacp",
	"openconfig-network-instance",
	"openconfig-routing-policy",
	"openconfig-vlan",
}

// sharedSubtrees are the owned subtrees other than the interfaces, which are
// one subtree each. Each is a whole list or protocol, so replacing it removes
// an entry that left intent.
var sharedSubtrees = []*gnmi.Path{
	lacpPath,
	bgpProtocolPath,
	staticProtocolPath,
	vlansPath,
	prefixSetsPath,
	policiesPath,
}

// changeClasses is the change-class table. Where two patterns match a path,
// the longer one says more about it and applies. The short ones give every
// path a class, and class adding or removing a whole subtree.
func changeClasses() []*providerv1alpha1.ChangeClassRule {
	const (
		nonDisruptive = providerv1alpha1.ChangeClass_CHANGE_CLASS_NON_DISRUPTIVE
		sessionReset  = providerv1alpha1.ChangeClass_CHANGE_CLASS_SESSION_RESET
		interfaceFlap = providerv1alpha1.ChangeClass_CHANGE_CLASS_INTERFACE_FLAP
		disruptive    = providerv1alpha1.ChangeClass_CHANGE_CLASS_DISRUPTIVE
	)
	iface := interfacePath("*")
	sub := entry(at(iface, "subinterfaces"), "subinterface", "index", "*")
	neighbor := entry(at(bgpPath, "neighbors"), "neighbor", "neighbor-address", "*")
	return []*providerv1alpha1.ChangeClassRule{
		{Path: iface, Class: disruptive},
		{Path: at(iface, "config", "description"), Class: nonDisruptive},
		{Path: at(iface, "config", "enabled"), Class: interfaceFlap},
		{Path: at(iface, "config", "mtu"), Class: interfaceFlap},
		{Path: at(iface, "aggregation", "config"), Class: interfaceFlap},
		{Path: at(iface, "ethernet", "config", "aggregate-id"), Class: interfaceFlap},
		{Path: sub, Class: interfaceFlap},
		{Path: at(sub, "config", "description"), Class: nonDisruptive},
		{Path: lacpPath, Class: interfaceFlap},
		{Path: vlansPath, Class: disruptive},
		{Path: at(entry(vlansPath, "vlan", "vlan-id", "*"), "config", "name"), Class: nonDisruptive},
		{Path: bgpProtocolPath, Class: disruptive},
		{Path: neighbor, Class: sessionReset},
		{Path: at(neighbor, "config", "description"), Class: nonDisruptive},
		{Path: staticProtocolPath, Class: disruptive},
		{Path: prefixSetsPath, Class: nonDisruptive},
		{Path: policiesPath, Class: nonDisruptive},
	}
}

func declaration() *providerv1alpha1.Declaration {
	modelData := make([]*gnmi.ModelData, 0, len(models))
	for _, m := range openconfig.ΓModelData {
		if slices.Contains(models, m.GetName()) {
			modelData = append(modelData, m)
		}
	}
	return &providerv1alpha1.Declaration{
		Name:             Platform,
		SemanticsVersion: SemanticsVersion,
		ElementModels:    []string{"reference"},
		OsTrains:         []string{OSTrain},
		GnmiCapabilities: &providerv1alpha1.GNMICapabilities{
			Models:      modelData,
			Encodings:   []gnmi.Encoding{gnmi.Encoding_JSON_IETF},
			GnmiVersion: "0.10.0",
		},
		Coverage:      coverage,
		OwnablePaths:  slices.Concat([]*gnmi.Path{interfacePath("*")}, sharedSubtrees),
		ChangeClasses: changeClasses(),
		Health: []*providerv1alpha1.HealthRule{
			{
				Subject:  providerv1alpha1.HealthSubject_HEALTH_SUBJECT_PEER,
				Path:     at(entry(at(bgpPath, "neighbors"), "neighbor", "neighbor-address", "*"), "state", "session-state"),
				UpValues: []*gnmi.TypedValue{{Value: &gnmi.TypedValue_StringVal{StringVal: "ESTABLISHED"}}},
			},
			{
				Subject:  providerv1alpha1.HealthSubject_HEALTH_SUBJECT_INTERFACE,
				Path:     at(interfacePath("*"), "state", "oper-status"),
				UpValues: []*gnmi.TypedValue{{Value: &gnmi.TypedValue_StringVal{StringVal: "UP"}}},
			},
		},
		UnusedPort: &providerv1alpha1.UnusedPortConfig{
			PortPath: interfacePath("*"),
			Payload: gnmiPayload(&providerv1alpha1.GNMIPayload{SetRequest: &gnmi.SetRequest{Replace: []*gnmi.Update{{
				// An empty path is the whole port, so its addresses and
				// switchport go too.
				Path: root(),
				Val:  mustTypedValue(map[string]any{"config": unusedPort}),
			}}}}),
		},
		Transports: []string{providerv1alpha1.TransportGNMI},
	}
}

// unusedPort is the config container of a physical port no Interface names:
// admin down, with no addresses and no switchport. The port's name is not in
// it, since the name is the key of the port's path.
var unusedPort = map[string]any{
	"type":    "iana-if-type:ethernetCsmacd",
	"enabled": false,
}

// unusedPortLeaves is the declared unused-port config as the leaves of the
// named port, with its name.
func unusedPortLeaves(name string) []leaf {
	config := at(interfacePath(name), "config")
	return []leaf{
		{path: at(config, "name"), raw: name},
		{path: at(config, "type"), raw: unusedPort["type"]},
		{path: at(config, "enabled"), raw: unusedPort["enabled"]},
	}
}

func mustTypedValue(v any) *gnmi.TypedValue {
	val, err := typedValue(v)
	if err != nil {
		panic(err) // v is a constant.
	}
	return val
}

func gnmiPayload(body *providerv1alpha1.GNMIPayload) *providerv1alpha1.Payload {
	return &providerv1alpha1.Payload{
		Transport: providerv1alpha1.TransportGNMI,
		Body:      &providerv1alpha1.Payload_Gnmi{Gnmi: body},
	}
}
