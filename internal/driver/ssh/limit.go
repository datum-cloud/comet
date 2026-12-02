// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package ssh

import (
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/scrapli/scrapligo/transport"
)

// maxOutputBytes bounds what comet accepts from a device while opening a
// session and for each command. scrapligo buffers a command's output until
// the prompt returns, so without a bound a device that never sends its prompt
// could grow comet's memory until the operation timeout. Running
// configurations are a few megabytes; the limit leaves room for large
// operational output such as a full routing table.
const maxOutputBytes = 256 << 20

var errOutputLimit = errors.New("device output exceeded the per-command limit")

// limitedTransport counts the bytes read from the wrapped transport and fails
// reads once more than limit have arrived since the last reset. It stops
// reading from the device at that point, so nothing more is buffered.
type limitedTransport struct {
	transport.Implementation

	limit int64
	n     atomic.Int64
}

// sshInChannelTransport is what scrapligo's system transport implements: the
// channel type-asserts the transport to decide on in-channel SSH
// authentication.
type sshInChannelTransport interface {
	transport.SSHImplementation
	GetInChannelAuthType() transport.InChannelAuthType
}

// limitedSSHTransport keeps the SSH and in-channel authentication interfaces
// of a wrapped transport visible to scrapligo.
type limitedSSHTransport struct {
	*limitedTransport

	ssh sshInChannelTransport
}

func (t *limitedSSHTransport) GetSSHArgs() *transport.SSHArgs {
	return t.ssh.GetSSHArgs()
}

func (t *limitedSSHTransport) GetInChannelAuthType() transport.InChannelAuthType {
	return t.ssh.GetInChannelAuthType()
}

// limitOutput replaces tr's implementation with one that fails reads after
// limit bytes, and returns it so the caller can reset the count. It wraps the
// transport scrapligo already built, so every option applied to it (OpenSSH
// arguments, host key and config file settings) is kept; passing a wrapper
// through options.WithCustomTransport instead would skip building the system
// transport and drop those options. Call it before the transport is opened.
func limitOutput(tr *transport.Transport, limit int64) *limitedTransport {
	l := &limitedTransport{Implementation: tr.Impl, limit: limit}

	if s, ok := tr.Impl.(sshInChannelTransport); ok {
		tr.Impl = &limitedSSHTransport{limitedTransport: l, ssh: s}
	} else {
		tr.Impl = l
	}

	return l
}

func (t *limitedTransport) Read(n int) ([]byte, error) {
	if t.n.Load() > t.limit {
		return nil, t.err()
	}

	b, err := t.Implementation.Read(n)
	if t.n.Add(int64(len(b))) > t.limit {
		return nil, t.err()
	}

	return b, err
}

func (t *limitedTransport) err() error {
	return fmt.Errorf("%w of %d bytes", errOutputLimit, t.limit)
}

// reset starts a new count, before each command. scrapligo's reader reads
// ahead between commands, so bytes a device sends while idle are counted
// against the next command.
func (t *limitedTransport) reset() {
	t.n.Store(0)
}
