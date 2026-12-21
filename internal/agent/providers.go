// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/stats"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// describeTimeout bounds one attempt with a provider, from TCP to the
// Describe response.
const describeTimeout = 20 * time.Second

// errProviderName is the reason no provider with such a name is called.
var errProviderName = errors.New("spec.provider is not a valid Service name")

// providerFiles are the paths of the PEM files for mutual TLS with providers.
type providerFiles struct{ cert, key, ca string }

func (f *providerFiles) load() (tls.Certificate, *x509.CertPool, error) {
	cert, err := tls.LoadX509KeyPair(f.cert, f.key)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("provider client certificate: %w", err)
	}
	raw, err := os.ReadFile(f.ca)
	if err != nil {
		return tls.Certificate{}, nil, fmt.Errorf("provider CA: %w", err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(raw) {
		return tls.Certificate{}, nil, fmt.Errorf("provider CA: %s holds no certificate", f.ca)
	}

	return cert, roots, nil
}

// providers keeps a connection to each provider a Platform names, and calls
// Describe on every new one. A provider's Service has one address whatever
// version runs behind it, so a new version shows as a new connection. The
// manager runs it on the leader only.
type providers struct {
	files providerFiles
	port  int
	clock clock.Clock
	// dial connects to host:port. Tests replace it.
	dial func(ctx context.Context, address string) (net.Conn, error)

	mu      sync.Mutex
	workers map[string]*providerWorker
	// answered are called with a provider's name each time it answers
	// Describe.
	answered []func(provider string)
	stopped  bool
}

// providerWorker calls one provider.
type providerWorker struct {
	cancel context.CancelFunc
	done   chan struct{}
	// The provider's last answer, and the connection it came on until that
	// ends. providers.mu guards all three.
	described    bool
	declarations []*providerv1alpha1.Declaration
	conn         *providerConn
}

func newProviders(files providerFiles, port int, c clock.Clock) *providers {
	return &providers{
		files: files,
		port:  port,
		clock: c,
		// The dialer's default TCP keepalive finds a provider that went away
		// without closing the connection.
		dial: func(ctx context.Context, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", address)
		},
		workers: map[string]*providerWorker{},
	}
}

func providerRequest(provider string) reconcile.Request {
	return reconcile.Request{NamespacedName: types.NamespacedName{Name: provider}}
}

// source queues what requests returns for a provider, each time that provider
// answers Describe.
func (p *providers) source(requests func(ctx context.Context, provider string) []reconcile.Request) source.Source {
	return source.Func(func(ctx context.Context, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.answered = append(p.answered, func(provider string) {
			for _, req := range requests(ctx, provider) {
				queue.Add(req)
			}
		})

		return nil
	})
}

// live returns a client for the provider that a platform names, or false when
// there is no connection to it or it no longer declares the semantics version
// that the platform pins.
func (p *providers) live(platform *cometv1alpha1.Platform) (providerv1alpha1.ProviderClient, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.workers[platform.Spec.Provider]
	if w == nil || w.conn == nil {
		return nil, false
	}
	if _, err := declared(platform, w.declarations); err != nil {
		return nil, false
	}

	return w.conn.client, true
}

// Start waits for ctx to end, then closes every connection.
func (p *providers) Start(ctx context.Context) error {
	<-ctx.Done()

	p.mu.Lock()
	p.stopped = true
	workers := p.workers
	p.workers = nil
	p.mu.Unlock()
	for _, w := range workers {
		w.cancel()
	}
	for _, w := range workers {
		<-w.done
	}

	return nil
}

// NeedLeaderElection makes the manager run providers on the leader only.
func (*providers) NeedLeaderElection() bool { return true }

// ensure keeps a connection to a provider, and returns its last answer and
// whether there is one. The name becomes part of a host name, so any name that
// is not a single DNS label is refused.
func (p *providers) ensure(name string) ([]*providerv1alpha1.Declaration, bool, error) {
	if len(validation.IsDNS1123Label(name)) > 0 {
		return nil, false, errProviderName
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return nil, false, nil
	}
	if w := p.workers[name]; w != nil {
		return w.declarations, w.described, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	w := &providerWorker{cancel: cancel, done: make(chan struct{})}
	p.workers[name] = w
	go func() {
		defer close(w.done)
		p.run(ctx, name, w)
	}()

	return nil, false, nil
}

// stop closes the connection to a provider, if there is one. The controller
// never runs stop and ensure for one provider at once.
func (p *providers) stop(name string) {
	p.mu.Lock()
	w := p.workers[name]
	p.mu.Unlock()
	if w == nil {
		return
	}
	w.cancel()
	<-w.done

	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.workers, name)
}

// run connects to a provider, asks for its declarations, waits for the
// connection to end and starts again, until ctx ends.
func (p *providers) run(ctx context.Context, name string, w *providerWorker) {
	backoff := newBackoff()
	for ctx.Err() == nil {
		opened := p.clock.Now()
		conn, declarations, err := p.describe(ctx, name)
		switch {
		case ctx.Err() != nil:
		case err != nil:
			log.Log.WithName("providers").Error(err, "call provider", "provider", name)
		default:
			p.publish(name, w, conn, declarations)
			select {
			case <-conn.ended:
			case <-ctx.Done():
			}
			p.disconnected(w)
			// The delay goes on growing for a provider that drops each
			// connection soon after it opens.
			if p.clock.Since(opened) >= backoffMax {
				backoff = newBackoff()
			}
		}
		if conn != nil {
			_ = conn.client.Close()
		}

		select {
		case <-p.clock.After(backoff.Step()):
		case <-ctx.Done():
		}
	}
}

func (p *providers) publish(name string, w *providerWorker, conn *providerConn, declarations []*providerv1alpha1.Declaration) {
	p.mu.Lock()
	w.described, w.declarations, w.conn = true, declarations, conn
	answered := slices.Clone(p.answered)
	p.mu.Unlock()
	for _, notify := range answered {
		notify(name)
	}
}

func (p *providers) disconnected(w *providerWorker) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w.conn = nil
}

