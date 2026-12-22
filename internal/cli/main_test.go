// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.datum.net/comet/internal/providers/reference"
	"go.datum.net/comet/pkg/gnmitest"
)

const (
	// helperEnv makes the test binary act as a helper process instead of
	// running tests.
	helperEnv = "COMET_CLI_TEST_HELPER"

	// helperExit is a provider binary that exits with status 3 before it
	// serves.
	helperExit = "exit"

	// helperRunner runs the runner on the binary helperBinaryEnv names until
	// it is signalled.
	helperRunner    = "runner"
	helperBinaryEnv = "COMET_CLI_TEST_BINARY"
)

// The reference provider's own names, so a fixture cannot drift from it.
const (
	referencePlatform = reference.Platform
	referenceVersion  = reference.SemanticsVersion
)

func TestMain(m *testing.M) {
	switch os.Getenv(helperEnv) {
	case helperExit:
		_, _ = fmt.Fprintln(os.Stderr, "refusing to serve")
		os.Exit(3)
	case helperRunner:
		os.Exit(runRunnerHelper())
	}

	code := m.Run()
	if referenceDir != "" {
		_ = os.RemoveAll(referenceDir)
	}
	os.Exit(code)
}

// runRunnerHelper starts a provider the way a command does, prints its
// process ID and socket directory, and waits for a signal.
func runRunnerHelper() int {
	ctx, stop := SignalContext(context.Background())
	defer stop()

	p, err := StartProvider(ctx, os.Getenv(helperBinaryEnv))
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)

		return 1
	}
	defer p.Stop()
	_, _ = fmt.Printf("%d %s\n", p.Pid(), p.dir)
	<-ctx.Done()

	return 0
}

var (
	referenceOnce sync.Once
	referenceDir  string
	referencePath string
	errReference  error
)

// referenceBinary builds comet-provider-reference once and returns its path.
func referenceBinary(t *testing.T) string {
	t.Helper()
	referenceOnce.Do(func() {
		gobin, err := exec.LookPath("go")
		if err != nil {
			errReference = fmt.Errorf("go not found on PATH: %w", err)

			return
		}
		referenceDir, errReference = os.MkdirTemp("", "comet-cli-test-")
		if errReference != nil {
			return
		}
		referencePath = filepath.Join(referenceDir, "comet-provider-reference")
		build := exec.Command(gobin, "build", "-o", referencePath, "go.datum.net/comet/cmd/comet-provider-reference")
		if msg, err := build.CombinedOutput(); err != nil {
			errReference = fmt.Errorf("go build: %w\n%s", err, msg)
		}
	})
	if errReference != nil {
		t.Fatal(errReference)
	}

	return referencePath
}

// socketParent makes a short temporary directory the parent of every socket
// directory the test's runners create, and returns it. A Unix socket path is
// bounded at about 100 bytes, which t.TempDir can pass.
func socketParent(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ct")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("TMPDIR", dir)

	return dir
}

// wantNoSocketDir fails unless parent, from socketParent, is empty.
func wantNoSocketDir(t *testing.T, parent string) {
	t.Helper()
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		t.Errorf("%s is left behind in %s", e.Name(), parent)
	}
}

// wantNoConnections fails unless the fake target comes to hold no open
// connection. It waits, because the target sees a connection close after the
// client has closed it.
func wantNoConnections(t *testing.T, target *gnmitest.Target) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for target.Connections() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("target connections = %d, want none", target.Connections())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// wantExited fails unless the process pid has exited and been reaped.
func wantExited(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d is still there (kill -0: %v)", pid, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

const (
	testUsername   = "operator"
	testPassword   = "not-a-real-password"
	testProvider   = "reference"
	testServerName = "element.example.com"

	// testSerial is the serial the fake target reports.
	testSerial = "SN0001"
)

// chassisConfig gives the fake target the one chassis component that carries
// its serial.
const chassisConfig = `{"components": {"component": [{"name": "chassis", "state": {"type": "openconfig-platform-types:CHASSIS"}}]}}`

// connectFixture is a fake gNMI target and a config file whose credentials it
// accepts.
type connectFixture struct {
	target *gnmitest.Target
	host   string
	port   int32

	// configFile names the reference provider's binary under testProvider,
	// and the operator's credentials.
	configFile string
	dir        string
}

// newConnectFixture starts a target that requires the client certificate, username
// and password the config file names. Each option changes the target's config
// before it starts.
func newConnectFixture(t *testing.T, options ...func(*gnmitest.Config)) *connectFixture {
	t.Helper()
	ca, err := gnmitest.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	server, err := ca.Issue("127.0.0.1", testServerName)
	if err != nil {
		t.Fatal(err)
	}
	operator, err := ca.Issue("operator")
	if err != nil {
		t.Fatal(err)
	}
	targetConfig := gnmitest.Config{
		Certificate: server, ClientCAs: ca.Pool(), Username: testUsername, Password: testPassword,
		Serial: testSerial, InitialConfig: []byte(chassisConfig),
	}
	for _, option := range options {
		option(&targetConfig)
	}
	target, err := gnmitest.Start(targetConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(target.Close)

	f := &connectFixture{target: target, dir: t.TempDir()}
	host, port, err := net.SplitHostPort(target.Addr())
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.ParseInt(port, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	f.host, f.port = host, int32(n)

	certPEM, keyPEM := encodeCertificate(t, operator)
	f.write(t, "client.crt", certPEM)
	f.write(t, "client.key", keyPEM)
	f.write(t, "ca.crt", ca.PEM())
	f.write(t, "password", []byte(testPassword+"\n"))
	f.configFile = f.write(t, "config.yaml", fmt.Appendf(nil, `providers:
  %s: %s
gnmi:
  certificate: client.crt
  key: client.key
  caBundle: ca.crt
  username: %s
  passwordFile: password
`, testProvider, referenceBinary(t), testUsername))

	return f
}

// write writes a file under the fixture's directory and returns its path.
func (f *connectFixture) write(t *testing.T, name string, content []byte) string {
	t.Helper()
	path := filepath.Join(f.dir, name)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

// config loads the fixture's config file.
func (f *connectFixture) config(t *testing.T) *Config {
	t.Helper()
	cfg, err := LoadConfig(f.configFile)
	if err != nil {
		t.Fatal(err)
	}

	return cfg
}

// platformFile writes a Platform manifest that names providerPlatform of the
// reference provider and pins semanticsVersion, and returns its path.
func (f *connectFixture) platformFile(t *testing.T, providerPlatform, semanticsVersion string) string {
	t.Helper()

	return f.write(t, "platform.yaml", fmt.Appendf(nil, `apiVersion: comet.datumapis.com/v1alpha1
kind: Platform
metadata:
  name: reference
spec:
  provider: %s
  providerPlatform: %s
  semanticsVersion: %q
  ownedPaths:
    - /interfaces
`, testProvider, providerPlatform, semanticsVersion))
}

func encodeCertificate(t *testing.T, cert tls.Certificate) (certPEM, keyPEM []byte) {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}

	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}
