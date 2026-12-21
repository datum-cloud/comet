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
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"syscall"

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

func serve(ctx context.Context, o options, stderr io.Writer) error {
	lis, tlsConfig, err := listen(ctx, o)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stderr, "%s: serving on %s\n", name, lis.Addr())
	return providerv1alpha1.Serve(ctx, lis, reference.New(), tlsConfig)
}

func listen(ctx context.Context, o options) (net.Listener, *tls.Config, error) {
	if o.unixSocket != "" {
		lis, err := providerv1alpha1.ListenUnix(o.unixSocket)
		return lis, nil, err
	}
	cert, err := tls.LoadX509KeyPair(o.tlsCert, o.tlsKey)
	if err != nil {
		return nil, nil, fmt.Errorf("load the server certificate: %w", err)
	}
	pem, err := os.ReadFile(o.tlsCA)
	if err != nil {
		return nil, nil, fmt.Errorf("read the client CAs: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, nil, fmt.Errorf("%s holds no PEM certificate", o.tlsCA)
	}
	tlsConfig, err := providerv1alpha1.ServerTLSConfig(cert, pool)
	if err != nil {
		return nil, nil, err
	}
	var lc net.ListenConfig
	lis, err := lc.Listen(ctx, "tcp", o.listen)
	return lis, tlsConfig, err
}
