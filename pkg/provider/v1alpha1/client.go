// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package providerv1alpha1

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// Client calls a provider and validates every response: a response carrying
// a payload whose transport is not gNMI is refused with an error naming the
// transport, wrapping [ErrUnsupportedTransport]. It implements
// [ProviderClient].
type Client struct {
	rpc  ProviderClient
	conn *grpc.ClientConn
}

var _ ProviderClient = (*Client)(nil)

// NewClient returns a Client over an existing connection, such as an
// in-process one in a test. Closing the Client does not close cc.
func NewClient(cc grpc.ClientConnInterface) *Client {
	return &Client{rpc: NewProviderClient(cc)}
}

// Dial returns a Client for the provider at target, without connecting yet.
//
// A target of the form unix:///path/to/socket (or unix:relative/path) is a
// Unix socket, and tlsConfig must be nil: the socket's file permissions are
// its access control. Any other target is a gRPC TCP target such as
// host:port, and tlsConfig is required and must hold a client certificate,
// as [ClientTLSConfig] builds, so the connection is mTLS.
//
// opts are passed to [grpc.NewClient] after the transport credentials.
func Dial(target string, tlsConfig *tls.Config, opts ...grpc.DialOption) (*Client, error) {
	var creds credentials.TransportCredentials
	if strings.HasPrefix(target, "unix:") {
		if tlsConfig != nil {
			return nil, fmt.Errorf("dial %s: a Unix socket takes no TLS config", target)
		}
		creds = insecure.NewCredentials()
	} else {
		if tlsConfig == nil {
			return nil, fmt.Errorf("dial %s: TCP needs an mTLS config", target)
		}
		if len(tlsConfig.Certificates) == 0 && tlsConfig.GetClientCertificate == nil {
			return nil, fmt.Errorf("dial %s: the TLS config has no client certificate", target)
		}
		creds = credentials.NewTLS(tlsConfig)
	}
	conn, err := grpc.NewClient(target, append([]grpc.DialOption{grpc.WithTransportCredentials(creds)}, opts...)...)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", target, err)
	}
	return &Client{rpc: NewProviderClient(conn), conn: conn}, nil
}

// Close closes the connection Dial opened. It does nothing for a Client
// from NewClient.
func (c *Client) Close() error {
	if c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// Describe calls Describe and validates the response.
func (c *Client) Describe(ctx context.Context, in *DescribeRequest, opts ...grpc.CallOption) (*DescribeResponse, error) {
	return checked(c.rpc.Describe(ctx, in, opts...))
}

// Compile calls Compile and validates the response.
func (c *Client) Compile(ctx context.Context, in *CompileRequest, opts ...grpc.CallOption) (*CompileResponse, error) {
	return checked(c.rpc.Compile(ctx, in, opts...))
}

// Import calls Import and validates the response.
func (c *Client) Import(ctx context.Context, in *ImportRequest, opts ...grpc.CallOption) (*ImportResponse, error) {
	return checked(c.rpc.Import(ctx, in, opts...))
}

// Normalize calls Normalize and validates the response.
func (c *Client) Normalize(ctx context.Context, in *NormalizeRequest, opts ...grpc.CallOption) (*NormalizeResponse, error) {
	return checked(c.rpc.Normalize(ctx, in, opts...))
}

// ErrInvalidResponse wraps every error from validating a provider's
// response.
var ErrInvalidResponse = errors.New("invalid provider response")

func checked[T any](resp T, err error) (T, error) {
	if err != nil {
		return resp, err
	}
	if err := validateResponse(resp); err != nil {
		var zero T
		return zero, fmt.Errorf("%w: %w", ErrInvalidResponse, err)
	}
	return resp, nil
}
