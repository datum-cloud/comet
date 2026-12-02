// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package ssh implements the "ssh" transport with scrapligo, driving the
// device CLI over the system OpenSSH client. Authentication is left to
// OpenSSH (ssh-agent, default identities, or a key passed with -i); comet never
// reads private keys, and password prompts are disabled.
package ssh

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/scrapli/scrapligo/driver/network"
	"github.com/scrapli/scrapligo/driver/options"
	"github.com/scrapli/scrapligo/platform"
	"github.com/scrapli/scrapligo/response"
	"github.com/scrapli/scrapligo/util"

	"go.datum.net/comet/internal/driver"
)

// Name is the transport name this package registers.
const Name = "ssh"

// systemSSHConfig is the OpenSSH client's system-wide configuration. Tests
// point it elsewhere so they do not depend on the host's files.
var systemSSHConfig = "/etc/ssh/ssh_config"

// platformSpec maps a comet platform to its scrapligo definition and the CLI
// command that prints the running configuration. Supporting another network
// operating system over SSH means adding an entry here.
type platformSpec struct {
	scrapli       string
	configCommand string
}

var platforms = map[string]platformSpec{
	"eos":   {scrapli: "arista_eos", configCommand: "show running-config"},
	"junos": {scrapli: "juniper_junos", configCommand: "show configuration"},
}

func init() {
	driver.Register(Name, New)
}

// Platforms returns the platform names this transport supports, sorted.
func Platforms() []string {
	names := make([]string, 0, len(platforms))
	for n := range platforms {
		names = append(names, n)
	}

	sort.Strings(names)

	return names
}

type session struct {
	target driver.Target
	spec   platformSpec
	opts   []util.Option
	d      *network.Driver
	// maxOutput is the byte limit for each command; out enforces it.
	maxOutput int64
	out       *limitedTransport
}

// New validates t and returns an unopened SSH session.
func New(t driver.Target) (driver.Session, error) {
	return newSession(t)
}

func newSession(t driver.Target, extra ...util.Option) (*session, error) {
	spec, ok := platforms[t.Platform]
	if !ok {
		return nil, fmt.Errorf(
			"platform %q is not supported by the ssh transport (supported: %s)",
			t.Platform, strings.Join(Platforms(), ", "),
		)
	}

	if err := checkArg("host", t.Host); err != nil {
		return nil, err
	}

	if err := checkArg("username", t.Username); err != nil {
		return nil, err
	}

	// OpenSSH takes ConnectTimeout and ServerAliveInterval in whole seconds,
	// and scrapligo truncates, so a shorter timeout would disable both.
	if t.Timeout < time.Second {
		return nil, fmt.Errorf("timeout must be at least 1s, got %s", t.Timeout)
	}

	// Key and agent authentication only: fail instead of waiting at a
	// password prompt.
	sshArgs := []string{"-o", "BatchMode=yes"}

	if t.SSHKeyFile != "" {
		key, err := localFile("ssh key", t.SSHKeyFile)
		if err != nil {
			return nil, err
		}

		// Passed to OpenSSH rather than scrapligo's private key option, which
		// reads and parses the key itself and so rejects passphrase-protected
		// keys even when ssh-agent holds them.
		sshArgs = append(sshArgs, "-i", key)
	}

	opts := []util.Option{
		options.WithAuthUsername(t.Username),
		options.WithTimeoutSocket(t.Timeout),
		options.WithTimeoutOps(t.Timeout),
		// Appends to the system transport's arguments; pass a single slice.
		options.WithSystemTransportOpenArgs(sshArgs),
	}

	if t.Port != 0 {
		opts = append(opts, options.WithPort(t.Port))
	}

	if t.SSHConfigFile != "" {
		cfg, err := localFile("ssh config", t.SSHConfigFile)
		if err != nil {
			return nil, err
		}

		opts = append(opts, options.WithSSHConfigFile(cfg))
	} else if ok, err := regularFile(systemSSHConfig); err != nil {
		// Only a missing system config falls back to no config; one that
		// exists but cannot be inspected would silently drop system policy.
		return nil, fmt.Errorf("system ssh config: %w; fix access to it, or choose a config with --ssh-config", err)
	} else if ok {
		// Without a config file scrapligo passes "-F /dev/null", and any -F
		// stops OpenSSH reading the system configuration, which is where
		// system-wide policy such as crypto policies is included. Name it
		// explicitly; the user's ~/.ssh/config stays opt-in. Options passed
		// with -o, such as BatchMode and StrictHostKeyChecking, take
		// precedence over it.
		if err := checkSystemConfig(systemSSHConfig); err != nil {
			return nil, err
		}

		opts = append(opts, options.WithSSHConfigFile(systemSSHConfig))
	}

	if t.InsecureIgnoreHostKey {
		opts = append(opts, options.WithAuthNoStrictKey())
	}

	return &session{
		target:    t,
		spec:      spec,
		opts:      append(opts, extra...),
		maxOutput: maxOutputBytes,
	}, nil
}

