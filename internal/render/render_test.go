// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package render

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/gnmi/proto/gnmi_ext"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/internal/providers/reference"
	"go.datum.net/comet/pkg/declaration"
	"go.datum.net/comet/pkg/gnmitest"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

var update = flag.Bool("update", false, "rewrite golden files")

// provider is a provider in the test's own process. Its Compile and Normalize
// are the reference provider's unless a test sets them.
type provider struct {
	providerv1alpha1.ProviderClient
	compile   func(*providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error)
	normalize func(*providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error)
}

func (p *provider) Compile(ctx context.Context, req *providerv1alpha1.CompileRequest, _ ...grpc.CallOption) (*providerv1alpha1.CompileResponse, error) {
	if p.compile != nil {
		return p.compile(req)
	}

	return reference.New().Compile(ctx, req)
}

func (p *provider) Normalize(ctx context.Context, req *providerv1alpha1.NormalizeRequest, _ ...grpc.CallOption) (*providerv1alpha1.NormalizeResponse, error) {
	if p.normalize != nil {
		return p.normalize(req)
	}

	return reference.New().Normalize(ctx, req)
}

func payload(body *providerv1alpha1.GNMIPayload) *providerv1alpha1.Payload {
	return &providerv1alpha1.Payload{Transport: providerv1alpha1.TransportGNMI, Body: &providerv1alpha1.Payload_Gnmi{Gnmi: body}}
}

// compiles is a provider that renders req whatever it is given, and returns
// config as it is.
func compiles(req *gpb.SetRequest) *provider {
	return &provider{
		compile: func(*providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
			return &providerv1alpha1.CompileResponse{Payload: payload(&providerv1alpha1.GNMIPayload{SetRequest: req})}, nil
		},
		normalize: func(req *providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error) {
			return &providerv1alpha1.NormalizeResponse{Payload: req.GetPayload()}, nil
		},
	}
}

func replace(path, value string) *gpb.Update {
	return &gpb.Update{Path: gnmitest.MustParsePath(path), Val: &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: []byte(value)}}}
}

// input is a revision with the given intent for the reference platform.
func input(t *testing.T, resources ...cometv1alpha1.RevisionResource) Input {
	t.Helper()
	resp, err := reference.New().Describe(t.Context(), &providerv1alpha1.DescribeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	declared := resp.GetDeclarations()[0]
	published := &cometv1alpha1.PlatformDeclaration{SemanticsVersion: declared.GetSemanticsVersion()}
	platform := &cometv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: "platform-1"},
		Spec: cometv1alpha1.PlatformSpec{
			ProviderPlatform: declared.GetName(),
			NeverOwnedPaths:  []string{"/interfaces/interface[name=mgmt0]"},
		},
		Status: cometv1alpha1.PlatformStatus{Declaration: published},
	}
	for _, p := range declared.GetOwnablePaths() {
		platform.Spec.OwnedPaths = append(platform.Spec.OwnedPaths, declaration.FormatPath(p))
	}
	classes := map[providerv1alpha1.ChangeClass]cometv1alpha1.PlatformChangeClass{
		providerv1alpha1.ChangeClass_CHANGE_CLASS_NON_DISRUPTIVE: cometv1alpha1.PlatformChangeClassNonDisruptive,
		providerv1alpha1.ChangeClass_CHANGE_CLASS_SESSION_RESET:  cometv1alpha1.PlatformChangeClassSessionReset,
		providerv1alpha1.ChangeClass_CHANGE_CLASS_INTERFACE_FLAP: cometv1alpha1.PlatformChangeClassInterfaceFlap,
		providerv1alpha1.ChangeClass_CHANGE_CLASS_DISRUPTIVE:     cometv1alpha1.PlatformChangeClassDisruptive,
	}
	for _, r := range declared.GetChangeClasses() {
		published.ChangeClasses = append(published.ChangeClasses, cometv1alpha1.PlatformChangeClassRule{
			Path: declaration.FormatPath(r.GetPath()), Class: classes[r.GetClass()],
		})
	}
	raw, err := json.Marshal(cometv1alpha1.RevisionConfiguration{Resources: resources})
	if err != nil {
		t.Fatal(err)
	}

	return Input{
		Revision: &cometv1alpha1.ConfigRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "leaf1-0123456789"},
			Spec:       cometv1alpha1.ConfigRevisionSpec{Configuration: runtime.RawExtension{Raw: raw}},
		},
		Platform: platform, UnusedPort: declared.GetUnusedPort(), OSTrain: reference.OSTrain,
	}
}

