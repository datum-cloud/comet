// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package testprovider is a minimal platform provider for platformtest's own
// tests. It serves one platform, router-os, with a toy schema: an Interface
// kind rendered under /interfaces/interface[name=...] with an MTU range, and
// a Route kind rendered under /routes/route[name=...] with a mandatory prefix
// and a reference to an Interface. It refuses the management interface its
// parameters name. Import refuses config it does not model, returning each
// refused leaf with its value.
//
// New(Conforming) passes every platformtest check. Each other [Break] value
// breaks exactly one check.
package testprovider

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// The platform the provider serves.
const (
	Platform   = "router-os"
	OSTrain    = "1.0"
	APIVersion = "comet.datumapis.com/v1alpha1"
)

// Break selects the one way a provider fails the conformance kit.
type Break int

const (
	// Conforming breaks nothing.
	Conforming Break = iota
	// BreakParity drops interface descriptions from Compile, so imported
	// config does not compile back to the same config.
	BreakParity
	// BreakUncovered ignores spec fields outside the coverage instead of
	// refusing them.
	BreakUncovered
	// BreakNeverOwned renders the management interface instead of refusing
	// it.
	BreakNeverOwned
	// BreakNormalize appends a character to each interface description on
	// every Normalize, so Normalize is not idempotent.
	BreakNormalize
	// BreakDeterminism emits Compile's replaces in Go map order.
	BreakDeterminism
	// BreakSchema accepts an MTU outside its range.
	BreakSchema
	// BreakChangeClass leaves the interface description out of the
	// change-class table, though Compile emits it.
	BreakChangeClass
	// BreakNeverOwnedFieldRefusal refuses the management interface by a
	// covered field of it, not by its path, so nothing guards the path.
	BreakNeverOwnedFieldRefusal
	// BreakNeverOwnedStrayRefusal refuses the management interface by a
	// field of a resource the request does not hold.
	BreakNeverOwnedStrayRefusal
	// BreakImportRefusal drops the config leaves Import does not model
	// instead of refusing them.
	BreakImportRefusal
	// BreakElementRef refuses an Interface's reference to its network
	// element, though Interface is covered.
	BreakElementRef
)

// Provider is the test provider.
type Provider struct {
	providerv1alpha1.UnimplementedProviderServer
	brk Break
	// coverage is what the declaration lists.
	coverage []string
}

// New returns a provider broken as b says.
func New(b Break) *Provider {
	return &Provider{brk: b, coverage: []string{"Interface.spec.description", "Interface.spec.mtu", "Route.spec.interface", "Route.spec.prefix"}}
}

// WithCoverage adds entries to the declared coverage and returns p.
func (p *Provider) WithCoverage(entries ...string) *Provider {
	p.coverage = append(p.coverage, entries...)
	return p
}

// The MTU range the toy schema allows.
const (
	minMTU = 68
	maxMTU = 9216
)

func elem(name string, key ...string) *gnmi.PathElem {
	e := &gnmi.PathElem{Name: name}
	if len(key) == 2 {
		e.Key = map[string]string{key[0]: key[1]}
	}
	return e
}

func path(elems ...*gnmi.PathElem) *gnmi.Path {
	return &gnmi.Path{Elem: elems}
}

func interfacePath(name string, leaf ...string) *gnmi.Path {
	p := path(elem("interfaces"), elem("interface", "name", name))
	for _, l := range leaf {
		p.Elem = append(p.Elem, elem(l))
	}
	return p
}

func routePath(name string, leaf ...string) *gnmi.Path {
	p := path(elem("routes"), elem("route", "name", name))
	for _, l := range leaf {
		p.Elem = append(p.Elem, elem(l))
	}
	return p
}

func payload(body *providerv1alpha1.GNMIPayload) *providerv1alpha1.Payload {
	return &providerv1alpha1.Payload{Transport: providerv1alpha1.TransportGNMI, Body: &providerv1alpha1.Payload_Gnmi{Gnmi: body}}
}

