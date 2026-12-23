// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmitest

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/gnmi/proto/gnmi_ext"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	testingclock "k8s.io/utils/clock/testing"
)

const initialConfig = `{
  "interfaces": {"interface": [
    {"name": "port1", "config": {"name": "port1", "description": "a", "mtu": 1500}},
    {"name": "port2", "config": {"name": "port2", "description": "b"}}
  ]},
  "system": {"config": {"hostname": "router1"}}
}`

const descPath = "/interfaces/interface[name=port1]/config/description"

type fixture struct {
	target *Target
	client gpb.GNMIClient
	clock  *testingclock.FakeClock
	ca     *CA
}

// start runs a target with cfg, filling in a certificate, the initial config
// and a fake clock, and connects a client that trusts it.
func start(t *testing.T, cfg Config) *fixture {
	t.Helper()
	ca, err := NewCA()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Certificate.Certificate) == 0 {
		if cfg.Certificate, err = ca.Issue("localhost", "127.0.0.1"); err != nil {
			t.Fatal(err)
		}
	}
	if cfg.InitialConfig == nil {
		cfg.InitialConfig = []byte(initialConfig)
	}
	clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))
	cfg.Clock = clk
	target, err := Start(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(target.Close)
	f := &fixture{target: target, clock: clk, ca: ca}
	f.client = f.dial(t, &tls.Config{RootCAs: ca.Pool(), ServerName: "localhost", MinVersion: tls.VersionTLS12})
	return f
}

func (f *fixture) dial(t *testing.T, tlsCfg *tls.Config) gpb.GNMIClient {
	t.Helper()
	conn, err := grpc.NewClient(f.target.Addr(), grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return gpb.NewGNMIClient(conn)
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

func jsonVal(s string) *gpb.TypedValue {
	return &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: []byte(s)}}
}

func update(path, value string) *gpb.SetRequest {
	return &gpb.SetRequest{Update: []*gpb.Update{{Path: MustParsePath(path), Val: jsonVal(value)}}}
}

func withCommit(req *gpb.SetRequest, c *gnmi_ext.Commit) *gpb.SetRequest {
	req.Extension = append(req.Extension, &gnmi_ext.Extension{Ext: &gnmi_ext.Extension_Commit{Commit: c}})
	return req
}

// commitReq starts commit id with a one-minute rollback duration.
func commitReq(id string) *gnmi_ext.Commit {
	return &gnmi_ext.Commit{Id: id, Action: &gnmi_ext.Commit_Commit{
		Commit: &gnmi_ext.CommitRequest{RollbackDuration: durationpb.New(time.Minute)},
	}}
}

func wantCode(t *testing.T, err error, code codes.Code) {
	t.Helper()
	if status.Code(err) != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}

func wantTree(t *testing.T, f *fixture, want string) {
	t.Helper()
	w, err := decodeJSON([]byte(want))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.target.Tree(); !reflect.DeepEqual(got, w) {
		t.Fatalf("tree = %s\nwant %s", f.target.TreeJSON(), want)
	}
}

