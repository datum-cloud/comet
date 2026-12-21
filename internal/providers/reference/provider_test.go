// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package reference

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/pkg/platformtest"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

var update = flag.Bool("update", false, "rewrite golden files")

var target = &providerv1alpha1.Target{Platform: Platform, OsTrain: OSTrain}

const element = `"networkElementRef":{"name":"leaf1"}`

// resource returns a typed object whose spec holds the given JSON members
// and a reference to element leaf1.
func resource(kind, name, spec string) *providerv1alpha1.Resource {
	version := cometv1alpha1.GroupVersion.String()
	doc := fmt.Sprintf(`{"apiVersion":%q,"kind":%q,"metadata":{"name":%q},"spec":{%s,%s}}`, version, kind, name, element, spec)
	raw, err := providerv1alpha1.Canonicalize([]byte(doc))
	if err != nil {
		panic(fmt.Sprintf("%s: %v", doc, err))
	}
	return &providerv1alpha1.Resource{ApiVersion: version, Kind: kind, Name: name, Json: raw}
}

func compile(t *testing.T, parameters string, resources ...*providerv1alpha1.Resource) *providerv1alpha1.CompileResponse {
	t.Helper()
	req := &providerv1alpha1.CompileRequest{Target: target, Resources: resources}
	if parameters != "" {
		req.Parameters = []byte(parameters)
	}
	resp, err := newClient(t).Compile(t.Context(), req)
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return resp
}

// refusals returns each refusal's path or field, and its reason.
func refusals(list []*providerv1alpha1.Refusal) map[string]string {
	out := map[string]string{}
	for _, r := range list {
		key := r.GetField()
		if r.GetPath() != nil {
			key = pathString(r.GetPath())
		}
		out[key] = r.GetReason()
	}
	return out
}

func compiled(t *testing.T, resp *providerv1alpha1.CompileResponse) *gnmi.SetRequest {
	t.Helper()
	if len(resp.GetRefusals()) > 0 {
		t.Fatalf("Compile refused: %v", refusals(resp.GetRefusals()))
	}
	return resp.GetPayload().GetGnmi().GetSetRequest()
}

// replaces returns the JSON each path is replaced with.
func replaces(sr *gnmi.SetRequest) map[string]string {
	out := map[string]string{}
	for _, u := range sr.GetReplace() {
		out[pathString(u.GetPath())] = string(u.GetVal().GetJsonIetfVal())
	}
	return out
}

func pathStrings(paths []*gnmi.Path) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = pathString(p)
	}
	return out
}

func upd(path, value string) *gnmi.Update {
	return &gnmi.Update{
		Path: platformtest.MustParsePaths(path)[0],
		Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_JsonIetfVal{JsonIetfVal: []byte(value)}},
	}
}

func notify(element string, updates ...*gnmi.Update) *providerv1alpha1.Payload {
	n := &gnmi.Notification{Update: updates}
	if element != "" {
		n.Prefix = &gnmi.Path{Target: element}
	}
	return gnmiPayload(&providerv1alpha1.GNMIPayload{Notifications: []*gnmi.Notification{n}})
}

func importConfig(t *testing.T, p *providerv1alpha1.Payload) *providerv1alpha1.ImportResponse {
	t.Helper()
	resp, err := newClient(t).Import(t.Context(), &providerv1alpha1.ImportRequest{Target: target, Payload: p})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	return resp
}

func normalize(t *testing.T, p *providerv1alpha1.Payload) *gnmi.Notification {
	t.Helper()
	resp, err := newClient(t).Normalize(t.Context(), &providerv1alpha1.NormalizeRequest{Target: target, Payload: p})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	return resp.GetPayload().GetGnmi().GetNotifications()[0]
}

func leafValues(n *gnmi.Notification) map[string]string {
	out := map[string]string{}
	for _, u := range n.GetUpdate() {
		out[pathString(u.GetPath())] = string(u.GetVal().GetJsonIetfVal())
	}
	return out
}

func diff(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if g, ok := got[k]; !ok || g != want[k] {
			t.Errorf("%s: %s = %q, want %q", what, k, g, want[k])
		}
	}
	for _, k := range slices.Sorted(maps.Keys(got)) {
		if _, ok := want[k]; !ok {
			t.Errorf("%s: unexpected %s = %q", what, k, got[k])
		}
	}
}

