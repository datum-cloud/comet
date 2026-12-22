// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"fmt"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// heartbeatInterval is the longest the agent leaves a deployment it serves
// without a heartbeat, the interval Galactic's fabric agent uses.
const heartbeatInterval = 30 * time.Second

// maxAgentVersion is the schema's bound on status.agentVersion.
const maxAgentVersion = 64

// heartbeats write status.heartbeatTime and status.agentVersion with every
// status change of a deployment the agent serves, and queue each deployment
// heartbeatInterval after its last heartbeat, so that one with nothing else
// to report still gets one. No event reports that an agent is alive, so this
// is a timer, on the agent's clock. The manager runs heartbeats on the leader
// only, as it does the reconcilers that write status, so a standby writes
// none. Every method is a no-op on nil.
type heartbeats struct {
	clock   clock.Clock
	version string
	metrics *agentMetrics

	mu     sync.Mutex
	due    map[types.NamespacedName]time.Time
	queues []workqueue.TypedRateLimitingInterface[reconcile.Request]
	// changed wakes Start when a due time changes.
	changed chan struct{}
}

func newHeartbeats(c clock.Clock, version string, m *agentMetrics) *heartbeats {
	return &heartbeats{
		clock: c, version: fmt.Sprintf("%.*s", maxAgentVersion, version), metrics: m,
		due: map[types.NamespacedName]time.Time{}, changed: make(chan struct{}, 1),
	}
}

// stamp sets the heartbeat in after, a status about to be written over
// before, if after changes anything else or the heartbeat is due. It reports
// whether it did. A heartbeat read from a stale cache is older than the one
// written, so it is due sooner: the agent writes one too many, never one too
// few.
func (h *heartbeats) stamp(before, after *cometv1alpha1.ConfigDeploymentStatus) bool {
	if h == nil {
		return false
	}
	// The API keeps whole seconds, so the heartbeat written is at most a
	// second before now, and the next one is due no later than
	// heartbeatInterval after the clock read here.
	now := h.clock.Now()
	last := before.HeartbeatTime
	// A heartbeat ahead of the clock, as a previous leader's can be, is due
	// too: otherwise none is written until the clock catches up.
	due := last == nil || !now.Before(last.Add(heartbeatInterval)) || last.After(now) || before.AgentVersion != h.version
	if !due && sameStatus(before, after) {
		return false
	}
	at := metav1.NewTime(now).Rfc3339Copy()
	after.HeartbeatTime, after.AgentVersion = &at, h.version

	return true
}

// sameStatus compares two statuses but for their heartbeats.
func sameStatus(a, b *cometv1alpha1.ConfigDeploymentStatus) bool {
	a, b = a.DeepCopy(), b.DeepCopy()
	a.HeartbeatTime, b.HeartbeatTime = nil, nil
	a.AgentVersion, b.AgentVersion = "", ""

	return equality.Semantic.DeepEqual(a, b)
}

// reported records the deployment's status as written, or as read when
// nothing needed writing, and queues the deployment when its next heartbeat
// is due.
func (h *heartbeats) reported(key types.NamespacedName, status *cometv1alpha1.ConfigDeploymentStatus) {
	if h == nil || status.HeartbeatTime == nil {
		return
	}
	h.metrics.heartbeat(key, status.HeartbeatTime.Time)
	// A heartbeat ahead of the clock is due now, so the deployment is queued
	// no later than heartbeatInterval from now.
	due := status.HeartbeatTime.Add(heartbeatInterval)
	if latest := h.clock.Now().Add(heartbeatInterval); due.After(latest) {
		due = latest
	}
	h.mu.Lock()
	h.due[key] = due
	h.mu.Unlock()
	h.wake()
}

// forget stops the heartbeats of a deployment the agent no longer serves.
func (h *heartbeats) forget(key types.NamespacedName) {
	if h == nil {
		return
	}
	h.metrics.heartbeatGone(key)
	h.mu.Lock()
	delete(h.due, key)
	h.mu.Unlock()
	h.wake()
}

func (h *heartbeats) wake() {
	select {
	case h.changed <- struct{}{}:
	default:
	}
}

// source queues a deployment when its heartbeat is due.
func (h *heartbeats) source() source.Source {
	return source.Func(func(_ context.Context, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.queues = append(h.queues, queue)

		return nil
	})
}

// Start queues each deployment once its heartbeat is due, until ctx ends.
func (h *heartbeats) Start(ctx context.Context) error {
	for {
		next, ok := h.queueDue()
		var timer clock.Timer
		var fired <-chan time.Time
		if ok {
			timer = h.clock.NewTimer(next.Sub(h.clock.Now()))
			fired = timer.C()
		}
		select {
		case <-ctx.Done():
		case <-h.changed:
		case <-fired:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// queueDue queues every deployment whose heartbeat is due, and returns when
// the next one is.
func (h *heartbeats) queueDue() (time.Time, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.clock.Now()
	var next time.Time
	ok := false
	for key, due := range h.due {
		if !due.After(now) {
			// The report that writes the heartbeat schedules the next one. A
			// reconcile that fails before it reports does not, so the
			// deployment is queued again in heartbeatInterval regardless.
			due = now.Add(heartbeatInterval)
			h.due[key] = due
			for _, q := range h.queues {
				q.Add(reconcile.Request{NamespacedName: key})
			}
		}
		if !ok || due.Before(next) {
			next, ok = due, true
		}
	}

	return next, ok
}

// NeedLeaderElection makes the manager run heartbeats on the leader only.
func (*heartbeats) NeedLeaderElection() bool { return true }
