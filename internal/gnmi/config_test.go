// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.datum.net/comet/pkg/declaration"
	"go.datum.net/comet/pkg/gnmitest"
)

func paths(list ...string) []*gpb.Path {
	var out []*gpb.Path
	for _, p := range list {
		out = append(out, gnmitest.MustParsePath(p))
	}

	return out
}

var (
	ownedPaths = paths("/interfaces/interface[name=*]", "/network-instances/network-instance[name=default]/vlans")
	neverOwned = paths("/interfaces/interface[name=mgmt0]")
)

func TestReadOwned(t *testing.T) {
	const instances = "/network-instances/network-instance"
	for name, tc := range map[string]struct {
		config []*gpb.Update
		state  []*gpb.Update
	}{
		"one value": {
			config: []*gpb.Update{
				jsonUpdate("/interfaces", `{"openconfig-interfaces:interface": [
				  {"name": "eth1", "config": {"name": "eth1", "type": "iana-if-type:ethernetCsmacd"}},
				  {"name": "lo1", "config": {"name": "lo1"}}, {"name": "lo2"}, {"name": "mgmt0", "config": {"mtu": 1}}]}`),
				jsonUpdate("/network-instances", `{"network-instance": [{"name": "default", "vlans": {"vlan": []}}, {"name": "other", "vlans": {"vlan": [1]}}]}`),
			},
			state: []*gpb.Update{jsonUpdate("/interfaces", `{"interface": [{"name": "lo1", "state": {"type": "iana-if-type:softwareLoopback"}},
			  {"name": "lo2", "state": {"type": "softwareLoopback"}}, {"name": "mgmt0", "state": {"type": "ethernetCsmacd"}}]}`)},
		},
		"a value per entry": {
			config: []*gpb.Update{
				jsonUpdate("/interfaces/interface[name=eth1]", `{"config": {"name": "eth1", "type": "iana-if-type:ethernetCsmacd"}}`),
				jsonUpdate("/interfaces/interface[name=lo1]", `{"config": {"name": "lo1"}}`),
				jsonUpdate("/interfaces/interface[name=lo2]", `{"name": "lo2", "state": {"counters": {"in": 1}}}`),
				jsonUpdate("/interfaces/interface[name=mgmt0]", `{"config": {"mtu": 1}}`),
				jsonUpdate(instances+"[name=default]", `{"vlans": {"vlan": []}, "config": {"name": "default"}}`),
			},
			state: []*gpb.Update{
				jsonUpdate("/interfaces/interface[name=lo1]", `{"state": {"type": "softwareLoopback"}}`),
				jsonUpdate("/interfaces/interface[name=lo2]", `{"state": {"type": "softwareLoopback"}}`),
				jsonUpdate("/interfaces/interface[name=mgmt0]", `{"state": {"type": "ethernetCsmacd"}}`),
			},
		},
		"a value per leaf": {
			config: []*gpb.Update{
				textUpdate("/interfaces/interface[name=eth1]/config/type", "ethernetCsmacd"),
				textUpdate("/interfaces/interface[name=lo1]/config/name", "lo1"),
				textUpdate("/interfaces/interface[name=mgmt0]/config/mtu", "1"),
				jsonUpdate(instances+"[name=default]/vlans/vlan", `[]`),
			},
			state: []*gpb.Update{
				textUpdate("/interfaces/interface[name=lo1]/state/type", "softwareLoopback"),
				textUpdate("/interfaces/interface[name=lo2]/state/type", "softwareLoopback"),
				textUpdate("/interfaces/interface[name=mgmt0]/state/type", "ethernetCsmacd"),
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := mustDial(t, startStub(t, &stubServer{typed: func(dataType gpb.GetRequest_DataType, path string) (*gpb.GetResponse, error) {
				updates := tc.config
				if dataType == gpb.GetRequest_STATE {
					updates = tc.state
				}
				resp := &gpb.Notification{}
				for _, u := range updates {
					if u.GetPath().GetElem()[0].GetName() == path {
						resp.Update = append(resp.Update, u)
					}
				}

				return &gpb.GetResponse{Notification: []*gpb.Notification{resp}}, nil
			}}, "127.0.0.1"))
			got, err := s.ReadOwned(t.Context(), ownedPaths, neverOwned)
			if err != nil {
				t.Fatal(err)
			}
			if want := []Interface{
				{"eth1", "ethernetCsmacd", true}, {"lo1", "softwareLoopback", true}, {"lo2", "softwareLoopback", false}, {"mgmt0", "ethernetCsmacd", true},
			}; !slices.Equal(got.Interfaces, want) {
				t.Errorf("interfaces = %+v, want %+v", got.Interfaces, want)
			}
			var subtrees []string
			for _, u := range got.Updates {
				if !underAny(u.GetPath(), ownedPaths) || underAny(u.GetPath(), neverOwned) {
					t.Errorf("read %s, which is not owned", declaration.FormatPath(u.GetPath()))
				}
				subtrees = append(subtrees, declaration.FormatPath(&gpb.Path{Elem: u.GetPath().GetElem()[:2]}))
			}
			if want := []string{"/interfaces/interface[name=eth1]", "/interfaces/interface[name=lo1]", instances + "[name=default]"}; !slices.Equal(subtrees, want) {
				t.Errorf("read config of %q, want of %q", subtrees, want)
			}
		})
	}

	t.Run("nothing there", func(t *testing.T) {
		s := mustDial(t, startStub(t, &stubServer{get: func(string) (*gpb.GetResponse, error) {
			return nil, status.Error(codes.NotFound, "no such path")
		}}, "127.0.0.1"))
		if got, err := s.ReadOwned(t.Context(), ownedPaths, neverOwned); err != nil || len(got.Updates) != 0 || len(got.Interfaces) != 0 {
			t.Errorf("config = %+v, error %v, want none", got, err)
		}
	})
	t.Run("an entry without its key", func(t *testing.T) {
		s := mustDial(t, startStub(t, &stubServer{get: func(string) (*gpb.GetResponse, error) {
			return &gpb.GetResponse{Notification: []*gpb.Notification{{Update: []*gpb.Update{jsonUpdate("/interfaces", `{"interface": [{"config": {"mtu": 1}}]}`)}}}}, nil
		}}, "127.0.0.1"))
		if _, err := s.ReadOwned(t.Context(), ownedPaths, neverOwned); !errors.Is(err, errNoKey) {
			t.Errorf("error = %v, want %v: the entry may be never-owned", err, errNoKey)
		}
	})
}

