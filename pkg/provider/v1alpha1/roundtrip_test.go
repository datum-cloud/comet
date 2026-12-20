// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package providerv1alpha1

import (
	"testing"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func testPath(elems ...string) *gnmi.Path {
	p := &gnmi.Path{Origin: "openconfig"}
	for _, e := range elems {
		p.Elem = append(p.Elem, &gnmi.PathElem{Name: e})
	}
	return p
}

func testPayload() *Payload {
	return &Payload{
		Transport: TransportGNMI,
		Body: &Payload_Gnmi{Gnmi: &GNMIPayload{
			SetRequest: &gnmi.SetRequest{
				Replace: []*gnmi.Update{{
					Path: testPath("interfaces"),
					Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_JsonIetfVal{JsonIetfVal: []byte(`{"name":"eth0"}`)}},
				}},
			},
			Notifications: []*gnmi.Notification{{
				Timestamp: 1,
				Update: []*gnmi.Update{{
					Path: testPath("system", "config", "hostname"),
					Val:  &gnmi.TypedValue{Value: &gnmi.TypedValue_StringVal{StringVal: "router-1"}},
				}},
			}},
		}},
	}
}

func testTarget() *Target {
	return &Target{Platform: "router-os", OsTrain: "1.0"}
}

func testResource() *Resource {
	return &Resource{
		ApiVersion: "comet.datumapis.com/v1alpha1",
		Kind:       "Interface",
		Name:       "eth0",
		Json:       []byte(`{"spec":{"mtu":9000}}`),
	}
}

func testDeclaration() *Declaration {
	return &Declaration{
		Name:             "router-os",
		SemanticsVersion: "1.0.0",
		ElementModels:    []string{"model-a"},
		OsTrains:         []string{"1.0"},
		GnmiCapabilities: &GNMICapabilities{
			Models:          []*gnmi.ModelData{{Name: "openconfig-interfaces", Organization: "OpenConfig working group", Version: "3.0.0"}},
			Encodings:       []gnmi.Encoding{gnmi.Encoding_JSON_IETF},
			GnmiVersion:     "0.10.0",
			CommitConfirmed: true,
		},
		Coverage:     []string{"Interface.spec.mtu"},
		OwnablePaths: []*gnmi.Path{testPath("interfaces")},
		ChangeClasses: []*ChangeClassRule{{
			Path:  testPath("interfaces", "interface", "config", "mtu"),
			Class: ChangeClass_CHANGE_CLASS_INTERFACE_FLAP,
		}},
		Health: []*HealthRule{{
			Subject:  HealthSubject_HEALTH_SUBJECT_INTERFACE,
			Path:     testPath("interfaces", "interface", "state", "oper-status"),
			UpValues: []*gnmi.TypedValue{{Value: &gnmi.TypedValue_StringVal{StringVal: "UP"}}},
		}},
		UnusedPort: &UnusedPortConfig{
			PortPath: testPath("interfaces", "interface"),
			Payload:  testPayload(),
		},
		Transports: []string{TransportGNMI},
	}
}

// roundTripFixtures returns one fixture per request, response and
// declaration message, with every field of this package's messages set
// somewhere across them.
func roundTripFixtures() map[string]proto.Message {
	return map[string]proto.Message{
		"DescribeRequest":  &DescribeRequest{},
		"DescribeResponse": &DescribeResponse{Declarations: []*Declaration{testDeclaration()}},
		"Declaration":      testDeclaration(),
		"CompileRequest": &CompileRequest{
			Target:     testTarget(),
			Resources:  []*Resource{testResource()},
			Parameters: []byte(`{"mtu":9000}`),
		},
		"CompileResponse": &CompileResponse{
			Payload: testPayload(),
			Refusals: []*Refusal{
				{Target: &Refusal_Field{Field: "Interface/eth0.spec.bfd"}, Reason: "not covered by router-os"},
				{Target: &Refusal_Path{Path: testPath("interfaces", "interface", "config", "mtu")}, Reason: "out of range"},
			},
		},
		"ImportRequest": &ImportRequest{Target: testTarget(), Payload: testPayload()},
		"ImportResponse": &ImportResponse{
			Resources:     []*Resource{testResource()},
			RefusedLeaves: testPayload(),
			Refusals:      []*Refusal{{Target: &Refusal_Path{Path: testPath("system")}, Reason: "not representable"}},
		},
		"NormalizeRequest":  &NormalizeRequest{Target: testTarget(), Payload: testPayload()},
		"NormalizeResponse": &NormalizeResponse{Payload: testPayload()},
	}
}

func TestRoundTrip(t *testing.T) {
	for name, msg := range roundTripFixtures() {
		t.Run(name, func(t *testing.T) {
			wire, err := proto.Marshal(msg)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			got := msg.ProtoReflect().New().Interface()
			if err := proto.Unmarshal(wire, got); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if !proto.Equal(msg, got) {
				t.Errorf("round trip changed the message:\n got %v\nwant %v", got, msg)
			}
			if len(got.ProtoReflect().GetUnknown()) != 0 {
				t.Errorf("round trip left unknown fields")
			}
		})
	}
}

// TestRoundTripCoversContract fails when a message or field is added to
// provider.proto without a fixture that sets it, so TestRoundTrip always
// covers the whole contract.
func TestRoundTripCoversContract(t *testing.T) {
	fixtures := roundTripFixtures()
	file := File_pkg_provider_v1alpha1_provider_proto

	set := map[protoreflect.FullName]bool{}
	seen := map[protoreflect.FullName]bool{}
	var walk func(m protoreflect.Message)
	walk = func(m protoreflect.Message) {
		desc := m.Descriptor()
		if desc.ParentFile().Path() != file.Path() {
			return // a gNMI message: not ours to cover.
		}
		seen[desc.FullName()] = true
		m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
			set[fd.FullName()] = true
			switch {
			case fd.IsList() && fd.Message() != nil:
				for i := range v.List().Len() {
					walk(v.List().Get(i).Message())
				}
			case fd.Message() != nil && !fd.IsMap():
				walk(v.Message())
			}
			return true
		})
	}
	for _, msg := range fixtures {
		walk(msg.ProtoReflect())
	}

	msgs := file.Messages()
	for i := range msgs.Len() {
		md := msgs.Get(i)
		if !seen[md.FullName()] {
			t.Errorf("no fixture reaches message %s", md.FullName())
		}
		if md.Name() == "Declaration" || isRequestOrResponse(md) {
			if _, ok := fixtures[string(md.Name())]; !ok {
				t.Errorf("no round-trip fixture for %s", md.Name())
			}
		}
		fields := md.Fields()
		for j := range fields.Len() {
			if fd := fields.Get(j); !set[fd.FullName()] {
				t.Errorf("no fixture sets field %s", fd.FullName())
			}
		}
	}
}

func isRequestOrResponse(md protoreflect.MessageDescriptor) bool {
	svc := File_pkg_provider_v1alpha1_provider_proto.Services().ByName("Provider")
	methods := svc.Methods()
	for i := range methods.Len() {
		m := methods.Get(i)
		if m.Input().FullName() == md.FullName() || m.Output().FullName() == md.FullName() {
			return true
		}
	}
	return false
}
