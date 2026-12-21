// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmitest

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
)

func TestCredentialsRequired(t *testing.T) {
	f := start(t, Config{Username: "user", Password: "pass"})
	with := func(password string) context.Context {
		return metadata.AppendToOutgoingContext(ctx(t), "username", "user", "password", password)
	}
	if _, err := f.client.Capabilities(with("pass"), &gpb.CapabilityRequest{}); err != nil {
		t.Errorf("the right password: %v", err)
	}
	_, err := f.client.Capabilities(with("other"), &gpb.CapabilityRequest{})
	wantCode(t, err, codes.Unauthenticated)
	_, err = f.client.Get(ctx(t), &gpb.GetRequest{})
	wantCode(t, err, codes.Unauthenticated)
	stream, err := f.client.Subscribe(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	_, err = stream.Recv()
	wantCode(t, err, codes.Unauthenticated)
	if got := len(f.target.GetRequests()); got != 0 {
		t.Errorf("%d Gets recorded, want none from a refused caller", got)
	}
}

func TestGetRequests(t *testing.T) {
	f := start(t, Config{})
	for _, path := range []string{descPath, "/no/such/path"} {
		_, _ = f.client.Get(ctx(t), &gpb.GetRequest{Path: []*gpb.Path{MustParsePath(path)}, Encoding: gpb.Encoding_JSON})
	}
	if got := len(f.target.GetRequests()); got != 2 {
		t.Errorf("%d Gets recorded, want 2, the refused one included", got)
	}
}

func TestDropConnections(t *testing.T) {
	f := start(t, Config{})
	// A plain TLS connection, because gRPC's client may move a call to a new
	// connection by itself.
	conn, err := tls.Dial("tcp", f.target.Addr(), &tls.Config{
		RootCAs: f.ca.Pool(), ServerName: "localhost", NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS12,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); f.target.Connections() != 1; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections, want 1", f.target.Connections())
		}
	}
	f.target.DropConnections()
	if _, err := io.Copy(io.Discard, conn); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("the connection is still open")
	}
	if got := f.target.Connections(); got != 0 {
		t.Errorf("%d connections after the drop, want none", got)
	}
	// The target accepts a new one.
	if _, err := f.client.Capabilities(ctx(t), &gpb.CapabilityRequest{}); err != nil {
		t.Errorf("after the drop: %v", err)
	}
}

func TestCAPEM(t *testing.T) {
	ca, err := NewCA()
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca.PEM()) || !pool.Equal(ca.Pool()) {
		t.Error("the PEM bundle does not hold the CA")
	}
	if bytes.Contains(ca.PEM(), []byte("PRIVATE")) {
		t.Error("the PEM bundle holds a private key")
	}
}
