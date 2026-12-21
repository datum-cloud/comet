// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"go.datum.net/comet/pkg/gnmitest"
)

const chassisConfig = `{"components": {"component": [
  {"name": "fan-1", "state": {"type": "openconfig-platform-types:FAN", "serial-no": "FAN0001"}},
  {"name": "chassis", "state": {"type": "openconfig-platform-types:CHASSIS"}}
]}}`

func newCA(t *testing.T) *gnmitest.CA {
	t.Helper()
	ca, err := gnmitest.NewCA()
	if err != nil {
		t.Fatal(err)
	}

	return ca
}

func issue(t *testing.T, ca *gnmitest.CA, names ...string) tls.Certificate {
	t.Helper()
	cert, err := ca.Issue(names...)
	if err != nil {
		t.Fatal(err)
	}

	return cert
}

// startTarget runs a target that requires a client certificate, and returns
// the config that reaches it. mutate changes the target.
func startTarget(t *testing.T, mutate func(*gnmitest.Config)) (*gnmitest.Target, Config) {
	t.Helper()
	ca := newCA(t)
	cfg := gnmitest.Config{
		Certificate:     issue(t, ca, "element-1.example.com", "127.0.0.1"),
		ClientCAs:       ca.Pool(),
		Serial:          "SN0001",
		Model:           "model-1",
		SoftwareVersion: "1.2.3",
		InitialConfig:   []byte(chassisConfig),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	target, err := gnmitest.Start(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(target.Close)

	return target, Config{
		Addresses:   []string{"127.0.0.1"},
		Port:        portOf(t, target.Addr()),
		RootCAs:     ca.Pool(),
		Certificate: issue(t, ca, "agent"),
	}
}

func portOf(t *testing.T, addr string) int32 {
	t.Helper()
	_, text, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.ParseInt(text, 10, 32)
	if err != nil {
		t.Fatal(err)
	}

	return int32(port)
}

func dial(t *testing.T, cfg Config) (*Session, error) {
	t.Helper()
	s, err := Dial(t.Context(), cfg)
	if err == nil {
		t.Cleanup(s.Close)
	}

	return s, err
}

func mustDial(t *testing.T, cfg Config) *Session {
	t.Helper()
	s, err := dial(t, cfg)
	if err != nil {
		t.Fatal(err)
	}

	return s
}

func TestDialRefusesServer(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *Config){
		"another server name": func(_ *testing.T, c *Config) { c.ServerName = "element-2.example.com" },
		"another CA":          func(t *testing.T, c *Config) { c.RootCAs = newCA(t).Pool() },
	} {
		t.Run(name, func(t *testing.T) {
			target, cfg := startTarget(t, nil)
			change(t, &cfg)
			if _, err := dial(t, cfg); !errors.Is(err, ErrTLS) {
				t.Errorf("error = %v, want ErrTLS", err)
			}
			if got := len(target.GetRequests()); got != 0 {
				t.Errorf("the target received %d Gets, want none", got)
			}
		})
	}
}

func TestDialServerName(t *testing.T) {
	_, cfg := startTarget(t, nil)
	cfg.ServerName = "element-1.example.com"
	if got, want := mustDial(t, cfg).Address(), net.JoinHostPort("127.0.0.1", strconv.Itoa(int(cfg.Port))); got != want {
		t.Errorf("address = %s, want %s", got, want)
	}
}

// The element's certificate must carry the IPv6 address when no server name
// is set.
func TestDialIPv6(t *testing.T) {
	for name, tc := range map[string]struct {
		san  string
		want error
	}{
		"in the certificate":     {"::1", nil},
		"not in the certificate": {"2001:db8::1", ErrTLS},
	} {
		t.Run(name, func(t *testing.T) {
			ca := newCA(t)
			target, cfg := startTarget(t, func(c *gnmitest.Config) {
				c.Certificate, c.ClientCAs = issue(t, ca, tc.san), ca.Pool()
			})
			cfg.RootCAs, cfg.Certificate = ca.Pool(), issue(t, ca, "agent")
			cfg.Addresses, cfg.Port = []string{"::1"}, forwardIPv6(t, target.Addr())

			s, err := dial(t, cfg)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			if err != nil {
				return
			}
			if id, err := s.Identity(t.Context()); err != nil || id.Serial != "SN0001" {
				t.Errorf("identity = %+v, %v; want serial SN0001", id, err)
			}
		})
	}
}

// forwardIPv6 listens on the IPv6 loopback and forwards to addr, because the
// fake target listens on IPv4 only.
func forwardIPv6(t *testing.T, addr string) int32 {
	t.Helper()
	l, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", addr)
			if err != nil {
				_ = in.Close()

				continue
			}
			pipe := func(dst, src net.Conn) {
				_, _ = io.Copy(dst, src)
				_ = dst.Close()
			}
			go pipe(out, in)
			go pipe(in, out)
		}
	}()

	return portOf(t, l.Addr().String())
}

