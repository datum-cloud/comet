// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func TestLoadConfig(t *testing.T) {
	path := writeConfig(t, `context: lab
providers:
  reference: bin/comet-provider-reference
  other: comet-provider-other
  absolute: /opt/comet/provider
gnmi:
  certificate: client.crt
  key: /etc/comet/client.key
  caBundle: ca.crt
  username: operator
  passwordFile: password
`)
	dir := filepath.Dir(path)
	t.Setenv(ConfigEnv, "")

	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Context != "lab" || cfg.Path() != path {
		t.Errorf("context = %q, path = %q", cfg.Context, cfg.Path())
	}
	// A relative path is relative to the config file, and a bare name is
	// left for PATH.
	wantProviders := map[string]string{
		"reference": filepath.Join(dir, "bin/comet-provider-reference"),
		"other":     "comet-provider-other",
		"absolute":  "/opt/comet/provider",
	}
	for name, want := range wantProviders {
		if got := cfg.Providers[name]; got != want {
			t.Errorf("providers[%s] = %q, want %q", name, got, want)
		}
	}
	want := GNMICredentials{
		Certificate:  filepath.Join(dir, "client.crt"),
		Key:          "/etc/comet/client.key",
		CABundle:     filepath.Join(dir, "ca.crt"),
		Username:     "operator",
		PasswordFile: filepath.Join(dir, "password"),
	}
	if cfg.GNMI != want {
		t.Errorf("gnmi = %+v, want %+v", cfg.GNMI, want)
	}
}

// A provider written as ./name beside a config file named without a
// directory is a path, not a name to look up on PATH.
func TestLoadConfigInWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.WriteFile("config.yaml", []byte("providers:\n  reference: ./provider\ngnmi:\n  key: client.key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Getwd() // As the OS names it, past any symlink.
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadConfig("config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Providers["reference"], filepath.Join(dir, "provider"); got != want {
		t.Errorf("provider = %q, want %q", got, want)
	}
	if got, want := cfg.GNMI.Key, filepath.Join(dir, "client.key"); got != want {
		t.Errorf("key = %q, want %q", got, want)
	}
}

// A config with an unknown key is refused, at any level.
func TestLoadConfigRefusesUnknownKey(t *testing.T) {
	for name, tt := range map[string]struct{ content, key string }{
		"top level": {"kubeconfig: /tmp/kubeconfig\n", "kubeconfig"},
		"gnmi":      {"gnmi:\n  password: not-a-real-password\n", "password"},
	} {
		t.Run(name, func(t *testing.T) {
			path := writeConfig(t, tt.content)
			_, err := LoadConfig(path)
			if err == nil {
				t.Fatal("LoadConfig accepted an unknown key")
			}
			if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), tt.key) {
				t.Errorf("error = %q, want it to name %s and the key %q", err, path, tt.key)
			}
			if strings.Contains(err.Error(), "not-a-real-password") {
				t.Errorf("error = %q holds a value from the file", err)
			}
		})
	}
}

func TestLoadConfigRefusesSecondDocument(t *testing.T) {
	if _, err := LoadConfig(writeConfig(t, "context: a\n---\ncontext: b\n")); err == nil {
		t.Fatal("LoadConfig accepted two documents")
	}
}

// The environment variable is read, and the flag wins over it.
func TestConfigPathOrder(t *testing.T) {
	fromEnv := writeConfig(t, "context: from-env\n")
	fromFlag := writeConfig(t, "context: from-flag\n")
	t.Setenv(ConfigEnv, fromEnv)

	cfg, err := LoadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Context != "from-env" {
		t.Errorf("without the flag, context = %q, want the file %s names", cfg.Context, ConfigEnv)
	}

	cfg, err = LoadConfig(fromFlag)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Context != "from-flag" {
		t.Errorf("with the flag, context = %q, want the flag's file", cfg.Context)
	}
}