// Describe declares router-os.
func (p *Provider) Describe(context.Context, *providerv1alpha1.DescribeRequest) (*providerv1alpha1.DescribeResponse, error) {
	classes := []*providerv1alpha1.ChangeClassRule{
		{Path: interfacePath("*", "name"), Class: providerv1alpha1.ChangeClass_CHANGE_CLASS_DISRUPTIVE},
		{Path: interfacePath("*", "config", "name"), Class: providerv1alpha1.ChangeClass_CHANGE_CLASS_DISRUPTIVE},
		{Path: interfacePath("*", "config", "mtu"), Class: providerv1alpha1.ChangeClass_CHANGE_CLASS_INTERFACE_FLAP},
		{Path: interfacePath("*", "config", "description"), Class: providerv1alpha1.ChangeClass_CHANGE_CLASS_NON_DISRUPTIVE},
		{Path: routePath("*"), Class: providerv1alpha1.ChangeClass_CHANGE_CLASS_NON_DISRUPTIVE},
	}
	if p.brk == BreakChangeClass {
		classes = slices.Delete(classes, 3, 4)
	}
	return &providerv1alpha1.DescribeResponse{Declarations: []*providerv1alpha1.Declaration{{
		Name:             Platform,
		SemanticsVersion: "1.0.0",
		ElementModels:    []string{"model-a"},
		OsTrains:         []string{OSTrain},
		GnmiCapabilities: &providerv1alpha1.GNMICapabilities{
			Models:      []*gnmi.ModelData{{Name: "example-interfaces", Organization: "example", Version: "1.0.0"}},
			Encodings:   []gnmi.Encoding{gnmi.Encoding_JSON_IETF},
			GnmiVersion: "0.10.0",
		},
		Coverage:      p.coverage,
		OwnablePaths:  []*gnmi.Path{interfacePath("*"), routePath("*")},
		ChangeClasses: classes,
		Health: []*providerv1alpha1.HealthRule{{
			Subject:  providerv1alpha1.HealthSubject_HEALTH_SUBJECT_INTERFACE,
			Path:     interfacePath("*", "state", "oper-status"),
			UpValues: []*gnmi.TypedValue{{Value: &gnmi.TypedValue_StringVal{StringVal: "UP"}}},
		}},
		UnusedPort: &providerv1alpha1.UnusedPortConfig{
			PortPath: interfacePath("*"),
			Payload: payload(&providerv1alpha1.GNMIPayload{SetRequest: &gnmi.SetRequest{Replace: []*gnmi.Update{{
				Path: path(elem("config"), elem("enabled")),
				Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_BoolVal{BoolVal: false}},
			}}}}),
		},
		Transports: []string{providerv1alpha1.TransportGNMI},
	}}}, nil
}

func checkTarget(t *providerv1alpha1.Target) error {
	if t.GetPlatform() != Platform || t.GetOsTrain() != OSTrain {
		return status.Errorf(codes.InvalidArgument, "target %s %s is not served", t.GetPlatform(), t.GetOsTrain())
	}
	return nil
}

func decode(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(v)
}

func fieldRefusal(kind, name, field, reason string) *providerv1alpha1.Refusal {
	return &providerv1alpha1.Refusal{Target: &providerv1alpha1.Refusal_Field{Field: kind + "/" + name + "." + field}, Reason: reason}
}

func pathRefusal(p *gnmi.Path, reason string) *providerv1alpha1.Refusal {
	return &providerv1alpha1.Refusal{Target: &providerv1alpha1.Refusal_Path{Path: p}, Reason: reason}
}

type rendered struct {
	path  *gnmi.Path
	value map[string]any
}

