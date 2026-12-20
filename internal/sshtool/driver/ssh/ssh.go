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
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/scrapli/scrapligo/assets"
	"github.com/scrapli/scrapligo/driver/network"
	"github.com/scrapli/scrapligo/driver/options"
	"github.com/scrapli/scrapligo/platform"
	"github.com/scrapli/scrapligo/response"
	"github.com/scrapli/scrapligo/util"

	"gopkg.in/yaml.v3"

	"go.datum.net/comet/internal/sshtool/driver"
)

// Name is the transport name this package registers.
const Name = "ssh"

// systemSSHConfig is the OpenSSH client's system-wide configuration. Tests
// point it elsewhere so they do not depend on the host's files.
var systemSSHConfig = "/etc/ssh/ssh_config"

// builtinName matches the names of scrapligo's embedded platform definitions.
var builtinName = regexp.MustCompile(`^[a-z0-9_]+$`)

func init() {
	driver.Register(Name, New)
}

type session struct {
	target driver.Target
	// definition is the scrapligo platform definition document. The driver
	// is always built from these bytes, so scrapligo never resolves a name
	// as a file path or URL.
	definition    []byte
	configCommand string
	opts          []util.Option
	d             *network.Driver
	// maxOutput is the byte limit for each command; out enforces it.
	maxOutput int64
	out       *limitedTransport
}

// New validates t and returns an unopened SSH session.
func New(t driver.Target) (driver.Session, error) {
	return newSession(t)
}