// getString returns the JSON-decoded value at path.
func getString(t *testing.T, f *fixture, path string) string {
	t.Helper()
	resp, err := f.client.Get(ctx(t), &gpb.GetRequest{
		Path: []*gpb.Path{MustParsePath(path)}, Encoding: gpb.Encoding_JSON_IETF,
	})
	if err != nil {
		t.Fatalf("Get %s: %v", path, err)
	}
	var s string
	if err := json.Unmarshal(resp.GetNotification()[0].GetUpdate()[0].GetVal().GetJsonIetfVal(), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSetInvalidLastOperationLeavesTreeUnchanged(t *testing.T) {
	f := start(t, Config{})
	valid := &gpb.Update{Path: MustParsePath(descPath), Val: jsonVal(`"changed"`)}

	t.Run("invalid value", func(t *testing.T) {
		_, err := f.client.Set(ctx(t), &gpb.SetRequest{
			Delete:  []*gpb.Path{MustParsePath("/system")},
			Replace: []*gpb.Update{valid},
			Update:  []*gpb.Update{{Path: MustParsePath("/interfaces/interface[name=port2]/config"), Val: jsonVal(`{"mtu":`)}},
		})
		wantCode(t, err, codes.InvalidArgument)
		wantTree(t, f, initialConfig)
	})
	t.Run("path through a leaf", func(t *testing.T) {
		_, err := f.client.Set(ctx(t), &gpb.SetRequest{
			Update: []*gpb.Update{valid, {Path: MustParsePath(descPath + "/below"), Val: jsonVal(`1`)}},
		})
		wantCode(t, err, codes.InvalidArgument)
		wantTree(t, f, initialConfig)
	})
	t.Run("refused by fault", func(t *testing.T) {
		f.target.RefuseLastOperation()
		_, err := f.client.Set(ctx(t), &gpb.SetRequest{
			Delete: []*gpb.Path{MustParsePath("/system")},
			Update: []*gpb.Update{valid},
		})
		wantCode(t, err, codes.InvalidArgument)
		wantTree(t, f, initialConfig)
	})
	t.Run("the fault lasts one Set", func(t *testing.T) {
		if _, err := f.client.Set(ctx(t), &gpb.SetRequest{Update: []*gpb.Update{valid}}); err != nil {
			t.Fatal(err)
		}
		if got := getString(t, f, descPath); got != "changed" {
			t.Fatalf("description = %q, want changed", got)
		}
	})
	if n := len(f.target.SetRequests()); n != 4 {
		t.Fatalf("recorded %d SetRequests, want 4", n)
	}
}

// TestFailSets checks that every Set fails with the code, applying nothing,
// until the fault is cleared.
func TestFailSets(t *testing.T) {
	f := start(t, Config{})
	valid := &gpb.SetRequest{Update: []*gpb.Update{{Path: MustParsePath(descPath), Val: jsonVal(`"changed"`)}}}
	f.target.FailSets(codes.Internal)
	for range 2 {
		_, err := f.client.Set(ctx(t), valid)
		wantCode(t, err, codes.Internal)
		wantTree(t, f, initialConfig)
	}
	f.target.FailSets(codes.OK)
	if _, err := f.client.Set(ctx(t), valid); err != nil {
		t.Fatal(err)
	}
	if got := getString(t, f, descPath); got != "changed" {
		t.Fatalf("description = %q, want changed", got)
	}
	if n := len(f.target.SetRequests()); n != 3 {
		t.Fatalf("recorded %d SetRequests, want 3", n)
	}
}

// TestIdentityKeys checks that a key the path names without its module prefix
// matches the prefixed identity in the value, and that another key does not.
func TestIdentityKeys(t *testing.T) {
	f := start(t, Config{})
	protocol := "/network-instances/network-instance[name=default]/protocols/protocol[identifier=BGP][name=BGP]"
	if _, err := f.client.Set(ctx(t), &gpb.SetRequest{Replace: []*gpb.Update{{
		Path: MustParsePath(protocol),
		Val:  jsonVal(`{"identifier": "openconfig-policy-types:BGP", "name": "BGP", "config": {"name": "BGP"}}`),
	}}}); err != nil {
		t.Fatalf("a prefixed identity key: %v", err)
	}
	if got := getString(t, f, protocol+"/config/name"); got != "BGP" {
		t.Errorf("the entry's name = %q, want BGP: the unprefixed path finds the prefixed entry", got)
	}
	_, err := f.client.Set(ctx(t), &gpb.SetRequest{Replace: []*gpb.Update{{
		Path: MustParsePath(protocol), Val: jsonVal(`{"identifier": "openconfig-policy-types:STATIC", "name": "BGP"}`),
	}}})
	wantCode(t, err, codes.InvalidArgument)
}

// TestKeyEqual checks that only a module prefix on one side is ignored, never
// part of an IPv6 address or an interface name.
func TestKeyEqual(t *testing.T) {
	for _, tc := range []struct {
		got, want string
		equal     bool
	}{
		{"openconfig-policy-types:BGP", "BGP", true},
		{"BGP", "openconfig-policy-types:BGP", true},
		{"BGP", "BGP", true},
		{"module-a:BGP", "module-b:BGP", false},
		{"openconfig-policy-types:STATIC", "BGP", false},
		{"2001:db8::1", "2001:db8::1", true},
		{"2001:db8::1", "3fff:db8::1", false},
		{"2001:db8::1", "db8::1", false},
		{"fe80::1", "fe80::2", false},
		{"eth0:1", "eth0:2", false},
		{"eth0:1", "1", false},
	} {
		if got := keyEqual(tc.got, tc.want); got != tc.equal {
			t.Errorf("keyEqual(%q, %q) = %v, want %v", tc.got, tc.want, got, tc.equal)
		}
	}
}

// TestIPv6NeighborKeys checks that neighbors keyed by IPv6 addresses that
// differ only before their first colon stay apart.
func TestIPv6NeighborKeys(t *testing.T) {
	f := start(t, Config{})
	neighbor := func(address string) string {
		return "/network-instances/network-instance[name=default]/protocols/protocol[identifier=BGP][name=BGP]/bgp/neighbors/neighbor[neighbor-address=" + address + "]"
	}
	for _, address := range []string{"2001:db8::1", "3fff:db8::1"} {
		if _, err := f.client.Set(ctx(t), &gpb.SetRequest{Replace: []*gpb.Update{{
			Path: MustParsePath(neighbor(address)),
			Val:  jsonVal(`{"neighbor-address": "` + address + `", "config": {"description": "` + address + `"}}`),
		}}}); err != nil {
			t.Fatalf("neighbor %s: %v", address, err)
		}
	}
	for _, address := range []string{"2001:db8::1", "3fff:db8::1"} {
		if got := getString(t, f, neighbor(address)+"/config/description"); got != address {
			t.Errorf("neighbor %s has description %q, want its own", address, got)
		}
	}
}

func TestCapabilitiesAndIdentity(t *testing.T) {
	models := []*gpb.ModelData{
		{Name: "openconfig-platform", Organization: "OpenConfig working group", Version: "0.24.0"},
		{Name: "openconfig-system", Organization: "OpenConfig working group", Version: "2.1.0"},
	}
	f := start(t, Config{
		Models:          models,
		Encodings:       []gpb.Encoding{gpb.Encoding_JSON_IETF},
		Chassis:         "chassis-0",
		Model:           "model-x",
		Serial:          "SN-0001",
		SoftwareVersion: "1.2.3",
	})

	caps, err := f.client.Capabilities(ctx(t), &gpb.CapabilityRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(caps.GetSupportedModels()) != len(models) {
		t.Fatalf("models = %v, want %v", caps.GetSupportedModels(), models)
	}
	for i, m := range caps.GetSupportedModels() {
		if !proto.Equal(m, models[i]) {
			t.Fatalf("model %d = %v, want %v", i, m, models[i])
		}
	}
	if got := caps.GetSupportedEncodings(); !reflect.DeepEqual(got, []gpb.Encoding{gpb.Encoding_JSON_IETF}) {
		t.Fatalf("encodings = %v, want [JSON_IETF]", got)
	}
	if caps.GetGNMIVersion() == "" {
		t.Fatal("gNMI version is empty")
	}

	serialPath := "/components/component[name=chassis-0]/state/serial-no"
	if got := getString(t, f, serialPath); got != "SN-0001" {
		t.Fatalf("serial = %q, want SN-0001", got)
	}
	if got := getString(t, f, "/components/component[name=chassis-0]/state/model-name"); got != "model-x" {
		t.Fatalf("model = %q, want model-x", got)
	}
	if got := getString(t, f, "/system/state/software-version"); got != "1.2.3" {
		t.Fatalf("software version = %q, want 1.2.3", got)
	}

	f.target.ReportSerial("SN-9999")
	if got := getString(t, f, serialPath); got != "SN-9999" {
		t.Fatalf("serial after fault = %q, want SN-9999", got)
	}
	f.target.ReportSerial("")
	if got := getString(t, f, serialPath); got != "SN-0001" {
		t.Fatalf("serial after clearing the fault = %q, want SN-0001", got)
	}

	// An encoding the target does not support is refused.
	_, err = f.client.Get(ctx(t), &gpb.GetRequest{Path: []*gpb.Path{MustParsePath(serialPath)}, Encoding: gpb.Encoding_JSON})
	wantCode(t, err, codes.InvalidArgument)

	// Identity lives in what reads see, not in the config tree, and reads
	// record no Set.
	wantTree(t, f, initialConfig)
	if n := len(f.target.SetRequests()); n != 0 {
		t.Fatalf("recorded %d SetRequests, want 0", n)
	}
}

// subscribe opens an ON_CHANGE stream on paths and returns its responses on a
// channel.
func subscribe(t *testing.T, f *fixture, paths ...string) <-chan *gpb.SubscribeResponse {
	t.Helper()
	return subscribeUnder(t, f, "", paths...)
}

// subscribeUnder is subscribe with a subscription prefix.
func subscribeUnder(t *testing.T, f *fixture, prefix string, paths ...string) <-chan *gpb.SubscribeResponse {
	t.Helper()
	sctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stream, err := f.client.Subscribe(sctx)
	if err != nil {
		t.Fatal(err)
	}
	list := &gpb.SubscriptionList{Mode: gpb.SubscriptionList_STREAM, Encoding: gpb.Encoding_JSON_IETF}
	if prefix != "" {
		list.Prefix = MustParsePath(prefix)
	}
	for _, p := range paths {
		list.Subscription = append(list.Subscription, &gpb.Subscription{Path: MustParsePath(p), Mode: gpb.SubscriptionMode_ON_CHANGE})
	}
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: list}}); err != nil {
		t.Fatal(err)
	}
	ch := make(chan *gpb.SubscribeResponse, 16)
	go func() {
		defer close(ch)
		for {
			r, err := stream.Recv()
			if err != nil {
				return
			}
			ch <- r
		}
	}()
	return ch
}

