// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"errors"
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
)

// TestSetCode checks that a refused Set keeps the element's code, so a caller
// can tell one refusal from another, and that an unanswered Set has none.
func TestSetCode(t *testing.T) {
	target, cfg := startTarget(t, nil)
	s := mustDial(t, cfg)
	req := &gpb.SetRequest{Delete: []*gpb.Path{{Elem: []*gpb.PathElem{{Name: "system"}}}}}
	for _, code := range []codes.Code{codes.Internal, codes.FailedPrecondition} {
		target.FailSets(code)
		err := s.Set(t.Context(), req)
		if !errors.Is(err, ErrRPC) || errors.Is(err, ErrNoAnswer) || Code(err) != code {
			t.Errorf("error = %v, code %s, want a refusal with code %s", err, Code(err), code)
		}
	}
	target.FailSets(codes.OK)
	if err := s.Set(t.Context(), req); err != nil || Code(err) != codes.Unknown {
		t.Errorf("error = %v, code %s, want none", err, Code(err))
	}
}
