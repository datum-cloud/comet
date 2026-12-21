// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
)

const (
	// MaxReceiveBytes bounds one message from an element. gRPC's own limit is
	// 4 MiB, which a read of every component or of a whole owned subtree can
	// pass on a large element.
	MaxReceiveBytes = 64 << 20

	// openTimeout bounds connecting to one address, from TCP to the
	// Capabilities response.
	openTimeout = 20 * time.Second

	// alertTimeout bounds how long a failed write waits for the element's TLS
	// alert.
	alertTimeout = time.Second

	// maxEncodings bounds the encodings Versions returns. gNMI defines five.
	maxEncodings = 16
)

var (
	// ErrTLS is wrapped by Dial's error when either side refused the other's
	// certificate or the TLS handshake failed in another way.
	ErrTLS = errors.New("TLS refused")

	// ErrRPC is wrapped by an error for a gNMI call that the element answered
	// with an error or with something comet cannot use.
	ErrRPC = errors.New("gNMI call failed")

	// ErrClosed is Session.Err after Close.
	ErrClosed = errors.New("session closed")

	errConnectionLost = errors.New("connection lost")
)

// Config is how to reach one element. Everything but Username and Password is
// required.
type Config struct {
	// Addresses are host names or IP addresses, tried in order.
	Addresses []string
	Port      int32

	// ServerName is the name the element's certificate must carry. When it is
	// empty, the certificate must carry the address dialed.
	ServerName string

	// RootCAs is what the element's certificate must chain to. The system
	// roots are never used.
	RootCAs *x509.CertPool

	// Certificate is the client certificate presented to the element.
	Certificate tls.Certificate

	// Username and Password are sent with every call when Username is set.
	Username string
	Password string

	// maxReceive replaces MaxReceiveBytes in tests.
	maxReceive int
}

func (c *Config) check() error {
	switch {
	case len(c.Addresses) == 0:
		return errors.New("no address")
	case c.Port < 1 || c.Port > 65535:
		return fmt.Errorf("port %d is out of range", c.Port)
	case c.RootCAs == nil || c.RootCAs.Equal(x509.NewCertPool()):
		return errors.New("no CA certificate")
	case len(c.Certificate.Certificate) == 0:
		return errors.New("no client certificate")
	case c.Username == "" && c.Password != "":
		return errors.New("a password without a username")
	}

	return nil
}

func (c *Config) receiveLimit() int {
	if c.maxReceive != 0 {
		return c.maxReceive
	}

	return MaxReceiveBytes
}

// Session is one gNMI connection to an element. Its methods are safe for
// concurrent use.
type Session struct {
	cfg     Config
	address string
	remote  netip.Addr
	conn    *grpc.ClientConn
	client  gpb.GNMIClient
	caps    *gpb.CapabilityResponse
	enc     gpb.Encoding

	endOnce sync.Once
	done    chan struct{}
	err     error
}

