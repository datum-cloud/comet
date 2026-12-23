// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command comet-provider-reference serves the reference platform provider,
// for comet's tests and as an example for authors of providers. No release
// includes it.
//
// It serves on a Unix socket:
//
//	comet-provider-reference --unix-socket /run/comet/reference.sock
//
// or on TCP with mTLS:
//
//	comet-provider-reference --listen 127.0.0.1:9443 \
//	  --tls-cert server.crt --tls-key server.key --tls-client-ca clients.crt
//
// It prints the address it serves on to stderr once it accepts connections,
// and stops on SIGINT or SIGTERM, removing the socket.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"go.datum.net/comet/internal/buildinfo"
	"go.datum.net/comet/internal/providers/reference"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

const name = "comet-provider-reference"

// version is set at link time by release builds (-X main.version=...).
var version = ""

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

type options struct {
	unixSocket, listen     string
	tlsCert, tlsKey, tlsCA string
	reloadInterval         time.Duration
}

// check refuses anything but one Unix socket, or one TCP address with all of
// its TLS files.
func (o options) check() error {
	tlsFiles := 0
	for _, f := range []string{o.tlsCert, o.tlsKey, o.tlsCA} {
		if f != "" {
			tlsFiles++
		}
	}
	switch {
	case o.reloadInterval <= 0:
		return errors.New("--reload-interval must be positive")
	case (o.unixSocket == "") == (o.listen == ""):
		return errors.New("set one of --unix-socket and --listen")
	case o.unixSocket != "" && tlsFiles > 0:
		return errors.New("the --tls flags are for --listen: a Unix socket is protected by its file permissions")
	case o.listen != "" && tlsFiles != 3:
		return errors.New("--listen needs --tls-cert, --tls-key and --tls-client-ca")
	}
	return nil
}

// run serves until the process is signalled. It returns the process exit
// code: 2 for bad flags, 1 for any other failure.
func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	showVersion := fs.Bool("version", false, "Print the version and exit.")
	var o options
	fs.StringVar(&o.unixSocket, "unix-socket", "", "Serve on a Unix socket at this path. The file must not exist.")
	fs.StringVar(&o.listen, "listen", "", "Serve on this TCP address, with mTLS.")
	fs.StringVar(&o.tlsCert, "tls-cert", "", "PEM file with the server's certificate, for --listen.")
	fs.StringVar(&o.tlsKey, "tls-key", "", "PEM file with the server's private key, for --listen.")
	fs.StringVar(&o.tlsCA, "tls-client-ca", "", "PEM file with the CAs that sign client certificates, for --listen.")
	fs.DurationVar(&o.reloadInterval, "reload-interval", time.Minute, "How often to check the --tls files and serve renewed ones, for --listen.")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "Error: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if *showVersion {
		_, _ = fmt.Fprintf(stdout, "%s version %s\n", name, buildinfo.Version(version))
		return 0
	}
	if err := o.check(); err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: %v\n", err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// After the first signal the default handling is back, so a second one
	// ends a stop that waits on an open call.
	context.AfterFunc(ctx, stop)

	if err := serve(ctx, o, stderr); err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	return 0
}

// swapGrace is how long a stopped server's connections have to finish before
// they are closed.
const swapGrace = 3 * time.Second

// handoff lets one server stop and the next take over the same TCP socket.
// Closing it interrupts the pending Accept, so the stopped server's accept
// loop ends and cannot take a connection meant for its successor, and a
// connection that arrives in between waits in the backlog. Reset clears the
// interruption for the next server.
//
// It also tracks the connections it hands out, and closes those still open
// swapGrace after a close. gRPC does not track a connection until its TLS
// handshake is done, so Stop cannot close one that never handshakes, and the
// stopped server's Serve would wait on it for gRPC's 120 second connection
// timeout while the next server could not start.
type handoff struct {
	*net.TCPListener
	mu    sync.Mutex
	conns map[*trackedConn]struct{}
}

func newHandoff(lis *net.TCPListener) *handoff {
	return &handoff{TCPListener: lis, conns: map[*trackedConn]struct{}{}}
}

func (h *handoff) Accept() (net.Conn, error) {
	c, err := h.TCPListener.Accept()
	if err != nil {
		return nil, err
	}
	t := &trackedConn{Conn: c, h: h}
	h.mu.Lock()
	h.conns[t] = struct{}{}
	h.mu.Unlock()
	return t, nil
}

