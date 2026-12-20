// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package providerv1alpha1

import (
	"errors"
	"fmt"
)

// TransportGNMI is the transport tag of a [Payload] whose body is gNMI. It is
// the only transport this version of the contract defines.
const TransportGNMI = "gnmi"

// ErrUnsupportedTransport is wrapped by the error [ValidatePayload] returns
// for a payload whose transport is not gNMI.
var ErrUnsupportedTransport = errors.New("unsupported payload transport")

// ValidatePayload checks that p, if set, is tagged with a transport this
// package knows and carries the body for that transport. A nil payload is
// valid: messages that may omit their payload say so.
func ValidatePayload(p *Payload) error {
	if p == nil {
		return nil
	}
	if p.GetTransport() != TransportGNMI {
		return fmt.Errorf("%w %q: only %q is supported", ErrUnsupportedTransport, p.GetTransport(), TransportGNMI)
	}
	if p.GetGnmi() == nil {
		return fmt.Errorf("payload is tagged %q but has no gNMI body", TransportGNMI)
	}
	return nil
}

// validateResponse checks every payload in a response from a provider.
func validateResponse(resp any) error {
	type field struct {
		name    string
		payload *Payload
	}
	var fields []field
	switch r := resp.(type) {
	case *DescribeResponse:
		for i, d := range r.GetDeclarations() {
			fields = append(fields, field{fmt.Sprintf("declarations[%d].unused_port.payload", i), d.GetUnusedPort().GetPayload()})
		}
	case *CompileResponse:
		fields = []field{{"payload", r.GetPayload()}}
	case *ImportResponse:
		fields = []field{{"refused_leaves", r.GetRefusedLeaves()}}
	case *NormalizeResponse:
		fields = []field{{"payload", r.GetPayload()}}
	default:
		return fmt.Errorf("unexpected response type %T", resp)
	}
	for _, f := range fields {
		if err := ValidatePayload(f.payload); err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
	}
	return nil
}