func newSession(t driver.Target, extra ...util.Option) (*session, error) {
	definition, configCommand, err := sshPlatform(t.Platform)
	if err != nil {
		return nil, err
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

	s := &session{
		target:        t,
		definition:    definition,
		configCommand: configCommand,
		opts:          append(opts, extra...),
		maxOutput:     maxOutputBytes,
	}

	// Building the driver parses the definition without network I/O, so a
	// bad definition stops the run before any device is contacted.
	if _, err := s.build(); err != nil {
		return nil, err
	}

	return s, nil
}

// sshPlatform returns the scrapligo definition document and configuration
// command for p. A built-in definition is read from scrapligo's embedded
// assets by name; anything else scrapligo would accept as a name, such as a
// path or URL, is rejected.
func sshPlatform(p driver.Platform) ([]byte, string, error) {
	if p.Name == "" {
		return nil, "", errors.New("platform is required")
	}

	ssh := p.SSH
	if ssh == nil {
		return nil, "", fmt.Errorf("platform %q has no ssh settings", p.Name)
	}

	if ssh.ConfigCommand == "" {
		return nil, "", fmt.Errorf("platform %q: config command is required", p.Name)
	}

	if strings.IndexFunc(ssh.ConfigCommand, unicode.IsControl) >= 0 {
		return nil, "", fmt.Errorf("platform %q: config command must not contain control characters", p.Name)
	}

	switch {
	case ssh.ScrapliPlatform != "" && ssh.ScrapliDefinition != nil:
		return nil, "", fmt.Errorf("platform %q: set either a scrapligo platform or a definition, not both", p.Name)
	case ssh.ScrapliDefinition != nil:
		if err := checkDefinition(ssh.ScrapliDefinition); err != nil {
			return nil, "", fmt.Errorf("platform %q: %w", p.Name, err)
		}

		return ssh.ScrapliDefinition, ssh.ConfigCommand, nil
	case ssh.ScrapliPlatform == "":
		return nil, "", fmt.Errorf("platform %q: a scrapligo platform or a definition is required", p.Name)
	}

	if !builtinName.MatchString(ssh.ScrapliPlatform) {
		return nil, "", fmt.Errorf("platform %q: %q is not a scrapligo platform name", p.Name, ssh.ScrapliPlatform)
	}

	def, err := assets.Assets.ReadFile("platforms/" + ssh.ScrapliPlatform + ".yaml")
	if err != nil {
		return nil, "", fmt.Errorf("platform %q: scrapligo has no built-in platform %q", p.Name, ssh.ScrapliPlatform)
	}

	if err := checkDefinition(def); err != nil {
		return nil, "", fmt.Errorf("platform %q: built-in %q: %w", p.Name, ssh.ScrapliPlatform, err)
	}

	return def, ssh.ConfigCommand, nil
}

// checkDefinition rejects a scrapligo definition document that scrapligo
// would panic on or that cannot drive a network CLI: no default platform, a
// privilege level with an invalid pattern or a previous level that is not
// defined, a default privilege level that is not defined, a malformed open or
// close step, or an option outside definitionOptions.
func checkDefinition(b []byte) error {
	var d platform.Definition
	if err := yaml.Unmarshal(b, &d); err != nil {
		return fmt.Errorf("parsing scrapligo definition: %w", err)
	}

	p := d.Default
	if p == nil {
		return errors.New("scrapligo definition has no default platform")
	}

	if p.DriverType != "network" {
		return fmt.Errorf("scrapligo definition driver-type is %q, want \"network\"", p.DriverType)
	}

	if len(p.PrivilegeLevels) == 0 {
		return errors.New("scrapligo definition has no privilege levels")
	}

	names := make(map[string]bool, len(p.PrivilegeLevels))

	for key, l := range p.PrivilegeLevels {
		if l == nil || l.Name == "" {
			return fmt.Errorf("scrapligo definition privilege level %q has no name", key)
		}

		if _, err := regexp.Compile(l.Pattern); err != nil {
			return fmt.Errorf("scrapligo definition privilege level %q pattern: %w", l.Name, err)
		}

		names[l.Name] = true
	}

	for _, l := range p.PrivilegeLevels {
		if l.PreviousPriv != "" && !names[l.PreviousPriv] {
			return fmt.Errorf("scrapligo definition privilege level %q: previous-priv %q is not defined", l.Name, l.PreviousPriv)
		}
	}

	if !names[p.DefaultDesiredPrivilegeLevel] {
		return fmt.Errorf("scrapligo definition default-desired-privilege-level %q is not defined", p.DefaultDesiredPrivilegeLevel)
	}

	steps := []struct {
		key     string
		steps   []map[string]any
		network bool
	}{
		{"on-open", p.OnOpen, false},
		{"on-close", p.OnClose, false},
		{"network-on-open", p.NetworkOnOpen, true},
		{"network-on-close", p.NetworkOnClose, true},
	}

	for _, s := range steps {
		for i, step := range s.steps {
			if err := checkStep(step, s.network, names); err != nil {
				return fmt.Errorf("scrapligo definition %s step %d: %w", s.key, i, err)
			}
		}
	}

	for i, o := range p.Options {
		if o == nil {
			return fmt.Errorf("scrapligo definition option %d is empty", i)
		}

		if err := checkOption(o.Option, o.Value); err != nil {
			return fmt.Errorf("scrapligo definition option %q: %w", o.Option, err)
		}
	}

	return nil
}

// checkStep rejects an open or close step that scrapligo would panic on or
// silently skip: an operation that is missing, not a string or not one
// scrapligo knows, a write without input, a send-command without a command,
// or an acquire-priv target that is not a defined privilege level. Network
// steps run on the connected session, outside build's recover, so they must
// be checked here.
func checkStep(step map[string]any, network bool, levels map[string]bool) error {
	op, ok := step["operation"].(string)
	if !ok {
		return errors.New("operation must be a string")
	}

	switch op {
	case platform.OpChannelReturn:
	case platform.OpChannelWrite:
		if _, ok := step["input"].(string); !ok {
			return fmt.Errorf("%s needs a string input", op)
		}
	case platform.OpAcquirePriv:
		if !network {
			return fmt.Errorf("%s is only valid in network steps", op)
		}

		if t, ok := step["target"]; ok {
			if name, ok := t.(string); !ok || !levels[name] {
				return fmt.Errorf("%s target %v is not a defined privilege level", op, t)
			}
		}
	case platform.OpDriverSendCommand:
		if !network {
			return fmt.Errorf("%s is only valid in network steps", op)
		}

		if _, ok := step["command"].(string); !ok {
			return fmt.Errorf("%s needs a string command", op)
		}
	default:
		return fmt.Errorf("unknown operation %q", op)
	}

	return nil
}

// definitionOptions lists the scrapligo definition options comet accepts,
// each with a check that its value has the type scrapligo asserts (a wrong
// type panics). Options that change how comet connects or authenticates are
// left out, so a definition cannot weaken the session comet builds:
// auth-strict-key turns off host key checking whatever its value,
// auth-bypass skips in-channel authentication, transport-type can replace
// OpenSSH, and transport-system-open-args adds arbitrary ssh arguments.
var definitionOptions = map[string]func(any) error{
	"port":                 isType[int],
	"prompt-pattern":       isPattern,
	"username-pattern":     isPattern,
	"password-pattern":     isPattern,
	"passphrase-pattern":   isPattern,
	"return-char":          isType[string],
	"read-delay":           isType[float64],
	"timeout-ops":          isType[float64],
	"read-size":            isType[int],
	"transport-pty-height": isType[int],
	"transport-pty-width":  isType[int],
}

func checkOption(name string, v any) error {
	check, ok := definitionOptions[name]
	if !ok {
		return errors.New("is not supported in a comet platform definition")
	}

	return check(v)
}

func isType[T any](v any) error {
	if _, ok := v.(T); !ok {
		return fmt.Errorf("value must be a %T, got %T", *new(T), v)
	}

	return nil
}

func isPattern(v any) error {
	s, ok := v.(string)
	if !ok {
		return fmt.Errorf("value must be a string, got %T", v)
	}

	if _, err := regexp.Compile(s); err != nil {
		return fmt.Errorf("value: %w", err)
	}

	return nil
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

// build constructs the scrapligo driver without network I/O. A panic in
// scrapligo while building from a definition checkDefinition accepted is
// returned as an error, so a bad definition fails the run instead of
// crashing it.
func (s *session) build() (d *network.Driver, err error) {
	defer func() {
		if r := recover(); r != nil {
			d, err = nil, fmt.Errorf("platform %q: building driver: scrapligo rejected the definition: %v", s.target.Platform.Name, r)
		}
	}()

	p, err := platform.NewPlatform(s.definition, s.target.Host, s.opts...)
	if err != nil {
		return nil, fmt.Errorf("platform %q: building driver: %w", s.target.Platform.Name, err)
	}

	d, err = p.GetNetworkDriver()
	if err != nil {
		return nil, fmt.Errorf("platform %q: building driver: %w", s.target.Platform.Name, err)
	}

	return d, nil
}

func (s *session) Open() (err error) {
	d, err := s.build()
	if err != nil {
		return err
	}

	out := limitOutput(d.Transport, s.maxOutput)

	// scrapligo runs the definition's open steps on the connected session
	// and panics on some malformed ones. checkDefinition rejects those it
	// knows; anything else is this device's error, and the connection is
	// closed rather than left to the process exit.
	defer func() {
		if r := recover(); r != nil {
			_ = d.Channel.Close()
			err = fmt.Errorf("connecting to %s: platform %q: scrapligo failed running the definition: %v", s.target.Host, s.target.Platform.Name, r)
		}
	}()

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
	out, err := s.RunCommands([]string{s.configCommand})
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