func TestCompileSchemaRefusals(t *testing.T) {
	resp := compile(t, "",
		resource("Interface", "leaf1-eth1", `"name":"eth1","type":"Ethernet","mtu":70000`),
		resource("BGPInstance", "leaf1-default", `"networkInstance":"default","routerID":"203.0.113.1","addressFamilies":[{"afi":"ipv4","safi":"unicast"}]`),
		resource("PolicyDefinition", "export", `"terms":[{"sequence":10,"action":"permit","match":{"prefixSetRef":{"name":"aggregates"}}}]`),
	)
	if resp.GetPayload() != nil {
		t.Error("Compile returned a payload with refusals")
	}
	got := refusals(resp.GetRefusals())
	want := map[string]string{
		"/interfaces/interface[name=eth1]/config/mtu": "70000 falls outside the int range [0, 65535] (mtu takes 68..9216)",
		"/network-instances/network-instance[name=default]/protocols/protocol[identifier=BGP][name=BGP]/bgp/global/config/as":                           "mandatory leaf is missing",
		"/routing-policy/policy-definitions/policy-definition[name=export]/statements/statement[name=10]/conditions/match-prefix-set/config/prefix-set": `references "aggregates", which does not exist`,
	}
	for path, reason := range want {
		if !strings.Contains(got[path], reason) {
			t.Errorf("%s: refused with %q, want a reason with %q", path, got[path], reason)
		}
	}
	if len(got) != len(want) {
		t.Errorf("refusals = %v, want %d", got, len(want))
	}
}

func TestCompileUncoveredField(t *testing.T) {
	resp := compile(t, "",
		resource("Interface", "leaf1-eth1", `"name":"eth1","type":"Ethernet","mtu":70000,"speed":"fast"`),
		resource("PolicyDefinition", "export", `"terms":[{"sequence":10,"action":"permit","match":{"localPreference":100},"set":{"metric":5}}]`),
		resource("CommunitySet", "customers", `"members":["64500:1"]`),
	)
	if resp.GetPayload() != nil {
		t.Error("Compile returned a payload with refusals")
	}
	diff(t, "refusals", refusals(resp.GetRefusals()), map[string]string{
		"Interface/leaf1-eth1.spec.speed":                          "not covered by reference-os",
		"PolicyDefinition/export.spec.terms.match.localPreference": "not covered by reference-os",
		"PolicyDefinition/export.spec.terms.set.metric":            "not covered by reference-os",
		"CommunitySet/customers.spec.members":                      "not covered by reference-os",
		"CommunitySet/customers.spec.networkElementRef.name":       "not covered by reference-os",
	})
}

