// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"fmt"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
)

// committedWatches keeps judging the health of each deployment's committed
// epoch after its stabilization window, with the same judge and the same
// health table as the window. It reports what it sees to the activation
// reconciler, which writes Ready: Unhealthy when a required peer or interface
// fails on a live subscription, and another reason while it cannot see the
// element. It never sends a Set and never recovers an epoch: returning a
// member is the rollout manager's job.
//
// A failure is reported only once it has held, without a break, for the
// hold-down, so that a neighbor reset of a few seconds does not fail a
// domain. Until then the watch reports what it did before. A member whose
// health fails flapCount times within flapWindow is Unhealthy at once, however
// short each failure, and stays so until health has held for flapWindow.
//
// It does not watch the owned config, so drift never makes a deployment
// Unhealthy. The manager runs it on the leader only.
type committedWatches struct {
	clock      clock.Clock
	holdDown   time.Duration
	flapCount  int
	flapWindow time.Duration
	// observed runs after the judge has taken a leaf and the watch has
	// reported its verdict.
	observed func(types.NamespacedName, gnmi.Leaf)
	// holding runs when a hold-down starts.
	holding func(types.NamespacedName)
	// metrics may be nil.
	metrics *agentMetrics

	mu      sync.Mutex
	queue   workqueue.TypedRateLimitingInterface[reconcile.Request]
	watches map[types.NamespacedName]*committedWatch
	// flaps outlives the watches of one deployment, so that a lost session or
	// subscription does not clear it.
	flaps   map[types.NamespacedName]*flapHistory
	stopped bool
}

const (
	// defaultHoldDown is the hold-down of an agent whose config sets none.
	defaultHoldDown = 30 * time.Second
	// defaultFlapCount and defaultFlapWindow are the flap settings of an
	// agent whose config sets none.
	defaultFlapCount  = 3
	defaultFlapWindow = 10 * time.Minute
)

// committedWatch is the watch of one deployment's committed epoch. Its
// owner's mu guards health, failing, hold and quiet.
type committedWatch struct {
	spec    committedSpec
	session *gnmi.Session
	cancel  context.CancelFunc
	done    chan struct{}
	health  outcome
	// failing is the latest Unhealthy verdict while hold runs.
	failing outcome
	hold    *holdDown
	// quiet runs while health holds after the member flapped, and fires
	// once it has held for the flap window.
	quiet *holdDown
}

// flapHistory is what the agent remembers of the health of one deployment's
// committed epoch across its watches, in memory only: an agent that restarts
// starts afresh. Its owner's mu guards it.
type flapHistory struct {
	uid   types.UID
	epoch int64
	// starts are the failure starts less than the flap window ago, oldest
	// first, as of the latest one.
	starts []time.Time
	// judged says whether a live subscription has given a verdict, and
	// healthy what the latest one was.
	judged, healthy bool
	// flapped says that the member flapped, and Ready reports Unhealthy
	// until health has held for the flap window.
	flapped bool
	// why is what failed at the latest failing verdict.
	why string
}

// failed records a failure start at now and returns how many starts are less
// than window apart from it, itself included.
func (h *flapHistory) failed(now time.Time, window time.Duration) int {
	h.starts = withinWindow(append(h.starts, now), now, window)

	return len(h.starts)
}

// withinWindow drops the starts, oldest first, that are window or more
// before now.
func withinWindow(starts []time.Time, now time.Time, window time.Duration) []time.Time {
	i := 0
	for i < len(starts) && now.Sub(starts[i]) >= window {
		i++
	}

	return starts[i:]
}

// holdDown is a timer of the watch, which fires at end: the hold-down of a
// failure the watch has not reported yet, or the wait for health to hold after
// a flap.
type holdDown struct {
	timer clock.Timer
	stop  chan struct{}
	end   time.Time
}

// endHold stops the hold-down, if one runs. The failure it held is not
// reported.
func (w *committedWatch) endHold() {
	if w.hold == nil {
		return
	}
	w.hold.timer.Stop()
	close(w.hold.stop)
	w.hold = nil
}

// endQuiet stops the wait for health to hold after a flap, if one runs.
func (w *committedWatch) endQuiet() {
	if w.quiet == nil {
		return
	}
	w.quiet.timer.Stop()
	close(w.quiet.stop)
	w.quiet = nil
}