// The fake target refuses a path with a wildcard.
func TestReadOwnedAsksNoWildcard(t *testing.T) {
	target, cfg := startTarget(t, func(c *gnmitest.Config) {
		c.InitialConfig = []byte(`{"interfaces": {"interface": [{"name": "eth1", "config": {"mtu": 1500}}, {"name": "mgmt0", "config": {"mtu": 1500}}]}}`)
	})
	got, err := mustDial(t, cfg).ReadOwned(t.Context(), ownedPaths, neverOwned)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Updates) != 1 || declaration.FormatPath(got.Updates[0].GetPath()) != "/interfaces/interface[name=eth1]" {
		t.Errorf("updates = %v, want one for eth1", got.Updates)
	}
	for _, req := range target.GetRequests() {
		for _, p := range req.GetPath() {
			if strings.Contains(declaration.FormatPath(p), "*") {
				t.Errorf("asked for %s", declaration.FormatPath(p))
			}
		}
	}
}

// watched runs WatchOwned and records what it reports.
type watched struct {
	synced, changed chan struct{}
	ended           chan error
}

func watchOwned(t *testing.T, s *Session) *watched {
	t.Helper()
	w := &watched{synced: make(chan struct{}, 1), changed: make(chan struct{}, 100), ended: make(chan error, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		w.ended <- s.WatchOwned(ctx, ownedPaths, neverOwned, func() { w.synced <- struct{}{} }, func() { w.changed <- struct{}{} })
	}()
	t.Cleanup(cancel)

	return w
}

func receive[T any](t *testing.T, what string, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(30 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

func TestWatchOwned(t *testing.T) {
	const eth1 = "/interfaces/interface[name=eth1]"
	target, cfg := startTarget(t, func(c *gnmitest.Config) {
		c.ListKeys = map[string][]string{"subinterface": {"index"}}
		c.InitialConfig = []byte(`{"interfaces": {"interface": [{"name": "eth1", "config": {"mtu": 1500, "enabled": true}, "subinterfaces": {"subinterface": [{"index": 0}]}},{"name": "mgmt0", "config": {"mtu": 1500}}]}}`)
	})
	change := func(path, value string) {
		t.Helper()
		req := &gpb.SetRequest{Update: []*gpb.Update{jsonUpdate(path, value)}}
		if value == "" {
			req = &gpb.SetRequest{Delete: []*gpb.Path{gnmitest.MustParsePath(path)}}
		}
		if err := target.ChangeOutOfBand(req); err != nil {
			t.Fatal(err)
		}
	}
	w := watchOwned(t, mustDial(t, cfg))
	receive(t, "the sync", w.synced)

	// Each step is one the watch ignores, then one that it reports, so a
	// report of the first shows as one too many.
	for _, step := range []struct{ ignored, ignoredValue, reported, reportedValue string }{
		{"/interfaces/interface[name=mgmt0]/config/mtu", "9000", eth1 + "/config/mtu", "9000"},
		{eth1 + "/state/oper-status", `"UP"`, eth1 + "/state/type", `"ethernetCsmacd"`},
		{"/network-instances/network-instance[name=other]/vlans/mode", "1", "/network-instances/network-instance[name=default]/vlans/mode", "1"},
		{eth1 + "/subinterfaces/subinterface[index=0]/state/type", `"x"`, eth1 + "/config/mtu", ""},
	} {
		change(step.ignored, step.ignoredValue)
		change(step.reported, step.reportedValue)
		receive(t, "the change of "+step.reported, w.changed)
	}
	target.DropConnections()
	if err := receive(t, "the end", w.ended); err == nil {
		t.Error("the watch ended without an error")
	}
	if n := len(w.changed); n != 0 {
		t.Errorf("%d more changes reported, want only those of owned config", n)
	}
}

func TestWatchOwnedStalled(t *testing.T) {
	target, cfg := startTarget(t, nil)
	target.StallSubscriptions()
	w := watchOwned(t, mustDial(t, cfg))
	select {
	case <-w.synced:
		t.Error("synced before the element confirmed the subscription")
	case <-time.After(200 * time.Millisecond):
	}
	target.ReleaseSubscriptions()
	receive(t, "the sync", w.synced)
}

func TestWatchOwnedRefused(t *testing.T) {
	const secret = "s3cr3t-value"
	s := mustDial(t, startStub(t, &stubServer{subscribe: func(gpb.GNMI_SubscribeServer) error {
		return status.Error(codes.InvalidArgument, "ON_CHANGE is not supported for "+secret)
	}}, "127.0.0.1"))
	err := receive(t, "the end", watchOwned(t, s).ended)
	if !errors.Is(err, ErrRPC) || !strings.Contains(err.Error(), "the element refused the ON_CHANGE subscription: code InvalidArgument") {
		t.Errorf("error = %v, want that the element refused the subscription", err)
	}
	if strings.Contains(fmt.Sprint(err), secret) {
		t.Errorf("error = %v, want none of the element's text", err)
	}
}

// Elements report a change in more than one shape.
func TestChangesOwned(t *testing.T) {
	const eth1 = "/interfaces/interface[name=eth1]"
	full := func(p string) *gpb.Path { return gnmitest.MustParsePath(p) }
	for name, tc := range map[string]struct {
		n    *gpb.Notification
		want bool
	}{
		"below the prefix":            {&gpb.Notification{Prefix: full(eth1), Update: []*gpb.Update{{Path: full("/config/mtu")}}}, true},
		"never owned by the prefix":   {&gpb.Notification{Prefix: full("/interfaces/interface[name=mgmt0]"), Update: []*gpb.Update{{Path: full("/config/mtu")}}}, false},
		"above an owned path":         {&gpb.Notification{Delete: []*gpb.Path{full("/network-instances")}}, true},
		"an interface is gone":        {&gpb.Notification{Delete: []*gpb.Path{full(eth1)}}, true},
		"an interface's state":        {&gpb.Notification{Delete: []*gpb.Path{full(eth1 + "/state")}}, true},
		"the state of something else": {&gpb.Notification{Delete: []*gpb.Path{full("/network-instances/network-instance[name=default]/vlans/vlan[vlan-id=1]/state")}}, false},
		"counters":                    {&gpb.Notification{Update: []*gpb.Update{{Path: full(eth1 + "/state/counters/in-octets")}}}, false},
		"atomic":                      {&gpb.Notification{Atomic: true, Prefix: full(eth1 + "/config")}, true},
		"another origin":              {&gpb.Notification{Update: []*gpb.Update{{Path: &gpb.Path{Origin: "cli", Elem: full(eth1).GetElem()}}}}, false},
		"the origin by name":          {&gpb.Notification{Prefix: &gpb.Path{Origin: "openconfig"}, Update: []*gpb.Update{{Path: full(eth1 + "/config/mtu")}}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := changesOwned(tc.n, ownedPaths, neverOwned); got != tc.want {
				t.Errorf("changesOwned = %t, want %t", got, tc.want)
			}
		})
	}
}