// TestCompileFieldRefusals covers combinations the schema has no rule for.
func TestCompileFieldRefusals(t *testing.T) {
	eth1 := resource("Interface", "leaf1-eth1", `"name":"eth1","type":"Ethernet"`)
	const ipv4 = `"addressFamilies":[{"afi":"ipv4","safi":"unicast"}]`
	const ipv6 = `"addressFamilies":[{"afi":"ipv6","safi":"unicast"}]`
	for name, tc := range map[string]struct {
		resources []*providerv1alpha1.Resource
		want      string
	}{
		"interface configured twice": {
			[]*providerv1alpha1.Resource{eth1, resource("Interface", "leaf1-other", `"name":"eth1","type":"Ethernet"`)},
			"Interface/leaf1-other.spec.name",
		},
		"VLAN configured twice": {
			[]*providerv1alpha1.Resource{resource("VLAN", "a", `"vlanID":10`), resource("VLAN", "b", `"vlanID":10`)},
			"VLAN/b.spec.vlanID",
		},
		"member in two aggregates": {
			[]*providerv1alpha1.Resource{
				resource("Interface", "ae1", `"name":"ae1","type":"Aggregate","aggregate":{"members":["eth1"]}`),
				resource("Interface", "ae2", `"name":"ae2","type":"Aggregate","aggregate":{"members":["eth1"]}`),
			},
			"Interface/ae2.spec.aggregate.members",
		},
		"MTU on a subinterface": {
			[]*providerv1alpha1.Resource{eth1, resource("Interface", "sub", `"name":"eth1.5","type":"Subinterface","mtu":1500,"subinterface":{"parent":"eth1","index":5}`)},
			"Interface/sub.spec.mtu",
		},
		"subinterface with another name": {
			[]*providerv1alpha1.Resource{eth1, resource("Interface", "sub", `"name":"eth1-5","type":"Subinterface","subinterface":{"parent":"eth1","index":5}`)},
			"Interface/sub.spec.name",
		},
		"trunk with no VLANs": {
			[]*providerv1alpha1.Resource{resource("Interface", "leaf1-eth1", `"name":"eth1","type":"Ethernet","switchport":{"mode":"Trunk"}`)},
			"Interface/leaf1-eth1.spec.switchport.trunkVLANs",
		},
		"prefix limit with restart": {
			[]*providerv1alpha1.Resource{
				resource("BGPInstance", "leaf1-default", `"localASN":64500,"routerID":"203.0.113.1",`+ipv4),
				resource("BGPNeighbor", "peer", `"peerASN":64501,"address":"192.0.2.1",`+ipv4+`,"familySettings":[{"afi":"ipv4","safi":"unicast","prefixLimit":{"maximum":5,"action":"Restart"}}]`),
			},
			"BGPNeighbor/peer.spec.familySettings.prefixLimit.action",
		},
		"extended next hop with no IPv4 family": {
			[]*providerv1alpha1.Resource{
				resource("BGPInstance", "leaf1-default", `"localASN":64500,"routerID":"203.0.113.1",`+ipv6),
				resource("BGPNeighbor", "peer", `"peerASN":64501,"address":"2001:db8::1",`+ipv6+`,"transport":{"extendedNextHop":true}`),
			},
			"BGPNeighbor/peer.spec.transport.extendedNextHop",
		},
		"timer with a fraction of a second": {
			[]*providerv1alpha1.Resource{
				resource("BGPInstance", "leaf1-default", `"localASN":64500,"routerID":"203.0.113.1",`+ipv4),
				resource("BGPNeighbor", "peer", `"peerASN":64501,"address":"192.0.2.1","holdTime":"9.5s",`+ipv4),
			},
			"BGPNeighbor/peer.spec.holdTime",
		},
		"route given twice": {
			[]*providerv1alpha1.Resource{
				resource("StaticRoute", "a", `"addressFamily":"ipv4","destination":"0.0.0.0/0","action":"Discard"`),
				resource("StaticRoute", "b", `"addressFamily":"ipv4","destination":"0.0.0.0/0","action":"Discard"`),
			},
			"StaticRoute/b.spec.destination",
		},
	} {
		t.Run(name, func(t *testing.T) {
			resp := compile(t, "", tc.resources...)
			got := refusals(resp.GetRefusals())
			if _, ok := got[tc.want]; !ok || len(got) != 1 || resp.GetPayload() != nil {
				t.Errorf("refusals = %v, want only %s", got, tc.want)
			}
		})
	}
}

// TestCompileFamilySettings checks that every family's settings have a place
// in the schema.
func TestCompileFamilySettings(t *testing.T) {
	const all = `"addressFamilies":[{"afi":"ipv4","safi":"unicast"},{"afi":"ipv6","safi":"unicast"},{"afi":"l2vpn","safi":"evpn"}]`
	const limit = `"sendCommunity":"large","prefixLimit":{"maximum":5,"warningThresholdPercent":50,"action":"WarnOnly"}`
	sr := compiled(t, compile(t, "",
		resource("BGPInstance", "leaf1-default", `"localASN":64500,"routerID":"203.0.113.1",`+all),
		resource("BGPNeighbor", "peer", `"peerASN":64501,"address":"192.0.2.1",`+all+`,"familySettings":[
			{"afi":"ipv4","safi":"unicast",`+limit+`},{"afi":"ipv6","safi":"unicast",`+limit+`},{"afi":"l2vpn","safi":"evpn",`+limit+`}]`),
	))
	got := leafValues(normalize(t, notify("", sr.GetReplace()...)))
	for _, f := range families {
		p := familyPath(entry(at(bgpPath, "neighbors"), "neighbor", "neighbor-address", "192.0.2.1"), f.identity)
		for leaf, want := range map[*gnmi.Path]string{
			at(p, "config", "send-community-type"):                                `["LARGE"]`,
			at(p, f.container, "prefix-limit", "config", "max-prefixes"):          `5`,
			at(p, f.container, "prefix-limit", "config", "warning-threshold-pct"): `50`,
			at(p, f.container, "prefix-limit", "config", "prevent-teardown"):      `true`,
		} {
			if got[pathString(leaf)] != want {
				t.Errorf("%s = %q, want %q", pathString(leaf), got[pathString(leaf)], want)
			}
		}
	}
}