// committedSpec is what a watch judges: one epoch of one deployment, by a
// judge built from the revision, the platform's health table and the journal.
// A watch whose spec or session changes starts again.
type committedSpec struct {
	uid      types.UID
	epoch    int64
	element  string
	revision string
	judge    string
}

// newCommittedWatches builds the watches with the clock, the hold-down, the
// flap settings and the test hooks of the agent's applier. A setting of zero
// is the default. A hold-down or flap window below zero is refused, and so is
// a flap count below two.
func newCommittedWatches(config applyConfig) (*committedWatches, error) {
	holdDown, flapCount, flapWindow := config.holdDown, config.flapCount, config.flapWindow
	switch {
	case holdDown < 0:
		return nil, fmt.Errorf("the hold-down of a committed epoch's health is %s: it must be zero, for the default of %s, or more", holdDown, defaultHoldDown)
	case holdDown == 0:
		holdDown = defaultHoldDown
	}
	switch {
	case flapCount < 0 || flapCount == 1:
		return nil, fmt.Errorf("the flap count of a committed epoch's health is %d: it must be zero, for the default of %d, or two or more", flapCount, defaultFlapCount)
	case flapCount == 0:
		flapCount = defaultFlapCount
	}
	switch {
	case flapWindow < 0:
		return nil, fmt.Errorf("the flap window of a committed epoch's health is %s: it must be zero, for the default of %s, or more", flapWindow, defaultFlapWindow)
	case flapWindow == 0:
		flapWindow = defaultFlapWindow
	}

	return &committedWatches{
		clock: config.clock, holdDown: holdDown, flapCount: flapCount, flapWindow: flapWindow,
		observed: config.observed, holding: config.holding,
		watches: map[types.NamespacedName]*committedWatch{},
		flaps:   map[types.NamespacedName]*flapHistory{},
	}, nil
}

// Start waits for ctx to end, then ends every watch.
func (c *committedWatches) Start(ctx context.Context) error {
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

// NeedLeaderElection makes the manager run committedWatches on the leader
// only.
func (*committedWatches) NeedLeaderElection() bool { return true }

// source queues a deployment each time what its watch sees changes.
func (c *committedWatches) source() source.Source {
	return source.Func(func(_ context.Context, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.queue = queue

		return nil
	})
}

// ensure keeps a watch of the committed epoch spec names, on session, judged
// by judge. With no session, or a judge that cannot judge, it holds no
// subscription and reports why. The activation reconciler never runs ensure
// and stop for one deployment at once.
func (c *committedWatches) ensure(key types.NamespacedName, spec committedSpec, session *gnmi.Session, judge *healthJudge) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped {
		return
	}
	old := c.watches[key]
	if old != nil && old.spec == spec && old.session == session &&
		(session == nil || session.Err() == nil || old.health.reason == cometv1alpha1.DeploymentReasonNoSession) {
		// The same watch, or one whose session ended and that already says so.
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	w := &committedWatch{spec: spec, session: session, cancel: cancel, done: make(chan struct{})}
	switch {
	case session == nil || session.Err() != nil:
		w.health = noCommittedSession(spec)
	case judge.broken != "":
		w.health = outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonPlatformNotSupported,
			fmt.Sprintf("the agent cannot judge the health of committed epoch %d of deployment %s: %s", spec.epoch, spec.element, judge.broken)}
	default:
		w.health = pendingCommitted(spec)
	}
	c.watches[key] = w
	if old != nil {
		old.cancel()
	}
	run := w.health.reason == cometv1alpha1.DeploymentReasonSubscriptionPending
	go func() {
		defer close(w.done)
		if old != nil {
			<-old.done
		}
		if run {
			w.run(ctx, c, key, judge)
		}
	}()
}

// stop ends the watch of a deployment, if there is one, waits for it, and
// forgets the deployment's flap history.
func (c *committedWatches) stop(key types.NamespacedName) {
	c.mu.Lock()
	w := c.watches[key]
	if w != nil {
		delete(c.watches, key)
	}
	delete(c.flaps, key)
	c.mu.Unlock()
	if w == nil {
		return
	}
	w.cancel()
	<-w.done
}

// health returns what the watch of the deployment's epoch sees, if there is
// one for that epoch under that UID.
func (c *committedWatches) health(key types.NamespacedName, uid types.UID, epoch int64) (outcome, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w := c.watches[key]
	if w == nil || w.spec.uid != uid || w.spec.epoch != epoch {
		return outcome{}, false
	}

	return w.health, true
}