// owning is input for a platform that owns the given paths, with no intent.
func owning(t *testing.T, owned ...string) Input {
	t.Helper()
	in := input(t)
	in.Platform.Spec.OwnedPaths = owned

	return in
}

func ethernetPort(name, more string) cometv1alpha1.RevisionResource {
	return cometv1alpha1.RevisionResource{
		APIVersion: cometv1alpha1.GroupVersion.String(), Kind: "Interface", Name: "leaf1-" + name,
		Spec: runtime.RawExtension{Raw: fmt.Appendf(nil, `{"networkElementRef":{"name":"leaf1"},"name":%q,"type":"Ethernet"%s}`, name, more)},
	}
}

func raw(text string) runtime.RawExtension { return runtime.RawExtension{Raw: []byte(text)} }

func ethernetInterface(name string) gnmi.Interface {
	return gnmi.Interface{Name: name, Type: ethernet, Configured: true}
}

func mustRender(t *testing.T, p *provider, in Input) *Rendered {
	t.Helper()
	r, err := Render(t.Context(), p, in)
	if err != nil {
		t.Fatal(err)
	}

	return r
}

// wantRefused checks that err refuses the revision with one reason that
// starts with at and contains why.
func wantRefused(t *testing.T, err error, at, why string) {
	t.Helper()
	refused, ok := errors.AsType[*RefusedError](err)
	if !ok {
		t.Fatalf("error = %v, want a refusal", err)
	}
	if !slices.ContainsFunc(refused.Reasons, func(r string) bool { return strings.HasPrefix(r, at) && strings.Contains(r, why) }) {
		t.Errorf("reasons = %q, want one that starts with %q and contains %q", refused.Reasons, at, why)
	}
}

// operationsAt returns the request's operations as text, by path.
func operationsAt(r *Rendered) map[string]string {
	out := map[string]string{}
	for _, p := range r.Request.GetDelete() {
		out[declaration.FormatPath(p)] = "delete"
	}
	for _, u := range r.Request.GetReplace() {
		out[declaration.FormatPath(u.GetPath())] = string(u.GetVal().GetJsonIetfVal())
	}

	return out
}

// TestRequestDigest checks that the digest of the request Render made is the
// rendered digest, and that an extension the agent adds does not change it.
func TestRequestDigest(t *testing.T) {
	in := input(t, ethernetPort("eth2", ""))
	in.Interfaces = []gnmi.Interface{
		{Name: "eth2", Type: "ethernetCsmacd", Configured: true},
		{Name: "lo1", Type: "softwareLoopback", Configured: true},
	}
	r := mustRender(t, &provider{}, in)
	req := proto.Clone(r.Request).(*gpb.SetRequest)
	req.Extension = append(req.Extension, &gnmi_ext.Extension{Ext: &gnmi_ext.Extension_Commit{Commit: &gnmi_ext.Commit{Id: "commit-1"}}})
	for name, req := range map[string]*gpb.SetRequest{"as rendered": r.Request, "with an extension": req} {
		got, err := RequestDigest(req)
		if err != nil || got != r.Digest {
			t.Errorf("%s: RequestDigest = %s, %v, want %s", name, got, err, r.Digest)
		}
	}
	changed := proto.Clone(r.Request).(*gpb.SetRequest)
	changed.Delete = nil
	if got, err := RequestDigest(changed); err != nil || got == r.Digest {
		t.Errorf("RequestDigest of a request without its delete = %s, %v, want another digest", got, err)
	}
}