// describe opens a connection to a provider and calls Describe on it. The
// files are read each time, so a renewed certificate needs no restart.
func (p *providers) describe(ctx context.Context, name string) (*providerConn, []*providerv1alpha1.Declaration, error) {
	cert, roots, err := p.files.load()
	if err != nil {
		return nil, nil, err
	}
	host := name + "." + installNamespace + ".svc"
	tlsConfig, err := providerv1alpha1.ClientTLSConfig(cert, roots, host)
	if err != nil {
		return nil, nil, err
	}

	conn := &providerConn{ended: make(chan struct{})}
	conn.client, err = providerv1alpha1.Dial("passthrough:///"+net.JoinHostPort(host, strconv.Itoa(p.port)), tlsConfig,
		grpc.WithContextDialer(p.dial),
		grpc.WithStatsHandler(conn),
		grpc.WithIdleTimeout(0),
		grpc.WithDisableServiceConfig(),
	)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, describeTimeout)
	defer cancel()
	resp, err := conn.client.Describe(ctx, &providerv1alpha1.DescribeRequest{})
	if err != nil {
		_ = conn.client.Close()

		return nil, nil, fmt.Errorf("describe %s: %w", host, err)
	}

	return conn, resp.GetDeclarations(), nil
}

// providerConn is a connection to a provider that notices its end.
type providerConn struct {
	client  *providerv1alpha1.Client
	endOnce sync.Once
	ended   chan struct{}
}

// HandleConn implements stats.Handler.
func (c *providerConn) HandleConn(_ context.Context, s stats.ConnStats) {
	if _, ok := s.(*stats.ConnEnd); ok {
		c.endOnce.Do(func() { close(c.ended) })
	}
}

// TagConn implements stats.Handler.
func (*providerConn) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context { return ctx }

// TagRPC implements stats.Handler.
func (*providerConn) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context { return ctx }

// HandleRPC implements stats.Handler.
func (*providerConn) HandleRPC(context.Context, stats.RPCStats) {}
