// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"strings"
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"go.datum.net/comet/pkg/gnmitest"
)

func TestIdentity(t *testing.T) {
	target, cfg := startTarget(t, nil)
	s := mustDial(t, cfg)
	id, err := s.Identity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if want := (Identity{Serial: "SN0001", Model: "model-1", OSVersion: "1.2.3"}); id != want {
		t.Errorf("identity = %+v, want %+v", id, want)
	}
	version, encodings := s.Versions()
	if got := version + " " + strings.Join(encodings, ","); got != "0.10.0 JSON_IETF,JSON" {
		t.Errorf("versions = %s, want 0.10.0 JSON_IETF,JSON", got)
	}
	if got := len(target.SetRequests()); got != 0 {
		t.Errorf("the target received %d Sets, want none", got)
	}
}

func jsonUpdate(path, value string) *gpb.Update {
	return &gpb.Update{
		Path: gnmitest.MustParsePath(path),
		Val:  &gpb.TypedValue{Value: &gpb.TypedValue_JsonVal{JsonVal: []byte(value)}},
	}
}

func textUpdate(path, value string) *gpb.Update {
	return &gpb.Update{
		Path: gnmitest.MustParsePath(path),
		Val:  &gpb.TypedValue{Value: &gpb.TypedValue_StringVal{StringVal: value}},
	}
}

// Elements answer a Get for one container in different shapes.
func TestIdentityShapes(t *testing.T) {
	full := Identity{Serial: "SN0001", Model: "model-1"}
	for name, tc := range map[string]struct {
		updates []*gpb.Update
		want    Identity
	}{
		"one value with module prefixes": {
			[]*gpb.Update{jsonUpdate("/components", `{"openconfig-platform:component": [
			  {"name": "fan", "state": {"type": "openconfig-platform-types:FAN", "serial-no": "FAN0001"}},
			  {"name": "chassis", "state": {"type": "openconfig-platform-types:CHASSIS", "serial-no": "SN0001", "model-name": "model-1"}}]}`)},
			full,
		},
		"a value per component": {
			[]*gpb.Update{
				jsonUpdate("/components/component[name=fan]", `{"state": {"type": "FAN", "serial-no": "FAN0001"}}`),
				jsonUpdate("/components/component[name=chassis]", `{"state": {"type": "CHASSIS", "serial-no": "SN0001", "model-name": "model-1"}}`),
			},
			full,
		},
		"a value per leaf": {
			[]*gpb.Update{
				textUpdate("/components/component[name=fan]/state/type", "FAN"),
				textUpdate("/components/component[name=fan]/state/serial-no", "FAN0001"),
				textUpdate("/components/component[name=chassis]/state/serial-no", "SN0001"),
				textUpdate("/components/component[name=chassis]/state/model-name", "model-1"),
				textUpdate("/components/component[name=chassis]/state/type", "CHASSIS"),
			},
			full,
		},
		"two chassis": {
			[]*gpb.Update{jsonUpdate("/components", `{"component": [
			  {"name": "a", "state": {"type": "CHASSIS", "serial-no": "SN0001"}},
			  {"name": "b", "state": {"type": "CHASSIS", "serial-no": "SN0002"}}]}`)},
			Identity{},
		},
		"no chassis": {
			[]*gpb.Update{jsonUpdate("/components", `{"component": [{"name": "fan", "state": {"type": "FAN", "serial-no": "SN0001"}}]}`)},
			Identity{},
		},
		"unexpected types": {
			[]*gpb.Update{
				jsonUpdate("/components", `{"component": {"state": 1}}`),
				jsonUpdate("/components/component[name=chassis]", `[1]`),
				jsonUpdate("/", `null`),
			},
			Identity{},
		},
		"no values": {nil, Identity{}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := startStub(t, &stubServer{get: func(path string) (*gpb.GetResponse, error) {
				if path != "components" {
					return nil, status.Error(codes.NotFound, "no such path")
				}

				return &gpb.GetResponse{Notification: []*gpb.Notification{{Update: tc.updates}}}, nil
			}}, "127.0.0.1")
			got, err := mustDial(t, cfg).Identity(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("identity = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestIdentityBound(t *testing.T) {
	_, cfg := startTarget(t, func(c *gnmitest.Config) { c.SoftwareVersion = strings.Repeat("9\x00", 10_000) })
	id, err := mustDial(t, cfg).Identity(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(id.OSVersion) > maxText || strings.Contains(id.OSVersion, "\x00") {
		t.Errorf("OS version has %d bytes, want at most %d and all printable", len(id.OSVersion), maxText)
	}
}