func TestRenderCompletesInterfaces(t *testing.T) {
	const ethernetType, loopback = "ethernetCsmacd", "softwareLoopback"
	in := input(t, ethernetPort("eth1", ""))
	in.Interfaces = []gnmi.Interface{
		{Name: "eth1", Type: ethernetType, Configured: true},
		{Name: "eth2", Type: ethernetType, Configured: true},
		{Name: "eth3", Type: ethernetType},
		{Name: "lo1", Type: loopback, Configured: true},
		{Name: "mgmt0", Type: ethernetType, Configured: true},
	}
	r := mustRender(t, &provider{}, in)
	got := operationsAt(r)
	unused := `{"config":{"enabled":false,"type":"iana-if-type:ethernetCsmacd"}}`
	for path, want := range map[string]string{
		"/interfaces/interface[name=eth2]":  unused,
		"/interfaces/interface[name=eth3]":  unused,
		"/interfaces/interface[name=lo1]":   "delete",
		"/interfaces/interface[name=mgmt0]": "",
	} {
		if got[path] != want {
			t.Errorf("operation at %s = %q, want %q", path, got[path], want)
		}
	}
	if !strings.Contains(got["/interfaces/interface[name=eth1]"], `"name":"eth1"`) {
		t.Errorf("operation of the named port = %q, want what the provider rendered", got["/interfaces/interface[name=eth1]"])
	}

	t.Run("only in state", func(t *testing.T) {
		in := in
		in.Interfaces = append(slices.Clone(in.Interfaces), gnmi.Interface{Name: "lo2", Type: loopback})
		withState := mustRender(t, &provider{}, in)
		if op, ok := operationsAt(withState)["/interfaces/interface[name=lo2]"]; ok {
			t.Errorf("operation = %q, want none for an interface with no config", op)
		}
		if withState.Digest != r.Digest {
			t.Error("an interface with no config changes the digest")
		}
	})
	t.Run("no type", func(t *testing.T) {
		in := in
		in.Interfaces = []gnmi.Interface{{Name: "xe9"}}
		_, err := Render(t.Context(), &provider{}, in)
		wantRefused(t, err, `interface "xe9": no Interface names it and the element reports no type`, "name it in intent")
	})
	t.Run("no unused-port config", func(t *testing.T) {
		in := in
		in.UnusedPort = nil
		_, err := Render(t.Context(), &provider{}, in)
		wantRefused(t, err, `interface "eth2": `, "platform platform-1 declares no unused-port config")
	})
}