// The same order holds through the root command's --config flag.
func TestConfigFromCommand(t *testing.T) {
	fromEnv := writeConfig(t, "context: from-env\n")
	fromFlag := writeConfig(t, "context: from-flag\n")
	t.Setenv(ConfigEnv, fromEnv)

	for name, tt := range map[string]struct {
		args []string
		want string
	}{
		"environment":     {[]string{"probe"}, "from-env"},
		"flag":            {[]string{"probe", "--config", fromFlag}, "from-flag"},
		"flag before":     {[]string{"--config", fromFlag, "probe"}, "from-flag"},
		"flag with equal": {[]string{"probe", "--config=" + fromFlag}, "from-flag"},
	} {
		t.Run(name, func(t *testing.T) {
			var got string
			root := newRootCommand("v0.0.0")
			root.AddCommand(&cobra.Command{Use: "probe", RunE: func(cmd *cobra.Command, _ []string) error {
				cfg, err := ConfigFromCommand(cmd)
				if err != nil {
					return err
				}
				got = cfg.Context

				return nil
			}})
			root.SetArgs(tt.args)
			if err := root.Execute(); err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("context = %q, want %q", got, tt.want)
			}
		})
	}
}

// Without the flag and the variable, the file is comet/config.yaml under the
// user config directory, and may be missing.
func TestConfigDefaultPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv(ConfigEnv, "")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))

	userDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(userDir, "comet", "config.yaml")
	path, explicit, err := ConfigPath("")
	if err != nil || path != want || explicit {
		t.Fatalf("ConfigPath = %q, %v, %v, want %q, false", path, explicit, err, want)
	}

	cfg, err := LoadConfig("")
	if err != nil {
		t.Fatalf("a missing default file: %v", err)
	}
	if cfg.Path() != want || len(cfg.Providers) != 0 {
		t.Errorf("config = %+v, want an empty one at %s", cfg, want)
	}

	if err := os.MkdirAll(filepath.Dir(want), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(want, []byte("context: default-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = LoadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Context != "default-file" {
		t.Errorf("default file: context = %q", cfg.Context)
	}
}

// A file the flag or the variable names must exist.
func TestLoadConfigMissingNamedFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	t.Setenv(ConfigEnv, "")
	if _, err := LoadConfig(missing); err == nil {
		t.Error("LoadConfig accepted a missing --config file")
	}
	t.Setenv(ConfigEnv, missing)
	if _, err := LoadConfig(""); err == nil {
		t.Errorf("LoadConfig accepted a missing %s file", ConfigEnv)
	}
}

func TestCredentialsNameWhatIsMissing(t *testing.T) {
	for name, tt := range map[string]struct{ content, want string }{
		"no certificate":            {"gnmi:\n  key: k\n  caBundle: c\n", "gnmi.certificate"},
		"no key":                    {"gnmi:\n  certificate: c\n  caBundle: c\n", "gnmi.key"},
		"no CA bundle":              {"gnmi:\n  certificate: c\n  key: k\n", "gnmi.caBundle"},
		"password without username": {"gnmi:\n  certificate: c\n  key: k\n  caBundle: c\n  passwordFile: p\n", "gnmi.passwordFile"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := LoadConfig(writeConfig(t, tt.content))
			if err != nil {
				t.Fatal(err)
			}
			_, err = cfg.credentials()
			if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), cfg.Path()) {
				t.Errorf("error = %v, want it to name %s and the file", err, tt.want)
			}
		})
	}
}

// A key file and a password file that others than the owner can read are
// each refused by name, before either is read.
func TestCredentialsRefusePublicFiles(t *testing.T) {
	for name, file := range map[string]string{"key": "client.key", "password file": "password"} {
		for _, mode := range []os.FileMode{0o640, 0o604, 0o644} {
			t.Run(fmt.Sprintf("%s %04o", name, mode), func(t *testing.T) {
				f := newConnectFixture(t)
				path := filepath.Join(f.dir, file)
				if err := os.Chmod(path, mode); err != nil {
					t.Fatal(err)
				}
				_, err := f.config(t).credentials()
				if err == nil {
					t.Fatalf("credentials accepted %s with mode %04o", file, mode)
				}
				if !strings.Contains(err.Error(), path) {
					t.Errorf("error = %q, want it to name %s", err, path)
				}
				if strings.Contains(err.Error(), testPassword) {
					t.Errorf("error = %q holds the password", err)
				}
			})
		}
	}

	// Files only the owner can use are accepted, whatever the owner's bits.
	t.Run("private", func(t *testing.T) {
		f := newConnectFixture(t)
		for _, file := range []string{"client.key", "password"} {
			if err := os.Chmod(filepath.Join(f.dir, file), 0o400); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := f.config(t).credentials(); err != nil {
			t.Fatal(err)
		}
	})
}
