// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package ssh

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/scrapli/scrapligo/assets"
	"github.com/scrapli/scrapligo/driver/options"
	"github.com/scrapli/scrapligo/transport"

	"go.datum.net/comet/internal/sshtool/driver"
)

// exampleDefinition is the repository's example scrapligo definition. The
// recorded sessions in testdata follow its prompts and on-open commands, so
// the tests also prove the example works.
var exampleDefinition = sync.OnceValue(func() []byte {
	b, err := os.ReadFile("../../../../examples/platform-definition.example.yaml")
	if err != nil {
		panic(err)
	}

	return b
})

// target returns a valid target on a platform defined by the example
// definition, with "show running-config" as its config command.
func target() driver.Target {
	return driver.Target{
		Name: "dev",
		Host: "192.0.2.1",
		Platform: driver.Platform{
			Name: "test-os",
			SSH: &driver.SSHPlatform{
				ScrapliDefinition: exampleDefinition(),
				ConfigCommand:     "show running-config",
			},
		},
		Transport: Name,
		Username:  "admin",
		Timeout:   2 * time.Second,
	}
}

// replay opens a session for tgt whose transport replays a recorded device
// session from fixture instead of connecting over SSH.
func replay(t *testing.T, tgt driver.Target, fixture string) *session {
	t.Helper()

	s, err := newSession(
		tgt,
		options.WithTransportType(transport.FileTransport),
		options.WithFileTransportFile("testdata/"+fixture),
	)
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}

	if err := s.Open(); err != nil {
		t.Fatalf("Open: %v", err)
	}

	t.Cleanup(func() { _ = s.Close() })

	return s
}

func TestGetConfig(t *testing.T) {
	cases := []struct {
		name, fixture, configCommand string
		want                         []string
		notWant                      string
	}{
		{
			name:          "escalates to privileged",
			fixture:       "config.txt",
			configCommand: "show running-config",
			want:          []string{"hostname leaf1", "interface port1", "end"},
			notWant:       "leaf1#",
		},
		{
			name:          "already privileged",
			fixture:       "privileged.txt",
			configCommand: "show configuration",
			want:          []string{"system host-name r1"},
			notWant:       "r1#",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tgt := target()
			tgt.Platform.SSH.ConfigCommand = tc.configCommand

			cfg, err := replay(t, tgt, tc.fixture).GetConfig()
			if err != nil {
				t.Fatalf("GetConfig: %v", err)
			}

			for _, w := range tc.want {
				if !strings.Contains(cfg, w) {
					t.Errorf("config missing %q:\n%s", w, cfg)
				}
			}

			if strings.Contains(cfg, tc.notWant) {
				t.Errorf("config contains prompt %q:\n%s", tc.notWant, cfg)
			}
		})
	}
}

func TestRunCommandsDeviceError(t *testing.T) {
	out, err := replay(t, target(), "invalid.txt").RunCommands([]string{"show bogus"})
	if err == nil || !strings.Contains(err.Error(), "Invalid input") {
		t.Fatalf("RunCommands error = %v, want device error", err)
	}

	if len(out) != 0 {
		t.Fatalf("RunCommands returned output for a failed command: %+v", out)
	}
}

// A rejected command's error names the matched failure string but none of the
// device output, which can hold secrets and terminal escape sequences.
func TestRunCommandsDeviceErrorOmitsOutput(t *testing.T) {
	_, err := replay(t, target(), "invalid-output.txt").RunCommands([]string{"show bogus"})
	if err == nil {
		t.Fatal("RunCommands succeeded, want device error")
	}

	msg := err.Error()

	if want := `running "show bogus": device reported "% Invalid input"`; msg != want {
		t.Errorf("error = %q, want %q", msg, want)
	}

	if strings.Contains(msg, "fixture-secret") || strings.ContainsRune(msg, '\x1b') {
		t.Errorf("error includes device output: %q", msg)
	}
}

