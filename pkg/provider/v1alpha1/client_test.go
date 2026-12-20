// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package providerv1alpha1

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

// fakeProvider answers every call with a fixed payload.
type fakeProvider struct {
	UnimplementedProviderServer
	payload *Payload
}

func (f *fakeProvider) Describe(context.Context, *DescribeRequest) (*DescribeResponse, error) {
	d := testDeclaration()
	d.UnusedPort.Payload = f.payload
	return &DescribeResponse{Declarations: []*Declaration{d}}, nil
}

func (f *fakeProvider) Compile(context.Context, *CompileRequest) (*CompileResponse, error) {
	return &CompileResponse{Payload: f.payload}, nil
}

func (f *fakeProvider) Import(context.Context, *ImportRequest) (*ImportResponse, error) {
	return &ImportResponse{Resources: []*Resource{testResource()}, RefusedLeaves: f.payload}, nil
}

func (f *fakeProvider) Normalize(context.Context, *NormalizeRequest) (*NormalizeResponse, error) {
	return &NormalizeResponse{Payload: f.payload}, nil
}

// inProcessClient serves impl over an in-memory connection.
func inProcessClient(t *testing.T, impl ProviderServer) *Client {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	RegisterProviderServer(srv, impl)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///provider",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return NewClient(conn)
}

// call runs one RPC by name and returns its error.
func call(ctx context.Context, c *Client, rpc string) error {
	var err error
	switch rpc {
	case "Describe":
		_, err = c.Describe(ctx, &DescribeRequest{})
	case "Compile":
		_, err = c.Compile(ctx, &CompileRequest{Target: testTarget()})
	case "Import":
		_, err = c.Import(ctx, &ImportRequest{Target: testTarget(), Payload: testPayload()})
	case "Normalize":
		_, err = c.Normalize(ctx, &NormalizeRequest{Target: testTarget(), Payload: testPayload()})
	}
	return err
}

func TestClientRefusesOtherTransports(t *testing.T) {
	// "netconf" stands for any transport a later contract might add; the
	// "" case is a provider that forgot the tag.
	for _, transport := range []string{"netconf", "x-private", ""} {
		payload := &Payload{Transport: transport}
		c := inProcessClient(t, &fakeProvider{payload: payload})
		for _, rpc := range []string{"Compile", "Import", "Normalize", "Describe"} {
			err := call(t.Context(), c, rpc)
			if err == nil {
				t.Errorf("%s with transport %q: no error", rpc, transport)
				continue
			}
			if !errors.Is(err, ErrUnsupportedTransport) || !errors.Is(err, ErrInvalidResponse) {
				t.Errorf("%s with transport %q: error %v does not wrap ErrUnsupportedTransport and ErrInvalidResponse", rpc, transport, err)
			}
			if !strings.Contains(err.Error(), `"`+transport+`"`) {
				t.Errorf("%s with transport %q: error %q does not name the transport", rpc, transport, err)
			}
		}
	}
}

func TestClientRefusesTaggedPayloadWithoutBody(t *testing.T) {
	c := inProcessClient(t, &fakeProvider{payload: &Payload{Transport: TransportGNMI}})
	for _, rpc := range []string{"Compile", "Import", "Normalize", "Describe"} {
		if err := call(t.Context(), c, rpc); !errors.Is(err, ErrInvalidResponse) {
			t.Errorf("%s: got %v, want ErrInvalidResponse", rpc, err)
		}
	}
}

func TestClientAcceptsGNMI(t *testing.T) {
	for _, payload := range []*Payload{testPayload(), nil} {
		c := inProcessClient(t, &fakeProvider{payload: payload})
		for _, rpc := range []string{"Compile", "Import", "Normalize", "Describe"} {
			if err := call(t.Context(), c, rpc); err != nil {
				t.Errorf("%s with payload %v: %v", rpc, payload, err)
			}
		}
		resp, err := c.Compile(t.Context(), &CompileRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(resp.GetPayload(), payload) {
			t.Errorf("Compile payload = %v, want %v", resp.GetPayload(), payload)
		}
	}
}
