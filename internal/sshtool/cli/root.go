// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package cli implements the comet-ssh command line.
package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"go.datum.net/comet/internal/sshtool/driver"
	"go.datum.net/comet/internal/sshtool/inventory"
	"go.datum.net/comet/internal/sshtool/platforms"
)

// globalOptions are the flags shared by every subcommand. Connection flags act
// as defaults for inventory devices that leave the field unset.
type globalOptions struct {
	inventory    string
	platforms    string
	host         string
	platform     string
	name         string
	port         int
	transport    string
	username     string
	sshKey       string
	sshConfig    string
	insecureHost bool
	timeout      time.Duration
	workers      int
	limit        []string
	stdout       io.Writer
	stderr       io.Writer
	newSession   func(driver.Target) (driver.Session, error)
}

// NewRootCommand returns the comet-ssh root command.
func NewRootCommand() *cobra.Command {
	return newRootCommand(&globalOptions{
		stdout:     os.Stdout,
		stderr:     os.Stderr,
		newSession: driver.New,
	})
}

func newRootCommand(o *globalOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "comet-ssh",
		Short:         "Run commands against network devices and collect their configurations",
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	f := cmd.PersistentFlags()
	f.StringVarP(&o.inventory, "inventory", "i", "", "path to a YAML device inventory")
	f.StringVar(&o.host, "host", "", "single device address (instead of --inventory)")
	f.StringVar(&o.platforms, "platforms", "", "path to the YAML platforms file (default: $COMET_PLATFORMS)")
	f.StringVar(&o.platform, "platform", "", "platform name for --host, as defined in the platforms file")
	f.StringVar(&o.name, "name", "", "device name for --host (default: the host)")
	f.IntVar(&o.port, "port", 0, "port (default: the transport default)")
	f.StringVar(&o.transport, "transport", "ssh", "transport to use")
	f.StringVarP(&o.username, "username", "u", "", "login username (default: $COMET_USERNAME, then $USER)")
	f.StringVar(&o.sshKey, "ssh-key", "", "SSH private key file (default: ssh-agent and default identities)")
	f.StringVar(&o.sshConfig, "ssh-config", "", "ssh_config file to use, for example for jump hosts")
	f.BoolVar(&o.insecureHost, "insecure-ignore-host-key", false, "skip SSH host key verification")
	f.DurationVar(&o.timeout, "timeout", 60*time.Second, "timeout for connecting and for each command")
	f.IntVarP(&o.workers, "workers", "w", 10, "number of devices to process concurrently")
	f.StringSliceVarP(&o.limit, "limit", "l", nil,
		"only run devices whose name or group matches one of these glob patterns (comma-separated or repeated)")

	cmd.AddCommand(newConfigCommand(o), newExecCommand(o))

	return cmd
}

// Execute runs the root command, reporting version for --version, and returns
// the process exit code.
func Execute(version string) int {
	cmd := NewRootCommand()
	cmd.Version = version
	if err := cmd.Execute(); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "Error:", err)

		return 1
	}

	return 0
}