// report records what the watch sees, ends any hold-down or wait after a
// flap, and queues the deployment if what it reports changed. A watch that was
// replaced reports nothing.
func (c *committedWatches) report(key types.NamespacedName, w *committedWatch, o outcome) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.watches[key] != w {
		return
	}
	c.set(key, w, o)
}

// set is report with c.mu held.
func (c *committedWatches) set(key types.NamespacedName, w *committedWatch, o outcome) {
	w.endHold()
	w.endQuiet()
	c.show(key, w, o)
}

// show records what the watch reports, with c.mu held, and leaves any
// timer running.
func (c *committedWatches) show(key types.NamespacedName, w *committedWatch, o outcome) {
	if w.health == o {
		return
	}
	w.health = o
	if c.queue != nil {
		c.queue.Add(reconcile.Request{NamespacedName: key})
	}
}

// judged reports the judge's verdict on a live subscription, and why is what
// fails, if anything. A failure the watch does not report yet starts the
// hold-down and keeps the reason the watch reports: the watch reports
// Unhealthy only if the judge still fails when the hold-down ends. If that
// reason is SubscriptionPending, its message says what fails and when the
// hold-down ends, because the subscription has synced. While the watch
// reports Unhealthy, a failure is reported at once.
//
// A failing verdict after a healthy one is a failure start, also when a lost
// session or subscription came between them. The first verdict after the
// agent starts follows none. The flapCount-th start within flapWindow reports
// Unhealthy at once, and so does every verdict after it until health has held
// for flapWindow.
func (c *committedWatches) judged(key types.NamespacedName, w *committedWatch, o outcome, why string) {
	c.mu.Lock()
	if c.watches[key] != w {
		c.mu.Unlock()

		return
	}
	fh := c.history(key, w.spec)
	switch o.reason {
	case cometv1alpha1.DeploymentReasonCommitted:
		fh.judged, fh.healthy = true, true
		if fh.flapped {
			c.recovering(key, w, fh)
			c.mu.Unlock()

			return
		}
	case cometv1alpha1.DeploymentReasonUnhealthy:
		if fh.judged && fh.healthy && fh.failed(c.clock.Now(), c.flapWindow) >= c.flapCount {
			fh.flapped = true
		}
		fh.judged, fh.healthy, fh.why = true, false, why
		if fh.flapped {
			c.set(key, w, flappedCommitted(w.spec, fh, c.flapWindow))
			c.mu.Unlock()

			return
		}
	}
	if o.reason != cometv1alpha1.DeploymentReasonUnhealthy || w.health.reason == cometv1alpha1.DeploymentReasonUnhealthy {
		c.set(key, w, o)
		c.mu.Unlock()

		return
	}
	w.failing = o
	h := w.hold
	started := h == nil
	if started {
		h = &holdDown{timer: c.clock.NewTimer(c.holdDown), stop: make(chan struct{}), end: c.clock.Now().Add(c.holdDown)}
		w.hold = h
	}
	// Otherwise the failure goes on, and the hold-down keeps its end.
	if w.health.reason == cometv1alpha1.DeploymentReasonSubscriptionPending {
		c.show(key, w, holdingCommitted(w.spec, why, h.end))
	}
	c.mu.Unlock()
	if !started {
		return
	}
	go func() {
		select {
		case <-h.timer.C():
			c.heldDown(key, w, h)
		case <-h.stop:
		}
	}()
	if c.holding != nil {
		c.holding(key)
	}
}

// heldDown reports the failure that hold-down h held, unless something ended
// it first.
func (c *committedWatches) heldDown(key types.NamespacedName, w *committedWatch, h *holdDown) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if w.hold != h || c.watches[key] != w {
		return
	}
	w.hold = nil
	if w.session.Err() != nil {
		// The session ended before run reported it: a lost session ends the
		// hold-down, and run reports NoSession.
		return
	}
	c.set(key, w, w.failing)
}

// history returns the flap history of the deployment's committed epoch, with
// c.mu held. A new epoch, or a new deployment of the same name, starts a new
// one.
func (c *committedWatches) history(key types.NamespacedName, spec committedSpec) *flapHistory {
	h := c.flaps[key]
	if h == nil || h.uid != spec.uid || h.epoch != spec.epoch {
		h = &flapHistory{uid: spec.uid, epoch: spec.epoch}
		c.flaps[key] = h
	}

	return h
}

