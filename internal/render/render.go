// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package render turns a ConfigRevision into the gNMI SetRequest for its
// element, digests the request, and compares it with the element's config.
// It calls the platform's provider and nothing else: it never reaches an
// element and writes nothing.
package render

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/pkg/declaration"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// ErrProvider means a call to the provider failed, or its answer cannot be
// used.
var ErrProvider = errors.New("provider")

// RefusedError means the revision cannot be applied to the element. Asking
// again with the same input gives the same answer.
type RefusedError struct {
	// ByProvider is whether the provider refused the revision, rather than
	// comet what the provider rendered.
	ByProvider bool
	// Reasons each name a field, a path or an interface, and say what is
	// wrong with it. They are sorted, printable and hold no value read from
	// the element.
	Reasons []string
}

func (e *RefusedError) Error() string { return strings.Join(e.Reasons, "; ") }

func refuse(format string, args ...any) *RefusedError {
	return &RefusedError{Reasons: []string{fmt.Sprintf(format, args...)}}
}

// Input is what a rendered request depends on.
type Input struct {
	Revision *cometv1alpha1.ConfigRevision
	Platform *cometv1alpha1.Platform
	// UnusedPort is the platform's declared config for a port that intent
	// does not name.
	UnusedPort *providerv1alpha1.UnusedPortConfig
	// OSTrain is the OS version the element reports.
	OSTrain string
	// Interfaces are the interfaces the element has.
	Interfaces []gnmi.Interface
}

// Rendered is a complete request for one element.
type Rendered struct {
	// Request has one operation per subtree, sorted by path, with canonical
	// JSON values. It has no extension.
	Request *gpb.SetRequest
	// Digest is the rendered digest, in hex.
	Digest string

	operations []operation
	owned      []*gpb.Path
}

// operation is a delete or a replace.
type operation struct {
	path *gpb.Path
	// value is canonical JSON, or nil for a delete.
	value []byte
	// ietf is whether value is JSON_IETF rather than JSON.
	ietf bool
	// removes is whether comet added the delete for an interface that has
	// config and that intent does not name.
	removes bool
}

// Render compiles a revision, completes the request for the interfaces that
// intent does not name, and digests it. The error wraps ErrProvider, or is a
// RefusedError when the revision cannot be applied.
//
// It refuses a request that could change a never-owned path or anything
// outside the owned paths, whatever the provider returns.
func Render(ctx context.Context, provider providerv1alpha1.ProviderClient, in Input) (*Rendered, error) {
	owned, never, err := platformPaths(in.Platform)
	if err != nil {
		return nil, err
	}
	compiled, err := compile(ctx, provider, in)
	if err != nil {
		return nil, err
	}
	operations, err := readRequest(compiled)
	if err != nil {
		return nil, err
	}
	completion, err := complete(operations, in, owned, never)
	if err != nil {
		return nil, err
	}
	operations = append(operations, completion...)
	slices.SortStableFunc(operations, func(a, b operation) int { return comparePaths(a.path, b.path) })
	if err := check(operations, owned, never); err != nil {
		return nil, err
	}
	digest, err := digest(operations)
	if err != nil {
		return nil, err
	}

	return &Rendered{Request: setRequest(operations), Digest: digest, operations: operations, owned: owned}, nil
}

func platformPaths(platform *cometv1alpha1.Platform) (owned, never []*gpb.Path, err error) {
	parse := func(paths []string) []*gpb.Path {
		out := make([]*gpb.Path, 0, len(paths))
		for _, s := range paths {
			p, parseErr := declaration.ParsePath(s)
			err = errors.Join(err, parseErr)
			out = append(out, p)
		}

		return out
	}
	owned, never = parse(platform.Spec.OwnedPaths), parse(platform.Spec.NeverOwnedPaths)
	if err != nil {
		return nil, nil, refuse("platform %s has a path that cannot be read", platform.Name)
	}

	return owned, never, nil
}

func target(platform *cometv1alpha1.Platform, osTrain string) *providerv1alpha1.Target {
	return &providerv1alpha1.Target{Platform: platform.Spec.ProviderPlatform, OsTrain: osTrain}
}

func compile(ctx context.Context, provider providerv1alpha1.ProviderClient, in Input) (*gpb.SetRequest, error) {
	resources, err := resources(in.Revision)
	if err != nil {
		return nil, refuse("ConfigRevision %s has a configuration that cannot be read", in.Revision.Name)
	}
	req := &providerv1alpha1.CompileRequest{Target: target(in.Platform, in.OSTrain), Resources: resources}
	if p := in.Platform.Spec.Parameters; p != nil && len(p.Raw) > 0 {
		if req.Parameters, err = providerv1alpha1.Canonicalize(p.Raw); err != nil {
			return nil, refuse("platform %s has parameters that cannot be read", in.Platform.Name)
		}
	}
	resp, err := provider.Compile(ctx, req)
	if err != nil {
		// Compile sees nothing of the element, so its text can be shown.
		st := status.Convert(err)

		return nil, fmt.Errorf("%w: Compile: code %s: %s", ErrProvider, st.Code(), printable(st.Message(), maxReasonBytes))
	}
	if len(resp.GetRefusals()) > 0 {
		refused := &RefusedError{ByProvider: true}
		for _, r := range resp.GetRefusals() {
			at := r.GetField()
			if r.GetPath() != nil {
				at = declaration.FormatPath(r.GetPath())
			}
			refused.Reasons = append(refused.Reasons, reason(at, r.GetReason()))
		}
		slices.Sort(refused.Reasons)
		refused.Reasons = slices.Compact(refused.Reasons)

		return nil, refused
	}
	gnmiPayload := resp.GetPayload().GetGnmi()
	if resp.GetPayload().GetTransport() != providerv1alpha1.TransportGNMI || gnmiPayload.GetSetRequest() == nil {
		return nil, fmt.Errorf("%w: Compile returned neither a request nor a refusal", ErrProvider)
	}

	return gnmiPayload.GetSetRequest(), nil
}

