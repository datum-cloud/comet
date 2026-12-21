// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package reference is a platform provider that speaks plain OpenConfig. It
// serves comet's tests, and is an example for authors of providers. It
// supports no real element, and no release includes it.
//
// It serves one platform, reference-os, defined by OpenConfig's YANG models
// at a pinned revision and the deviations in yang/. Package openconfig holds
// the Go bindings that `task generate` makes from them.
//
// Compile takes these parameters, all optional:
//
//	{
//	  "managementInterface": "mgmt0",
//	  "interfaces": [{"name": "eth1", "type": "Ethernet"}]
//	}
//
// managementInterface is never owned, and is mgmt0 if not given. interfaces
// lists what the element has. A listed Ethernet port that no Interface names
// is set to the unused-port config, and any other listed interface that none
// names is deleted. With no list, the caller does that itself from the
// declaration.
package reference

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/ygot/ygot"
	"github.com/openconfig/ygot/ytypes"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// Provider is the reference provider. It holds no state.
type Provider struct {
	providerv1alpha1.UnimplementedProviderServer
}

// New returns the reference provider.
func New() *Provider { return &Provider{} }

// Describe returns the platform's declaration.
func (*Provider) Describe(context.Context, *providerv1alpha1.DescribeRequest) (*providerv1alpha1.DescribeResponse, error) {
	return &providerv1alpha1.DescribeResponse{Declarations: []*providerv1alpha1.Declaration{declaration()}}, nil
}

// parameters is Platform.spec.parameters, as this provider reads it.
type parameters struct {
	ManagementInterface string             `json:"managementInterface"`
	Interfaces          []elementInterface `json:"interfaces"`
}

type elementInterface struct {
	Name string                      `json:"name"`
	Type cometv1alpha1.InterfaceType `json:"type"`
}

func decodeParameters(raw []byte) (parameters, error) {
	p := parameters{ManagementInterface: "mgmt0"}
	if len(raw) == 0 {
		return p, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return p, err
	}
	if p.ManagementInterface == "" {
		return p, errors.New("managementInterface is empty")
	}
	for i, iface := range p.Interfaces {
		if _, ok := interfaceTypes[iface.Type]; !ok || iface.Name == "" {
			return p, fmt.Errorf("interfaces[%d]: needs a name, and a type of Ethernet, Aggregate or Loopback", i)
		}
	}
	return p, nil
}

// Compile renders resources into one replace per owned subtree, or refuses
// them. An owned subtree with nothing in it is deleted.
func (*Provider) Compile(_ context.Context, req *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
	if err := checkTarget(req.GetTarget()); err != nil {
		return nil, err
	}
	params, err := decodeParameters(req.GetParameters())
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "parameters: %v", err)
	}
	refusals, err := uncovered(req.GetResources())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if len(refusals) > 0 {
		return refused(refusals), nil
	}
	objects, err := decodeObjects(req.GetResources())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	r := render(params, objects)
	deletes := r.renderUnnamed()
	t, refusals, err := validate(r.leaves)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	refusals = slices.Concat(r.refusals, r.danglingLocalInterfaces(), refusals)
	if len(refusals) > 0 {
		return refused(refusals), nil
	}
	sr, err := setRequest(t, deletes)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &providerv1alpha1.CompileResponse{Payload: gnmiPayload(&providerv1alpha1.GNMIPayload{SetRequest: sr})}, nil
}

// refused returns refusals sorted, with repeats dropped.
func refused(refusals []*providerv1alpha1.Refusal) *providerv1alpha1.CompileResponse {
	key := func(r *providerv1alpha1.Refusal) string {
		if r.GetPath() != nil {
			return pathString(r.GetPath()) + "\x00" + r.GetReason()
		}
		return r.GetField() + "\x00" + r.GetReason()
	}
	slices.SortFunc(refusals, func(a, b *providerv1alpha1.Refusal) int { return cmp.Compare(key(a), key(b)) })
	refusals = slices.CompactFunc(refusals, func(a, b *providerv1alpha1.Refusal) bool { return key(a) == key(b) })
	return &providerv1alpha1.CompileResponse{Refusals: refusals}
}

