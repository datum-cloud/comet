// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"cmp"
	"context"
	"encoding/json"
	"net/netip"
	"slices"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
)

// InterfaceAddress is one IP address an interface of the element holds. The
// names are the element's own text, as it sent them.
type InterfaceAddress struct {
	Interface string
	// Subinterface is the index of the subinterface that holds the address,
	// or empty when the interface does so itself, as a routed VLAN's does.
	Subinterface string
	Address      netip.Addr
}

// InterfaceAddresses reads the IPv4 and IPv6 addresses of every interface.
func (s *Session) InterfaceAddresses(ctx context.Context) ([]InterfaceAddress, error) {
	updates, err := s.get(ctx, gpb.GetRequest_STATE, listPath("interfaces"))
	if err != nil {
		return nil, err
	}

	var out []InterfaceAddress
	for _, u := range updates {
		doc, err := nest(u)
		if err != nil {
			return nil, err
		}
		for _, iface := range entries(child(doc, "interfaces"), "interface") {
			name := leaf(iface, "name")
			out = appendAddresses(out, name, "", child(iface, "routed-vlan"))
			for _, sub := range entries(child(iface, "subinterfaces"), "subinterface") {
				out = appendAddresses(out, name, leaf(sub, "index"), sub)
			}
		}
	}

	return out, nil
}

func appendAddresses(out []InterfaceAddress, iface, subinterface string, holder any) []InterfaceAddress {
	for _, family := range []string{"ipv4", "ipv6"} {
		for _, entry := range entries(child(child(holder, family), "addresses"), "address") {
			if addr, err := netip.ParseAddr(leaf(entry, "ip")); err == nil {
				out = append(out, InterfaceAddress{Interface: iface, Subinterface: subinterface, Address: plainAddr(addr)})
			}
		}
	}

	return out
}

// plainAddr drops what can differ between two spellings of one address: an
// IPv4 address mapped to IPv6, and a zone, which only has a meaning on the
// host that names it.
func plainAddr(addr netip.Addr) netip.Addr { return addr.Unmap().WithZone("") }

// NetworkInstance is a network instance of the element.
type NetworkInstance struct {
	Name string
	// Default is whether it is the default instance, by its name or by its
	// OpenConfig type.
	Default bool

	// members are the instance's interfaces, by their id.
	members map[string]member
}

// member is the interface and subinterface that an entry of a network
// instance's interface list names. Either is empty when the entry does not.
type member struct{ iface, subinterface string }

// NetworkInstances reads the element's network instances and the interfaces
// in each, and returns them sorted by name. An element can put interfaces in
// an instance without config for it, so for the default instance and the ones
// in named it also reads the interfaces' state. It reads no instance's state
// in full, because that holds its routing tables.
func (s *Session) NetworkInstances(ctx context.Context, named []string) ([]NetworkInstance, error) {
	instances := map[string]*NetworkInstance{}
	add := func(updates []*gpb.Update) error {
		for _, u := range updates {
			doc, err := nest(u)
			if err != nil {
				return err
			}
			for _, entry := range entries(child(doc, "network-instances"), "network-instance") {
				name := leaf(entry, "name")
				instance := instances[name]
				if instance == nil {
					instance = &NetworkInstance{Name: name, Default: name == defaultInstance, members: map[string]member{}}
					instances[name] = instance
				}
				if localName(leaf(entry, "type")) == "DEFAULT_INSTANCE" {
					instance.Default = true
				}
				for _, v := range entries(child(entry, "interfaces"), "interface") {
					// An element that answers per leaf gives an entry in parts.
					id := leaf(v, "id")
					m := instance.members[id]
					m.iface = cmp.Or(leaf(v, "interface"), m.iface)
					m.subinterface = cmp.Or(leaf(v, "subinterface"), m.subinterface)
					instance.members[id] = m
				}
			}
		}

		return nil
	}

	updates, err := s.get(ctx, gpb.GetRequest_CONFIG, listPath("network-instances"))
	if err != nil {
		return nil, err
	}
	if err := add(updates); err != nil {
		return nil, err
	}

	names := map[string]bool{defaultInstance: true}
	for _, name := range named {
		names[name] = true
	}
	for name, instance := range instances {
		if instance.Default {
			names[name] = true
		}
	}
	for name := range names {
		updates, err := s.get(ctx, gpb.GetRequest_STATE, &gpb.Path{Elem: []*gpb.PathElem{
			{Name: "network-instances"},
			{Name: "network-instance", Key: map[string]string{"name": name}},
			{Name: "interfaces"},
		}})
		if err != nil {
			return nil, err
		}
		if err := add(updates); err != nil {
			return nil, err
		}
	}

	out := make([]NetworkInstance, 0, len(instances))
	for _, instance := range instances {
		out = append(out, *instance)
	}
	slices.SortFunc(out, func(a, b NetworkInstance) int { return cmp.Compare(a.Name, b.Name) })

	return out, nil
}

const defaultInstance = "default"

// Holds reports whether the interface or subinterface that holds a is in the
// network instance.
func (n *NetworkInstance) Holds(a InterfaceAddress) bool {
	for id, m := range n.members {
		if m.iface == "" {
			// The id is any text, and by custom one of these.
			if id == a.Interface || id == a.Interface+"."+a.Subinterface {
				return true
			}
		} else if m.iface == a.Interface && (m.subinterface == "" || a.Subinterface == "" || m.subinterface == a.Subinterface) {
			return true
		}
	}

	return false
}

func listPath(name string) *gpb.Path { return &gpb.Path{Elem: []*gpb.PathElem{{Name: name}}} }

// leaf returns the text of a leaf of a list entry: the key itself, or the
// copy in the entry's state or config container.
func leaf(entry any, name string) string {
	for _, holder := range []any{entry, child(entry, "state"), child(entry, "config")} {
		switch v := child(holder, name).(type) {
		case string:
			return v
		case json.Number:
			return v.String()
		}
	}

	return ""
}
