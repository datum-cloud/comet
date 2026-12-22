// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/clock"

	"go.datum.net/comet/internal/gnmi"
)

// syncTimeout bounds how long an element may take to confirm a subscription.
const syncTimeout = time.Minute

var errSyncTimeout = errors.New("the element did not confirm the ON_CHANGE subscription in time")

// configWatches keeps a subscription to the owned config of each element that
// has a deployment, on the element's session. It tells what a comparison with
// the element's config needs to know: whether that config changed since the
// comparison began. The manager runs it on the leader only.
type configWatches struct {
	clock clock.Clock
	// enqueue queues an element for staging after a delay.
	enqueue func(key types.NamespacedName, after time.Duration)
	// metrics may be nil.
	metrics *agentMetrics

	mu      sync.Mutex
	watches map[types.NamespacedName]*configWatch
	stopped bool
}

// configWatch is the subscription to one element. Its owner's mu guards the
// fields below done.
type configWatch struct {
	owner *configWatches
	key   types.NamespacedName
	// The subscription's paths are the platform's, whose spec cannot change.
	session  *gnmi.Session
	platform types.UID
	cancel   context.CancelFunc
	done     chan struct{}

	// synced is whether the subscription is in place.
	synced bool
	// err is why the last attempt ended. It stays until one is in place.
	err error
	// changes counts changes of owned config, and ends of the subscription.
	changes uint64
	// settled is whether a comparison covers every change so far. Until one
	// does, the element is queued or being staged already.
	settled   bool
	settledAt time.Time
	// backoff spaces out the comparisons of an element that keeps changing.
	backoff wait.Backoff
}

func newConfigWatches(c clock.Clock) *configWatches {
	return &configWatches{clock: c, watches: map[types.NamespacedName]*configWatch{}}
}

// Start waits for ctx to end, then ends every subscription.
func (c *configWatches) Start(ctx context.Context) error {
	<-ctx.Done()

	c.mu.Lock()
	c.stopped = true
	watches := c.watches
	c.watches = nil
	c.mu.Unlock()
	for _, w := range watches {
		w.cancel()
	}
	for _, w := range watches {
		<-w.done
	}

	return nil
}

// NeedLeaderElection makes the manager run configWatches on the leader only.
func (*configWatches) NeedLeaderElection() bool { return true }

// ensure keeps a subscription to the element at key on a session, for one
// platform's paths. It returns nil once configWatches has stopped.
func (c *configWatches) ensure(key types.NamespacedName, session *gnmi.Session, platform types.UID, owned, never []*gpb.Path) *configWatch {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return nil
	}
	old := c.watches[key]
	if old != nil && old.session == session && old.platform == platform {
		return old
	}

	ctx, cancel := context.WithCancel(context.Background())
	w := &configWatch{
		owner: c, key: key, session: session, platform: platform,
		cancel: cancel, done: make(chan struct{}), backoff: newBackoff(),
	}
	c.watches[key] = w
	if old != nil {
		old.cancel()
	}
	go func() {
		defer close(w.done)
		if old != nil {
			<-old.done
		}
		w.run(ctx, owned, never)
	}()

	return w
}

// stop ends the subscription to an element, if there is one. The controller
// never runs stop and ensure for one element at once.
func (c *configWatches) stop(key types.NamespacedName) {
	c.mu.Lock()
	w := c.watches[key]
	c.mu.Unlock()
	if w == nil {
		return
	}
	w.cancel()
	<-w.done

	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.watches, key)
}

// run subscribes, waits for the subscription to end and starts again, until
// ctx or the session ends.
func (w *configWatch) run(ctx context.Context, owned, never []*gpb.Path) {
	c := w.owner
	backoff := newBackoff()
	for ctx.Err() == nil && w.session.Err() == nil {
		opened := c.clock.Now()
		err := w.subscribe(ctx, owned, never)
		if ctx.Err() != nil || w.session.Err() != nil {
			// Whoever ended it queues the element.
			return
		}
		w.ended(err)
		// The delay goes on growing for an element that ends each
		// subscription soon after it starts.
		if c.clock.Since(opened) >= backoffMax {
			backoff = newBackoff()
		}

		select {
		case <-c.clock.After(backoff.Step()):
		case <-w.session.Done():
		case <-ctx.Done():
		}
		if ctx.Err() == nil && w.session.Err() == nil {
			c.metrics.resync(subscriptionConfig)
		}
	}
}

// subscribe holds one subscription until it ends.
func (w *configWatch) subscribe(ctx context.Context, owned, never []*gpb.Path) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := w.owner.clock.NewTimer(syncTimeout)
	defer timer.Stop()
	synced := make(chan struct{})
	go func() {
		select {
		case <-timer.C():
			cancel(errSyncTimeout)
		case <-synced:
		case <-ctx.Done():
		}
	}()

	err := w.session.WatchOwned(ctx, owned, never, func() {
		close(synced)
		w.started()
	}, w.changed)
	if errors.Is(context.Cause(ctx), errSyncTimeout) {
		return fmt.Errorf("%w (%s)", errSyncTimeout, syncTimeout)
	}

	return err
}

func (w *configWatch) started() {
	w.owner.mu.Lock()
	defer w.owner.mu.Unlock()
	w.synced, w.err, w.settled = true, nil, false
	w.owner.enqueue(w.key, 0)
}

func (w *configWatch) ended(err error) {
	w.owner.mu.Lock()
	defer w.owner.mu.Unlock()
	w.synced, w.err, w.settled = false, err, false
	w.changes++
	w.owner.enqueue(w.key, 0)
}

// changed counts a change of owned config. It queues the element unless that
// has happened already since the last comparison.
func (w *configWatch) changed() {
	w.owner.mu.Lock()
	defer w.owner.mu.Unlock()
	w.changes++
	if !w.settled {
		return
	}
	w.settled = false
	if w.owner.clock.Since(w.settledAt) >= backoffMax {
		w.backoff = newBackoff()
	}
	w.owner.enqueue(w.key, w.backoff.Step())
}

// state returns whether the subscription is in place, and if not, why the
// last attempt ended, or nil while there is only the first.
func (w *configWatch) state() (synced bool, err error) {
	w.owner.mu.Lock()
	defer w.owner.mu.Unlock()

	return w.synced, w.err
}

// begin returns the count of changes, which a comparison takes before it
// reads the element.
func (w *configWatch) begin() uint64 {
	w.owner.mu.Lock()
	defer w.owner.mu.Unlock()

	return w.changes
}

// settle reports whether nothing changed since begin returned count. If it
// did, it returns how long to wait before the next comparison, which is
// longer each time.
func (w *configWatch) settle(count uint64) (bool, time.Duration) {
	w.owner.mu.Lock()
	defer w.owner.mu.Unlock()
	if w.changes != count {
		return false, w.backoff.Step()
	}
	w.settled, w.settledAt = true, w.owner.clock.Now()

	return true, 0
}