// recovering reports a member that flapped and whose health holds, with c.mu
// held. It starts the wait for health to hold for the flap window, unless one
// runs, and keeps reporting Unhealthy until that wait ends.
func (c *committedWatches) recovering(key types.NamespacedName, w *committedWatch, h *flapHistory) {
	w.endHold()
	q := w.quiet
	started := q == nil
	if started {
		q = &holdDown{timer: c.clock.NewTimer(c.flapWindow), stop: make(chan struct{}), end: c.clock.Now().Add(c.flapWindow)}
		w.quiet = q
	}
	c.show(key, w, recoveringCommitted(w.spec, h, c.flapWindow, q.end))
	if !started {
		return
	}
	go func() {
		select {
		case <-q.timer.C():
			c.quieted(key, w, q)
		case <-q.stop:
		}
	}()
}

// quieted reports a member that flapped as healthy once its health has held
// for the flap window, unless something ended wait q first.
func (c *committedWatches) quieted(key types.NamespacedName, w *committedWatch, q *holdDown) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if w.quiet != q || c.watches[key] != w {
		return
	}
	w.quiet = nil
	if w.session.Err() != nil {
		// The session ended before run reported it: a lost session ends the
		// wait, and run reports NoSession.
		return
	}
	h := c.history(key, w.spec)
	h.flapped, h.starts = false, nil
	c.show(key, w, healthyCommitted(w.spec))
}

// endTimers ends the watch's hold-down and its wait after a flap, if either
// runs, without reporting.
func (c *committedWatches) endTimers(w *committedWatch) {
	c.mu.Lock()
	defer c.mu.Unlock()
	w.endHold()
	w.endQuiet()
}

// run subscribes to the health table, judges every event and subscribes
// again with backoff after a subscription ends, until ctx or the session
// ends. Every report that is not a verdict on a live subscription ends the
// hold-down and the wait after a flap, and so does the end of the watch: a new
// subscription, or a new agent, judges again and starts a full timer of its
// own.
func (w *committedWatch) run(ctx context.Context, c *committedWatches, key types.NamespacedName, judge *healthJudge) {
	defer c.endTimers(w)
	logger := log.FromContext(ctx).WithValues("deployment", key, "epoch", w.spec.epoch)
	backoff := wait.Backoff{Duration: resubscribeMin, Factor: 2, Cap: resubscribeMax, Steps: 1 << 30}
	judgeNow := func() {
		_, why := judge.verdict()
		c.judged(key, w, committedHealth(w.spec, judge), why)
	}
	paths := judge.paths()
	for ctx.Err() == nil && w.session.Err() == nil {
		judge.restart()
		c.report(key, w, pendingCommitted(w.spec))
		if len(paths) == 0 {
			// Nothing is required, so nothing can fail.
			judge.sync()
			judgeNow()
			select {
			case <-w.session.Done():
			case <-ctx.Done():
			}

			break
		}
		err := w.session.WatchLeaves(ctx, paths, func() {
			judge.sync()
			backoff = wait.Backoff{Duration: resubscribeMin, Factor: 2, Cap: resubscribeMax, Steps: 1 << 30}
			judgeNow()
		}, func(l gnmi.Leaf) {
			judge.observe(l)
			judgeNow()
			if c.observed != nil {
				c.observed(key, l)
			}
		})
		if ctx.Err() != nil || w.session.Err() != nil {
			break
		}
		// The element's error text stays in the log: status gets none.
		logger.V(1).Info("the health subscription of a committed epoch ended", "error", err)
		c.report(key, w, outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonSubscriptionFailed,
			fmt.Sprintf("the subscription to the health table of element %s ended, so the agent cannot judge the health of committed epoch %d: it subscribes again",
				w.spec.element, w.spec.epoch)})
		timer := c.clock.NewTimer(backoff.Step())
		select {
		case <-timer.C():
		case <-w.session.Done():
		case <-ctx.Done():
		}
		timer.Stop()
		if ctx.Err() == nil && w.session.Err() == nil {
			c.metrics.resync(subscriptionCommitted)
		}
	}
	if ctx.Err() == nil {
		// The session ended. Sessions queues the deployment, whose next
		// reconcile watches on the next session.
		c.report(key, w, noCommittedSession(w.spec))
	}
}

