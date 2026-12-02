// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package ssh

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/scrapli/scrapligo/driver/options"
	"github.com/scrapli/scrapligo/transport"
)

// fakeDevice is a transport that behaves like an EOS CLI in privileged mode:
// it echoes input and, on each newline, sends the reply for that line and a
// prompt. Unlike the file transport, it sends a command's output only after
// the command is written, so the bytes each command reads are predictable.
type fakeDevice struct {
	replies map[string]string

	mu   sync.Mutex
	out  []byte
	line []byte
}

func (d *fakeDevice) Open(*transport.Args) error { return nil }
func (d *fakeDevice) Close() error               { return nil }
func (d *fakeDevice) IsAlive() bool              { return true }

func (d *fakeDevice) Read(n int) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	n = min(n, len(d.out))
	b := slices.Clone(d.out[:n])
	d.out = d.out[n:]

	return b, nil
}

func (d *fakeDevice) Write(b []byte) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	for _, c := range b {
		if c != '\n' {
			d.line = append(d.line, c)
			d.out = append(d.out, c)

			continue
		}

		d.out = append(d.out, '\n')

		if r := d.replies[string(d.line)]; r != "" {
			d.out = append(d.out, r...)
		}

		d.out = append(d.out, "leaf1#"...)
		d.line = d.line[:0]
	}

	return nil
}

// openFake opens an eos session over dev with the given output limit.
func openFake(t *testing.T, dev *fakeDevice, limit int64) *session {
	t.Helper()

	s, err := newSession(target("eos"), options.WithCustomTransport(dev))
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}

	s.maxOutput = limit

	if err := s.Open(); err != nil {
		t.Fatalf("Open: %v", err)
	}

	t.Cleanup(func() { _ = s.Close() })

	return s
}

// floodDevice sends output forever and never a prompt.
type floodDevice struct{}

func (floodDevice) Open(*transport.Args) error { return nil }
func (floodDevice) Close() error               { return nil }
func (floodDevice) IsAlive() bool              { return true }
func (floodDevice) Write([]byte) error         { return nil }

func (floodDevice) Read(n int) ([]byte, error) {
	return []byte(strings.Repeat("x", min(n, 512))), nil
}

func TestOpenOutputLimit(t *testing.T) {
	s, err := newSession(target("eos"), options.WithCustomTransport(floodDevice{}))
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}

	s.maxOutput = 1024

	err = s.Open()
	if err == nil {
		_ = s.Close()
		t.Fatal("Open succeeded against a device that never sends a prompt")
	}

	if !errors.Is(err, errOutputLimit) {
		t.Fatalf("Open error = %v, want %v", err, errOutputLimit)
	}
}

func TestRunCommandsOutputLimit(t *testing.T) {
	dev := &fakeDevice{replies: map[string]string{
		"show big": strings.Repeat("0123456789abcdef\n", 256), // 4352 bytes
	}}

	_, err := openFake(t, dev, 1024).RunCommands([]string{"show big"})
	if !errors.Is(err, errOutputLimit) {
		t.Fatalf("RunCommands error = %v, want %v", err, errOutputLimit)
	}

	if !strings.Contains(err.Error(), `running "show big"`) || !strings.Contains(err.Error(), "1024 bytes") {
		t.Errorf("error %q does not name the command and the limit", err)
	}
}

func TestRunCommandsOutputLimitIsPerCommand(t *testing.T) {
	reply := strings.Repeat("0123456789abcdef\n", 40) // 680 bytes
	cmds := []string{"show a", "show b", "show c"}

	dev := &fakeDevice{replies: map[string]string{}}
	for _, c := range cmds {
		dev.replies[c] = reply
	}

	// Each command's output fits in the limit; together they exceed it.
	out, err := openFake(t, dev, 1024).RunCommands(cmds)
	if err != nil {
		t.Fatalf("RunCommands: %v", err)
	}

	if len(out) != len(cmds) {
		t.Fatalf("RunCommands returned %d results, want %d", len(out), len(cmds))
	}

	for _, o := range out {
		if !strings.Contains(o.Result, "0123456789abcdef") {
			t.Errorf("%s output missing reply:\n%s", o.Command, o.Result)
		}
	}
}

// TestOutputLimitKeepsSystemTransport checks that wrapping the system
// transport changes neither the ssh arguments nor the interfaces scrapligo
// asserts for in-channel authentication.
func TestOutputLimitKeepsSystemTransport(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "id_test")
	sshConfig := filepath.Join(dir, "ssh_config")

	writeFile(t, key)
	writeFile(t, sshConfig)

	tgt := target("junos")
	tgt.Port = 2222
	tgt.SSHKeyFile = key
	tgt.SSHConfigFile = sshConfig

	want := openArgs(t, tgt)

	s, err := newSession(
		tgt,
		options.WithSystemTransportOpenBin(filepath.Join(dir, "no-ssh")),
	)
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}

	d, err := s.build()
	if err != nil {
		t.Fatalf("build: %v", err)
	}

	out := limitOutput(d.Transport, s.maxOutput)

	if err := d.Open(); err == nil {
		_ = d.Close()
		t.Fatal("Open with a missing ssh binary succeeded")
	}

	sys, ok := out.Implementation.(*transport.System)
	if !ok {
		t.Fatalf("wrapped transport is %T, want *transport.System", out.Implementation)
	}

	if !slices.Equal(sys.OpenArgs, want) {
		t.Errorf("ssh args through the limit differ:\n got %q\nwant %q", sys.OpenArgs, want)
	}

	if _, ok := d.Transport.Impl.(transport.SSHImplementation); !ok {
		t.Fatalf("limited transport %T does not implement SSHImplementation", d.Transport.Impl)
	}

	if got := d.Transport.Impl.(transport.SSHImplementation).GetSSHArgs(); got != sys.SSHArgs {
		t.Error("limited transport returns different SSH arguments")
	}

	if got := d.Transport.InChannelAuthData().Type; got != transport.InChannelAuthSSH {
		t.Errorf("in-channel auth type = %q, want %q", got, transport.InChannelAuthSSH)
	}

	if d.Transport.IsAlive() != sys.IsAlive() {
		t.Error("limited transport reports different liveness")
	}
}