func next(t *testing.T, ch <-chan *gpb.SubscribeResponse) *gpb.SubscribeResponse {
	t.Helper()
	select {
	case r, ok := <-ch:
		if !ok {
			t.Fatal("subscription closed")
		}
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("no subscription response")
	}
	return nil
}

// nextValue returns the decoded value of the next update.
func nextValue(t *testing.T, ch <-chan *gpb.SubscribeResponse) any {
	t.Helper()
	r := next(t, ch)
	u := r.GetUpdate().GetUpdate()
	if len(u) != 1 {
		t.Fatalf("response = %v, want one update", r)
	}
	v, err := decodeJSON(u[0].GetVal().GetJsonIetfVal())
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func wantSync(t *testing.T, ch <-chan *gpb.SubscribeResponse) {
	t.Helper()
	if r := next(t, ch); !r.GetSyncResponse() {
		t.Fatalf("response = %v, want sync_response", r)
	}
}

func TestCommitConfirmed(t *testing.T) {
	const changed = `{"name":"port1","config":{"name":"port1","description":"new"}}`
	change := func() *gpb.SetRequest {
		return &gpb.SetRequest{Replace: []*gpb.Update{{Path: MustParsePath("/interfaces/interface[name=port1]"), Val: jsonVal(changed)}}}
	}

	t.Run("rollback on lapse", func(t *testing.T) {
		f := start(t, Config{CommitConfirmed: true})
		ch := subscribe(t, f, descPath)
		if got := nextValue(t, ch); got != "a" {
			t.Fatalf("initial description = %v, want a", got)
		}
		wantSync(t, ch)

		if _, err := f.client.Set(ctx(t), withCommit(change(), commitReq("c1"))); err != nil {
			t.Fatal(err)
		}
		if got := nextValue(t, ch); got != "new" {
			t.Fatalf("description = %v, want new", got)
		}
		f.clock.Step(59 * time.Second)
		if !f.target.CommitPending() {
			t.Fatal("commit lapsed before its rollback duration")
		}
		f.clock.Step(2 * time.Second)
		if got := nextValue(t, ch); got != "a" {
			t.Fatalf("description after lapse = %v, want a", got)
		}
		wantTree(t, f, initialConfig)
		if f.target.CommitPending() {
			t.Fatal("commit still pending after lapse")
		}
	})

	t.Run("confirm keeps the change", func(t *testing.T) {
		f := start(t, Config{CommitConfirmed: true})
		if _, err := f.client.Set(ctx(t), withCommit(change(), commitReq("c1"))); err != nil {
			t.Fatal(err)
		}
		applied := string(f.target.TreeJSON())
		f.clock.Step(30 * time.Second)
		confirm := &gnmi_ext.Commit{Id: "c1", Action: &gnmi_ext.Commit_Confirm{Confirm: &gnmi_ext.CommitConfirm{}}}
		if _, err := f.client.Set(ctx(t), withCommit(&gpb.SetRequest{}, confirm)); err != nil {
			t.Fatal(err)
		}
		if f.clock.HasWaiters() {
			t.Fatal("rollback timer still armed after confirm")
		}
		f.clock.Step(time.Hour)
		wantTree(t, f, applied)
		if f.target.CommitPending() {
			t.Fatal("commit still pending after confirm")
		}
	})

	t.Run("cancel restores", func(t *testing.T) {
		f := start(t, Config{CommitConfirmed: true})
		if _, err := f.client.Set(ctx(t), withCommit(change(), commitReq("c1"))); err != nil {
			t.Fatal(err)
		}
		cancel := &gnmi_ext.Commit{Id: "c1", Action: &gnmi_ext.Commit_Cancel{Cancel: &gnmi_ext.CommitCancel{}}}
		if _, err := f.client.Set(ctx(t), withCommit(&gpb.SetRequest{}, cancel)); err != nil {
			t.Fatal(err)
		}
		wantTree(t, f, initialConfig)
		if f.clock.HasWaiters() {
			t.Fatal("rollback timer still armed after cancel")
		}
	})

	t.Run("plain Set while pending", func(t *testing.T) {
		f := start(t, Config{CommitConfirmed: true})
		if _, err := f.client.Set(ctx(t), withCommit(change(), commitReq("c1"))); err != nil {
			t.Fatal(err)
		}
		applied := string(f.target.TreeJSON())
		_, err := f.client.Set(ctx(t), update(descPath, `"other"`))
		wantCode(t, err, codes.FailedPrecondition)
		_, err = f.client.Set(ctx(t), withCommit(update(descPath, `"other"`), commitReq("c2")))
		wantCode(t, err, codes.FailedPrecondition)
		wantTree(t, f, applied)
	})

	t.Run("default rollback duration", func(t *testing.T) {
		f := start(t, Config{CommitConfirmed: true})
		noDuration := &gnmi_ext.Commit{Id: "c1", Action: &gnmi_ext.Commit_Commit{Commit: &gnmi_ext.CommitRequest{}}}
		if _, err := f.client.Set(ctx(t), withCommit(change(), noDuration)); err != nil {
			t.Fatal(err)
		}
		f.clock.Step(DefaultRollbackDuration - time.Second)
		if !f.target.CommitPending() {
			t.Fatal("commit lapsed before the default rollback duration")
		}
		f.clock.Step(2 * time.Second)
		waitFor(t, "rollback", func() bool { return !f.target.CommitPending() })
		wantTree(t, f, initialConfig)
	})

	t.Run("disabled", func(t *testing.T) {
		f := start(t, Config{})
		_, err := f.client.Set(ctx(t), withCommit(change(), commitReq("c1")))
		wantCode(t, err, codes.Unimplemented)
		wantTree(t, f, initialConfig)
	})
}

func TestOutOfBandChangeReachesSubscriberOnce(t *testing.T) {
	f := start(t, Config{})
	ch := subscribe(t, f, descPath)
	if got := nextValue(t, ch); got != "a" {
		t.Fatalf("initial description = %v, want a", got)
	}
	wantSync(t, ch)

	if err := f.target.ChangeOutOfBand(update(descPath, `"oob"`)); err != nil {
		t.Fatal(err)
	}
	if got := nextValue(t, ch); got != "oob" {
		t.Fatalf("description = %v, want oob", got)
	}
	// A change outside the subscribed path sends nothing, so the next
	// response is the one for the second change on it: the first arrived once.
	if err := f.target.ChangeOutOfBand(update("/system/config/hostname", `"router2"`)); err != nil {
		t.Fatal(err)
	}
	if err := f.target.ChangeOutOfBand(update(descPath, `"oob2"`)); err != nil {
		t.Fatal(err)
	}
	if got := nextValue(t, ch); got != "oob2" {
		t.Fatalf("description = %v, want oob2", got)
	}
	if n := len(f.target.SetRequests()); n != 0 {
		t.Fatalf("out-of-band changes recorded %d SetRequests, want 0", n)
	}
}

// TestReportedStateOutlivesSet replaces the node above a reported state leaf.
// The leaf stays, as operational state does on an element, until the report
// stops.
func TestReportedStateOutlivesSet(t *testing.T) {
	const statePath = "/interfaces/interface[name=port1]/state/oper-status"
	f := start(t, Config{})
	f.target.ReportState(statePath, "UP")
	ch := subscribe(t, f, statePath)
	if got := nextValue(t, ch); got != "UP" {
		t.Fatalf("initial oper-status = %v, want UP", got)
	}
	wantSync(t, ch)

	if _, err := f.client.Set(ctx(t), &gpb.SetRequest{Replace: []*gpb.Update{{
		Path: MustParsePath("/interfaces/interface[name=port1]"),
		Val:  jsonVal(`{"name":"port1","config":{"name":"port1","mtu":9000}}`),
	}}}); err != nil {
		t.Fatal(err)
	}
	if got := getString(t, f, statePath); got != "UP" {
		t.Fatalf("oper-status after the Set = %q, want UP", got)
	}
	if strings.Contains(string(f.target.TreeJSON()), "oper-status") {
		t.Fatalf("tree = %s, want no reported state in it", f.target.TreeJSON())
	}

	f.target.ReportState(statePath, "DOWN")
	if got := nextValue(t, ch); got != "DOWN" {
		t.Fatalf("oper-status = %v, want DOWN", got)
	}
	f.target.ReportState(statePath, "")
	if r := next(t, ch); len(r.GetUpdate().GetDelete()) != 1 {
		t.Fatalf("response = %v, want one delete", r)
	}
}

func TestStalledSubscriptionDeliversNothingUntilReleased(t *testing.T) {
	f := start(t, Config{})
	ch := subscribe(t, f, descPath)
	nextValue(t, ch)
	wantSync(t, ch)

	f.target.StallSubscriptions()
	if err := f.target.ChangeOutOfBand(update(descPath, `"held"`)); err != nil {
		t.Fatal(err)
	}
	// The change is queued for the subscriber; give a delivery that should
	// not happen time to show up.
	if n := f.target.queued(); n != 1 {
		t.Fatalf("queued = %d, want 1", n)
	}
	select {
	case r := <-ch:
		t.Fatalf("stalled subscription delivered %v", r)
	case <-time.After(200 * time.Millisecond):
	}

	f.target.ReleaseSubscriptions()
	if got := nextValue(t, ch); got != "held" {
		t.Fatalf("description = %v, want held", got)
	}
}

// TestStalledAtHoldsOnlyItsPath stalls the subscriptions to one path. Another
// subscription syncs, and the stalled one only once it is released.
func TestStalledAtHoldsOnlyItsPath(t *testing.T) {
	f := start(t, Config{})
	f.target.StallSubscriptionsAt("/interfaces/interface[name=port1]")
	held := subscribe(t, f, descPath)
	other := subscribe(t, f, "/system/config/hostname")
	if got := nextValue(t, other); got != "router1" {
		t.Fatalf("hostname = %v, want router1", got)
	}
	wantSync(t, other)
	select {
	case r := <-held:
		t.Fatalf("stalled subscription delivered %v", r)
	case <-time.After(200 * time.Millisecond):
	}

	f.target.ReleaseSubscriptions()
	if got := nextValue(t, held); got != "a" {
		t.Fatalf("description = %v, want a", got)
	}
	wantSync(t, held)
}

func TestEndedSubscriptionKeepsConnection(t *testing.T) {
	f := start(t, Config{})
	ch := subscribe(t, f, descPath)
	nextValue(t, ch)
	wantSync(t, ch)
	connections := f.target.Connections()

	f.target.EndSubscriptions()
	select {
	case r, ok := <-ch:
		if ok {
			t.Fatalf("ended subscription delivered %v", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the subscription did not end")
	}
	waitFor(t, "the target forgets the subscription", func() bool { return f.target.Subscriptions() == 0 })
	if n := f.target.Connections(); n != connections {
		t.Fatalf("connections = %d, want %d", n, connections)
	}

	// A new subscription on the same connection is served as usual.
	again := subscribe(t, f, descPath)
	nextValue(t, again)
	wantSync(t, again)
}

func TestDroppedConnection(t *testing.T) {
	t.Run("before Set", func(t *testing.T) {
		f := start(t, Config{})
		f.target.DropBeforeSet()
		_, err := f.client.Set(ctx(t), update(descPath, `"dropped"`))
		if err == nil {
			t.Fatal("Set succeeded on a dropped connection")
		}
		wantTree(t, f, initialConfig)
	})
	t.Run("after Set", func(t *testing.T) {
		f := start(t, Config{})
		f.target.DropAfterSet()
		_, err := f.client.Set(ctx(t), update(descPath, `"applied"`))
		if err == nil {
			t.Fatal("Set succeeded on a dropped connection")
		}
		// The client reconnects for the next call.
		if got := getString(t, f, descPath); got != "applied" {
			t.Fatalf("description = %q, want applied", got)
		}
		if n := len(f.target.SetRequests()); n != 1 {
			t.Fatalf("recorded %d SetRequests, want 1", n)
		}
	})
}

func TestHeldSet(t *testing.T) {
	t.Run("the client gives up", func(t *testing.T) {
		f := start(t, Config{})
		f.target.HoldNextSet()
		call, cancel := context.WithCancel(ctx(t))
		done := make(chan error, 1)
		go func() {
			_, err := f.client.Set(call, update(descPath, `"held"`))
			done <- err
		}()
		waitFor(t, "the Set arrives", func() bool { return len(f.target.SetRequests()) == 1 })
		cancel()
		wantCode(t, <-done, codes.Canceled)
		wantTree(t, f, initialConfig)
		// Only the next Set is held.
		if _, err := f.client.Set(ctx(t), update(descPath, `"next"`)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("released", func(t *testing.T) {
		f := start(t, Config{})
		release := f.target.HoldNextSet()
		done := make(chan error, 1)
		go func() {
			_, err := f.client.Set(ctx(t), update(descPath, `"released"`))
			done <- err
		}()
		waitFor(t, "the Set arrives", func() bool { return len(f.target.SetRequests()) == 1 })
		release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if got := getString(t, f, descPath); got != "released" {
			t.Fatalf("description = %q, want released", got)
		}
	})
}

func TestClientCARequired(t *testing.T) {
	clientCA, err := NewCA()
	if err != nil {
		t.Fatal(err)
	}
	f := start(t, Config{ClientCAs: clientCA.Pool()})

	// No client certificate: the handshake fails.
	_, err = f.client.Capabilities(ctx(t), &gpb.CapabilityRequest{})
	wantCode(t, err, codes.Unavailable)

	// A certificate from the configured CA is accepted.
	cert, err := clientCA.Issue("client")
	if err != nil {
		t.Fatal(err)
	}
	client := f.dial(t, &tls.Config{
		RootCAs: f.ca.Pool(), ServerName: "localhost", Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12,
	})
	if _, err := client.Capabilities(ctx(t), &gpb.CapabilityRequest{}); err != nil {
		t.Fatal(err)
	}
}

func TestWrongServerNameIsRefused(t *testing.T) {
	ca, err := NewCA()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.Issue("other.example.com")
	if err != nil {
		t.Fatal(err)
	}
	f := start(t, Config{Certificate: cert})
	client := f.dial(t, &tls.Config{RootCAs: ca.Pool(), ServerName: "router1.example.com", MinVersion: tls.VersionTLS12})
	_, err = client.Capabilities(ctx(t), &gpb.CapabilityRequest{})
	wantCode(t, err, codes.Unavailable)
}

func TestSubscribeOnce(t *testing.T) {
	f := start(t, Config{})
	stream, err := f.client.Subscribe(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	list := &gpb.SubscriptionList{
		Mode:         gpb.SubscriptionList_ONCE,
		Encoding:     gpb.Encoding_JSON_IETF,
		Subscription: []*gpb.Subscription{{Path: MustParsePath(descPath)}},
	}
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: list}}); err != nil {
		t.Fatal(err)
	}
	r, err := stream.Recv()
	if err != nil || len(r.GetUpdate().GetUpdate()) != 1 {
		t.Fatalf("first response = %v, %v; want one update", r, err)
	}
	if r, err = stream.Recv(); err != nil || !r.GetSyncResponse() {
		t.Fatalf("second response = %v, %v; want sync_response", r, err)
	}
	if _, err = stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("after sync_response: %v, want the stream closed", err)
	}
}

func TestParsePath(t *testing.T) {
	p, err := ParsePath(`/a/b[k=v\]x][j=w]/c`)
	if err != nil {
		t.Fatal(err)
	}
	want := &gpb.Path{Elem: []*gpb.PathElem{
		{Name: "a"},
		{Name: "b", Key: map[string]string{"k": "v]x", "j": "w"}},
		{Name: "c"},
	}}
	if !proto.Equal(p, want) {
		t.Fatalf("ParsePath = %v, want %v", p, want)
	}
	for _, bad := range []string{"/a[k]", "/a[k=v", "/a[k=v]b", "//a"} {
		if _, err := ParsePath(bad); err == nil {
			t.Errorf("ParsePath(%q) succeeded", bad)
		}
	}
}

// waitFor polls cond until it holds, for work the target finishes on another
// goroutine.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// leafChanges returns a notification's updates as path to decoded value, and
// its deletes as paths.
func leafChanges(t *testing.T, r *gpb.SubscribeResponse) (map[string]any, []string) {
	t.Helper()
	n := r.GetUpdate()
	if n == nil {
		t.Fatalf("response = %v, want a notification", r)
	}
	upd := map[string]any{}
	for _, u := range n.GetUpdate() {
		v, err := decodeJSON(u.GetVal().GetJsonIetfVal())
		if err != nil {
			t.Fatal(err)
		}
		upd[pathString(u.GetPath().GetElem())] = v
	}
	var del []string
	for _, p := range n.GetDelete() {
		del = append(del, pathString(p.GetElem()))
	}
	return upd, del
}

func wantChanges(t *testing.T, r *gpb.SubscribeResponse, wantUpd map[string]any, wantDel []string) {
	t.Helper()
	upd, del := leafChanges(t, r)
	if wantUpd == nil {
		wantUpd = map[string]any{}
	}
	if !reflect.DeepEqual(upd, wantUpd) {
		t.Errorf("updates = %v, want %v", upd, wantUpd)
	}
	if !reflect.DeepEqual(del, wantDel) {
		t.Errorf("deletes = %v, want %v", del, wantDel)
	}
}

func TestDeleteSubtreeReportsOneDelete(t *testing.T) {
	const (
		entry  = "/interfaces/interface[name=port1]"
		config = entry + "/config"
	)
	for _, at := range []string{entry, "/interfaces/interface", "/interfaces"} {
		t.Run(at, func(t *testing.T) {
			f := start(t, Config{})
			ch := subscribe(t, f, config+"/description", config+"/mtu")
			next(t, ch)
			next(t, ch)
			wantSync(t, ch)
			if err := f.target.DeleteSubtreeOutOfBand(MustParsePath(at)); err != nil {
				t.Fatal(err)
			}
			// Each subscription path reports the one delete of at.
			wantChanges(t, next(t, ch), nil, []string{at})
			wantChanges(t, next(t, ch), nil, []string{at})
			if err := f.target.ChangeOutOfBand(update(descPath, `"back"`)); err != nil {
				t.Fatal(err)
			}
			wantChanges(t, next(t, ch), map[string]any{config + "/description": "back"}, nil)
		})
	}
}

func TestContainerSubscriptionReportsLeaves(t *testing.T) {
	const (
		entry  = "/interfaces/interface[name=port1]"
		config = entry + "/config"
	)
	f := start(t, Config{})
	ch := subscribe(t, f, config)
	wantChanges(t, next(t, ch), map[string]any{
		config + "/name":        "port1",
		config + "/description": "a",
		config + "/mtu":         json.Number("1500"),
	}, nil)
	wantSync(t, ch)

	t.Run("changing one leaf updates that leaf", func(t *testing.T) {
		if err := f.target.ChangeOutOfBand(update(descPath, `"changed"`)); err != nil {
			t.Fatal(err)
		}
		wantChanges(t, next(t, ch), map[string]any{descPath: "changed"}, nil)
	})
	t.Run("deleting a leaf deletes that leaf", func(t *testing.T) {
		if err := f.target.ChangeOutOfBand(&gpb.SetRequest{Delete: []*gpb.Path{MustParsePath(config + "/mtu")}}); err != nil {
			t.Fatal(err)
		}
		wantChanges(t, next(t, ch), nil, []string{config + "/mtu"})
	})
	t.Run("replacing a list entry", func(t *testing.T) {
		req := &gpb.SetRequest{Replace: []*gpb.Update{{
			Path: MustParsePath(entry),
			Val:  jsonVal(`{"name":"port1","config":{"name":"port1","description":"replaced","enabled":true}}`),
		}}}
		if err := f.target.ChangeOutOfBand(update(config+"/mtu", `9000`)); err != nil {
			t.Fatal(err)
		}
		wantChanges(t, next(t, ch), map[string]any{config + "/mtu": json.Number("9000")}, nil)
		if err := f.target.ChangeOutOfBand(req); err != nil {
			t.Fatal(err)
		}
		// name is unchanged, so only the changed, added and removed leaves
		// are reported.
		wantChanges(t, next(t, ch), map[string]any{
			config + "/description": "replaced",
			config + "/enabled":     true,
		}, []string{config + "/mtu"})
	})
	t.Run("deleting the entry deletes every leaf", func(t *testing.T) {
		if err := f.target.ChangeOutOfBand(&gpb.SetRequest{Delete: []*gpb.Path{MustParsePath(entry)}}); err != nil {
			t.Fatal(err)
		}
		wantChanges(t, next(t, ch), nil, []string{
			config + "/description", config + "/enabled", config + "/name",
		})
	})
}

func TestListSubscriptionKeysEntries(t *testing.T) {
	f := start(t, Config{
		InitialConfig: []byte(`{"interfaces":{"interface":[{"name":"port1","subinterfaces":{"subinterface":[
			{"index":0,"config":{"index":0,"enabled":true}}]}}]}}`),
		ListKeys: map[string][]string{"subinterface": {"index"}},
	})
	// Paths in notifications are relative to the subscription prefix.
	ch := subscribeUnder(t, f, "/interfaces", "/interface")
	wantChanges(t, next(t, ch), map[string]any{
		"/interface[name=port1]/name":                                               "port1",
		"/interface[name=port1]/subinterfaces/subinterface[index=0]/index":          json.Number("0"),
		"/interface[name=port1]/subinterfaces/subinterface[index=0]/config/index":   json.Number("0"),
		"/interface[name=port1]/subinterfaces/subinterface[index=0]/config/enabled": true,
	}, nil)
	wantSync(t, ch)
}

func TestListenAddress(t *testing.T) {
	f := start(t, Config{ListenAddress: "127.0.0.2:0"})
	if got := f.target.Addr(); !strings.HasPrefix(got, "127.0.0.2:") {
		t.Errorf("Addr() = %q, want an address on 127.0.0.2", got)
	}

	ca, err := NewCA()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.Issue("localhost")
	if err != nil {
		t.Fatal(err)
	}
	if target, err := Start(Config{Certificate: cert, ListenAddress: "not an address"}); err == nil {
		target.Close()
		t.Error("Start with an unusable ListenAddress succeeded, want an error")
	}
}