// committedHealth is what the judge says about a committed epoch on a live
// subscription.
func committedHealth(spec committedSpec, judge *healthJudge) outcome {
	pending, why := judge.verdict()
	switch {
	case pending:
		return pendingCommitted(spec)
	case why != "":
		return outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonUnhealthy,
			fmt.Sprintf("committed epoch %d, ConfigRevision %s, lost its health on element %s: %s. The agent does not recover a committed epoch: Ready turns True once health holds again",
				spec.epoch, spec.revision, spec.element, why)}
	}

	return healthyCommitted(spec)
}

func healthyCommitted(spec committedSpec) outcome {
	return outcome{metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted,
		fmt.Sprintf("element %s runs ConfigRevision %s, committed at epoch %d, and its health holds", spec.element, spec.revision, spec.epoch)}
}

// flappedCommitted is Unhealthy for a member that flapped and fails now.
func flappedCommitted(spec committedSpec, h *flapHistory, window time.Duration) outcome {
	return outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonUnhealthy,
		fmt.Sprintf("committed epoch %d, ConfigRevision %s, flapped on element %s: its health failed %d times within %s, and now %s. The agent does not recover a committed epoch: Ready turns True once health has held for %s",
			spec.epoch, spec.revision, spec.element, len(h.starts), window, h.why, window)}
}

// recoveringCommitted is Unhealthy for a member that flapped and whose health
// has held since end less the flap window.
func recoveringCommitted(spec committedSpec, h *flapHistory, window time.Duration, end time.Time) outcome {
	return outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonUnhealthy,
		fmt.Sprintf("committed epoch %d, ConfigRevision %s, flapped on element %s: its health failed %d times within %s, the last time because %s. Health holds again: Ready turns True at %s unless it fails before",
			spec.epoch, spec.revision, spec.element, len(h.starts), window, h.why, end.UTC().Format(time.RFC3339))}
}

func pendingCommitted(spec committedSpec) outcome {
	return outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonSubscriptionPending,
		fmt.Sprintf("the agent waits for element %s to confirm its subscription to the health table, to judge the health of committed epoch %d",
			spec.element, spec.epoch)}
}

// holdingCommitted is SubscriptionPending once the subscription has synced
// and a failure is held down until end.
func holdingCommitted(spec committedSpec, why string, end time.Time) outcome {
	return outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonSubscriptionPending,
		fmt.Sprintf("the agent is judging the health of committed epoch %d on element %s: %s; it reports Unhealthy at %s unless health holds again",
			spec.epoch, spec.element, why, end.UTC().Format(time.RFC3339))}
}

func noCommittedSession(spec committedSpec) outcome {
	return outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonNoSession,
		fmt.Sprintf("the agent holds no verified session to element %s, so it cannot judge the health of committed epoch %d: see the Reachable and IdentityVerified conditions of the NetworkElement",
			spec.element, spec.epoch)}
}

// readyChanged passes a deployment update whose Ready condition changed. The
// activation reconciler reads deployments from the cache, and a report skips
// a patch that leaves the cached status as it is. After two quick changes of
// what a watch sees, such as Unhealthy and back, the second report can read
// a cache that does not hold the first one yet, find nothing to change, and
// leave Ready as the first one wrote it. This queues the deployment once the
// cache holds the write, so the report runs again on what it wrote.
func readyChanged() predicate.TypedPredicate[client.Object] {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok := e.ObjectOld.(*cometv1alpha1.ConfigDeployment)
		after, ok2 := e.ObjectNew.(*cometv1alpha1.ConfigDeployment)
		if !ok || !ok2 {
			return false
		}
		was := meta.FindStatusCondition(before.Status.Conditions, cometv1alpha1.DeploymentConditionReady)
		is := meta.FindStatusCondition(after.Status.Conditions, cometv1alpha1.DeploymentConditionReady)
		if was == nil || is == nil {
			return was != is
		}

		return was.Status != is.Status || was.Reason != is.Reason || was.Message != is.Message || was.ObservedGeneration != is.ObservedGeneration
	}}
}

// unwatch ends the watch of a deployment's committed epoch, if there is one.
func (r *activationReconciler) unwatch(key types.NamespacedName) {
	if r.config.committed != nil {
		r.config.committed.stop(key)
	}
}