func (h *handoff) Close() error {
	h.mu.Lock()
	open := make([]*trackedConn, 0, len(h.conns))
	for c := range h.conns {
		open = append(open, c)
	}
	h.mu.Unlock()
	// Only the connections open now belong to the server that is stopping:
	// no other has accepted since, and the next one starts after this one has
	// returned.
	time.AfterFunc(swapGrace, func() {
		for _, c := range open {
			_ = c.Close()
		}
	})
	return h.SetDeadline(time.Unix(1, 0))
}

func (h *handoff) Reset() error { return h.SetDeadline(time.Time{}) }

type trackedConn struct {
	net.Conn
	h *handoff
}

func (c *trackedConn) Close() error {
	c.h.mu.Lock()
	delete(c.h.conns, c)
	c.h.mu.Unlock()
	return c.Conn.Close()
}

func serve(ctx context.Context, o options, stderr io.Writer) error {
	if o.unixSocket != "" {
		lis, err := providerv1alpha1.ListenUnix(o.unixSocket)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stderr, "%s: serving on %s\n", name, lis.Addr())
		return providerv1alpha1.Serve(ctx, lis, reference.New(), nil)
	}

	tlsConfig, fingerprint, err := loadTLS(o)
	if err != nil {
		return err
	}
	var lc net.ListenConfig
	lis, err := lc.Listen(ctx, "tcp", o.listen)
	if err != nil {
		return err
	}
	defer func() { _ = lis.Close() }()
	shared := newHandoff(lis.(*net.TCPListener))
	_, _ = fmt.Fprintf(stderr, "%s: serving on %s\n", name, lis.Addr())
	for {
		if err := shared.Reset(); err != nil {
			return err
		}
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() {
			done <- providerv1alpha1.Serve(runCtx, shared, reference.New(), tlsConfig)
			stop() // a server that failed ends the wait for renewal
		}()
		next, nextFingerprint := waitForRenewal(runCtx, o, fingerprint, stderr)
		stop()
		if err := <-done; err != nil || ctx.Err() != nil {
			return err
		}
		tlsConfig, fingerprint = next, nextFingerprint
		_, _ = fmt.Fprintf(stderr, "%s: serving renewed certificates\n", name)
	}
}

// waitForRenewal returns the TLS config for the files once their content
// differs from fingerprint and loads, or nil when ctx ends first. cert-manager
// renews a certificate by replacing the Secret, and the kubelet swaps the
// mounted files without telling the process, so the files are read again
// every o.reloadInterval. A set that does not load, as while a renewal is
// half written, is tried again at the next check; the provider keeps serving
// its current certificates meanwhile.
func waitForRenewal(ctx context.Context, o options, fingerprint [sha256.Size]byte, stderr io.Writer) (*tls.Config, [sha256.Size]byte) {
	t := time.NewTicker(o.reloadInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, fingerprint
		case <-t.C:
		}
		cfg, fp, err := loadTLS(o)
		switch {
		case err != nil:
			_, _ = fmt.Fprintf(stderr, "%s: keeping the current certificates: %v\n", name, err)
		case fp != fingerprint:
			return cfg, fp
		}
	}
}

// loadTLS reads the three TLS files and returns the config they make with a
// fingerprint of their content.
func loadTLS(o options) (*tls.Config, [sha256.Size]byte, error) {
	var fp [sha256.Size]byte
	certPEM, err := os.ReadFile(o.tlsCert)
	if err != nil {
		return nil, fp, fmt.Errorf("read the server certificate: %w", err)
	}
	keyPEM, err := os.ReadFile(o.tlsKey)
	if err != nil {
		return nil, fp, fmt.Errorf("read the server key: %w", err)
	}
	caPEM, err := os.ReadFile(o.tlsCA)
	if err != nil {
		return nil, fp, fmt.Errorf("read the client CAs: %w", err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fp, fmt.Errorf("load the server certificate: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fp, fmt.Errorf("%s holds no PEM certificate", o.tlsCA)
	}
	cfg, err := providerv1alpha1.ServerTLSConfig(cert, pool)
	if err != nil {
		return nil, fp, err
	}
	h := sha256.New()
	for _, b := range [][]byte{certPEM, keyPEM, caPEM} {
		_, _ = fmt.Fprintf(h, "%d:", len(b))
		_, _ = h.Write(b)
	}
	copy(fp[:], h.Sum(nil))
	return cfg, fp, nil
}
