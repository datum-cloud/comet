// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.datum.net/comet/pkg/gnmitest"
)

func TestFlags(t *testing.T) {
	for name, tc := range map[string]struct {
		args     []string
		wantCode int
		wantOut  string
		wantErr  string
	}{
		"version":        {args: []string{"--version"}, wantOut: "comet-gnmitest version "},
		"no files":       {args: nil, wantCode: 2, wantErr: "--tls-cert, --tls-key and --client-ca are required"},
		"no config":      {args: []string{"--tls-cert=a", "--tls-key=b", "--client-ca=c"}, wantCode: 2, wantErr: "--config is required"},
		"extra argument": {args: []string{"extra"}, wantCode: 2, wantErr: `unexpected argument "extra"`},
	} {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := run(tc.args, &stdout, &stderr); code != tc.wantCode {
				t.Errorf("exit code = %d, want %d (stderr %q)", code, tc.wantCode, stderr.String())
			}
			if !strings.Contains(stdout.String(), tc.wantOut) {
				t.Errorf("stdout = %q, want it to contain %q", stdout.String(), tc.wantOut)
			}
			if !strings.Contains(stderr.String(), tc.wantErr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tc.wantErr)
			}
		})
	}
}

// writePEM writes the CA's certificate and a server certificate with its key.
func writePEM(t *testing.T, dir string) (certFile, keyFile, caFile string) {
	t.Helper()
	ca, err := gnmitest.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.Issue("fake-element")
	if err != nil {
		t.Fatal(err)
	}
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile, caFile = filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"), filepath.Join(dir, "ca.crt")
	for file, data := range map[string][]byte{
		certFile: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}),
		keyFile:  pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}),
		caFile:   ca.PEM(),
	} {
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return certFile, keyFile, caFile
}

// The config file's environment variables expand, so a pod can name its own
// address in the element's config.
func TestTargetExpandsConfig(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile, caFile := writePEM(t, dir)
	configFile := filepath.Join(dir, "config.json")
	if err := os.WriteFile(configFile, []byte(`{"address": "${TEST_POD_IP}"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_POD_IP", "192.0.2.7")

	cfg, err := target(options{
		listen: "127.0.0.1:0", tlsCert: certFile, tlsKey: keyFile, clientCA: caFile, config: configFile,
		serial: "SN1", model: "m", softwareVersion: "1.0",
	})
	if err != nil {
		t.Fatal(err)
	}
	tgt, err := gnmitest.Start(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tgt.Close)

	var tree map[string]string
	if err := json.Unmarshal(tgt.TreeJSON(), &tree); err != nil {
		t.Fatal(err)
	}
	if tree["address"] != "192.0.2.7" {
		t.Errorf("config = %v, want the address expanded", tree)
	}
}

func TestTargetRefusesBadFiles(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile, caFile := writePEM(t, dir)
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, o := range map[string]options{
		"no certificate":  {tlsCert: empty, tlsKey: keyFile, clientCA: caFile, config: caFile},
		"empty client CA": {tlsCert: certFile, tlsKey: keyFile, clientCA: empty, config: caFile},
		"no config":       {tlsCert: certFile, tlsKey: keyFile, clientCA: caFile, config: filepath.Join(dir, "missing")},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := target(o); err == nil {
				t.Error("target succeeded, want an error")
			}
		})
	}
}
