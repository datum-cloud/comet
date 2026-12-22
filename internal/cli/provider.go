// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"google.golang.org/grpc"

	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

const (
	// startTimeout bounds how long a provider binary may take to answer its
	// first Describe.
	startTimeout = 30 * time.Second

	// stopGrace is how long a provider gets to exit after SIGTERM before it
	// is killed.
	stopGrace = 5 * time.Second

	// socketPoll is how often the runner looks for the provider's socket.
	socketPoll = 10 * time.Millisecond

	// pipeGrace is how long Wait waits for a provider's stderr to close
	// after the process has exited. A process the provider started can hold
	// it open.
	pipeGrace = 2 * time.Second

	// stderrTail bounds how much of a provider's stderr an error quotes.
	stderrTail = 2048
)

// Provider is a provider binary running as a child process, and a client for
// it. Stop it when done.
type Provider struct {
	// Client calls the provider over its Unix socket.
	Client *providerv1alpha1.Client

	// Declarations is what the provider answered to Describe at start.
	Declarations []*providerv1alpha1.Declaration

	cmd    *exec.Cmd
	dir    string
	unlock func() // releases the socket directory's lock
	exited chan struct{}
	stderr *tailWriter

	stopOnce sync.Once
	mu       sync.Mutex // guards stopped, and Client until StartProvider returns
	stopped  bool
}

// StartProvider runs binary with --unix-socket on a socket in a private
// directory, waits until it answers Describe, and returns it. A binary that
// exits first fails with its exit status.
//
// The provider is stopped, and the directory removed, by Stop and when ctx
// ends. A command whose ctx comes from [SignalContext] therefore stops its
// provider on SIGINT and SIGTERM, as long as it waits for Stop before the
// process exits.
//
// A process that is killed runs neither. On Linux the kernel then kills the
// provider. On every Unix system the next StartProvider removes the socket
// directory that was left behind.
func StartProvider(ctx context.Context, binary string) (*Provider, error) {
	removeStaleSocketDirs()
	// 0700, so the socket's directory is its access control.
	dir, unlock, err := newSocketDir()
	if err != nil {
		return nil, fmt.Errorf("create the provider socket directory: %w", err)
	}
	socket := filepath.Join(dir, "p.sock")

	// Not CommandContext: Stop ends the process with SIGTERM first.
	cmd := exec.Command(binary, "--unix-socket", socket) //nolint:gosec // G204: the operator's config names the provider binary
	p := &Provider{cmd: cmd, dir: dir, unlock: unlock, exited: make(chan struct{}), stderr: &tailWriter{limit: stderrTail}}
	cmd.Stderr = p.stderr
	cmd.WaitDelay = pipeGrace
	dieWithParent(cmd)
	var waitErr error
	started := make(chan error)
	go func() {
		// The kernel ties the parent-death signal to the thread that starts
		// the process, not to this process. So that thread must live as long
		// as the provider: it is kept for this goroutine, which ends, and the
		// thread with it, only after the provider has exited.
		runtime.LockOSThread()
		err := cmd.Start()
		started <- err
		if err != nil {
			return
		}
		waitErr = cmd.Wait()
		close(p.exited)
	}()
	if err := <-started; err != nil {
		_ = os.RemoveAll(dir)
		unlock()

		return nil, fmt.Errorf("start provider binary %s: %w", binary, err)
	}
	// Stop runs once, so the registration needs no release.
	context.AfterFunc(ctx, p.Stop)

	client, declarations, err := p.await(ctx, socket)
	if err == nil {
		p.mu.Lock()
		p.Client, p.Declarations = client, declarations
		stopped := p.stopped
		p.mu.Unlock()
		if stopped {
			// ctx ended while the provider answered, and Stop missed the client.
			_ = client.Close()
			err = context.Cause(ctx)
		}
	}
	if err != nil {
		// Stop returns after the process has exited, so waitErr is set.
		p.Stop()
		if ctx.Err() != nil {
			// Stop ended the process, so its exit is not the cause.
			return nil, fmt.Errorf("provider binary %s: %w", binary, context.Cause(ctx))
		}
		if errors.Is(err, errExited) {
			// The provider is given no credentials, so its stderr holds none.
			return nil, fmt.Errorf("provider binary %s exited before serving: %s%s", binary, exitStatus(cmd, waitErr), p.stderr.quoted())
		}

		return nil, fmt.Errorf("provider binary %s: %w", binary, err)
	}

	return p, nil
}

var errExited = errors.New("exited")

// await waits for the socket, then for the answer to Describe.
func (p *Provider) await(ctx context.Context, socket string) (*providerv1alpha1.Client, []*providerv1alpha1.Declaration, error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()

	tick := time.NewTicker(socketPoll)
	defer tick.Stop()
	for {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		select {
		case <-p.exited:
			return nil, nil, errExited
		case <-ctx.Done():
			return nil, nil, fmt.Errorf("no socket yet: %w", ctx.Err())
		case <-tick.C:
		}
	}

	client, err := providerv1alpha1.Dial("unix://"+socket, nil)
	if err != nil {
		return nil, nil, err
	}
	type answer struct {
		resp *providerv1alpha1.DescribeResponse
		err  error
	}
	done := make(chan answer, 1)
	go func() {
		resp, err := client.Describe(ctx, &providerv1alpha1.DescribeRequest{}, grpc.WaitForReady(true))
		done <- answer{resp, err}
	}()
	select {
	case <-p.exited:
		_ = client.Close()

		return nil, nil, errExited
	case a := <-done:
		if a.err != nil {
			_ = client.Close()

			return nil, nil, fmt.Errorf("describe: %w", a.err)
		}

		return client, a.resp.GetDeclarations(), nil
	}
}

// Pid returns the provider's process ID.
func (p *Provider) Pid() int { return p.cmd.Process.Pid }

// Stop closes the client, ends the process and removes the socket directory.
// It returns once all three are done, and is safe to call more than once and
// from several goroutines.
func (p *Provider) Stop() {
	p.stopOnce.Do(func() {
		p.mu.Lock()
		p.stopped = true
		client := p.Client
		p.mu.Unlock()
		if client != nil {
			_ = client.Close()
		}
		_ = p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-p.exited:
		case <-time.After(stopGrace):
			_ = p.cmd.Process.Kill()
			<-p.exited
		}
		_ = os.RemoveAll(p.dir) //nolint:gosec // G703: the directory newSocketDir made in StartProvider, not a path from input
		p.unlock()
	})
}

// exitStatus describes how a process that Wait returned for ended.
func exitStatus(cmd *exec.Cmd, waitErr error) string {
	if cmd.ProcessState != nil {
		return cmd.ProcessState.String()
	}

	return fmt.Sprint(waitErr)
}

// tailWriter keeps the last limit bytes written to it.
type tailWriter struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func (w *tailWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, b...)
	if over := len(w.buf) - w.limit; over > 0 {
		w.buf = w.buf[over:]
	}

	return len(b), nil
}

// quoted returns what the process wrote, for the end of an error, or nothing.
func (w *tailWriter) quoted() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	text := strings.TrimSpace(string(w.buf))
	if text == "" {
		return ""
	}

	return fmt.Sprintf(" (stderr: %q)", text)
}
