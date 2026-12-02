// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package ssh

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// maxIncludeDepth matches OpenSSH's limit on nested Include directives.
const maxIncludeDepth = 16

// checkSystemConfig reports an error unless OpenSSH resolves every Include in
// the system client configuration at path, and in each file it includes, to
// the same files when comet passes the configuration with -F as when OpenSSH
// reads it as the system configuration.
//
// With -F, OpenSSH treats the file as a user configuration: a relative path
// resolves under ~/.ssh instead of /etc/ssh, and "~" is expanded. A path that
// uses tokens or environment variables cannot be resolved without OpenSSH's
// own expansion. So only absolute, literal paths are accepted, and an
// unsupported layout fails instead of silently dropping system policy.
func checkSystemConfig(path string) error {
	return checkIncludes(path, 0)
}

func checkIncludes(file string, depth int) error {
	if depth > maxIncludeDepth {
		return fmt.Errorf("system ssh config: %s: Include nested more than %d deep", file, maxIncludeDepth)
	}

	b, err := os.ReadFile(file) //nolint:gosec // G304: the system ssh config and the files it includes.
	if err != nil {
		return fmt.Errorf("reading system ssh config: %w", err)
	}

	for n, line := range strings.Split(string(b), "\n") {
		for _, arg := range includeArgs(line) {
			if !strings.HasPrefix(arg, "/") || strings.ContainsAny(arg, "%$") {
				return fmt.Errorf(
					"system ssh config: %s line %d: Include %q is not an absolute literal path, "+
						"so OpenSSH would resolve it differently when comet passes the file with -F; "+
						"make the path absolute in the system config, or choose a config with --ssh-config",
					file, n+1, arg,
				)
			}

			matches, err := filepath.Glob(arg)
			if err != nil {
				return fmt.Errorf("system ssh config: %s line %d: Include %q: %w", file, n+1, arg, err)
			}

			for _, m := range matches {
				ok, err := regularFile(m)
				if err != nil {
					return fmt.Errorf("system ssh config: %s line %d: Include %q: %w", file, n+1, arg, err)
				}

				if !ok {
					continue
				}

				if err := checkIncludes(m, depth+1); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

// includeArgs returns the path arguments of line when it is an Include
// directive. It splits the keyword as OpenSSH does: in any case, either
// double-quoted, with the arguments starting after the closing quote, or
// unquoted and ending at whitespace, a quote or a single "=" separator.
// OpenSSH itself rejects any other quoting of the keyword.
func includeArgs(line string) []string {
	line = strings.TrimSpace(line)
	if line == "" || line[0] == '#' {
		return nil
	}

	var kw, rest string

	if line[0] == '"' {
		end := strings.IndexByte(line[1:], '"')
		if end < 0 {
			return nil
		}

		kw, rest = line[1:end+1], strings.TrimLeft(line[end+2:], " \t")
	} else {
		i := strings.IndexAny(line, " \t=\"")
		if i < 0 {
			return nil
		}

		kw = line[:i]
		rest = strings.TrimLeft(line[i:], " \t")
		rest = strings.TrimLeft(strings.TrimPrefix(rest, "="), " \t")
	}

	if !strings.EqualFold(kw, "include") {
		return nil
	}

	return splitArgs(rest)
}

// splitArgs splits s into whitespace-separated arguments, honouring single
// and double quotes and stopping at an unquoted "#" that starts an argument,
// which OpenSSH treats as a trailing comment.
func splitArgs(s string) []string {
	var (
		args  []string
		cur   strings.Builder
		quote rune
		inArg bool
	)

	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote, inArg = r, true
		case r == ' ' || r == '\t':
			if inArg {
				args = append(args, cur.String())
				cur.Reset()
				inArg = false
			}
		case r == '#' && !inArg:
			return args
		default:
			cur.WriteRune(r)
			inArg = true
		}
	}

	if inArg {
		args = append(args, cur.String())
	}

	return args
}