func TestCompileInvalidRequest(t *testing.T) {
	eth1 := resource("Interface", "leaf1-eth1", `"name":"eth1","type":"Ethernet"`)
	other := resource("Interface", "leaf2-eth2", `"name":"eth2","type":"Ethernet"`)
	other.Json = bytes.ReplaceAll(other.GetJson(), []byte("leaf1"), []byte("leaf2"))
	for name, req := range map[string]*providerv1alpha1.CompileRequest{
		"unknown platform":  {Target: &providerv1alpha1.Target{Platform: "switch-os", OsTrain: OSTrain}},
		"unknown OS train":  {Target: &providerv1alpha1.Target{Platform: Platform, OsTrain: "9.9"}},
		"unknown parameter": {Target: target, Parameters: []byte(`{"ports":[]}`)},
		"bad interface":     {Target: target, Parameters: []byte(`{"interfaces":[{"name":"eth1","type":"Subinterface"}]}`)},
		"two elements":      {Target: target, Resources: []*providerv1alpha1.Resource{eth1, other}},
		"object twice":      {Target: target, Resources: []*providerv1alpha1.Resource{eth1, eth1}},
	} {
		if _, err := newClient(t).Compile(t.Context(), req); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: Compile returned %v, want InvalidArgument", name, err)
		}
	}
}

func TestCompileUnnamedInterfaces(t *testing.T) {
	sr := compiled(t, compile(t,
		`{"interfaces":[{"name":"eth1","type":"Ethernet"},{"name":"eth2","type":"Ethernet"},{"name":"eth3","type":"Ethernet"},{"name":"lo7","type":"Loopback"},{"name":"ae7","type":"Aggregate"},{"name":"mgmt0","type":"Ethernet"}]}`,
		resource("Interface", "leaf1-ae1", `"name":"ae1","type":"Aggregate","aggregate":{"members":["eth1"],"lacpMode":"Static"}`),
		resource("Interface", "leaf1-eth2", `"name":"eth2","type":"Ethernet","mtu":9000`),
	))
	got := replaces(sr)
	delete(got, "/interfaces/interface[name=ae1]")

	// eth3 gets the declared unused-port config, with its name.
	declared := declaration().GetUnusedPort().GetPayload().GetGnmi().GetSetRequest().GetReplace()[0]
	var port map[string]map[string]any
	if err := json.Unmarshal(declared.GetVal().GetJsonIetfVal(), &port); err != nil {
		t.Fatal(err)
	}
	port["config"]["name"] = "eth3"
	want, err := providerv1alpha1.CanonicalJSON(map[string]any{"name": "eth3", "config": port["config"]})
	if err != nil {
		t.Fatal(err)
	}
	diff(t, "replaces", got, map[string]string{
		"/interfaces/interface[name=eth1]": `{"config":{"name":"eth1","type":"iana-if-type:ethernetCsmacd"},"ethernet":{"config":{"aggregate-id":"ae1"}},"name":"eth1"}`,
		"/interfaces/interface[name=eth2]": `{"config":{"mtu":9000,"name":"eth2","type":"iana-if-type:ethernetCsmacd"},"name":"eth2"}`,
		"/interfaces/interface[name=eth3]": string(want),
	})
	deletes := pathStrings(sr.GetDelete())
	for _, p := range []string{"/interfaces/interface[name=lo7]", "/interfaces/interface[name=ae7]"} {
		if !slices.Contains(deletes, p) {
			t.Errorf("deletes = %v, want %s", deletes, p)
		}
	}
	for _, p := range deletes {
		if strings.Contains(p, "eth") || strings.Contains(p, "mgmt0") {
			t.Errorf("%s is deleted", p)
		}
	}
}

// TestCompileEmpty checks that an element whose objects are all gone is left
// with no config in the owned subtrees that are not interfaces.
func TestCompileEmpty(t *testing.T) {
	sr := compiled(t, compile(t, ""))
	if want := pathStrings(sharedSubtrees); !reflect.DeepEqual(slices.Sorted(slices.Values(pathStrings(sr.GetDelete()))), slices.Sorted(slices.Values(want))) || len(sr.GetReplace()) > 0 {
		t.Errorf("Compile of nothing = %v, want deletes of %v", sr, want)
	}
}