func TestNewRejectsInvalidTargets(t *testing.T) {
	cases := map[string]func(*driver.Target){
		"missing host":       func(t *driver.Target) { t.Host = "" },
		"missing username":   func(t *driver.Target) { t.Username = "" },
		"zero timeout":       func(t *driver.Target) { t.Timeout = 0 },
		"sub-second timeout": func(t *driver.Target) { t.Timeout = 500 * time.Millisecond },
		"host as option":     func(t *driver.Target) { t.Host = "-oProxyCommand=touch x" },
		"host with space":    func(t *driver.Target) { t.Host = "192.0.2.1 -v" },
		"username as option": func(t *driver.Target) { t.Username = "-v" },
		"username with tab":  func(t *driver.Target) { t.Username = "ops\tx" },
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			tgt := target()
			mutate(&tgt)

			if _, err := New(tgt); err == nil {
				t.Fatal("New succeeded, want error")
			}
		})
	}
}

// A platform the transport cannot use is rejected without network I/O, for
// the reason the error names.
func TestNewRejectsBadPlatforms(t *testing.T) {
	cases := map[string]struct {
		mutate func(*driver.Target)
		want   string
	}{
		"no platform":         {func(t *driver.Target) { t.Platform = driver.Platform{} }, "platform is required"},
		"no ssh settings":     {func(t *driver.Target) { t.Platform.SSH = nil }, "no ssh settings"},
		"no config command":   {func(t *driver.Target) { t.Platform.SSH.ConfigCommand = "" }, "config command is required"},
		"config cmd newline":  {func(t *driver.Target) { t.Platform.SSH.ConfigCommand = "show\nrun" }, "control characters"},
		"both definitions":    {func(t *driver.Target) { t.Platform.SSH.ScrapliPlatform = "x" }, "not both"},
		"no definition":       {func(t *driver.Target) { t.Platform.SSH.ScrapliDefinition = nil }, "is required"},
		"builtin as path":     {builtin("../../go.mod"), "not a scrapligo platform name"},
		"builtin as URL":      {builtin("https://192.0.2.1/x.yaml"), "not a scrapligo platform name"},
		"unknown builtin":     {builtin("no_such_platform"), "no built-in platform"},
		"definition not yaml": {func(t *driver.Target) { t.Platform.SSH.ScrapliDefinition = []byte("{") }, "parsing scrapligo definition"},
		"definition without default": {
			func(t *driver.Target) { t.Platform.SSH.ScrapliDefinition = []byte("platform-type: x\n") },
			"no default platform",
		},
		"generic definition": {
			func(t *driver.Target) { t.Platform.SSH.ScrapliDefinition = []byte("default: {driver-type: generic}\n") },
			`want "network"`,
		},
		"no privilege levels": {definition(""), "no privilege levels"},
		"bad prompt pattern": {definition(`
  privilege-levels: {p: {name: p, pattern: "("}}
  default-desired-privilege-level: p`), "pattern"},
		"undefined previous level": {definition(`
  privilege-levels: {p: {name: p, pattern: "#", previous-priv: missing}}
  default-desired-privilege-level: p`), `previous-priv "missing"`},
		"undefined default level": {definition(`
  privilege-levels: {p: {name: p, pattern: "#"}}
  default-desired-privilege-level: missing`), "default-desired-privilege-level"},
		"unnamed level": {definition(`
  privilege-levels: {p: {pattern: "#"}}
  default-desired-privilege-level: p`), "has no name"},
		"step without operation": {
			definition(levels + "\n  network-on-open: [{op: acquire-priv}]"),
			"network-on-open step 0: operation must be a string",
		},
		"step with non-string operation": {
			definition(levels + "\n  network-on-close: [{operation: 1}]"),
			"network-on-close step 0: operation must be a string",
		},
		"unknown operation": {
			definition(levels + "\n  network-on-open: [{operation: channel.return}, {operation: reboot}]"),
			`step 1: unknown operation "reboot"`,
		},
		"write without input": {
			definition(levels + "\n  network-on-close: [{operation: channel.write}]"),
			"needs a string input",
		},
		"send-command without command": {
			definition(levels + "\n  network-on-open: [{operation: driver.send-command, input: x}]"),
			"needs a string command",
		},
		"acquire-priv undefined target": {
			definition(levels + "\n  network-on-open: [{operation: acquire-priv, target: missing}]"),
			"is not a defined privilege level",
		},
		"network step in generic on-open": {
			definition(levels + "\n  on-open: [{operation: acquire-priv}]"),
			"on-open step 0: acquire-priv is only valid in network steps",
		},
		"generic step without operation": {
			definition(levels + "\n  on-close: [{}]"),
			"on-close step 0: operation must be a string",
		},
		"auth-strict-key true":  {option("auth-strict-key", "true"), `option "auth-strict-key": is not supported`},
		"auth-strict-key false": {option("auth-strict-key", "false"), `option "auth-strict-key": is not supported`},
		"auth-bypass":           {option("auth-bypass", "true"), `option "auth-bypass": is not supported`},
		"transport-type":        {option("transport-type", "telnet"), `option "transport-type": is not supported`},
		"transport open args": {
			option("transport-system-open-args", "[-o, ProxyCommand=x]"),
			`option "transport-system-open-args": is not supported`,
		},
		"unknown option":       {option("no-such-option", "1"), `option "no-such-option": is not supported`},
		"port not an int":      {option("port", "abc"), `option "port": value must be a int`},
		"read-delay as int":    {option("read-delay", "1"), `option "read-delay": value must be a float64`},
		"bad option pattern":   {option("prompt-pattern", `"("`), `option "prompt-pattern": value`},
		"option without value": {definition(levels + "\n  options: [{option: return-char}]"), "value must be a string"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			tgt := target()
			tc.mutate(&tgt)

			_, err := New(tgt)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("New error = %v, want containing %q", err, tc.want)
			}
		})
	}
}

