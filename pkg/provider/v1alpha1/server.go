// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package providerv1alpha1

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

// gracefulStopTimeout is how long Serve lets open connections and calls finish
// after ctx is done before it closes them. A connection that never starts its
// handshake would otherwise hold the stop for gRPC's connection timeout, 120
// seconds.
const gracefulStopTimeout = 5 * time.Second

// Serve registers impl on a gRPC server and serves it on lis until ctx is
// done, then stops gracefully, closing what is still open after
// gracefulStopTimeout, and returns nil.
//
// On a Unix socket listener tlsConfig must be nil: the socket's file
// permissions are its access control (see [ListenUnix]). On any other
// listener tlsConfig is required, as [ServerTLSConfig] builds: it must
// require and verify client certificates against a non-empty ClientCAs, and
// must not set GetConfigForClient. So every connection is mTLS, and a CA
// bundle that failed to load stops the provider instead of trusting the
// system roots.
//
// opts are passed to [grpc.NewServer] after the transport credentials.
func Serve(ctx context.Context, lis net.Listener, impl ProviderServer, tlsConfig *tls.Config, opts ...grpc.ServerOption) error {
	if lis.Addr().Network() == "unix" {
		if tlsConfig != nil {
			return errors.New("serve: a Unix socket takes no TLS config")
		}
	} else {
		if err := checkServerTLS(tlsConfig); err != nil {
			return fmt.Errorf("serve on %s: %w", lis.Addr(), err)
		}
		opts = append([]grpc.ServerOption{grpc.Creds(credentials.NewTLS(tlsConfig))}, opts...)
	}
	srv := grpc.NewServer(opts...)
	RegisterProviderServer(srv, impl)

	stopped := make(chan struct{})
	defer close(stopped)
	go func() {
		select {
		case <-ctx.Done():
			graceful := make(chan struct{})
			go func() {
				srv.GracefulStop()
				close(graceful)
			}()
			timer := time.NewTimer(gracefulStopTimeout)
			defer timer.Stop()
			select {
			case <-graceful:
			case <-timer.C:
				srv.Stop()
			}
		case <-stopped:
		}
	}()
	if err := srv.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		return fmt.Errorf("serve on %s: %w", lis.Addr(), err)
	}
	return nil
}

// ListenUnix listens on a Unix socket at path that only the current user
// can connect to. It refuses to replace an existing file, so a stale socket
// must be removed by the caller. The socket file is removed when the
// listener is closed.
func ListenUnix(path string) (net.Listener, error) {
	if _, err := os.Lstat(path); err == nil {
		return nil, fmt.Errorf("listen on %s: %w", path, fs.ErrExist)
	}
	// net.Listen creates the socket under the process umask, and the chmod
	// below narrows it to 0600. A peer connecting in between still needs
	// search permission on the socket's directory, so callers should put
	// the socket in a directory only the current user can enter.
	lis, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = lis.Close()
		return nil, fmt.Errorf("listen on %s: %w", path, err)
	}
	return lis, nil
}