func TestDescribe(t *testing.T) {
	resp, err := newClient(t).Describe(t.Context(), &providerv1alpha1.DescribeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := protojson.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	// protojson varies its spacing on purpose, so indent it again.
	var got bytes.Buffer
	if err := json.Indent(&got, raw, "", "  "); err != nil {
		t.Fatal(err)
	}
	got.WriteByte('\n')
	const golden = "testdata/declaration.golden.json"
	if *update {
		if err := os.WriteFile(golden, got.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Errorf("the declaration differs from %s. If that is meant, change SemanticsVersion as docs/provider-contract.md says and run the test with -update.\ngot:\n%s", golden, got.String())
	}
}

// classOf returns the class of the longest declared pattern at or above p.
func classOf(p *gnmi.Path) providerv1alpha1.ChangeClass {
	var best *providerv1alpha1.ChangeClassRule
	for _, r := range declaration().GetChangeClasses() {
		if under(p, r.GetPath()) && len(r.GetPath().GetElem()) > len(best.GetPath().GetElem()) {
			best = r
		}
	}
	return best.GetClass().FailSafe()
}

func TestChangeClasses(t *testing.T) {
	// The leaves that differ between two compiled configs are what changed.
	leaves := func(mtu int) map[string]string {
		sr := compiled(t, compile(t, "", resource("Interface", "leaf1-eth1", fmt.Sprintf(`"name":"eth1","type":"Ethernet","mtu":%d`, mtu))))
		return leafValues(normalize(t, notify("", sr.GetReplace()...)))
	}
	before, after := leaves(1500), leaves(9000)
	var changed []string
	for p, v := range after {
		if before[p] != v {
			changed = append(changed, p)
		}
	}
	if len(before) != len(after) || len(changed) != 1 {
		t.Fatalf("changed leaves = %v, want one", changed)
	}
	if got := classOf(platformtest.MustParsePaths(changed[0])[0]); got != providerv1alpha1.ChangeClass_CHANGE_CLASS_INTERFACE_FLAP {
		t.Errorf("a change of %s is %v, want InterfaceFlap", changed[0], got)
	}

	const bgp = "/network-instances/network-instance[name=default]/protocols/protocol[identifier=BGP][name=BGP]/bgp"
	for p, want := range map[string]providerv1alpha1.ChangeClass{
		"/interfaces/interface[name=eth1]":                                     providerv1alpha1.ChangeClass_CHANGE_CLASS_DISRUPTIVE,
		"/interfaces/interface[name=eth1]/config/description":                  providerv1alpha1.ChangeClass_CHANGE_CLASS_NON_DISRUPTIVE,
		bgp + "/global/config/as":                                              providerv1alpha1.ChangeClass_CHANGE_CLASS_DISRUPTIVE,
		bgp + "/neighbors/neighbor[neighbor-address=192.0.2.1]/config/peer-as": providerv1alpha1.ChangeClass_CHANGE_CLASS_SESSION_RESET,
		"/system/clock/config/timezone-name":                                   providerv1alpha1.ChangeClass_CHANGE_CLASS_DISRUPTIVE,
	} {
		if got := classOf(platformtest.MustParsePaths(p)[0]); got != want {
			t.Errorf("a change of %s is %v, want %v", p, got, want)
		}
	}
}

// TestCoverageNamesAPIFields checks each coverage entry against the API types.
func TestCoverageNamesAPIFields(t *testing.T) {
	if !slices.IsSorted(coverage) {
		t.Error("coverage is not sorted")
	}
	for _, c := range coverage {
		parts := strings.Split(c, ".")
		typ := reflect.TypeOf(newSpec[parts[0]]())
		for _, name := range parts[2:] {
			for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
				typ = typ.Elem()
			}
			i := slices.IndexFunc(reflect.VisibleFields(typ), func(f reflect.StructField) bool {
				tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
				return tag == name
			})
			if i < 0 {
				t.Errorf("%s: %s has no field %s", c, typ, name)
				break
			}
			typ = reflect.VisibleFields(typ)[i].Type
		}
	}
}