func TestDialClientCertificate(t *testing.T) {
	target, cfg := startTarget(t, nil)
	mustDial(t, cfg)

	other := cfg
	other.Certificate = issue(t, newCA(t), "agent")
	if _, err := dial(t, other); !errors.Is(err, ErrTLS) {
		t.Errorf("with another CA's certificate: error = %v, want ErrTLS", err)
	}

	none := cfg
	none.Certificate = tls.Certificate{}
	if _, err := dial(t, none); err == nil {
		t.Error("without a certificate: dialed, want an error")
	}
	if got := len(target.GetRequests()); got != 0 {
		t.Errorf("the target received %d Gets, want none", got)
	}
}

// alertConn fails each write, and reads an alert only a while after that, or
// nothing if it was closed first.
type alertConn struct {
	net.Conn
	alert, closed chan struct{}
}

func (c *alertConn) Write([]byte) (int, error) {
	time.AfterFunc(20*time.Millisecond, func() { close(c.alert) })

	return 0, syscall.EPIPE
}

func (c *alertConn) Read([]byte) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	case <-c.alert:
		return 0, &net.OpError{Op: "remote error", Err: errors.New("tls: bad certificate")}
	}
}

// An element that refuses the client certificate closes the connection right
// after its alert, so a write can fail before the alert is read.
func TestAlertAfterFailedWrite(t *testing.T) {
	f := newFailure()
	raw := &alertConn{alert: make(chan struct{}), closed: make(chan struct{})}
	conn := &watchedConn{Conn: raw, failure: f}
	read := make(chan struct{})
	go func() {
		defer close(read)
		_, _ = conn.Read(nil)
	}()
	if _, err := conn.Write(nil); !errors.Is(err, syscall.EPIPE) {
		t.Errorf("write error = %v, want EPIPE", err)
	}
	// What gRPC does after a failed write.
	close(raw.closed)
	<-read
	if err := f.cause(nil); !isTLSRefusal(err) {
		t.Errorf("cause = %v, want the alert", err)
	}
}

func TestDialSettings(t *testing.T) {
	_, valid := startTarget(t, nil)
	for name, change := range map[string]func(*Config){
		"no address":                  func(c *Config) { c.Addresses = nil },
		"no port":                     func(c *Config) { c.Port = 0 },
		"no CA":                       func(c *Config) { c.RootCAs = nil },
		"a password without username": func(c *Config) { c.Password = "x" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := valid
			change(&cfg)
			if _, err := dial(t, cfg); err == nil {
				t.Error("dialed, want an error")
			}
		})
	}
}

// droppingTarget closes each connection when it receives Capabilities.
type droppingTarget struct {
	gpb.UnimplementedGNMIServer
	net.Listener
	conns chan net.Conn
}

func (d *droppingTarget) Accept() (net.Conn, error) {
	conn, err := d.Listener.Accept()
	if err == nil {
		d.conns <- conn
	}

	return conn, err
}

func (d *droppingTarget) Capabilities(ctx context.Context, _ *gpb.CapabilityRequest) (*gpb.CapabilityResponse, error) {
	_ = (<-d.conns).Close()
	<-ctx.Done()

	return nil, ctx.Err()
}

