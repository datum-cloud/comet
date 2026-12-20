// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package providerv1alpha1

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// testCA is a certificate authority made up for one test.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

var serial int64

func newTestCA(t *testing.T, name string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial++
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{cert: cert, key: key, pool: pool}
}

// issue returns a leaf certificate for localhost, for server or client use.
func (ca *testCA) issue(t *testing.T, name string, usage x509.ExtKeyUsage) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial++
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: name},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// serve runs impl on lis until the test ends, and reports Serve's error.
func serve(t *testing.T, lis net.Listener, tlsConfig *tls.Config) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, lis, &fakeProvider{payload: testPayload()}, tlsConfig) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
}

func describe(t *testing.T, c *Client) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	resp, err := c.Describe(ctx, &DescribeRequest{})
	if err == nil && len(resp.GetDeclarations()) != 1 {
		t.Errorf("Describe returned %d declarations, want 1", len(resp.GetDeclarations()))
	}
	return err
}

func TestDescribeOverUnixSocket(t *testing.T) {
	// A short directory: socket paths are limited to about 100 bytes.
	dir, err := os.MkdirTemp("", "prov")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "p.sock")

	lis, err := ListenUnix(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("socket mode = %v (%v), want 0600", fi.Mode().Perm(), err)
	}
	if _, err := ListenUnix(path); !errors.Is(err, os.ErrExist) {
		t.Errorf("ListenUnix on an existing socket: got %v, want ErrExist", err)
	}
	serve(t, lis, nil)

	c, err := Dial("unix://"+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := describe(t, c); err != nil {
		t.Fatalf("Describe over a Unix socket: %v", err)
	}
}

func TestDescribeOverMTLS(t *testing.T) {
	ca := newTestCA(t, "test-ca")
	serverCert := ca.issue(t, "provider", x509.ExtKeyUsageServerAuth)
	clientCert := ca.issue(t, "agent", x509.ExtKeyUsageClientAuth)
	rogue := newTestCA(t, "untrusted-ca")
	rogueCert := rogue.issue(t, "agent", x509.ExtKeyUsageClientAuth)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serve(t, lis, must(t)(ServerTLSConfig(serverCert, ca.pool)))
	target := lis.Addr().String()

	t.Run("trusted client", func(t *testing.T) {
		c, err := Dial(target, must(t)(ClientTLSConfig(clientCert, ca.pool, "localhost")))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		if err := describe(t, c); err != nil {
			t.Fatalf("Describe over mTLS: %v", err)
		}
	})

	t.Run("client from an untrusted CA", func(t *testing.T) {
		c, err := Dial(target, must(t)(ClientTLSConfig(rogueCert, ca.pool, "localhost")))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		err = describe(t, c)
		if err == nil {
			t.Fatal("Describe succeeded with a client certificate from an untrusted CA")
		}
		if code := status.Code(err); code != codes.Unavailable {
			t.Errorf("Describe error code = %v (%v), want Unavailable", code, err)
		}
	})
}

// must fails the test on a TLS helper's error.
func must(t *testing.T) func(*tls.Config, error) *tls.Config {
	return func(cfg *tls.Config, err error) *tls.Config {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
}

func TestTLSHelpersRefuseMissingCAs(t *testing.T) {
	ca := newTestCA(t, "test-ca")
	cert := ca.issue(t, "provider", x509.ExtKeyUsageServerAuth)
	for name, pool := range map[string]*x509.CertPool{"nil": nil, "empty": x509.NewCertPool()} {
		if _, err := ServerTLSConfig(cert, pool); err == nil {
			t.Errorf("ServerTLSConfig with %s client CAs: no error", name)
		}
		if _, err := ClientTLSConfig(cert, pool, "localhost"); err == nil {
			t.Errorf("ClientTLSConfig with %s root CAs: no error", name)
		}
	}
}

func TestServeRefusesWeakConfig(t *testing.T) {
	ca := newTestCA(t, "test-ca")
	serverCert := ca.issue(t, "provider", x509.ExtKeyUsageServerAuth)
	weaken := func(f func(*tls.Config)) *tls.Config {
		cfg := must(t)(ServerTLSConfig(serverCert, ca.pool))
		f(cfg)
		return cfg
	}
	for name, cfg := range map[string]*tls.Config{
		"no TLS":                       nil,
		"client certificates optional": weaken(func(c *tls.Config) { c.ClientAuth = tls.VerifyClientCertIfGiven }),
		"nil client CAs":               weaken(func(c *tls.Config) { c.ClientCAs = nil }),
		"empty client CAs":             weaken(func(c *tls.Config) { c.ClientCAs = x509.NewCertPool() }),
		"GetConfigForClient set": weaken(func(c *tls.Config) {
			c.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) { return nil, nil }
		}),
	} {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		if err := Serve(t.Context(), lis, &fakeProvider{}, cfg); err == nil {
			t.Errorf("%s: Serve on TCP returned nil, want an error", name)
		}
		_ = lis.Close()
	}
}

func TestDialRefusesWeakConfig(t *testing.T) {
	ca := newTestCA(t, "test-ca")
	clientCert := ca.issue(t, "agent", x509.ExtKeyUsageClientAuth)
	weaken := func(f func(*tls.Config)) *tls.Config {
		cfg := must(t)(ClientTLSConfig(clientCert, ca.pool, "localhost"))
		f(cfg)
		return cfg
	}
	for name, cfg := range map[string]*tls.Config{
		"no TLS":                nil,
		"no client certificate": weaken(func(c *tls.Config) { c.Certificates = nil }),
		"nil root CAs":          weaken(func(c *tls.Config) { c.RootCAs = nil }),
		"empty root CAs":        weaken(func(c *tls.Config) { c.RootCAs = x509.NewCertPool() }),
		"InsecureSkipVerify":    weaken(func(c *tls.Config) { c.InsecureSkipVerify = true }),
	} {
		if c, err := Dial("127.0.0.1:1", cfg); err == nil {
			_ = c.Close()
			t.Errorf("%s: Dial over TCP returned no error", name)
		}
	}
	if _, err := Dial("unix:///tmp/p.sock", must(t)(ClientTLSConfig(clientCert, ca.pool, "localhost"))); err == nil {
		t.Error("Dial to a Unix socket with a TLS config returned no error")
	}
}