// Dial opens a session to the first of cfg's addresses that accepts a
// connection, and reads the element's capabilities. An address that cannot be
// connected to is skipped. A TLS refusal, or an element that answers with an
// error, ends the attempt without trying the rest.
//
// The error's text is bounded, and never holds the username, the password or
// key material.
func Dial(ctx context.Context, cfg Config) (*Session, error) {
	if err := cfg.check(); err != nil {
		return nil, fmt.Errorf("gNMI settings: %w", err)
	}

	var errs []error
	for _, host := range cfg.Addresses {
		address := net.JoinHostPort(host, strconv.Itoa(int(cfg.Port)))
		s, err := open(ctx, cfg, host, address)
		if err == nil {
			return s, nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", address, err))
		if errors.Is(err, ErrTLS) || errors.Is(err, ErrRPC) || ctx.Err() != nil {
			break
		}
	}

	return nil, errors.Join(errs...)
}

func open(ctx context.Context, cfg Config, host, address string) (*Session, error) {
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()

	// The dialer's default TCP keepalive finds a peer that went away without
	// closing the connection.
	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, cfg.connectionError(err)
	}

	serverName := cfg.ServerName
	if serverName == "" {
		serverName = host
	}
	watch := &watchedCreds{
		TransportCredentials: credentials.NewTLS(&tls.Config{
			MinVersion:   tls.VersionTLS12,
			RootCAs:      cfg.RootCAs,
			Certificates: []tls.Certificate{cfg.Certificate},
		}),
		serverName: serverName,
		failure:    newFailure(),
	}
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(watch),
		grpc.WithContextDialer(once(raw)),
		grpc.WithIdleTimeout(0),
		grpc.WithDisableServiceConfig(),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(cfg.receiveLimit())),
	}
	if cfg.Username != "" {
		opts = append(opts, grpc.WithPerRPCCredentials(callCredentials{cfg.Username, cfg.Password}))
	}
	conn, err := grpc.NewClient("passthrough:///"+address, opts...)
	if err != nil {
		_ = raw.Close()

		// Nothing was sent, so this is neither a TLS refusal nor the network.
		return nil, fmt.Errorf("set up the gRPC client: %s", cfg.scrub(err.Error()))
	}

	s := &Session{cfg: cfg, address: address, conn: conn, client: gpb.NewGNMIClient(conn), done: make(chan struct{})}
	if tcp, ok := raw.RemoteAddr().(*net.TCPAddr); ok {
		s.remote = plainAddr(tcp.AddrPort().Addr())
	}
	if err := s.handshake(ctx, watch.failure); err != nil {
		_ = conn.Close()
		_ = raw.Close()

		return nil, err
	}
	go s.watch() //nolint:gosec // G118: ctx covers opening the session, which outlives it and ends with Close

	return s, nil
}

// handshake connects and reads the element's capabilities.
func (s *Session) handshake(ctx context.Context, f *failure) error {
	s.conn.Connect()
	for state := s.conn.GetState(); state != connectivity.Ready; state = s.conn.GetState() {
		if state == connectivity.TransientFailure || !s.conn.WaitForStateChange(ctx, state) {
			return s.cfg.connectionError(f.cause(ctx.Err()))
		}
	}

	caps, err := s.client.Capabilities(ctx, &gpb.CapabilityRequest{})
	if err != nil {
		// gRPC can fail the call before it reports that the connection is gone,
		// but only after the read that found out.
		lost := status.Code(err) == codes.Unavailable && f.recorded()
		if lost || s.conn.GetState() != connectivity.Ready {
			return s.cfg.connectionError(f.cause(ctx.Err()))
		}

		return s.rpcError("Capabilities", err)
	}
	s.caps = caps
	for _, enc := range []gpb.Encoding{gpb.Encoding_JSON_IETF, gpb.Encoding_JSON} {
		if slices.Contains(caps.GetSupportedEncodings(), enc) {
			s.enc = enc

			return nil
		}
	}

	return fmt.Errorf("%w: the element supports neither JSON_IETF nor JSON encoding", ErrRPC)
}

// watch ends the session when its connection stops being usable, which
// includes the element asking clients to go away.
func (s *Session) watch() {
	for s.conn.GetState() == connectivity.Ready {
		// Close changes the state too, so this always returns.
		s.conn.WaitForStateChange(context.Background(), connectivity.Ready)
	}
	s.end(errConnectionLost)
}

func (s *Session) end(err error) {
	s.endOnce.Do(func() {
		s.err = err
		_ = s.conn.Close()
		close(s.done)
	})
}

// Client returns the session's gNMI client. Its calls fail once the session
// has ended. Its errors carry the element's own text, so callers must not
// publish them.
func (s *Session) Client() gpb.GNMIClient { return s.client }

// Address returns the host:port the session is connected to, as it was dialed.
func (s *Session) Address() string { return s.address }

// RemoteAddr returns the IP address the session is connected to, also when it
// was dialed by host name.
func (s *Session) RemoteAddr() netip.Addr { return s.remote }

