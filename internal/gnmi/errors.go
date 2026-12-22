// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"unicode"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// maxText bounds, in bytes, one piece of text that an element or its TLS
// stack supplied.
const maxText = 256

// connectionError describes a failure to connect. It wraps ErrTLS when the
// cause is TLS rather than the network. The text leaves out what differs
// between two equal failures, such as the local port, because it is written
// to status on every retry.
func (c *Config) connectionError(err error) error {
	if isTLSRefusal(err) {
		return fmt.Errorf("%w: %s", ErrTLS, c.scrub(reason(err)))
	}

	return errors.New(c.scrub(reason(err)))
}

func isTLSRefusal(err error) bool {
	if op, ok := errors.AsType[*net.OpError](err); ok {
		// crypto/tls reports an alert as an OpError with one of these.
		return op.Op == "remote error" || op.Op == "local error"
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return false
	}
	for _, network := range []error{errConnectionLost, io.EOF, io.ErrUnexpectedEOF, context.Canceled, context.DeadlineExceeded, net.ErrClosed, os.ErrDeadlineExceeded} {
		if errors.Is(err, network) {
			return false
		}
	}

	return true
}

func reason(err error) string {
	if invalid, ok := errors.AsType[x509.CertificateInvalidError](err); ok && invalid.Reason == x509.Expired {
		// The library's text holds the current time.
		return "the element's certificate has expired or is not yet valid"
	}
	if dns, ok := errors.AsType[*net.DNSError](err); ok {
		return dns.Err
	}
	if op, ok := errors.AsType[*net.OpError](err); ok {
		return op.Err.Error()
	}
	if errors.Is(err, io.EOF) {
		return "the element closed the connection"
	}

	return err.Error()
}

// rpcError describes a failed call by its code only. The element wrote the
// message, and could repeat the credentials it was sent.
func (s *Session) rpcError(call string, err error) error {
	st := status.Convert(err)
	// gRPC's client writes this text itself when a message is over the limit.
	if st.Code() == codes.ResourceExhausted && strings.Contains(st.Message(), "received message larger than max") {
		return fmt.Errorf("%w: %s: the response is larger than the %d byte limit", ErrRPC, call, s.cfg.receiveLimit())
	}

	// The code can also be the client's own, such as Unavailable.
	return &rpcFailure{code: st.Code(), text: fmt.Sprintf("%s: %s: code %s", ErrRPC, call, st.Code())}
}

// rpcFailure is a failed call: its code, and text that holds nothing the
// element wrote.
type rpcFailure struct {
	code codes.Code
	text string
}

func (e *rpcFailure) Error() string { return e.text }

func (e *rpcFailure) Unwrap() error { return ErrRPC }

// Code is the gRPC code of the failed call that err describes, or
// codes.Unknown if err describes none.
func Code(err error) codes.Code {
	if f, ok := errors.AsType[*rpcFailure](err); ok {
		return f.code
	}

	return codes.Unknown
}

// scrub removes the username and password from text and bounds it.
func (c *Config) scrub(text string) string { return bound(c.redact(text)) }

func (c *Config) redact(text string) string {
	var pairs []string
	for _, secret := range []string{c.Password, c.Username} {
		if secret != "" {
			pairs = append(pairs, secret, "[redacted]")
		}
	}

	return strings.NewReplacer(pairs...).Replace(text)
}

// bound cuts text to maxText bytes of printable UTF-8.
func bound(text string) string {
	const cut = "..."
	var b strings.Builder
	for _, r := range text {
		if !unicode.IsPrint(r) {
			r = ' '
		}
		if b.Len()+len(string(r)) > maxText-len(cut) {
			b.WriteString(cut)

			break
		}
		b.WriteRune(r)
	}

	return b.String()
}
