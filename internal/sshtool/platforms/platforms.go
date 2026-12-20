// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package platforms loads the operator's platforms file, which defines every
// network operating system comet can talk to. comet has no built-in
// platforms.
package platforms

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"go.datum.net/comet/internal/sshtool/driver"
)

// file is the platforms file document.
type file struct {
	Platforms []entry `yaml:"platforms"`
}

type entry struct {
	Name string `yaml:"name"`
	SSH  *ssh   `yaml:"ssh"`
}

type ssh struct {
	ScrapliPlatform   string `yaml:"scrapli_platform"`
	ScrapliDefinition string `yaml:"scrapli_definition"`
	ConfigCommand     string `yaml:"config_command"`
}

// Load reads the platforms file at path and returns its platforms by name.
// A relative scrapli_definition path is resolved against the directory that
// holds the platforms file, and the definition is read here, so every file
// the run needs is checked before any device is contacted.
func Load(path string) (map[string]driver.Platform, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: path is the operator's --platforms argument.
	if err != nil {
		return nil, err
	}

	return Parse(b, filepath.Dir(path))
}

// Parse decodes and validates a platforms document. dir is the directory
// relative scrapli_definition paths are resolved against. Unknown keys are
// rejected so that typos do not silently fall back to defaults.
func Parse(b []byte, dir string) (map[string]driver.Platform, error) {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)

	var f file
	if err := dec.Decode(&f); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("platforms file is empty")
		}

		return nil, fmt.Errorf("parsing platforms file: %w", err)
	}

	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("platforms file must be a single YAML document")
	}

	if len(f.Platforms) == 0 {
		return nil, errors.New("platforms file defines no platforms")
	}

	out := make(map[string]driver.Platform, len(f.Platforms))

	for i, e := range f.Platforms {
		p, err := e.platform(dir)
		if err != nil {
			return nil, fmt.Errorf("platform %d (%q): %w", i, e.Name, err)
		}

		if _, ok := out[p.Name]; ok {
			return nil, fmt.Errorf("duplicate platform name %q", p.Name)
		}

		out[p.Name] = p
	}

	return out, nil
}

func (e entry) platform(dir string) (driver.Platform, error) {
	if e.Name == "" {
		return driver.Platform{}, errors.New("name is required")
	}

	if strings.IndexFunc(e.Name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return driver.Platform{}, errors.New("name must not contain whitespace or control characters")
	}

	if e.SSH == nil {
		return driver.Platform{}, errors.New("ssh settings are required")
	}

	if e.SSH.ConfigCommand == "" {
		return driver.Platform{}, errors.New("ssh.config_command is required")
	}

	if strings.IndexFunc(e.SSH.ConfigCommand, unicode.IsControl) >= 0 {
		return driver.Platform{}, errors.New("ssh.config_command must not contain control characters")
	}

	p := driver.Platform{
		Name: e.Name,
		SSH:  &driver.SSHPlatform{ConfigCommand: e.SSH.ConfigCommand},
	}

	switch {
	case (e.SSH.ScrapliPlatform == "") == (e.SSH.ScrapliDefinition == ""):
		return driver.Platform{}, errors.New("set exactly one of ssh.scrapli_platform and ssh.scrapli_definition")
	case e.SSH.ScrapliPlatform != "":
		p.SSH.ScrapliPlatform = e.SSH.ScrapliPlatform
	default:
		def := e.SSH.ScrapliDefinition
		if !filepath.IsAbs(def) {
			def = filepath.Join(dir, def)
		}

		b, err := readDefinition(def)
		if err != nil {
			return driver.Platform{}, fmt.Errorf("ssh.scrapli_definition: %w", err)
		}

		p.SSH.ScrapliDefinition = b
	}

	return p, nil
}

// maxDefinitionBytes caps a scrapligo definition file. scrapligo's own
// definitions are a few kilobytes.
const maxDefinitionBytes = 1 << 20

// readDefinition reads a definition file, which must be a regular file of at
// most maxDefinitionBytes, so a FIFO or device named by mistake fails the
// load instead of hanging it.
func readDefinition(p string) ([]byte, error) {
	// Checked before opening: opening a FIFO for reading blocks until a
	// writer appears.
	fi, err := os.Stat(p)
	if err != nil {
		return nil, err
	}

	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", p)
	}

	f, err := os.Open(p) //nolint:gosec // G304: a definition file the operator's platforms file names.
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	b, err := io.ReadAll(io.LimitReader(f, maxDefinitionBytes+1))
	if err != nil {
		return nil, err
	}

	if len(b) > maxDefinitionBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", p, maxDefinitionBytes)
	}

	return b, nil
}