func TestRenderRefusesPaths(t *testing.T) {
	const eth1 = "/interfaces/interface[name=eth1]"
	for name, tc := range map[string]struct {
		req     *gpb.SetRequest
		at, why string
	}{
		"never owned": {
			&gpb.SetRequest{Replace: []*gpb.Update{replace("/interfaces/interface[name=mgmt0]", `{}`)}},
			"/interfaces/interface[name=mgmt0]: ", "never-owned path",
		},
		"below never owned": {
			&gpb.SetRequest{Delete: []*gpb.Path{gnmitest.MustParsePath("/interfaces/interface[name=mgmt0]/config/mtu")}},
			"/interfaces/interface[name=mgmt0]/config/mtu: ", "never-owned path",
		},
		"never owned through the prefix": {
			&gpb.SetRequest{Prefix: gnmitest.MustParsePath("/interfaces/interface[name=mgmt0]"), Replace: []*gpb.Update{replace("/config", `{}`)}},
			"/interfaces/interface[name=mgmt0]/config: ", "never-owned path",
		},
		"above never owned": {
			&gpb.SetRequest{Delete: []*gpb.Path{gnmitest.MustParsePath("/interfaces")}}, "/interfaces: ", "never-owned path",
		},
		"never owned by key": {
			&gpb.SetRequest{Replace: []*gpb.Update{replace(eth1, `{"config":{"name":"mgmt0"}}`)}}, eth1, "another key than its path",
		},
		"never owned by key of the config container": {
			&gpb.SetRequest{Replace: []*gpb.Update{replace(eth1+"/config", `{"openconfig-interfaces:name":"mgmt0"}`)}}, eth1 + "/config", "another key than its path",
		},
		"not owned": {&gpb.SetRequest{Replace: []*gpb.Update{replace("/system/config", `{}`)}}, "/system/config: ", "outside the platform's owned paths"},
		"other origin": {
			&gpb.SetRequest{Delete: []*gpb.Path{{Origin: "cli", Elem: gnmitest.MustParsePath(eth1).GetElem()}}}, "cli:" + eth1, "outside the platform's owned paths",
		},
		"root":     {&gpb.SetRequest{Delete: []*gpb.Path{{}}}, "/: ", "never-owned path"},
		"wildcard": {&gpb.SetRequest{Delete: []*gpb.Path{gnmitest.MustParsePath("/lacp/interfaces/interface[name=*]")}}, "/lacp/interfaces", "wildcard"},
		"overlap": {
			&gpb.SetRequest{Replace: []*gpb.Update{replace(eth1, `{}`), replace(eth1+"/config", `{}`)}}, eth1 + "/config: ", "overlap",
		},
		"twice": {
			&gpb.SetRequest{Replace: []*gpb.Update{replace(eth1, `{}`)}, Delete: []*gpb.Path{gnmitest.MustParsePath(eth1)}}, eth1, "overlap",
		},
		"update":        {&gpb.SetRequest{Update: []*gpb.Update{replace(eth1, `{}`)}}, "the provider rendered an update", ""},
		"union replace": {&gpb.SetRequest{UnionReplace: []*gpb.Update{replace(eth1, `{}`)}}, "the provider rendered an update or union_replace", ""},
		"not JSON":      {&gpb.SetRequest{Replace: []*gpb.Update{replace(eth1, `{`)}}, eth1, "not JSON"},
		"no value":      {&gpb.SetRequest{Replace: []*gpb.Update{{Path: gnmitest.MustParsePath(eth1)}}}, eth1, "not JSON"},
		"too deep": {
			&gpb.SetRequest{Replace: []*gpb.Update{replace(eth1, strings.Repeat("[", 20_000)+strings.Repeat("]", 20_000))}}, eth1, "not JSON",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Render(t.Context(), compiles(tc.req), input(t))
			wantRefused(t, err, tc.at, tc.why)
		})
	}

	// The module of an identity may be in the value only.
	const bgp = "/network-instances/network-instance[name=default]/protocols/protocol[identifier=BGP][name=BGP]"
	mustRender(t, compiles(&gpb.SetRequest{Replace: []*gpb.Update{
		replace(bgp, `{"identifier":"openconfig-policy-types:BGP","config":{"name":"BGP"}}`),
	}}), input(t))
}

func TestRenderCompile(t *testing.T) {
	t.Run("refusals", func(t *testing.T) {
		_, err := Render(t.Context(), &provider{}, input(t, ethernetPort("eth1", `,"mtu":70000`)))
		wantRefused(t, err, "/interfaces/interface[name=eth1]/config/mtu: ", "")
		if refused, _ := errors.AsType[*RefusedError](err); !refused.ByProvider {
			t.Error("the refusal is not marked as the provider's")
		}
	})
	t.Run("call", func(t *testing.T) {
		p := &provider{compile: func(*providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
			return nil, status.Error(codes.InvalidArgument, "parameters: mtu is not a number")
		}}
		_, err := Render(t.Context(), p, input(t))
		if !errors.Is(err, ErrProvider) || !strings.Contains(err.Error(), "code InvalidArgument: parameters: mtu is not a number") {
			t.Errorf("error = %v, want the provider's", err)
		}
	})
	t.Run("empty answer", func(t *testing.T) {
		p := &provider{compile: func(*providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
			return &providerv1alpha1.CompileResponse{}, nil
		}}
		if _, err := Render(t.Context(), p, input(t)); !errors.Is(err, ErrProvider) {
			t.Errorf("error = %v, want ErrProvider", err)
		}
	})
}