// Redact prepares text the element supplied for a status or a log: it takes
// the session's username and password out and bounds the rest.
func (s *Session) Redact(text string) string { return s.cfg.scrub(text) }

// RedactAll takes the session's username and password out of text that the
// caller has bounded and made printable.
func (s *Session) RedactAll(text string) string { return s.cfg.redact(text) }

// Versions returns the gNMI version and the encodings, each once, that the
// element reported when the session opened.
func (s *Session) Versions() (gnmiVersion string, encodings []string) {
	for _, enc := range s.caps.GetSupportedEncodings() {
		if name := enc.String(); !slices.Contains(encodings, name) && len(encodings) < maxEncodings {
			encodings = append(encodings, name)
		}
	}

	return bound(s.caps.GetGNMIVersion()), encodings
}

// Done is closed when the session ends, by Close or by losing its connection.
func (s *Session) Done() <-chan struct{} { return s.done }

// Err returns nil while the session is live, then why it ended.
func (s *Session) Err() error {
	select {
	case <-s.done:
		return s.err
	default:
		return nil
	}
}

// Close ends the session and closes its connection.
func (s *Session) Close() { s.end(ErrClosed) }

// once returns a dialer that hands out conn on its first call and fails
// after that, so gRPC cannot reconnect.
func once(conn net.Conn) func(context.Context, string) (net.Conn, error) {
	conns := make(chan net.Conn, 1)
	conns <- conn

	return func(context.Context, string) (net.Conn, error) {
		select {
		case c := <-conns:
			return c, nil
		default:
			return nil, errConnectionLost
		}
	}
}

// callCredentials sends the username and password as gNMI does, in each
// call's metadata.
type callCredentials struct{ username, password string }

func (c callCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	md := map[string]string{"username": c.username}
	if c.password != "" {
		md["password"] = c.password
	}

	return md, nil
}

func (callCredentials) RequireTransportSecurity() bool { return true }

// failure is the first error of a connection attempt. gRPC reports only that
// an attempt failed, and wraps the reason in text.
type failure struct {
	mu  sync.Mutex
	err error
	// seen is closed when err is set.
	seen chan struct{}
}

func newFailure() *failure { return &failure{seen: make(chan struct{})} }

func (f *failure) record(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err == nil {
		f.err = err
		close(f.seen)
	}
}

func (f *failure) recorded() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.err != nil
}

// cause returns the recorded error, else fallback, else errConnectionLost.
func (f *failure) cause(fallback error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.err != nil:
		return f.err
	case fallback != nil:
		return fallback
	default:
		return errConnectionLost
	}
}

// watchedCreds verifies the element against serverName, whatever authority
// gRPC derives from the target, and records why a TLS handshake or a read
// after it failed. An element that refuses the client certificate under TLS
// 1.3 says so only after the client's side of the handshake is done.
type watchedCreds struct {
	credentials.TransportCredentials
	serverName string
	failure    *failure
}

func (w *watchedCreds) ClientHandshake(ctx context.Context, _ string, raw net.Conn) (net.Conn, credentials.AuthInfo, error) {
	conn, info, err := w.TransportCredentials.ClientHandshake(ctx, w.serverName, raw)
	if err != nil {
		w.failure.record(err)

		return nil, nil, err
	}

	return &watchedConn{Conn: conn, failure: w.failure}, info, nil
}

func (w *watchedCreds) Clone() credentials.TransportCredentials {
	return &watchedCreds{TransportCredentials: w.TransportCredentials.Clone(), serverName: w.serverName, failure: w.failure}
}

type watchedConn struct {
	net.Conn
	failure *failure
}

func (c *watchedConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if err != nil {
		c.failure.record(err)
	}

	return n, err
}

// Write holds back a failure until the read that is always pending has failed
// too. gRPC closes the connection when a write fails, and an alert that says
// why the element closed its side could then never be read.
func (c *watchedConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if err != nil {
		select {
		case <-c.failure.seen:
		case <-time.After(alertTimeout):
		}
	}

	return n, err
}