// targets resolves the device list from --inventory or --host and applies the
// connection flags as defaults. The username falls back to $COMET_USERNAME,
// then $USER, when neither the device nor --username sets it. Each target's
// platform is resolved from the platforms file after --limit, so a device the
// run leaves out does not need a defined platform.
func (o *globalOptions) targets() ([]driver.Target, error) {
	var devs []inventory.Device

	switch {
	case o.inventory != "" && o.host != "":
		return nil, errors.New("use either --inventory or --host, not both")
	case o.inventory != "":
		if o.name != "" || o.platform != "" {
			return nil, errors.New("--name and --platform apply only to --host; set them in the inventory instead")
		}

		inv, err := inventory.Load(o.inventory)
		if err != nil {
			return nil, err
		}

		devs = inv.Devices
	case o.host != "":
		if o.platform == "" {
			return nil, errors.New("--platform is required with --host")
		}

		if strings.IndexFunc(o.name, unicode.IsControl) >= 0 {
			return nil, fmt.Errorf("--name %q contains control characters", o.name)
		}

		devs = []inventory.Device{{
			Name:     firstNonEmpty(o.name, o.host),
			Host:     o.host,
			Platform: o.platform,
		}}
	default:
		return nil, errors.New("specify devices with --inventory or --host")
	}

	if o.workers < 1 {
		return nil, errors.New("--workers must be at least 1")
	}

	if o.port < 0 || o.port > 65535 {
		return nil, fmt.Errorf("--port %d is out of range 0-65535", o.port)
	}

	username := firstNonEmpty(o.username, os.Getenv("COMET_USERNAME"), os.Getenv("USER"))

	seen := map[string]bool{}

	for _, d := range devs {
		if seen[d.Name] {
			return nil, fmt.Errorf("duplicate device name %q", d.Name)
		}

		seen[d.Name] = true
	}

	devs, err := limitDevices(devs, o.limit)
	if err != nil {
		return nil, err
	}

	targets := make([]driver.Target, 0, len(devs))

	for _, d := range devs {
		port := d.Port
		if port == 0 {
			port = o.port
		}

		targets = append(targets, driver.Target{
			Name:                  d.Name,
			Host:                  d.Host,
			Port:                  port,
			Platform:              driver.Platform{Name: d.Platform},
			Transport:             firstNonEmpty(d.Transport, o.transport),
			Username:              firstNonEmpty(d.Username, username),
			SSHKeyFile:            firstNonEmpty(d.SSHKey, o.sshKey),
			SSHConfigFile:         o.sshConfig,
			InsecureIgnoreHostKey: o.insecureHost,
			Timeout:               o.timeout,
		})
	}

	return o.resolvePlatforms(targets)
}

// resolvePlatforms replaces each target's platform name with its definition
// from --platforms, or $COMET_PLATFORMS when the flag is unset.
func (o *globalOptions) resolvePlatforms(targets []driver.Target) ([]driver.Target, error) {
	file := firstNonEmpty(o.platforms, os.Getenv("COMET_PLATFORMS"))
	if file == "" {
		return nil, errors.New("no platforms file: pass --platforms or set COMET_PLATFORMS")
	}

	defined, err := platforms.Load(file)
	if err != nil {
		return nil, fmt.Errorf("platforms file %s: %w", file, err)
	}

	for i, t := range targets {
		p, ok := defined[t.Platform.Name]
		if !ok {
			return nil, fmt.Errorf("device %q: platform %q is not defined in %s", t.Name, t.Platform.Name, file)
		}

		targets[i].Platform = p
	}

	return targets, nil
}

// limitDevices keeps the devices whose name, or one of whose groups, matches
// any of patterns, using path.Match glob syntax. No patterns keeps every
// device. A pattern that matches no name and no group is an error, since it
// usually indicates a typo.
func limitDevices(devs []inventory.Device, patterns []string) ([]inventory.Device, error) {
	if len(patterns) == 0 {
		return devs, nil
	}

	matched := make([]bool, len(patterns))
	kept := make([]inventory.Device, 0, len(devs))

	for _, d := range devs {
		keep := false

		for i, p := range patterns {
			ok, err := matchesDevice(p, d)
			if err != nil {
				return nil, fmt.Errorf("invalid --limit pattern %q: %w", p, err)
			}

			if ok {
				matched[i] = true
				keep = true
			}
		}

		if keep {
			kept = append(kept, d)
		}
	}

	for i, p := range patterns {
		if !matched[i] {
			return nil, fmt.Errorf("--limit pattern %q matches no device", p)
		}
	}

	return kept, nil
}

// matchesDevice reports whether pattern matches d's name or one of its
// groups.
func matchesDevice(pattern string, d inventory.Device) (bool, error) {
	for _, s := range append([]string{d.Name}, d.Groups...) {
		ok, err := path.Match(pattern, s)
		if err != nil || ok {
			return ok, err
		}
	}

	return false, nil
}

// result is the outcome of running one device's work.
type result[T any] struct {
	target driver.Target
	value  T
	err    error
}

// plan is a validated set of devices, each with a session that has not been
// opened yet.
type plan struct {
	targets  []driver.Target
	sessions []driver.Session
}