func TestDigest(t *testing.T) {
	const mtu = 9000
	in := input(t)
	in.Platform.Spec.OwnedPaths = append(in.Platform.Spec.OwnedPaths, "native:/banner", "other:/banner", "/banner")
	// native is an operation on a path of another origin, with a JSON value.
	native := func() *gpb.Update {
		return &gpb.Update{
			Path: &gpb.Path{Origin: "native", Elem: []*gpb.PathElem{{Name: "banner"}}},
			Val:  &gpb.TypedValue{Value: &gpb.TypedValue_JsonVal{JsonVal: []byte(`{"text":"hello"}`)}},
		}
	}
	request := func(mtu int, reverse bool) *gpb.SetRequest {
		req := &gpb.SetRequest{
			Prefix: &gpb.Path{Target: "leaf1"},
			Replace: []*gpb.Update{
				native(),
				replace("/interfaces/interface[name=eth1]", fmt.Sprintf(`{"config": {"mtu": %d, "name": "eth1", "description": "<uplink>"}}`, mtu)),
				replace("/lacp/interfaces", `{"openconfig-lacp:interface": []}`),
			},
			Delete: []*gpb.Path{
				gnmitest.MustParsePath("/interfaces/interface[name=lo1]"),
				gnmitest.MustParsePath("/routing-policy/policy-definitions"),
			},
		}
		if reverse {
			slices.Reverse(req.Replace)
			slices.Reverse(req.Delete)
			req.Replace[1] = replace("/interfaces/interface[name=eth1]", fmt.Sprintf(`{"config":{"description":"<uplink>","name":"eth1","mtu":%d.0}}`, mtu))
			req.Extension = []*gnmi_ext.Extension{{Ext: &gnmi_ext.Extension_Commit{Commit: &gnmi_ext.Commit{Id: "1"}}}}
		}

		return req
	}
	r := mustRender(t, compiles(request(mtu, false)), in)
	const golden = "testdata/digest.golden"
	if *update {
		if err := os.WriteFile(golden, []byte(r.Digest+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got := r.Digest + "\n"; got != string(want) {
		t.Errorf("digest = %s, want %s: promotions hold digests, so this must not change", got, want)
	}

	reordered := mustRender(t, compiles(request(mtu, true)), in)
	if reordered.Digest != r.Digest {
		t.Error("the order of the operations, the form of the JSON or an extension changes the digest")
	}
	if len(reordered.Request.GetExtension()) != 0 || reordered.Request.GetPrefix() != nil {
		t.Errorf("request = %v, want only what the digest covers", reordered.Request)
	}
	for what, change := range map[string]func(*gpb.SetRequest){
		"another value": func(req *gpb.SetRequest) { req.Replace = request(mtu+1, false).GetReplace() },
		"a delete in place of a replace": func(req *gpb.SetRequest) {
			req.Delete, req.Replace = append(req.Delete, req.Replace[2].GetPath()), req.Replace[:2]
		},
		"another encoding of a value": func(req *gpb.SetRequest) {
			req.Replace[0].Val = replace("/banner", string(req.Replace[0].GetVal().GetJsonVal())).GetVal()
		},
		// Both origins sort after every path without one, so the operations
		// keep their order and only the origin differs.
		"another origin of a path": func(req *gpb.SetRequest) { req.Replace[0].Path.Origin = "other" },
	} {
		req := request(mtu, false)
		change(req)
		if other := mustRender(t, compiles(req), in); other.Digest == r.Digest {
			t.Errorf("%s does not change the digest", what)
		}
	}
}
