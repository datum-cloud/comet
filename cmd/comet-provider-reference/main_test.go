// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// runAsCommand makes the test binary act as the command, so the tests signal
// a real process.
const runAsCommand = "COMET_PROVIDER_REFERENCE_TEST_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runAsCommand) != "" {
		main()
	}
	os.Exit(m.Run())
}

// start runs the command and returns it with the address it says it serves
// on.
func start(t *testing.T, args ...string) (*exec.Cmd, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(), runAsCommand+"=1")
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	line, err := bufio.NewReader(stderr).ReadString('\n')
	if err != nil {
		t.Fatalf("read stderr: %v (got %q)", err, line)
	}
	_, addr, ok := strings.Cut(strings.TrimSpace(line), "serving on ")
	if !ok {
		t.Fatalf("stderr = %q, want the address served on", line)
	}
	return cmd, addr
}

func describe(t *testing.T, target string, tlsConfig *tls.Config) error {
	t.Helper()
	c, err := providerv1alpha1.Dial(target, tlsConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	resp, err := c.Describe(ctx, &providerv1alpha1.DescribeRequest{})
	if err == nil && len(resp.GetDeclarations()) != 1 {
		t.Errorf("Describe returned %d declarations, want 1", len(resp.GetDeclarations()))
	}
	return err
}

func TestServeUnixSocket(t *testing.T) {
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			socket := filepath.Join(t.TempDir(), "p.sock")
			cmd, addr := start(t, "--unix-socket", socket)
			if addr != socket {
				t.Errorf("serves on %q, want %q", addr, socket)
			}
			if err := describe(t, "unix://"+socket, nil); err != nil {
				t.Errorf("Describe: %v", err)
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err != nil {
				t.Errorf("after %v: %v, want exit status 0", sig, err)
			}
			if _, err := os.Stat(socket); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("socket after exit: %v, want it gone", err)
			}
		})
	}
}