// checkArg rejects values that OpenSSH would misread when passed on its
// command line: empty values, a leading "-" (parsed as an option, since the
// host is passed before the options), and whitespace or control characters.
func checkArg(field, v string) error {
	if v == "" {
		return fmt.Errorf("%s is required", field)
	}

	if strings.HasPrefix(v, "-") {
		return fmt.Errorf("%s %q must not start with \"-\"", field, v)
	}

	if strings.IndexFunc(v, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return fmt.Errorf("%s %q must not contain whitespace or control characters", field, v)
	}

	return nil
}

// localFile expands a leading "~" to the user's home directory, makes the path
// absolute, and checks that it names a regular file. It does not read the
// file. kind names the file in errors.
func localFile(kind, p string) (string, error) {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expanding %s path %q: %w", kind, p, err)
		}

		p = filepath.Join(home, p[1:])
	}

	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("%s %q: %w", kind, p, err)
	}

	fi, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("%s %q: %w", kind, abs, err)
	}

	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s %q is not a regular file", kind, abs)
	}

	return abs, nil
}

// regularFile reports whether p names a regular file, following symlinks. A
// missing file is (false, nil); any other failure to inspect p is an error, so
// callers cannot mistake an unreadable file for an absent one.
func regularFile(p string) (bool, error) {
	fi, err := os.Stat(p) //nolint:gosec // G703: p is the system ssh config or a file it includes, which OpenSSH reads anyway.
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	return fi.Mode().IsRegular(), nil
}

func (s *session) build() (*network.Driver, error) {
	p, err := platform.NewPlatform(s.spec.scrapli, s.target.Host, s.opts...)
	if err != nil {
		return nil, fmt.Errorf("building %s driver: %w", s.target.Platform, err)
	}

	d, err := p.GetNetworkDriver()
	if err != nil {
		return nil, fmt.Errorf("building %s driver: %w", s.target.Platform, err)
	}

	return d, nil
}

func (s *session) Open() error {
	d, err := s.build()
	if err != nil {
		return err
	}

	out := limitOutput(d.Transport, s.maxOutput)

	if err := d.Open(); err != nil {
		return fmt.Errorf("connecting to %s: %w", s.target.Host, err)
	}

	s.d = d
	s.out = out

	return nil
}

func (s *session) Close() error {
	if s.d == nil {
		return nil
	}

	err := s.d.Close()
	s.d = nil
	s.out = nil

	return err
}

func (s *session) GetConfig() (string, error) {
	out, err := s.RunCommands([]string{s.spec.configCommand})
	if err != nil {
		return "", err
	}

	return out[0].Result, nil
}

func (s *session) RunCommands(cmds []string) ([]driver.Output, error) {
	if s.d == nil {
		return nil, fmt.Errorf("session is not open")
	}

	out := make([]driver.Output, 0, len(cmds))

	for _, c := range cmds {
		s.out.reset()

		r, err := s.d.SendCommand(c)
		if err != nil {
			return out, fmt.Errorf("running %q: %w", c, err)
		}

		if r.Failed != nil {
			return out, fmt.Errorf("running %q: %w", c, commandFailed(r.Failed))
		}

		out = append(out, driver.Output{Command: c, Result: r.Result})
	}

	return out, nil
}

// commandFailed reports a command the device rejected. It names only the
// failure string that matched, never the command's output: scrapligo's own
// error message includes the full output, which can hold configuration
// secrets and terminal escape sequences.
func commandFailed(err error) error {
	var oe *response.OperationError
	if errors.As(err, &oe) {
		return fmt.Errorf("device reported %q", oe.ErrorString)
	}

	return errors.New("device reported a failure")
}