// watchCommitted watches the health of the deployment's active epoch if the
// journal records it as committed under the deployment's UID, and ends the
// watch otherwise: a new epoch is the stabilization window's to judge.
func (r *activationReconciler) watchCommitted(ctx context.Context, d *cometv1alpha1.ConfigDeployment, element *cometv1alpha1.NetworkElement, j *cometv1alpha1.ActivationJournal) error {
	key := client.ObjectKeyFromObject(d)
	c := committedEpoch(d, j)
	if r.config.committed == nil || c == nil {
		r.unwatch(key)

		return nil
	}
	judge, err := r.committedJudge(ctx, d, element, j, c)
	if err != nil {
		return err
	}
	var session *gnmi.Session
	if st, _, ok := r.elements.sessions.verified(key); ok {
		session = st.session
	}
	r.config.committed.ensure(key, committedSpec{
		uid: d.UID, epoch: c.Epoch, element: d.Name, revision: c.Revision, judge: judge.fingerprint(),
	}, session, judge)

	return nil
}

// committedJudge builds the judge of a committed epoch as its window did:
// from the revision's peers, the platform's health table, the deployment's
// activation settings and the journal's established peers.
func (r *activationReconciler) committedJudge(ctx context.Context, d *cometv1alpha1.ConfigDeployment, element *cometv1alpha1.NetworkElement,
	j *cometv1alpha1.ActivationJournal, c *cometv1alpha1.JournalCommit) (*healthJudge, error) {
	// The agent may get a revision, not list or watch one.
	var revision cometv1alpha1.ConfigRevision
	err := r.live.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: c.Revision}, &revision)
	if client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("get the committed revision: %w", err)
	}
	if err != nil {
		return &healthJudge{broken: fmt.Sprintf("its ConfigRevision %s does not exist", c.Revision)}, nil
	}
	var platform cometv1alpha1.Platform
	name := resolvedPlatform(element)
	err = r.elements.client.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: name}, &platform)
	if client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("get the platform: %w", err)
	}
	if name == "" || err != nil {
		return &healthJudge{broken: fmt.Sprintf("element %s has no Platform that exists", element.Name)}, nil
	}
	configured, err := revisionPeers(&revision)
	if err != nil {
		return &healthJudge{broken: fmt.Sprintf("the BGP neighbors of ConfigRevision %s cannot be read", c.Revision)}, nil
	}
	details, err := declarationDetails(platform.Status.Declaration)
	if err != nil {
		return &healthJudge{broken: fmt.Sprintf("the health table of Platform %s cannot be read", platform.Name)}, nil
	}
	settings := ptr.Deref(d.Spec.Activation, cometv1alpha1.ActivationSettings{})
	judge := newHealthJudge(details.GetHealth(), settings.RequiredInterfaces, requiredPeers(configured, settings.RequiredPeers),
		j.Spec.EstablishedPeers)
	// Only the peers the journal records are required after the commit.
	judge.fixed = true

	return judge, nil
}

// committedEpoch returns the journal's commit if it is the deployment's
// active epoch, committed under the UID the journal is bound to, which is
// the deployment's. A commit carried over by a rebind is not.
func committedEpoch(d *cometv1alpha1.ConfigDeployment, j *cometv1alpha1.ActivationJournal) *cometv1alpha1.JournalCommit {
	if j == nil || j.Spec.DeploymentUID != string(d.UID) {
		return nil
	}
	c := j.Spec.Committed
	if c == nil || c.DeploymentUID != string(d.UID) || c.Epoch != d.Spec.ActivationEpoch {
		return nil
	}
	if entry := journalEpoch(j, c.Epoch); entry == nil || entry.Stage != cometv1alpha1.ActivationStageCommitted {
		return nil
	}

	return c
}

// fingerprint identifies what a judge watches and requires, so that a watch
// starts again when the health table, the revision's peers or the settings
// change.
func (j *healthJudge) fingerprint() string {
	watches := make([]string, 0, len(j.watches))
	for _, w := range j.watches {
		watches = append(watches, fmt.Sprintf("%s=%q@%s", w.key, w.up, w.address))
	}
	established := make([]string, 0, len(j.established))
	for _, p := range j.peers {
		if j.established[p] {
			established = append(established, p.String())
		}
	}

	return fmt.Sprintf("%q|%q|%q|%q|%q", j.broken, j.interfaces, fmt.Sprint(j.peers), watches, established)
}
