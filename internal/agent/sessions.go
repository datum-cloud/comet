// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"math"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"go.datum.net/comet/internal/gnmi"
)

const (
	// The delay between attempts doubles from backoffMin to backoffMax, plus
	// up to a fifth at random, so it stays within two minutes.
	backoffMin    = time.Second
	backoffMax    = 100 * time.Second
	backoffJitter = 0.2

	// identityTimeout bounds reading an element's identity.
	identityTimeout = time.Minute
)

// phase is how far an element's worker got.
type phase int

const (
	// phaseConnecting is before the first attempt has an outcome.
	phaseConnecting phase = iota
	// phaseVerified holds a session to the expected element.
	phaseVerified
	// phaseRefused closed a session because of the element's identity.
	phaseRefused
	// phaseFailed could not open a session or read the identity.
	phaseFailed
	// phaseLost had a session, whose connection ended.
	phaseLost
)

// state is the outcome of a worker's last step.
type state struct {
	phase phase
	// session is set in phaseVerified only.
	session *gnmi.Session
	// identity and capabilities are set in phaseVerified and phaseRefused.
	identity    gnmi.Identity
	gnmiVersion string
	encodings   []string
	// err is set in phaseFailed.
	err error
}

// Sessions holds one gNMI session to each element at the agent's site, and
// reconnects with backoff. The manager runs it on the leader only, and it
// closes every session when it stops.
type Sessions struct {
	clock clock.Clock
	// metrics holds each element's session state. It may be nil.
	metrics *agentMetrics

	mu      sync.Mutex
	workers map[types.NamespacedName]*worker
	queues  []workqueue.TypedRateLimitingInterface[reconcile.Request]
	stopped bool
}

// worker keeps the session to one element.
type worker struct {
	settings settings
	cancel   context.CancelFunc
	// done is closed when the worker has closed its session and returned.
	done chan struct{}
	// state is guarded by Sessions.mu.
	state state
}

func newSessions(c clock.Clock) *Sessions {
	return &Sessions{clock: c, workers: map[types.NamespacedName]*worker{}}
}

// Get returns the live session to an element whose identity is verified. A
// caller that keeps the session watches its Done channel, and calls Get again
// when Source next queues the element.
func (s *Sessions) Get(key types.NamespacedName) (*gnmi.Session, bool) {
	st, _, ok := s.verified(key)

	return st.session, ok
}

// verified is Get, with the identity the element reported on the session and
// the settings the session was opened with. Those can differ from the
// element's current ones until the session is replaced.
func (s *Sessions) verified(key types.NamespacedName) (state, settings, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.workers[key]
	if w == nil || w.state.session == nil || w.state.session.Err() != nil {
		return state{}, settings{}, false
	}

	return w.state, w.settings, true
}

// Source queues an element each time its session opens, ends or is refused.
// Each controller that uses sessions watches a Source of its own.
func (s *Sessions) Source() source.Source {
	return source.Func(func(_ context.Context, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.queues = append(s.queues, queue)

		return nil
	})
}

// Start waits for ctx to end, then closes every session.
func (s *Sessions) Start(ctx context.Context) error {
	<-ctx.Done()

	s.mu.Lock()
	s.stopped = true
	workers := s.workers
	s.workers = nil
	s.mu.Unlock()
	for _, w := range workers {
		w.cancel()
	}
	for key, w := range workers {
		<-w.done
		s.metrics.sessionGone(key)
	}

	return nil
}

// NeedLeaderElection makes the manager run Sessions on the leader only.
func (*Sessions) NeedLeaderElection() bool { return true }

// ensure keeps a session to the element at key, opened with want, and returns
// its current state. When want differs from the settings in use, the old
// session closes before a new one opens.
func (s *Sessions) ensure(key types.NamespacedName, want settings) state {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return state{}
	}
	old := s.workers[key]
	if old != nil && old.settings.equal(want) {
		return old.state
	}

	ctx, cancel := context.WithCancel(context.Background())
	w := &worker{settings: want, cancel: cancel, done: make(chan struct{})}
	s.workers[key] = w
	s.metrics.session(key, w.state.phase)
	if old != nil {
		old.cancel()
	}
	go func() {
		defer close(w.done)
		if old != nil {
			<-old.done
		}
		s.run(ctx, key, w)
	}()

	return w.state
}

// has reports whether an element has a worker, connected or not.
func (s *Sessions) has(key types.NamespacedName) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.workers[key] != nil
}

// stop closes the session to an element, if there is one, and returns once it
// is closed. The worker stays in the map until then, so that Start waits for
// it too. The controller never runs stop and ensure for one element at once.
func (s *Sessions) stop(key types.NamespacedName) {
	s.mu.Lock()
	w := s.workers[key]
	s.mu.Unlock()
	if w == nil {
		return
	}
	w.cancel()
	<-w.done

	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.workers, key)
	s.metrics.sessionGone(key)
}

// publish records a worker's state and queues its element.
func (s *Sessions) publish(key types.NamespacedName, w *worker, st state) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w.state = st
	if s.workers[key] == w {
		// A worker that was replaced reports nothing.
		s.metrics.session(key, st.phase)
	}
	for _, queue := range s.queues {
		queue.Add(reconcile.Request{NamespacedName: key})
	}
}

// run opens a session, waits for it to end and starts again, until ctx ends.
func (s *Sessions) run(ctx context.Context, key types.NamespacedName, w *worker) {
	backoff := newBackoff()
	for ctx.Err() == nil {
		st := connect(ctx, w.settings)
		opened := s.clock.Now()
		if ctx.Err() == nil {
			s.publish(key, w, st)
		}
		if st.session != nil {
			select {
			case <-st.session.Done():
			case <-ctx.Done():
				st.session.Close()

				return
			}
			s.publish(key, w, state{phase: phaseLost})
			// The delay goes on growing for an element that drops each
			// session soon after it opens.
			if s.clock.Since(opened) >= backoffMax {
				backoff = newBackoff()
			}
		}

		select {
		case <-s.clock.After(backoff.Step()):
		case <-ctx.Done():
		}
	}
}

func newBackoff() wait.Backoff {
	return wait.Backoff{Duration: backoffMin, Factor: 2, Jitter: backoffJitter, Cap: backoffMax, Steps: math.MaxInt32}
}

// connect opens a session and verifies the element's identity on it. It
// leaves the session open only when the identity is the expected one.
func connect(ctx context.Context, want settings) state {
	session, err := gnmi.Dial(ctx, want.config)
	if err != nil {
		return state{phase: phaseFailed, err: err}
	}
	identityCtx, cancel := context.WithTimeout(ctx, identityTimeout)
	defer cancel()
	id, err := session.Identity(identityCtx)
	if err != nil {
		session.Close()

		return state{phase: phaseFailed, err: err}
	}

	st := state{identity: id}
	st.gnmiVersion, st.encodings = session.Versions()
	if want.serial == "" || id.Serial != want.serial {
		session.Close()
		st.phase = phaseRefused

		return st
	}
	st.phase, st.session = phaseVerified, session

	return st
}