// newPlan builds a session for every target, which validates each one
// without network I/O. Any invalid target fails the whole plan, so no device
// is contacted.
func (o *globalOptions) newPlan(targets []driver.Target) (*plan, error) {
	p := &plan{targets: targets, sessions: make([]driver.Session, len(targets))}

	for i, t := range targets {
		s, err := o.newSession(t)
		if err != nil {
			return nil, fmt.Errorf("device %q: %w", t.Name, err)
		}

		p.sessions[i] = s
	}

	return p, nil
}

// run runs fn against each device in p with at most o.workers in flight.
// Results are returned in target order.
func run[T any](o *globalOptions, p *plan, fn func(driver.Session) (T, error)) []result[T] {
	targets, sessions := p.targets, p.sessions
	warnInsecureHostKey(o.stderr, targets)

	results := make([]result[T], len(targets))
	sem := make(chan struct{}, o.workers)

	var wg sync.WaitGroup

	for i := range targets {
		wg.Add(1)

		sem <- struct{}{}

		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			results[i] = result[T]{target: targets[i]}
			results[i].value, results[i].err = withSession(sessions[i], fn)
		}()
	}

	wg.Wait()

	return results
}

// warnInsecureHostKey prints one warning naming the targets that skip host key
// verification. It runs after validation and before any device is contacted,
// so a run aimed at more devices than intended is visible before configs
// cross unauthenticated connections.
func warnInsecureHostKey(w io.Writer, targets []driver.Target) {
	var names []string

	for _, t := range targets {
		if t.InsecureIgnoreHostKey {
			names = append(names, t.Name)
		}
	}

	if len(names) == 0 {
		return
	}

	_, _ = fmt.Fprintf(w, "warning: host key verification is disabled (--insecure-ignore-host-key) for %d device(s): %s\n",
		len(names), strings.Join(names, ", "))
}

// withSession opens s, runs fn and closes s. A panic in the transport, such
// as a scrapligo panic on a malformed platform definition, becomes this
// device's error: it runs in a worker goroutine, where it would otherwise end
// the process and lose every other device's result.
func withSession[T any](s driver.Session, fn func(driver.Session) (T, error)) (v T, err error) {
	var zero T

	defer func() {
		if r := recover(); r != nil {
			closeAfterPanic(s)

			v, err = zero, fmt.Errorf("session failed: %v", r)
		}
	}()

	if err := s.Open(); err != nil {
		_ = s.Close()

		return zero, err
	}

	v, err = fn(s)
	if cerr := s.Close(); err == nil && cerr != nil {
		return v, fmt.Errorf("closing session: %w", cerr)
	}

	return v, err
}

// closeAfterPanic closes a session whose Open or command panicked. Close may
// panic on the same broken state; that is ignored, since the device already
// has its error.
func closeAfterPanic(s driver.Session) {
	defer func() { _ = recover() }()

	_ = s.Close()
}

// reportFailures prints each device error to stderr and returns an error
// summarising how many devices failed. Device errors can carry text the device
// or network peer sent, so control characters in them are escaped before they
// reach the terminal.
func reportFailures[T any](o *globalOptions, results []result[T]) error {
	failed := 0

	for _, r := range results {
		if r.err != nil {
			failed++

			_, _ = fmt.Fprintf(o.stderr, "%s: error: %s\n", r.target.Name, escapeControls(r.err.Error()))
		}
	}

	if failed > 0 {
		return fmt.Errorf("%d of %d devices failed", failed, len(results))
	}

	return nil
}

// escapeControls replaces each non-printable character in s, and each byte
// that is not valid UTF-8, with its Go escape (for example "\x1b"), so the
// text cannot move the cursor, change terminal state or split a line.
// Printable text, including non-ASCII letters, is left as is.
func escapeControls(s string) string {
	var b strings.Builder

	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])

		switch {
		case r == utf8.RuneError && size == 1:
			_, _ = fmt.Fprintf(&b, `\x%02x`, s[i])
		case !strconv.IsPrint(r):
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
		default:
			b.WriteString(s[i : i+size])
		}

		i += size
	}

	return b.String()
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}

	return ""
}
