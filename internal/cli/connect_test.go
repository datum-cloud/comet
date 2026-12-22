// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/pflag"

	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// noKubeconfig points every place a kubeconfig is looked for at nothing.
func noKubeconfig(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("KUBECONFIG", filepath.Join(home, "no-kubeconfig"))
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
}

// Connecting by flags opens a session on the fake target with no kubeconfig
// present.
func TestConnectByFlags(t *testing.T) {
	f := newConnectFixture(t)
	parent := socketParent(t)
	noKubeconfig(t)

	conn, cleanup, err := Connect(t.Context(), f.config(t), Target{
		Addresses:    []string{f.host},
		Port:         f.port,
		PlatformFile: f.platformFile(t, referencePlatform, referenceVersion),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	if got := f.target.Connections(); got != 1 {
		t.Errorf("target connections = %d, want 1", got)
	}
	if conn.Element != nil {
		t.Errorf("element = %v, want none for an element reached by flags", conn.Element.Name)
	}
	if conn.Platform.Spec.ProviderPlatform != referencePlatform || conn.Declaration.GetName() != referencePlatform {
		t.Errorf("platform = %q, declaration = %q, want %q", conn.Platform.Spec.ProviderPlatform, conn.Declaration.GetName(), referencePlatform)
	}
	// The provider client is the running binary's.
	if _, err := conn.Provider.Describe(t.Context(), &providerv1alpha1.DescribeRequest{}); err != nil {
		t.Errorf("describe through the connection's provider client: %v", err)
	}

	cleanup()
	wantNoSocketDir(t, parent)
	select {
	case <-conn.Session.Done():
	default:
		t.Error("the session is open after cleanup")
	}
}

// Connecting by flags with an expected serial that the element does not
// report fails naming both serials. With the serial it reports, and with
// none, it connects.
func TestConnectByFlagsSerial(t *testing.T) {
	f := newConnectFixture(t)
	parent := socketParent(t)
	noKubeconfig(t)
	target := Target{Addresses: []string{f.host}, Port: f.port, PlatformFile: f.platformFile(t, referencePlatform, referenceVersion)}

	t.Run("another serial", func(t *testing.T) {
		target := target
		target.Serial = "SN0002"
		_, _, err := Connect(t.Context(), f.config(t), target)
		if err == nil {
			t.Fatal("Connect returned a session to an element that reports another serial")
		}
		for _, want := range []string{`"` + testSerial + `"`, `"SN0002"`} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want it to name serial %s", err, want)
			}
		}
		wantConnections(t, f.target, 0)
		wantNoSocketDir(t, parent)
	})

	for name, serial := range map[string]string{"matching serial": testSerial, "no serial": ""} {
		t.Run(name, func(t *testing.T) {
			target := target
			target.Serial = serial
			_, cleanup, err := Connect(t.Context(), f.config(t), target)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			if got := f.target.Connections(); got != 1 {
				t.Errorf("target connections = %d, want 1", got)
			}
			cleanup()
			wantConnections(t, f.target, 0)
			wantNoSocketDir(t, parent)
		})
	}
}

// The serial flag is registered beside the address flag, and belongs to an
// element reached by flags.
func TestSerialFlag(t *testing.T) {
	var target Target
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	target.AddFlags(fs)
	if err := fs.Parse([]string{"--serial", testSerial}); err != nil {
		t.Fatal(err)
	}
	if target.Serial != testSerial {
		t.Errorf("serial = %q, want %q", target.Serial, testSerial)
	}
	target.Element = "leaf-1"
	_, _, err := Connect(t.Context(), &Config{}, target)
	if err == nil || !strings.Contains(err.Error(), "--address") {
		t.Errorf("error = %v, want --serial alone to need --address", err)
	}
}

// The TLS server name flag is the name the element's certificate must carry.
func TestConnectByFlagsServerName(t *testing.T) {
	f := newConnectFixture(t)
	socketParent(t)
	noKubeconfig(t)
	target := Target{Addresses: []string{f.host}, Port: f.port, PlatformFile: f.platformFile(t, referencePlatform, referenceVersion)}

	target.TLSServerName = testServerName
	_, cleanup, err := Connect(t.Context(), f.config(t), target)
	if err != nil {
		t.Fatalf("with the name the certificate carries: %v", err)
	}
	cleanup()

	target.TLSServerName = "other.example.com"
	if _, _, err := Connect(t.Context(), f.config(t), target); err == nil {
		t.Fatal("Connect accepted a certificate without the TLS server name")
	}
}

