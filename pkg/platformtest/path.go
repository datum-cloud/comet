// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package platformtest

import (
	"github.com/openconfig/gnmi/proto/gnmi"

	"go.datum.net/comet/pkg/declaration"
)

// ParsePath parses a gNMI path as [declaration.ParsePath] does.
func ParsePath(s string) (*gnmi.Path, error) {
	return declaration.ParsePath(s)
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