// A connection lost during a call is a connection failure, so that Dial tries
// the next address, although gRPC can fail the call before it reports that the
// connection is gone.
func TestDialConnectionLostInCall(t *testing.T) {
	ca := newCA(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	target := &droppingTarget{Listener: l, conns: make(chan net.Conn, 1)}
	cert := issue(t, ca, "127.0.0.1")
	server := grpc.NewServer(grpc.Creds(credentials.NewServerTLSFromCert(&cert)))
	gpb.RegisterGNMIServer(server, target)
	go func() { _ = server.Serve(target) }()
	t.Cleanup(server.Stop)

	cfg := Config{
		Addresses: []string{"127.0.0.1"}, Port: portOf(t, l.Addr().String()),
		RootCAs: ca.Pool(), Certificate: issue(t, ca, "agent"),
	}
	for range 200 {
		if _, err := dial(t, cfg); err == nil || errors.Is(err, ErrRPC) || errors.Is(err, ErrTLS) {
			t.Fatalf("error = %v, want a connection error", err)
		}
	}
}

func TestDialAddresses(t *testing.T) {
	t.Run("a dead address is skipped", func(t *testing.T) {
		_, cfg := startTarget(t, nil)
		// The target listens on 127.0.0.1 only.
		cfg.Addresses = []string{"127.0.0.2", "127.0.0.1"}
		if got := mustDial(t, cfg).Address(); !strings.HasPrefix(got, "127.0.0.1:") {
			t.Errorf("address = %s, want the second", got)
		}
	})

	t.Run("a TLS refusal ends the attempt", func(t *testing.T) {
		ca := newCA(t)
		_, cfg := startTarget(t, func(c *gnmitest.Config) {
			c.Certificate, c.ClientCAs = issue(t, ca, "localhost"), ca.Pool()
		})
		cfg.RootCAs, cfg.Certificate = ca.Pool(), issue(t, ca, "agent")
		cfg.Addresses = []string{"localhost"}
		mustDial(t, cfg)

		cfg.Addresses = []string{"127.0.0.1", "localhost"}
		if _, err := dial(t, cfg); !errors.Is(err, ErrTLS) {
			t.Errorf("error = %v, want ErrTLS from the first address", err)
		}
	})

	t.Run("no address answers", func(t *testing.T) {
		_, cfg := startTarget(t, nil)
		// A port that was in use a moment ago and now refuses connections.
		// Closing the target instead would race with the first dial.
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		cfg.Port = portOf(t, l.Addr().String())
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		cfg.Addresses = []string{"127.0.0.1", "127.0.0.2"}
		_, first := dial(t, cfg)
		_, second := dial(t, cfg)
		if first == nil || errors.Is(first, ErrTLS) || errors.Is(first, ErrRPC) {
			t.Fatalf("error = %v, want a connection error", first)
		}
		// The text goes to status on every retry.
		if first.Error() != second.Error() {
			t.Errorf("equal failures have different text:\n%v\n%v", first, second)
		}
		for _, address := range cfg.Addresses {
			if !strings.Contains(first.Error(), address) {
				t.Errorf("error %q does not name %s", first, address)
			}
		}
	})
}

func TestCallCredentials(t *testing.T) {
	_, cfg := startTarget(t, func(c *gnmitest.Config) { c.Username, c.Password = "comet", "correct-horse" })
	cfg.Username, cfg.Password = "comet", "correct-horse"
	if _, err := mustDial(t, cfg).Identity(t.Context()); err != nil {
		t.Error(err)
	}

	cfg.Password = "battery-staple"
	if _, err := dial(t, cfg); !errors.Is(err, ErrRPC) || !strings.Contains(err.Error(), "Unauthenticated") {
		t.Errorf("wrong password: error = %v, want ErrRPC naming Unauthenticated", err)
	}
}

// A session ends with its connection. It must not reconnect, because the new
// connection could reach another element.
func TestSessionEndsWithConnection(t *testing.T) {
	target, cfg := startTarget(t, nil)
	s := mustDial(t, cfg)
	if err := s.Err(); err != nil {
		t.Fatalf("Err = %v on a live session", err)
	}
	target.DropConnections()
	select {
	case <-s.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not end")
	}
	if s.Err() == nil || errors.Is(s.Err(), ErrClosed) {
		t.Errorf("Err = %v, want the lost connection", s.Err())
	}
	if _, err := s.Client().Capabilities(t.Context(), &gpb.CapabilityRequest{}); err == nil {
		t.Error("a call on an ended session succeeded")
	}
	if got := target.Connections(); got != 0 {
		t.Errorf("the target has %d connections, want none", got)
	}
}

func TestClose(t *testing.T) {
	target, cfg := startTarget(t, nil)
	s := mustDial(t, cfg)
	if got := target.Connections(); got != 1 {
		t.Errorf("the target has %d connections, want 1", got)
	}
	s.Close()
	s.Close()
	<-s.Done()
	if !errors.Is(s.Err(), ErrClosed) {
		t.Errorf("Err = %v, want ErrClosed", s.Err())
	}
	for deadline := time.Now().Add(10 * time.Second); target.Connections() != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the connection is still open")
		}
	}
}