func TestServeTCP(t *testing.T) {
	dir := t.TempDir()
	ca, caKey := newCert(t, nil, nil)
	server, serverKey := newCert(t, ca, caKey)
	client, clientKey := newCert(t, ca, caKey)
	stranger, strangerKey := newCert(t, nil, nil)
	keyDER, err := x509.MarshalPKCS8PrivateKey(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, kind string, der []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	_, addr := start(t, "--listen", "127.0.0.1:0",
		"--tls-cert", write("server.crt", "CERTIFICATE", server.Raw),
		"--tls-key", write("server.key", "PRIVATE KEY", keyDER),
		"--tls-client-ca", write("ca.crt", "CERTIFICATE", ca.Raw))

	roots := x509.NewCertPool()
	roots.AddCert(ca)
	dialWith := func(cert *x509.Certificate, key *ecdsa.PrivateKey) error {
		cfg, err := providerv1alpha1.ClientTLSConfig(tls.Certificate{Certificate: [][]byte{cert.Raw}, PrivateKey: key}, roots, "localhost")
		if err != nil {
			t.Fatal(err)
		}
		return describe(t, addr, cfg)
	}
	if err := dialWith(client, clientKey); err != nil {
		t.Errorf("Describe over mTLS: %v", err)
	}
	if err := dialWith(stranger, strangerKey); err == nil {
		t.Error("Describe with a certificate from another CA succeeded")
	}
}

// TestServeRenewedFiles replaces the certificate, key and client CA files, as
// cert-manager does on renewal, and expects the running provider to serve the
// new certificate and trust the new CA without a restart.
func TestServeRenewedFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name, kind string, der []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	issue := func() (ca, server, client *x509.Certificate, serverKey, clientKey *ecdsa.PrivateKey) {
		ca, caKey := newCert(t, nil, nil)
		server, serverKey = newCert(t, ca, caKey)
		client, clientKey = newCert(t, ca, caKey)
		return ca, server, client, serverKey, clientKey
	}
	install := func(ca, server *x509.Certificate, serverKey *ecdsa.PrivateKey) {
		keyDER, err := x509.MarshalPKCS8PrivateKey(serverKey)
		if err != nil {
			t.Fatal(err)
		}
		write("server.crt", "CERTIFICATE", server.Raw)
		write("server.key", "PRIVATE KEY", keyDER)
		write("ca.crt", "CERTIFICATE", ca.Raw)
	}
	dialWith := func(ca, client *x509.Certificate, clientKey *ecdsa.PrivateKey, addr string) error {
		roots := x509.NewCertPool()
		roots.AddCert(ca)
		cfg, err := providerv1alpha1.ClientTLSConfig(tls.Certificate{Certificate: [][]byte{client.Raw}, PrivateKey: clientKey}, roots, "localhost")
		if err != nil {
			t.Fatal(err)
		}
		return describe(t, addr, cfg)
	}

	ca1, server1, client1, serverKey1, clientKey1 := issue()
	install(ca1, server1, serverKey1)
	_, addr := start(t, "--listen", "127.0.0.1:0", "--reload-interval", "50ms",
		"--tls-cert", filepath.Join(dir, "server.crt"),
		"--tls-key", filepath.Join(dir, "server.key"),
		"--tls-client-ca", filepath.Join(dir, "ca.crt"))
	if err := dialWith(ca1, client1, clientKey1, addr); err != nil {
		t.Fatalf("Describe before the renewal: %v", err)
	}

	// A connection that never starts its handshake. gRPC does not track it, so
	// stopping the old server cannot close it, and the old server's Serve
	// waits on it for the 120 second connection timeout. Without the swap
	// closing it, the provider could not answer for two minutes after the
	// renewal, and the 15 second limit below would be missed.
	stalled, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stalled.Close() })

	// A half-written renewal (the new certificate with the old key) must not
	// stop the provider serving.
	ca2, server2, client2, serverKey2, clientKey2 := issue()
	write("server.crt", "CERTIFICATE", server2.Raw)
	time.Sleep(200 * time.Millisecond)
	if err := dialWith(ca1, client1, clientKey1, addr); err != nil {
		t.Fatalf("Describe during a half-written renewal: %v", err)
	}

	install(ca2, server2, serverKey2)
	deadline := time.Now().Add(15 * time.Second)
	for {
		err := dialWith(ca2, client2, clientKey2, addr)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Describe with the renewed CA: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := dialWith(ca1, client1, clientKey1, addr); err == nil {
		t.Error("Describe with the old CA still succeeds after the renewal")
	}
}

// newCert returns a certificate signed by the parent, or a self-signed CA
// with no parent.
func newCert(t *testing.T, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: serial.String()},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	if parent == nil {
		tmpl.IsCA, tmpl.BasicConstraintsValid, tmpl.KeyUsage = true, true, x509.KeyUsageCertSign
		parent, parentKey = tmpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &key.PublicKey, parentKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func TestBadFlags(t *testing.T) {
	for name, args := range map[string][]string{
		"no address":         {},
		"two addresses":      {"--unix-socket", "p.sock", "--listen", "127.0.0.1:0"},
		"TCP without TLS":    {"--listen", "127.0.0.1:0"},
		"TCP without the CA": {"--listen", "127.0.0.1:0", "--tls-cert", "a", "--tls-key", "b"},
		"TLS on a socket":    {"--unix-socket", "p.sock", "--tls-cert", "a"},
		"argument":           {"--unix-socket", "p.sock", "extra"},
		"unknown flag":       {"--insecure"},
	} {
		var stderr strings.Builder
		if code := run(args, io.Discard, &stderr); code != 2 || stderr.Len() == 0 {
			t.Errorf("%s: exit code %d with stderr %q, want 2 with a message", name, code, stderr.String())
		}
	}
}

func TestSocketExists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.sock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"--unix-socket", path}, io.Discard, io.Discard); code != 1 {
		t.Errorf("exit code %d, want 1", code)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the file that was there: %v, want it kept", err)
	}
}