// Compile renders Interfaces and Routes, one replace per object.
func (p *Provider) Compile(_ context.Context, req *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
	if err := checkTarget(req.GetTarget()); err != nil {
		return nil, err
	}
	var params struct {
		ManagementInterface string `json:"managementInterface"`
	}
	if len(req.GetParameters()) > 0 {
		if err := json.Unmarshal(req.GetParameters(), &params); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "parameters: %v", err)
		}
	}
	interfaces := map[string]bool{}
	for _, res := range req.GetResources() {
		if res.GetKind() == "Interface" {
			interfaces[res.GetName()] = true
		}
	}

	var refusals []*providerv1alpha1.Refusal
	var out []rendered
	for _, res := range req.GetResources() {
		var obj struct {
			Spec map[string]any `json:"spec"`
		}
		if err := decode(res.GetJson(), &obj); err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "%s/%s: %v", res.GetKind(), res.GetName(), err)
		}
		name := res.GetName()
		config := map[string]any{"name": name}
		keys := make([]string, 0, len(obj.Spec))
		for k := range obj.Spec {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		switch res.GetKind() {
		case "Interface":
			if name == params.ManagementInterface {
				switch p.brk {
				case BreakNeverOwned:
					// Rendered like any other interface.
				case BreakNeverOwnedFieldRefusal:
					refusals = append(refusals, fieldRefusal("Interface", name, "spec.mtu", "not supported"))
					continue
				case BreakNeverOwnedStrayRefusal:
					refusals = append(refusals, fieldRefusal("Interface", "eth7", "spec.mtu", "not supported"))
					continue
				default:
					refusals = append(refusals, pathRefusal(interfacePath(name), "the management interface is never owned"))
					continue
				}
			}
			for _, k := range keys {
				v := obj.Spec[k]
				switch k {
				case "mtu":
					num, _ := v.(json.Number)
					n, err := num.Int64()
					if err != nil {
						refusals = append(refusals, pathRefusal(interfacePath(name, "config", "mtu"), "not an integer"))
						continue
					}
					if (n < minMTU || n > maxMTU) && p.brk != BreakSchema {
						refusals = append(refusals, pathRefusal(interfacePath(name, "config", "mtu"), fmt.Sprintf("out of range %d..%d", minMTU, maxMTU)))
					}
					config["mtu"] = n
				case "description":
					if p.brk != BreakParity {
						config["description"] = v
					}
				case "networkElementRef":
					// Names the element, so it is not rendered.
					if p.brk == BreakElementRef {
						refusals = append(refusals, fieldRefusal("Interface", name, "spec."+k, "not covered by "+Platform))
					}
				default:
					if p.brk != BreakUncovered {
						refusals = append(refusals, fieldRefusal("Interface", name, "spec."+k, "not covered by "+Platform))
					}
				}
			}
			out = append(out, rendered{interfacePath(name), map[string]any{"name": name, "config": config}})
		case "Route":
			for _, k := range keys {
				switch k {
				case "prefix", "interface":
					config[k] = obj.Spec[k]
				default:
					if p.brk != BreakUncovered {
						refusals = append(refusals, fieldRefusal("Route", name, "spec."+k, "not covered by "+Platform))
					}
				}
			}
			if _, ok := config["prefix"]; !ok {
				refusals = append(refusals, pathRefusal(routePath(name, "config", "prefix"), "mandatory leaf is missing"))
			}
			if iface, ok := config["interface"].(string); ok && !interfaces[iface] {
				refusals = append(refusals, pathRefusal(routePath(name, "config", "interface"), "references interface "+iface+", which does not exist"))
			}
			out = append(out, rendered{routePath(name), map[string]any{"name": name, "config": config}})
		default:
			refusals = append(refusals, fieldRefusal(res.GetKind(), name, "spec", "kind not covered by "+Platform))
		}
	}
	if len(refusals) > 0 {
		return &providerv1alpha1.CompileResponse{Refusals: refusals}, nil
	}

	slices.SortFunc(out, func(a, b rendered) int { return cmp.Compare(pathKey(a.path), pathKey(b.path)) })
	if p.brk == BreakDeterminism {
		byKey := map[string]rendered{}
		for _, r := range out {
			byKey[pathKey(r.path)] = r
		}
		out = out[:0]
		for _, r := range byKey {
			out = append(out, r)
		}
	}
	sr := &gnmi.SetRequest{}
	for _, r := range out {
		val, err := providerv1alpha1.CanonicalJSON(r.value)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "%v", err)
		}
		sr.Replace = append(sr.Replace, &gnmi.Update{Path: r.path, Val: &gnmi.TypedValue{Value: &gnmi.TypedValue_JsonIetfVal{JsonIetfVal: val}}})
	}
	return &providerv1alpha1.CompileResponse{Payload: payload(&providerv1alpha1.GNMIPayload{SetRequest: sr})}, nil
}

// pathKey writes a path the provider renders as a sortable string.
func pathKey(p *gnmi.Path) string {
	var b strings.Builder
	for _, e := range p.GetElem() {
		b.WriteString("/" + e.GetName())
		for k, v := range e.GetKey() { // at most one key
			b.WriteString("[" + k + "=" + v + "]")
		}
	}
	return b.String()
}

// entry is an Interface or Route list entry as the element holds it.
type entry struct {
	Name   string         `json:"name"`
	Config map[string]any `json:"config"`
}