func TestReceiveLimit(t *testing.T) {
	const size = 5 << 20 // over gRPC's 4 MiB default
	large := fmt.Appendf(nil, `{"components": {"component": [
	  {"name": "chassis", "state": {"type": "CHASSIS"}},
	  {"name": "large", "state": {"description": "%s"}}]}}`, bytes.Repeat([]byte("x"), size))
	_, cfg := startTarget(t, func(c *gnmitest.Config) { c.InitialConfig = large })

	id, err := mustDial(t, cfg).Identity(t.Context())
	if err != nil {
		t.Fatalf("a response over 4 MiB: %v", err)
	}
	if id.Serial != "SN0001" {
		t.Errorf("serial = %q, want SN0001", id.Serial)
	}

	cfg.maxReceive = size - 1
	_, err = mustDial(t, cfg).Identity(t.Context())
	want := fmt.Sprintf("larger than the %d byte limit", size-1)
	if !errors.Is(err, ErrRPC) || !strings.Contains(err.Error(), want) {
		t.Errorf("a response over the limit: error = %v, want %q", err, want)
	}
}

// stubServer answers with what a test sets.
type stubServer struct {
	gpb.UnimplementedGNMIServer
	capabilities error
	get          func(path string) (*gpb.GetResponse, error)
	// typed replaces get for a test that tells config from state.
	typed     func(dataType gpb.GetRequest_DataType, path string) (*gpb.GetResponse, error)
	subscribe func(gpb.GNMI_SubscribeServer) error
}

func (s *stubServer) Subscribe(stream gpb.GNMI_SubscribeServer) error { return s.subscribe(stream) }

func (s *stubServer) Capabilities(context.Context, *gpb.CapabilityRequest) (*gpb.CapabilityResponse, error) {
	return &gpb.CapabilityResponse{SupportedEncodings: []gpb.Encoding{gpb.Encoding_JSON}}, s.capabilities
}

func (s *stubServer) Get(_ context.Context, req *gpb.GetRequest) (*gpb.GetResponse, error) {
	name := req.GetPath()[0].GetElem()[0].GetName()
	if s.typed != nil {
		return s.typed(req.GetType(), name)
	}

	return s.get(name)
}

// startStub serves stub with a certificate for names, and returns the config
// that reaches it.
func startStub(t *testing.T, stub *stubServer, names ...string) Config {
	t.Helper()
	ca := newCA(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(credentials.NewServerTLSFromCert(new(issue(t, ca, names...)))))
	gpb.RegisterGNMIServer(srv, stub)
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(srv.Stop)

	return Config{
		Addresses:   []string{"127.0.0.1"},
		Port:        portOf(t, l.Addr().String()),
		RootCAs:     ca.Pool(),
		Certificate: issue(t, ca, "agent"),
	}
}

// An element can put anything in its certificate and its errors, the
// credentials it was sent included.
func TestErrorText(t *testing.T) {
	const username, password = "operator-name", "correct-horse"
	echo := fmt.Sprintf("login %s:%s refused\n%s", username, password, strings.Repeat("x", 100_000))

	var longNames []string
	for i := range 50 { // Go stops listing the names at 100
		longNames = append(longNames, fmt.Sprintf("%s.%s.element-%d.example.com", username, password, i))
	}

	for name, tc := range map[string]struct {
		names []string
		stub  *stubServer
		want  error
	}{
		"in the certificate": {longNames, &stubServer{}, ErrTLS},
		"in the Capabilities error": {
			[]string{"127.0.0.1"}, &stubServer{capabilities: status.Error(codes.PermissionDenied, echo)}, ErrRPC,
		},
		"in the Get error": {
			[]string{"127.0.0.1"},
			&stubServer{get: func(string) (*gpb.GetResponse, error) { return nil, status.Error(codes.Internal, echo) }},
			ErrRPC,
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := startStub(t, tc.stub, tc.names...)
			cfg.Username, cfg.Password = username, password
			if errors.Is(tc.want, ErrTLS) {
				// Verifying a DNS name makes the error list the certificate's.
				cfg.ServerName = "element-1.example.com"
			}
			s, err := dial(t, cfg)
			if err == nil {
				_, err = s.Identity(t.Context())
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			if got := len(err.Error()); got > 2*maxText {
				t.Errorf("the error has %d bytes, want at most %d", got, 2*maxText)
			}
			for _, secret := range []string{username, password, "PRIVATE KEY"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("the error holds %q: %v", secret, err)
				}
			}
			if errors.Is(tc.want, ErrTLS) && !strings.Contains(err.Error(), "[redacted]") {
				t.Errorf("error = %v, want the certificate's names with the credentials redacted", err)
			}
		})
	}
}
