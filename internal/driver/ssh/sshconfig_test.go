// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package ssh

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, path, content string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCheckSystemConfig(t *testing.T) {
	cases := []struct {
		name string
		// files maps a path relative to the test's directory to its content;
		// "{dir}" in content is replaced with that directory. "ssh_config" is
		// the file checked.
		files map[string]string
		// wantErr is a substring of the expected error, or empty for success.
		wantErr string
	}{
		{
			name: "no includes",
			files: map[string]string{
				"ssh_config": "Host *\n    SendEnv LANG\n",
			},
		},
		{
			name: "absolute includes, nested",
			files: map[string]string{
				"ssh_config":                "Include {dir}/ssh_config.d/*.conf\n",
				"ssh_config.d/50-site.conf": "Match final all\n\tInclude \"{dir}/policy/openssh.config\" # trailing comment\n",
				"policy/openssh.config":     "Ciphers aes256-gcm@openssh.com\n",
			},
		},
		{
			name: "absolute include matching nothing",
			files: map[string]string{
				"ssh_config": "Include {dir}/ssh_config.d/*.conf\n",
			},
		},
		{
			name: "commented-out relative include",
			files: map[string]string{
				"ssh_config": "# Include ssh_config.d/*.conf\n",
			},
		},
		{
			name: "relative include",
			files: map[string]string{
				"ssh_config": "Include ssh_config.d/*.conf\n",
			},
			wantErr: `line 1: Include "ssh_config.d/*.conf" is not an absolute literal path`,
		},
		{
			name: "relative include nested in an absolute one",
			files: map[string]string{
				"ssh_config":                "Include {dir}/ssh_config.d/*.conf\n",
				"ssh_config.d/50-site.conf": "\n  include policy.conf\n",
			},
			wantErr: `50-site.conf line 2: Include "policy.conf"`,
		},
		{
			name: "keyword=value form, mixed case",
			files: map[string]string{
				"ssh_config": "INCLUDE = {dir}/a.conf other.conf\n",
				"a.conf":     "",
			},
			wantErr: `Include "other.conf"`,
		},
		{
			name: "quoted keyword",
			files: map[string]string{
				"ssh_config": "\"Include\" rel.conf\n",
			},
			wantErr: `Include "rel.conf"`,
		},
		{
			// After a quoted keyword OpenSSH keeps "=" in the argument, so
			// this path is relative to it.
			name: "quoted keyword then equals",
			files: map[string]string{
				"ssh_config": "\"include\"={dir}/a.conf\n",
				"a.conf":     "",
			},
			wantErr: `Include "=/`,
		},
		{
			name: "other keyword mentioning include",
			files: map[string]string{
				"ssh_config": "SetEnv Include=rel.conf\n\"Includes\" rel.conf\n",
			},
		},
		{
			name: "tilde",
			files: map[string]string{
				"ssh_config": "Include ~/.ssh/extra.conf\n",
			},
			wantErr: `Include "~/.ssh/extra.conf"`,
		},
		{
			name: "token",
			files: map[string]string{
				"ssh_config": "Include /etc/ssh/%u.conf\n",
			},
			wantErr: `Include "/etc/ssh/%u.conf"`,
		},
		{
			name: "environment variable",
			files: map[string]string{
				"ssh_config": "Include ${SSH_POLICY}\n",
			},
			wantErr: `Include "${SSH_POLICY}"`,
		},
		{
			name: "include loop",
			files: map[string]string{
				"ssh_config": "Include {dir}/ssh_config\n",
			},
			wantErr: "nested more than 16 deep",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for p, c := range tc.files {
				writeConfig(t, filepath.Join(dir, p), strings.ReplaceAll(c, "{dir}", dir))
			}

			err := checkSystemConfig(filepath.Join(dir, "ssh_config"))

			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.wantErr != "" && err == nil:
				t.Fatalf("want error containing %q, got nil", tc.wantErr)
			case tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr):
				t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestSystemConfigWithRelativeIncludeRejected(t *testing.T) {
	saved := systemSSHConfig
	t.Cleanup(func() { systemSSHConfig = saved })

	systemSSHConfig = filepath.Join(t.TempDir(), "ssh_config")
	writeConfig(t, systemSSHConfig, "Include ssh_config.d/*.conf\n")

	if _, err := newSession(target("eos")); err == nil || !strings.Contains(err.Error(), "--ssh-config") {
		t.Fatalf("want an error pointing at --ssh-config, got %v", err)
	}

	// An explicit --ssh-config is the operator's choice and is not checked.
	tgt := target("eos")
	tgt.SSHConfigFile = filepath.Join(t.TempDir(), "mine")
	writeConfig(t, tgt.SSHConfigFile, "Include relative.conf\n")

	if _, err := newSession(tgt); err != nil {
		t.Fatalf("explicit --ssh-config: %v", err)
	}
}

func TestSystemConfigStatErrors(t *testing.T) {
	saved := systemSSHConfig
	t.Cleanup(func() { systemSSHConfig = saved })

	// A missing system config falls back to no config file.
	systemSSHConfig = filepath.Join(t.TempDir(), "absent", "ssh_config")
	if _, err := newSession(target("eos")); err != nil {
		t.Fatalf("missing system config: %v", err)
	}

	if os.Geteuid() == 0 {
		t.Skip("root bypasses the permission check this case relies on")
	}

	// A system config that exists but cannot be inspected stops the run.
	locked := filepath.Join(t.TempDir(), "locked")
	systemSSHConfig = filepath.Join(locked, "ssh_config")
	writeConfig(t, systemSSHConfig, "Host *\n")

	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })

	_, err := newSession(target("eos"))
	if !errors.Is(err, fs.ErrPermission) || !strings.Contains(err.Error(), "--ssh-config") {
		t.Fatalf("want a permission error pointing at --ssh-config, got %v", err)
	}
}

func TestSplitArgs(t *testing.T) {
	cases := map[string][]string{
		`/a /b`:              {"/a", "/b"},
		"/a\t\"/b c\" '/d'":  {"/a", "/b c", "/d"},
		`/a # comment /b`:    {"/a"},
		`/a#b`:               {"/a#b"},
		``:                   nil,
		`"/unterminated x`:   {"/unterminated x"},
		`/a  "" /b`:          {"/a", "", "/b"},
		`"/x"y /z`:           {"/xy", "/z"},
		`#only a comment /a`: nil,
	}

	for in, want := range cases {
		if got := splitArgs(in); !slices.Equal(got, want) {
			t.Errorf("splitArgs(%q) = %q, want %q", in, got, want)
		}
	}
}
