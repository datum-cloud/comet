// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package platformtest

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/openconfig/gnmi/proto/gnmi"
)

// ParsePath parses a gNMI path written as `[origin:]/elem[key=value]/elem`,
// such as `/interfaces/interface[name=mgmt0]` or `openconfig:/system/aaa`. A
// backslash escapes the next character, so a name or key value can hold `/`,
// `[`, `]`, `=` or `\`. The root path is `/`.
func ParsePath(s string) (*gnmi.Path, error) {
	p := &gnmi.Path{}
	rest := s
	if !strings.HasPrefix(rest, "/") {
		origin, after, ok := strings.Cut(rest, ":")
		if !ok || !strings.HasPrefix(after, "/") || origin == "" || strings.ContainsAny(origin, `/[]=\`) {
			return nil, fmt.Errorf("path %q: must start with / or <origin>:/", s)
		}
		p.Origin, rest = origin, after
	}
	rest = rest[1:] // the leading '/'
	for rest != "" {
		var elem *gnmi.PathElem
		var err error
		elem, rest, err = parseElem(rest)
		if err != nil {
			return nil, fmt.Errorf("path %q: %w", s, err)
		}
		p.Elem = append(p.Elem, elem)
		if rest == "" {
			break
		}
		// parseElem stops only at the end or at an unescaped '/'.
		rest = rest[1:]
		if rest == "" {
			return nil, fmt.Errorf("path %q: trailing /", s)
		}
	}
	return p, nil
}

// MustParsePaths parses each string with [ParsePath] and panics on the first
// error. It is for path lists written in a test.
func MustParsePaths(s ...string) []*gnmi.Path {
	paths := make([]*gnmi.Path, 0, len(s))
	for _, str := range s {
		p, err := ParsePath(str)
		if err != nil {
			panic(err)
		}
		paths = append(paths, p)
	}
	return paths
}

// parseElem parses one element and returns the input after it, which is empty
// or starts with '/'.
func parseElem(s string) (*gnmi.PathElem, string, error) {
	name, rest, err := scan(s, "/[")
	if err != nil {
		return nil, "", err
	}
	if name == "" {
		return nil, "", errors.New("empty element name")
	}
	elem := &gnmi.PathElem{Name: name}
	for strings.HasPrefix(rest, "[") {
		var key, value string
		key, rest, err = scan(rest[1:], "=]")
		if err != nil {
			return nil, "", err
		}
		if key == "" || !strings.HasPrefix(rest, "=") {
			return nil, "", fmt.Errorf("element %q: a key must be written [name=value]", name)
		}
		value, rest, err = scan(rest[1:], "]")
		if err != nil {
			return nil, "", err
		}
		if !strings.HasPrefix(rest, "]") {
			return nil, "", fmt.Errorf("element %q: unterminated key %q", name, key)
		}
		rest = rest[1:]
		if elem.Key == nil {
			elem.Key = map[string]string{}
		}
		if _, dup := elem.Key[key]; dup {
			return nil, "", fmt.Errorf("element %q: duplicate key %q", name, key)
		}
		elem.Key[key] = value
	}
	if rest != "" && rest[0] != '/' {
		return nil, "", fmt.Errorf("element %q: unexpected %q", name, rest[:1])
	}
	return elem, rest, nil
}

// scan reads up to the first unescaped byte in stop, unescaping as it goes.
func scan(s, stop string) (string, string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\':
			if i+1 == len(s) {
				return "", "", errors.New("trailing backslash")
			}
			i++
			b.WriteByte(s[i])
		case strings.IndexByte(stop, c) >= 0:
			return b.String(), s[i:], nil
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), "", nil
}

// formatPath writes p in the form [ParsePath] reads, with keys sorted by
// name. It does not include p's target.
func formatPath(p *gnmi.Path) string {
	var b strings.Builder
	if p.GetOrigin() != "" {
		b.WriteString(p.GetOrigin())
		b.WriteByte(':')
	}
	if len(p.GetElem()) == 0 {
		b.WriteByte('/')
	}
	for _, e := range p.GetElem() {
		b.WriteByte('/')
		b.WriteString(escape(e.GetName(), `/[]\`))
		keys := make([]string, 0, len(e.GetKey()))
		for k := range e.GetKey() {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			b.WriteByte('[')
			b.WriteString(escape(k, `=[]\`))
			b.WriteByte('=')
			b.WriteString(escape(e.GetKey()[k], `]\`))
			b.WriteByte(']')
		}
	}
	return b.String()
}

func escape(s, special string) string {
	if !strings.ContainsAny(s, special) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(special, s[i]) >= 0 {
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
