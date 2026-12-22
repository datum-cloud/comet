// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// ConfigEnv names the config file when --config is not set.
const ConfigEnv = "COMET_CONFIG"

// maxFileBytes bounds the config file and each file it names.
const maxFileBytes = 1 << 20

// Config is the comet CLI's config file.
type Config struct {
	// Context is the kubeconfig context commands read the cluster with.
	// Empty means the kubeconfig's current context.
	Context string `yaml:"context"`

	// Providers maps a provider name, as Platform.spec.provider holds it, to
	// the provider binary to run. A value without a path separator is looked
	// up on PATH.
	Providers map[string]string `yaml:"providers"`

	// GNMI holds the operator's gNMI credentials.
	GNMI GNMICredentials `yaml:"gnmi"`

	// path is the file the config was read from, for error messages.
	path string
}

// GNMICredentials name the files that hold the operator's gNMI credentials.
// Certificate, Key and CABundle are needed to open a session.
type GNMICredentials struct {
	// Certificate and Key are PEM files with the client certificate and its
	// private key.
	Certificate string `yaml:"certificate"`
	Key         string `yaml:"key"`

	// CABundle is a PEM file with the CAs an element's certificate must
	// chain to.
	CABundle string `yaml:"caBundle"`

	// Username is sent with every call when it is set.
	Username string `yaml:"username"`

	// PasswordFile holds the password that goes with Username. One trailing
	// line ending is not part of the password.
	PasswordFile string `yaml:"passwordFile"`
}

// ConfigPath returns the config file to read: flag when it is set, else the
// value of COMET_CONFIG, else comet/config.yaml under the user config
// directory. explicit is false for the last of these, which may be missing.
func ConfigPath(flag string) (path string, explicit bool, err error) {
	if flag != "" {
		return flag, true, nil
	}
	if env := os.Getenv(ConfigEnv); env != "" {
		return env, true, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", false, fmt.Errorf("find the default config file (set --config or %s): %w", ConfigEnv, err)
	}

	return filepath.Join(dir, "comet", "config.yaml"), false, nil
}

// LoadConfig reads the config file that ConfigPath(flag) names. A file named
// by the flag or the environment variable must exist. A missing file at the
// default path gives an empty Config.
func LoadConfig(flag string) (*Config, error) {
	path, explicit, err := ConfigPath(flag)
	if err != nil {
		return nil, err
	}
	raw, err := readBounded(path)
	if errors.Is(err, fs.ErrNotExist) && !explicit {
		return &Config{path: path}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the config file: %w", err)
	}

	cfg := &Config{path: path}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("config file %s: %w", path, err)
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("config file %s: more than one YAML document", path)
	}
	// Absolute, so that ./provider beside a config file in the working
	// directory keeps its path separator and is not looked up on PATH.
	dir, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("config file %s: %w", path, err)
	}
	cfg.resolvePaths(dir)

	return cfg, nil
}

// Path returns the file the config was read from, or would have been.
func (c *Config) Path() string { return c.path }

// resolvePaths makes the relative file names in the config relative to dir,
// the config file's directory as an absolute path. A provider binary without a path separator
// stays as it is, for PATH.
func (c *Config) resolvePaths(dir string) {
	abs := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}

		return filepath.Join(dir, p)
	}
	for name, binary := range c.Providers {
		if strings.ContainsRune(binary, filepath.Separator) {
			c.Providers[name] = abs(binary)
		}
	}
	g := &c.GNMI
	g.Certificate, g.Key, g.CABundle, g.PasswordFile = abs(g.Certificate), abs(g.Key), abs(g.CABundle), abs(g.PasswordFile)
}

// providerBinary returns the binary configured for provider.
func (c *Config) providerBinary(provider string) (string, error) {
	binary := c.Providers[provider]
	if binary == "" {
		return "", fmt.Errorf("no binary for provider %q: add it under providers in %s", provider, c.path)
	}

	return binary, nil
}

// credentials are the loaded gNMI credentials.
type credentials struct {
	certificate tls.Certificate
	rootCAs     *x509.CertPool
	username    string
	password    string
}

// credentials reads the files the config names. Its errors name files, and
// never hold what a file contains.
func (c *Config) credentials() (*credentials, error) {
	g := c.GNMI
	for _, f := range []struct{ key, value string }{
		{"gnmi.certificate", g.Certificate}, {"gnmi.key", g.Key}, {"gnmi.caBundle", g.CABundle},
	} {
		if f.value == "" {
			return nil, fmt.Errorf("%s is not set in %s", f.key, c.path)
		}
	}
	if g.PasswordFile != "" && g.Username == "" {
		return nil, fmt.Errorf("gnmi.passwordFile is set without gnmi.username in %s", c.path)
	}

	private := []string{g.Key}
	if g.PasswordFile != "" {
		private = append(private, g.PasswordFile)
	}
	for _, path := range private {
		if err := checkPrivate(path); err != nil {
			return nil, err
		}
	}

	cert, err := tls.LoadX509KeyPair(g.Certificate, g.Key)
	if err != nil {
		return nil, fmt.Errorf("load the gNMI client certificate %s and key %s: %w", g.Certificate, g.Key, err)
	}
	pem, err := readBounded(g.CABundle)
	if err != nil {
		return nil, fmt.Errorf("read the gNMI CA bundle: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("the gNMI CA bundle %s holds no PEM certificate", g.CABundle)
	}

	creds := &credentials{certificate: cert, rootCAs: pool, username: g.Username}
	if g.PasswordFile != "" {
		password, err := readBounded(g.PasswordFile)
		if err != nil {
			return nil, fmt.Errorf("read the gNMI password file: %w", err)
		}
		creds.password = strings.TrimSuffix(strings.TrimSuffix(string(password), "\n"), "\r")
	}

	return creds, nil
}

// checkPrivate refuses a file that anyone but its owner can read, write or
// execute. A symbolic link is judged by the file it names.
func checkPrivate(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("check the permissions of %s: %w", path, err)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s has mode %04o, which lets others than its owner use it: make it private, for example with chmod 600", path, perm)
	}

	return nil
}

// readBounded reads a regular file of at most maxFileBytes.
func readBounded(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // G304: the operator names this file in their own config or flags
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(raw) > maxFileBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxFileBytes)
	}

	return raw, nil
}