// A scrapligo panic while building a driver is returned as an error. The
// definition bypasses checkDefinition, which would reject it first.
func TestBuildRecoversScrapligoPanic(t *testing.T) {
	s := &session{
		target: target(),
		definition: []byte(`default:
  driver-type: network
  privilege-levels: {p: {name: p, pattern: "#", previous-priv: missing}}
  default-desired-privilege-level: p
`),
	}

	if _, err := s.build(); err == nil || !strings.Contains(err.Error(), "scrapligo rejected the definition") {
		t.Fatalf("build error = %v, want recovered panic", err)
	}
}

// levels is default-platform YAML for one valid privilege level, for
// definitions that test other keys.
const levels = `
  privilege-levels: {p: {name: p, pattern: "#"}}
  default-desired-privilege-level: p`

// option returns a target mutation whose definition sets one scrapligo option
// to value, given as YAML.
func option(name, value string) func(*driver.Target) {
	return definition(levels + "\n  options: [{option: " + name + ", value: " + value + "}]")
}

// Options that only tune how comet reads the device are accepted.
func TestNewAcceptsDefinitionOptions(t *testing.T) {
	tgt := target()
	definition(levels + `
  options:
    - {option: port, value: 2222}
    - {option: prompt-pattern, value: '#\s?$'}
    - {option: return-char, value: "\n"}
    - {option: read-delay, value: 0.5}
    - {option: timeout-ops, value: 30.0}
    - {option: transport-pty-width, value: 511}`)(&tgt)

	if _, err := New(tgt); err != nil {
		t.Fatalf("New: %v", err)
	}
}

// New builds the driver, so a definition that scrapligo cannot build from
// fails validation even when checkDefinition accepts it.
func TestNewBuildsDriver(t *testing.T) {
	panicking := func(any) error { panic("option rejected") }

	_, err := newSession(target(), panicking)
	if err == nil || !strings.Contains(err.Error(), "scrapligo rejected the definition: option rejected") {
		t.Fatalf("newSession error = %v, want the build failure", err)
	}
}

// A scrapligo panic while running the definition's open steps on a
// connected session is returned as Open's error. The definition bypasses
// checkDefinition, which would reject it first.
func TestOpenRecoversScrapligoPanic(t *testing.T) {
	s, err := newSession(
		target(),
		options.WithTransportType(transport.FileTransport),
		options.WithFileTransportFile("testdata/privileged.txt"),
	)
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}

	s.definition = []byte(`default:
  driver-type: network
  privilege-levels: {p: {name: p, pattern: "#"}}
  default-desired-privilege-level: p
  network-on-open: [{op: acquire-priv}]
`)

	err = s.Open()
	if err == nil || !strings.Contains(err.Error(), "scrapligo failed running the definition") {
		t.Fatalf("Open error = %v, want recovered panic", err)
	}

	if s.d != nil {
		t.Error("session is marked open after a failed Open")
	}
}

// definition returns a target mutation whose definition is a network
// platform with the given extra default-platform YAML.
func definition(extra string) func(*driver.Target) {
	return func(t *driver.Target) {
		t.Platform.SSH.ScrapliDefinition = []byte("default:\n  driver-type: network" + extra + "\n")
	}
}

