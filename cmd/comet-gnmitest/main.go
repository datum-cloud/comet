// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command comet-gnmitest serves the fake gNMI target of pkg/gnmitest, for the
// CI job that installs comet in a kind cluster. It is a test tool. No release
// includes it.
//
//	comet-gnmitest --listen :9339 \
//	  --tls-cert server.crt --tls-key server.key --client-ca clients.crt \
//	  --config config.json --serial SN0001 --software-version 1.0
//
// The config file holds the target's JSON config tree. Environment variables
// in it are expanded ($POD_IP or ${POD_IP}), so a pod can name its own address
// as the element's management address. It prints the address it serves on to
// stderr, and stops on SIGINT or SIGTERM.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"go.datum.net/comet/internal/buildinfo"
	"go.datum.net/comet/pkg/gnmitest"
)

const name = "comet-gnmitest"

// version is set at link time by builds that set it (-X main.version=...).
var version = ""

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

type options struct {
	listen                         string
	tlsCert, tlsKey, clientCA      string
	config                         string
	serial, model, softwareVersion string
}

func (o options) check() error {
	switch {
	case o.tlsCert == "" || o.tlsKey == "" || o.clientCA == "":
		return errors.New("--tls-cert, --tls-key and --client-ca are required")
	case o.config == "":
		return errors.New("--config is required")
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
	fs.StringVar(&o.listen, "listen", ":9339", "Serve gNMI on this TCP address.")
	fs.StringVar(&o.tlsCert, "tls-cert", "", "PEM file with the server's certificate.")
	fs.StringVar(&o.tlsKey, "tls-key", "", "PEM file with the server's private key.")
	fs.StringVar(&o.clientCA, "client-ca", "", "PEM file with the CAs that sign client certificates.")
	fs.StringVar(&o.config, "config", "", "JSON file with the config tree. Environment variables in it are expanded.")
	fs.StringVar(&o.serial, "serial", "", "Chassis serial number to report.")
	fs.StringVar(&o.model, "model", "", "Chassis model to report.")
	fs.StringVar(&o.softwareVersion, "software-version", "", "Software version to report.")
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
	if err := serve(ctx, o, stderr); err != nil {
		_, _ = fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}
	return 0
}

func serve(ctx context.Context, o options, stderr io.Writer) error {
	cfg, err := target(o)
	if err != nil {
		return err
	}
	t, err := gnmitest.Start(cfg)
	if err != nil {
		return err
	}
	defer t.Close()
	_, _ = fmt.Fprintf(stderr, "%s: serving on %s\n", name, t.Addr())
	<-ctx.Done()
	return nil
}

// target reads the files o names into the fake target's configuration.
func target(o options) (gnmitest.Config, error) {
	cert, err := tls.LoadX509KeyPair(o.tlsCert, o.tlsKey)
	if err != nil {
		return gnmitest.Config{}, fmt.Errorf("loading the server certificate: %w", err)
	}
	caPEM, err := os.ReadFile(o.clientCA)
	if err != nil {
		return gnmitest.Config{}, fmt.Errorf("reading --client-ca: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return gnmitest.Config{}, fmt.Errorf("--client-ca %s holds no certificate", o.clientCA)
	}
	tree, err := os.ReadFile(o.config)
	if err != nil {
		return gnmitest.Config{}, fmt.Errorf("reading --config: %w", err)
	}

	return gnmitest.Config{
		ListenAddress:   o.listen,
		Certificate:     cert,
		ClientCAs:       pool,
		Serial:          o.serial,
		Model:           o.model,
		SoftwareVersion: o.softwareVersion,
		InitialConfig:   []byte(os.ExpandEnv(string(tree))),
	}, nil
}