// resources are the revision's objects as the provider contract gives them:
// each whole, as canonical JSON.
func resources(revision *cometv1alpha1.ConfigRevision) ([]*providerv1alpha1.Resource, error) {
	var config cometv1alpha1.RevisionConfiguration
	if err := json.Unmarshal(revision.Spec.Configuration.Raw, &config); err != nil {
		return nil, err
	}
	out := make([]*providerv1alpha1.Resource, 0, len(config.Resources))
	for _, r := range config.Resources {
		raw, err := providerv1alpha1.CanonicalJSON(map[string]any{
			"apiVersion": r.APIVersion,
			"kind":       r.Kind,
			"metadata":   map[string]string{"name": r.Name},
			"spec":       json.RawMessage(r.Spec.Raw),
		})
		if err != nil {
			return nil, err
		}
		out = append(out, &providerv1alpha1.Resource{ApiVersion: r.APIVersion, Kind: r.Kind, Name: r.Name, Json: raw})
	}

	return out, nil
}

// readRequest takes the operations from a request the provider wrote. What it
// does not know, such as an extension, is left out of the operations and so
// of the request that is sent.
func readRequest(req *gpb.SetRequest) ([]operation, error) {
	if len(req.GetUpdate()) > 0 || len(req.GetUnionReplace()) > 0 {
		return nil, refuse("the provider rendered an update or union_replace operation: only replace and delete are allowed")
	}
	var out []operation
	for _, p := range req.GetDelete() {
		out = append(out, operation{path: join(req.GetPrefix(), p)})
	}
	for _, u := range req.GetReplace() {
		op := operation{path: join(req.GetPrefix(), u.GetPath())}
		var raw []byte
		switch v := u.GetVal().GetValue().(type) {
		case *gpb.TypedValue_JsonIetfVal:
			raw, op.ietf = v.JsonIetfVal, true
		case *gpb.TypedValue_JsonVal:
			raw = v.JsonVal
		}
		// Valid limits how deep a value nests. Canonicalize does not.
		if !json.Valid(raw) {
			return nil, refuse("%s: the provider rendered a value that is not JSON", showPath(op.path))
		}
		var err error
		if op.value, err = providerv1alpha1.Canonicalize(raw); err != nil {
			return nil, refuse("%s: the provider rendered a value that is not JSON", showPath(op.path))
		}
		out = append(out, op)
	}

	return out, nil
}

// join returns p below prefix, without a target.
func join(prefix, p *gpb.Path) *gpb.Path {
	out := &gpb.Path{Origin: cmp.Or(p.GetOrigin(), prefix.GetOrigin())}
	for _, elem := range slices.Concat(prefix.GetElem(), p.GetElem()) {
		out.Elem = append(out.Elem, &gpb.PathElem{Name: elem.GetName(), Key: maps.Clone(elem.GetKey())})
	}

	return out
}

// Interface types without their module prefix, as gnmi.Interface has them.
const ethernet = "ethernetCsmacd"

// complete returns the operations for the owned interfaces that none of the
// provider's operations touch: the declared unused-port config for an
// Ethernet port, and a delete for any other interface with config.
func complete(operations []operation, in Input, owned, never []*gpb.Path) ([]operation, error) {
	var out []operation
	refused := &RefusedError{}
	for _, iface := range in.Interfaces {
		path := &gpb.Path{Elem: []*gpb.PathElem{
			{Name: "interfaces"}, {Name: "interface", Key: map[string]string{"name": iface.Name}},
		}}
		if !overlapsAny(path, owned) || underAny(path, never) ||
			slices.ContainsFunc(operations, func(op operation) bool { return declaration.Overlaps(op.path, path) }) {
			continue
		}
		switch {
		case iface.Type == "":
			refused.Reasons = append(refused.Reasons, reason(fmt.Sprintf("interface %q", iface.Name),
				"no Interface names it and the element reports no type for it: name it in intent, or remove it from the element"))
		case iface.Type == ethernet:
			port, err := unusedPort(in, iface.Name)
			if err != nil {
				refused.Reasons = append(refused.Reasons, reason(fmt.Sprintf("interface %q", iface.Name),
					"no Interface names it: "+err.Error()))
			}
			out = append(out, port...)
		case iface.Configured:
			out = append(out, operation{path: path, removes: true})
		}
	}
	if len(refused.Reasons) > 0 {
		slices.Sort(refused.Reasons)

		return nil, refused
	}

	return out, nil
}

