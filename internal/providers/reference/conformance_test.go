// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package reference

import (
	"context"
	"net"
	"testing"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"go.datum.net/comet/pkg/platformtest"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

func newClient(t *testing.T) providerv1alpha1.ProviderClient {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	providerv1alpha1.RegisterProviderServer(srv, New())
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufconn",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return providerv1alpha1.NewClient(conn)
}

func TestConformance(t *testing.T) {
	platformtest.Run(t, newClient(t), "testdata/conformance", map[string][]*gnmi.Path{
		Platform: platformtest.MustParsePaths("/interfaces/interface[name=mgmt0]"),
	})
}