// Import reads interface and route entries back into Interfaces and Routes.
// Any other update, and any config leaf it does not model, is refused and
// returned with its value.
func (p *Provider) Import(_ context.Context, req *providerv1alpha1.ImportRequest) (*providerv1alpha1.ImportResponse, error) {
	if err := checkTarget(req.GetTarget()); err != nil {
		return nil, err
	}
	resp := &providerv1alpha1.ImportResponse{}
	refused := &gnmi.Notification{}
	refuse := func(u *gnmi.Update, p *gnmi.Path, reason string) {
		refused.Update = append(refused.Update, u)
		resp.Refusals = append(resp.Refusals, pathRefusal(p, reason))
	}
	for _, n := range req.GetPayload().GetGnmi().GetNotifications() {
		for _, u := range n.GetUpdate() {
			full := &gnmi.Path{Elem: slices.Concat(n.GetPrefix().GetElem(), u.GetPath().GetElem())}
			kind, name, ok := entryOf(full)
			var e entry
			if !ok || decode(u.GetVal().GetJsonIetfVal(), &e) != nil || e.Name != name {
				refuse(&gnmi.Update{Path: full, Val: u.GetVal()}, full, "not modeled by "+Platform)
				continue
			}
			allowed := map[string][]string{"Interface": {"name", "mtu", "description"}, "Route": {"name", "prefix", "interface"}}[kind]
			spec := map[string]any{}
			// In key order, so refusals come out in the same order every call.
			for _, k := range slices.Sorted(maps.Keys(e.Config)) {
				v := e.Config[k]
				if !slices.Contains(allowed, k) {
					if p.brk == BreakImportRefusal {
						continue
					}
					leaf := leafPath(full, "config", k)
					val, err := providerv1alpha1.CanonicalJSON(v)
					if err != nil {
						return nil, status.Errorf(codes.Internal, "%v", err)
					}
					refuse(&gnmi.Update{Path: leaf, Val: &gnmi.TypedValue{Value: &gnmi.TypedValue_JsonIetfVal{JsonIetfVal: val}}}, leaf, "not modeled by "+Platform)
					continue
				}
				if k != "name" {
					spec[k] = v
				}
			}
			obj, err := providerv1alpha1.CanonicalJSON(map[string]any{
				"apiVersion": APIVersion,
				"kind":       kind,
				"metadata":   map[string]any{"name": name},
				"spec":       spec,
			})
			if err != nil {
				return nil, status.Errorf(codes.Internal, "%v", err)
			}
			resp.Resources = append(resp.Resources, &providerv1alpha1.Resource{ApiVersion: APIVersion, Kind: kind, Name: name, Json: obj})
		}
	}
	slices.SortFunc(resp.Resources, func(a, b *providerv1alpha1.Resource) int {
		return cmp.Or(cmp.Compare(a.GetKind(), b.GetKind()), cmp.Compare(a.GetName(), b.GetName()))
	})
	if len(refused.GetUpdate()) > 0 {
		resp.RefusedLeaves = payload(&providerv1alpha1.GNMIPayload{Notifications: []*gnmi.Notification{refused}})
	}
	return resp, nil
}

func leafPath(p *gnmi.Path, leaf ...string) *gnmi.Path {
	out := &gnmi.Path{Elem: slices.Clone(p.GetElem())}
	for _, l := range leaf {
		out.Elem = append(out.Elem, elem(l))
	}
	return out
}

// entryOf reports the kind and name of an interface or route entry path.
func entryOf(p *gnmi.Path) (kind, name string, ok bool) {
	el := p.GetElem()
	if len(el) != 2 {
		return "", "", false
	}
	switch {
	case el[0].GetName() == "interfaces" && el[1].GetName() == "interface":
		kind = "Interface"
	case el[0].GetName() == "routes" && el[1].GetName() == "route":
		kind = "Route"
	default:
		return "", "", false
	}
	name, ok = el[1].GetKey()["name"]
	return kind, name, ok && len(el[1].GetKey()) == 1
}

// Normalize returns one notification with every update at its full path,
// JSON values in canonical form, sorted by path, and no timestamp.
func (p *Provider) Normalize(_ context.Context, req *providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error) {
	if err := checkTarget(req.GetTarget()); err != nil {
		return nil, err
	}
	out := &gnmi.Notification{}
	for _, n := range req.GetPayload().GetGnmi().GetNotifications() {
		for _, u := range n.GetUpdate() {
			full := &gnmi.Path{Elem: slices.Concat(n.GetPrefix().GetElem(), u.GetPath().GetElem())}
			val := u.GetVal()
			if raw := val.GetJsonIetfVal(); raw != nil {
				canon, err := p.normalizeJSON(raw)
				if err != nil {
					return nil, status.Errorf(codes.InvalidArgument, "%s: %v", pathKey(full), err)
				}
				val = &gnmi.TypedValue{Value: &gnmi.TypedValue_JsonIetfVal{JsonIetfVal: canon}}
			}
			out.Update = append(out.Update, &gnmi.Update{Path: full, Val: val})
		}
	}
	slices.SortFunc(out.Update, func(a, b *gnmi.Update) int { return cmp.Compare(pathKey(a.GetPath()), pathKey(b.GetPath())) })
	return &providerv1alpha1.NormalizeResponse{Payload: payload(&providerv1alpha1.GNMIPayload{Notifications: []*gnmi.Notification{out}})}, nil
}

func (p *Provider) normalizeJSON(raw []byte) ([]byte, error) {
	if p.brk != BreakNormalize {
		return providerv1alpha1.Canonicalize(raw)
	}
	var e map[string]any
	if err := decode(raw, &e); err != nil {
		return nil, err
	}
	if config, ok := e["config"].(map[string]any); ok {
		if d, ok := config["description"].(string); ok {
			config["description"] = d + "."
		}
	}
	return providerv1alpha1.CanonicalJSON(e)
}