// builtin returns a target mutation that names a scrapligo built-in platform
// in place of the example definition.
func builtin(name string) func(*driver.Target) {
	return func(t *driver.Target) {
		t.Platform.SSH.ScrapliDefinition = nil
		t.Platform.SSH.ScrapliPlatform = name
	}
}

// Every platform definition embedded in scrapligo can be named as a
// built-in, by its file name without ".yaml". scrapligo's own "example" file
// is incomplete (a previous-priv that is not defined) and must be rejected
// rather than panic.
func TestBuiltinPlatforms(t *testing.T) {
	entries, err := fs.ReadDir(assets.Assets, "platforms")
	if err != nil || len(entries) == 0 {
		t.Fatalf("reading scrapligo's embedded platforms: %v (%d entries)", err, len(entries))
	}

	for _, e := range entries {
		name := strings.TrimSuffix(e.Name(), ".yaml")

		t.Run(name, func(t *testing.T) {
			tgt := target()
			builtin(name)(&tgt)

			_, err := newSession(tgt)
			if name == "example" {
				if err == nil || !strings.Contains(err.Error(), "previous-priv") {
					t.Fatalf("newSession error = %v, want previous-priv rejection", err)
				}

				return
			}

			if err != nil {
				t.Fatalf("newSession: %v", err)
			}
		})
	}
}

func TestRegistered(t *testing.T) {
	if _, err := driver.New(target()); err != nil {
		t.Fatalf("driver.New via registry: %v", err)
	}
}

func TestRunCommandsRequiresOpen(t *testing.T) {
	s, err := newSession(target())
	if err != nil {
		t.Fatal(err)
	}

	if _, err := s.RunCommands([]string{"show version"}); err == nil {
		t.Fatal("RunCommands on unopened session succeeded")
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close on unopened session: %v", err)
	}
}

// openArgs returns the argument list the system transport would pass to ssh
// for tgt. The transport's binary is a path that does not exist, so the
// arguments are built and the spawn fails without starting any process.
func openArgs(t *testing.T, tgt driver.Target) []string {
	t.Helper()

	s, err := newSession(
		tgt,
		options.WithSystemTransportOpenBin(filepath.Join(t.TempDir(), "no-ssh")),
	)
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}

	d, err := s.build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}

	if err := d.Open(); err == nil {
		_ = d.Close()
		t.Fatal("Open with a missing ssh binary succeeded")
	}

	sys, ok := d.Transport.Impl.(*transport.System)
	if !ok {
		t.Fatalf("transport is %T, want *transport.System", d.Transport.Impl)
	}

	if len(sys.OpenArgs) == 0 {
		t.Fatal("system transport built no arguments")
	}

	return sys.OpenArgs
}

// hasArgs reports whether want appears as a contiguous run in args.
func hasArgs(args []string, want ...string) bool {
	for i := range args {
		if slices.Equal(args[i:min(i+len(want), len(args))], want) {
			return true
		}
	}

	return false
}