// unusedPort returns the declared unused-port config for one port.
func unusedPort(in Input, name string) ([]operation, error) {
	req := in.UnusedPort.GetPayload().GetGnmi().GetSetRequest()
	if in.UnusedPort.GetPayload().GetTransport() != providerv1alpha1.TransportGNMI || len(req.GetReplace())+len(req.GetDelete()) == 0 {
		return nil, fmt.Errorf("platform %s declares no unused-port config to set the port to", in.Platform.Name)
	}
	port := join(nil, in.UnusedPort.GetPortPath())
	for _, elem := range port.GetElem() {
		for key, value := range elem.GetKey() {
			if value == "*" {
				elem.Key[key] = name
			}
		}
	}
	relative := proto.CloneOf(req)
	relative.Prefix = join(port, req.GetPrefix())

	return readRequest(relative)
}

// check refuses operations that comet must not send.
func check(operations []operation, owned, never []*gpb.Path) error {
	refused := &RefusedError{}
	add := func(op operation, reason string) {
		refused.Reasons = append(refused.Reasons, showPath(op.path)+": "+reason)
	}
	for i, op := range operations {
		switch {
		case wildcard(op.path):
			add(op, "the rendered request has a wildcard path")
		case overlapsAny(op.path, never):
			add(op, "the rendered request touches a never-owned path of the platform")
		case !underAny(op.path, owned):
			add(op, "the rendered request is outside the platform's owned paths")
		case !agreesWithKeys(op):
			add(op, "the rendered value has another key than its path")
		}
		for _, other := range operations[:i] {
			if declaration.Overlaps(op.path, other.path) {
				add(op, "two operations of the rendered request overlap")

				break
			}
		}
	}
	if len(refused.Reasons) > 0 {
		slices.Sort(refused.Reasons)

		return refused
	}

	return nil
}

func wildcard(p *gpb.Path) bool {
	return slices.ContainsFunc(p.GetElem(), func(elem *gpb.PathElem) bool {
		return elem.GetName() == "*" || elem.GetName() == "..." || slices.Contains(slices.Collect(maps.Values(elem.GetKey())), "*")
	})
}

// agreesWithKeys reports whether the keys in a list entry's value, where it
// has them, are the ones in its path. Another key could name an entry that is
// never owned.
func agreesWithKeys(op operation) bool {
	if op.value == nil {
		return true
	}
	// The value as a member of the closest list entry above it.
	elems, v := op.path.GetElem(), decode(op.value)
	for len(elems) > 0 && len(elems[len(elems)-1].GetKey()) == 0 {
		v = map[string]any{elems[len(elems)-1].GetName(): v}
		elems = elems[:len(elems)-1]
	}
	if len(elems) == 0 {
		return true
	}
	entry, _ := v.(map[string]any)
	holders := []map[string]any{entry}
	for name, v := range entry {
		if config, ok := v.(map[string]any); ok && declaration.ElemName(name) == "config" {
			holders = append(holders, config)
		}
	}
	for key, want := range elems[len(elems)-1].GetKey() {
		for _, holder := range holders {
			for name, v := range holder {
				if declaration.ElemName(name) != declaration.ElemName(key) {
					continue
				}
				// An identity can carry its module in either place.
				if got := scalar(v); got != want && !strings.HasSuffix(got, ":"+want) && !strings.HasSuffix(want, ":"+got) {
					return false
				}
			}
		}
	}

	return true
}

// decode reads JSON that is known to be valid.
func decode(raw []byte) any {
	var v any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	_ = dec.Decode(&v)

	return v
}

func scalar(v any) string {
	if s, ok := v.(string); ok {
		return s
	}

	return fmt.Sprint(v)
}

func setRequest(operations []operation) *gpb.SetRequest {
	out := &gpb.SetRequest{}
	for _, op := range operations {
		if op.value == nil {
			out.Delete = append(out.Delete, op.path)
		} else {
			out.Replace = append(out.Replace, &gpb.Update{Path: op.path, Val: op.typedValue()})
		}
	}

	return out
}

func (op *operation) typedValue() *gpb.TypedValue {
	if op.ietf {
		return &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: op.value}}
	}

	return &gpb.TypedValue{Value: &gpb.TypedValue_JsonVal{JsonVal: op.value}}
}

func comparePaths(a, b *gpb.Path) int {
	return cmp.Compare(declaration.FormatPath(a), declaration.FormatPath(b))
}

func underAny(p *gpb.Path, patterns []*gpb.Path) bool {
	return slices.ContainsFunc(patterns, func(pattern *gpb.Path) bool { return declaration.Under(p, pattern) })
}

func overlapsAny(p *gpb.Path, patterns []*gpb.Path) bool {
	return slices.ContainsFunc(patterns, func(pattern *gpb.Path) bool { return declaration.Overlaps(p, pattern) })
}