// With a Platform that names another semantics version, the call fails naming
// both versions, and the fake target reports no connection.
func TestConnectRefusesOtherSemanticsVersion(t *testing.T) {
	f := newConnectFixture(t)
	parent := socketParent(t)
	noKubeconfig(t)
	const pinned = "0.0.1-other"

	_, _, err := Connect(t.Context(), f.config(t), Target{
		Addresses:    []string{f.host},
		Port:         f.port,
		PlatformFile: f.platformFile(t, referencePlatform, pinned),
	})
	if err == nil {
		t.Fatal("Connect accepted a provider with another semantics version")
	}
	for _, want := range []string{pinned, referenceVersion} {
		if !strings.Contains(err.Error(), `"`+want+`"`) {
			t.Errorf("error = %q, want it to name version %q", err, want)
		}
	}
	if got := f.target.Connections(); got != 0 {
		t.Errorf("target connections = %d, want none", got)
	}
	wantNoSocketDir(t, parent)
}

// A provider that makes no declaration for the platform is refused too,
// before any gNMI connection.
func TestConnectRefusesUndeclaredPlatform(t *testing.T) {
	f := newConnectFixture(t)
	parent := socketParent(t)
	noKubeconfig(t)

	_, _, err := Connect(t.Context(), f.config(t), Target{
		Addresses:    []string{f.host},
		Port:         f.port,
		PlatformFile: f.platformFile(t, "undeclared-os", referenceVersion),
	})
	if err == nil || !strings.Contains(err.Error(), `"undeclared-os"`) {
		t.Fatalf("error = %v, want it to name the undeclared platform", err)
	}
	if got := f.target.Connections(); got != 0 {
		t.Errorf("target connections = %d, want none", got)
	}
	wantNoSocketDir(t, parent)
}

// A provider with no binary in the config fails naming the provider.
func TestConnectProviderWithoutBinary(t *testing.T) {
	f := newConnectFixture(t)
	parent := socketParent(t)
	noKubeconfig(t)
	cfg := f.config(t)
	delete(cfg.Providers, testProvider)

	_, _, err := Connect(t.Context(), cfg, Target{
		Addresses:    []string{f.host},
		Port:         f.port,
		PlatformFile: f.platformFile(t, referencePlatform, referenceVersion),
	})
	if err == nil || !strings.Contains(err.Error(), `provider "`+testProvider+`"`) || !strings.Contains(err.Error(), cfg.Path()) {
		t.Fatalf("error = %v, want it to name the provider and the config file", err)
	}
	if got := f.target.Connections(); got != 0 {
		t.Errorf("target connections = %d, want none", got)
	}
	wantNoSocketDir(t, parent)
}

// The flags for an element outside a cluster go together.
func TestConnectByFlagsNeedsBoth(t *testing.T) {
	f := newConnectFixture(t)
	noKubeconfig(t)
	for name, target := range map[string]Target{
		"address only":       {Addresses: []string{f.host}},
		"platform file only": {PlatformFile: f.platformFile(t, referencePlatform, referenceVersion)},
		"port only":          {Element: "leaf-1", Port: f.port},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Connect(t.Context(), f.config(t), target)
			if err == nil || !strings.Contains(err.Error(), "--address") || !strings.Contains(err.Error(), "--platform-file") {
				t.Errorf("error = %v, want it to name both flags", err)
			}
		})
	}
}

func TestReadPlatformRefuses(t *testing.T) {
	f := newConnectFixture(t)
	for name, content := range map[string]string{
		"another kind":  "apiVersion: comet.datumapis.com/v1alpha1\nkind: NetworkElement\nmetadata:\n  name: a\n",
		"unknown field": "apiVersion: comet.datumapis.com/v1alpha1\nkind: Platform\nspec:\n  provider: a\n  providerPlatform: b\n  semanticsVersion: c\n  vendor: d\n",
		"no provider":   "apiVersion: comet.datumapis.com/v1alpha1\nkind: Platform\nspec:\n  providerPlatform: b\n  semanticsVersion: c\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := f.write(t, "bad-platform.yaml", []byte(content))
			if _, err := readPlatform(path); err == nil || !strings.Contains(err.Error(), path) {
				t.Errorf("error = %v, want a refusal that names the file", err)
			}
		})
	}
}

// The CLI package links neither the agent nor Galactic nor the SSH tool.
func TestDependencies(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("go not found on PATH: %v", err)
	}
	out, err := exec.Command(gobin, "list", "-deps", ".").Output()
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}
	for _, pkg := range strings.Fields(string(out)) {
		for _, banned := range []string{
			"go.datum.net/comet/internal/agent",
			"go.datum.net/comet/internal/galactic",
			"go.datum.net/galactic",
			"go.datum.net/comet/internal/sshtool",
			"github.com/scrapli/scrapligo",
		} {
			if pkg == banned || strings.HasPrefix(pkg, banned+"/") {
				t.Errorf("internal/cli depends on %s", pkg)
			}
		}
	}
}