func writeFile(t *testing.T, path string) {
	t.Helper()

	if err := os.WriteFile(path, []byte("placeholder\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOpenArgs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	key := filepath.Join(home, ".ssh", "id_test")
	if err := os.MkdirAll(filepath.Dir(key), 0o700); err != nil {
		t.Fatal(err)
	}

	writeFile(t, key)

	sshConfig := filepath.Join(t.TempDir(), "ssh_config")
	writeFile(t, sshConfig)

	systemConfig := filepath.Join(t.TempDir(), "system_ssh_config")
	writeFile(t, systemConfig)

	// Each case sets systemSSHConfig, so the host's /etc/ssh never matters.
	saved := systemSSHConfig
	t.Cleanup(func() { systemSSHConfig = saved })

	cases := []struct {
		name    string
		mutate  func(*driver.Target)
		system  string // systemSSHConfig for the case; empty means a missing file
		want    [][]string
		notWant [][]string
	}{
		{
			name:   "defaults without system config",
			mutate: func(*driver.Target) {},
			want: [][]string{
				{"-o", "BatchMode=yes"},
				{"-o", "StrictHostKeyChecking=yes"},
				{"-F", "/dev/null"},
			},
			// No UserKnownHostsFile override: OpenSSH's default known_hosts applies.
			notWant: [][]string{
				{"-o", "StrictHostKeyChecking=no"},
				{"-o", "UserKnownHostsFile=/dev/null"},
				{"-i"},
			},
		},
		{
			name:   "insecure ignore host key",
			mutate: func(t *driver.Target) { t.InsecureIgnoreHostKey = true },
			want: [][]string{
				{"-o", "BatchMode=yes"},
				{"-o", "StrictHostKeyChecking=no"},
			},
			notWant: [][]string{{"-o", "StrictHostKeyChecking=yes"}},
		},
		{
			name:   "key file with tilde",
			mutate: func(t *driver.Target) { t.SSHKeyFile = "~/.ssh/id_test" },
			want: [][]string{
				{"-o", "BatchMode=yes"},
				{"-i", key},
			},
		},
		{
			name:   "ssh config file",
			mutate: func(t *driver.Target) { t.SSHConfigFile = sshConfig },
			want: [][]string{
				{"-o", "BatchMode=yes"},
				{"-F", sshConfig},
			},
			notWant: [][]string{{"-F", "/dev/null"}},
		},
		{
			name:   "system config",
			mutate: func(*driver.Target) {},
			system: systemConfig,
			want: [][]string{
				{"-o", "BatchMode=yes"},
				{"-o", "StrictHostKeyChecking=yes"},
				{"-F", systemConfig},
			},
			notWant: [][]string{{"-F", "/dev/null"}},
		},
		{
			name:    "system config is a directory",
			mutate:  func(*driver.Target) {},
			system:  home,
			want:    [][]string{{"-F", "/dev/null"}},
			notWant: [][]string{{"-F", home}},
		},
		{
			name:   "ssh config file overrides system config",
			mutate: func(t *driver.Target) { t.SSHConfigFile = sshConfig },
			system: systemConfig,
			want:   [][]string{{"-F", sshConfig}},
			notWant: [][]string{
				{"-F", systemConfig},
				{"-F", "/dev/null"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			systemSSHConfig = tc.system
			if systemSSHConfig == "" {
				systemSSHConfig = filepath.Join(t.TempDir(), "absent")
			}

			tgt := target()
			tc.mutate(&tgt)

			args := openArgs(t, tgt)

			for _, w := range tc.want {
				if !hasArgs(args, w...) {
					t.Errorf("ssh args missing %q:\n%q", w, args)
				}
			}

			for _, nw := range tc.notWant {
				if hasArgs(args, nw...) {
					t.Errorf("ssh args contain %q:\n%q", nw, args)
				}
			}
		})
	}
}

func TestNewRejectsBadLocalFiles(t *testing.T) {
	dir := t.TempDir()

	paths := map[string]string{
		"missing":   filepath.Join(dir, "absent"),
		"directory": dir,
	}

	fields := map[string]func(*driver.Target, string){
		"ssh key":    func(t *driver.Target, p string) { t.SSHKeyFile = p },
		"ssh config": func(t *driver.Target, p string) { t.SSHConfigFile = p },
	}

	for field, set := range fields {
		for name, path := range paths {
			t.Run(field+"/"+name, func(t *testing.T) {
				tgt := target()
				set(&tgt, path)

				_, err := New(tgt)
				if err == nil {
					t.Fatal("New succeeded, want error")
				}

				if !strings.Contains(err.Error(), field) || !strings.Contains(err.Error(), path) {
					t.Errorf("error %q does not name the %s path %q", err, field, path)
				}
			})
		}
	}
}

func TestPassphraseProtectedKey(t *testing.T) {
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("ssh-keygen not available")
	}

	key := filepath.Join(t.TempDir(), "id_ed25519")

	out, err := exec.Command(
		keygen, "-q", "-t", "ed25519", "-N", "comet-test-passphrase",
		"-C", "comet-test-only", "-f", key,
	).CombinedOutput()
	if err != nil {
		t.Fatalf("ssh-keygen: %v\n%s", err, out)
	}

	tgt := target()
	tgt.SSHKeyFile = key

	if _, err := New(tgt); err != nil {
		t.Fatalf("New rejected a passphrase-protected key: %v", err)
	}

	if args := openArgs(t, tgt); !hasArgs(args, "-i", key) {
		t.Errorf("ssh args missing -i %s:\n%q", key, args)
	}
}