// validate checks rendered leaves against the schema: each value's type,
// range and pattern, mandatory leaves, and references.
func validate(leaves *leafSet) (*tree, []*providerv1alpha1.Refusal, error) {
	set := leaves.all()
	// The network instance itself is not owned and not rendered, but the
	// schema needs it to be there.
	if slices.ContainsFunc(set, func(l leaf) bool { return under(l.path, instancePath) }) {
		scaffold := &renderer{leaves: newLeafSet()}
		scaffold.set(at(instancePath, "config", "name"), "default")
		scaffold.set(at(instancePath, "config", "type"), "openconfig-network-instance-types:DEFAULT_INSTANCE")
		set = append(set, scaffold.leaves.all()...)
	}
	t, bad, err := newTree(set)
	if err != nil {
		return nil, nil, err
	}
	var refusals []*providerv1alpha1.Refusal
	for _, b := range bad {
		refusals = append(refusals, pathRefusal(b.leaf.path, b.reason))
	}
	for _, p := range missingLeaves(set) {
		refusals = append(refusals, pathRefusal(p, "mandatory leaf is missing"))
	}
	for _, d := range danglingRefs(t) {
		refusals = append(refusals, pathRefusal(d.leaf.path, fmt.Sprintf("references %q, which does not exist at %s", scalarString(d.leaf.value), d.target)))
	}
	if len(refusals) > 0 {
		return t, refusals, nil
	}
	// The checks above name the exact path of a problem. This one covers the
	// whole tree with ygot's own validation, in case they miss something.
	if err := t.device.Validate(&ytypes.LeafrefOptions{}); err != nil {
		refusals = append(refusals, pathRefusal(root(), schemaReason(err)))
	}
	return t, refusals, nil
}

// setRequest writes the tree as one operation per owned subtree.
func setRequest(t *tree, deletes []*gnmi.Path) (*gnmi.SetRequest, error) {
	sr := &gnmi.SetRequest{Delete: deletes}
	replace := func(p *gnmi.Path) error {
		doc, err := subtreeJSON(t, p)
		if err != nil {
			return err
		}
		if doc == nil {
			sr.Delete = append(sr.Delete, p)
			return nil
		}
		val, err := typedValue(doc)
		if err != nil {
			return err
		}
		sr.Replace = append(sr.Replace, &gnmi.Update{Path: p, Val: val})
		return nil
	}
	for _, p := range slices.Concat(t.entries(interfacesPath, "interface"), sharedSubtrees) {
		if err := replace(p); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(sr.Delete, comparePaths)
	slices.SortFunc(sr.Replace, func(a, b *gnmi.Update) int { return comparePaths(a.GetPath(), b.GetPath()) })
	return sr, nil
}

func comparePaths(a, b *gnmi.Path) int {
	return cmp.Compare(pathString(a), pathString(b))
}

// subtreeJSON returns the config at p, or nil if there is none.
func subtreeJSON(t *tree, p *gnmi.Path) (any, error) {
	if !slices.ContainsFunc(t.leaves.all(), func(l leaf) bool { return under(l.path, p) }) {
		return nil, nil
	}
	nodes, err := ytypes.GetNode(rootSchema(), t.device, p)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", pathString(p), err)
	}
	s, ok := nodes[0].Data.(ygot.GoStruct)
	if !ok {
		return nil, fmt.Errorf("%s: is not a container or list entry", pathString(p))
	}
	return ietfJSON(s)
}

func checkTarget(t *providerv1alpha1.Target) error {
	if t.GetPlatform() != Platform || t.GetOsTrain() != OSTrain {
		return status.Errorf(codes.InvalidArgument, "platform %q with OS train %q is not served", t.GetPlatform(), t.GetOsTrain())
	}
	return nil
}

func fieldRefusal(field, reason string) *providerv1alpha1.Refusal {
	return &providerv1alpha1.Refusal{Target: &providerv1alpha1.Refusal_Field{Field: field}, Reason: reason}
}

func pathRefusal(p *gnmi.Path, reason string) *providerv1alpha1.Refusal {
	return &providerv1alpha1.Refusal{Target: &providerv1alpha1.Refusal_Path{Path: p}, Reason: reason}
}
