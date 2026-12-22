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
	"github.com/openconfig/gnmi/proto/gnmi_ext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/internal/render"
)

const (
	// resubscribeMin and resubscribeMax bound the wait before the agent
	// subscribes again after a subscription ended on a live session.
	resubscribeMin = time.Second
	resubscribeMax = 30 * time.Second

	// maxJournalAttempts bounds the updates of one journal write that lose
	// the lock to another writer.
	maxJournalAttempts = 5
)

// applyConfig is how setup builds the applier. comet-agent's production setup
// builds none yet.
type applyConfig struct {
	// clock runs the apply timeout, the stabilization window and the waits
	// before subscribing again. Tests pass a fake one.
	clock clock.Clock
	// stabilizing runs when a stabilization window starts, with the epoch.
	// Tests step the fake clock after it.
	stabilizing func(types.NamespacedName, int64)
	// observed runs after the judge has taken a leaf of the health table, so
	// a test steps the clock only once the leaf it changed is judged.
	observed func(types.NamespacedName, gnmi.Leaf)
}

// applier sends each accepted epoch to its element, judges its health for the
// stabilization window and commits it, or hands it over to recovery. It runs
// on the leader, with one worker per deployment, so a long Set or window
// holds up no other element.
type applier struct {
	client    client.Client
	live      client.Reader
	sessions  *Sessions
	providers *providers
	config    applyConfig
	// check is checkOutOfBand, except in tests.
	check func(context.Context, managedElement, []string) (outcome, error)

	started chan struct{}
	mu      sync.Mutex
	ctx     context.Context
	workers map[types.NamespacedName]*applyWorker
	wg      sync.WaitGroup
}

// applyWorker is the epoch one deployment is applying.
type applyWorker struct {
	epoch int64
	// wake is signalled when the element's session opens or ends.
	wake chan struct{}
}

func newApplier(c client.Client, live client.Reader, sessions *Sessions, providers *providers, config applyConfig) *applier {
	return &applier{
		client: c, live: live, sessions: sessions, providers: providers, config: config, check: checkOutOfBand,
		started: make(chan struct{}), workers: map[types.NamespacedName]*applyWorker{},
	}
}

// NeedLeaderElection is true: only the leader sends anything to an element.
func (*applier) NeedLeaderElection() bool { return true }

// Start runs until ctx ends, then waits for every worker. It passes each
// session change to the element's worker.
func (a *applier) Start(ctx context.Context) error {
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	if err := a.sessions.Source().Start(ctx, queue); err != nil {
		return fmt.Errorf("watch the sessions: %w", err)
	}
	a.mu.Lock()
	a.ctx = ctx
	close(a.started)
	a.mu.Unlock()
	go func() {
		<-ctx.Done()
		queue.ShutDown()
	}()
	for {
		item, shutdown := queue.Get()
		if shutdown {
			break
		}
		a.mu.Lock()
		if w := a.workers[item.NamespacedName]; w != nil {
			select {
			case w.wake <- struct{}{}:
			default:
			}
		}
		a.mu.Unlock()
		queue.Forget(item)
		queue.Done(item)
	}
	a.wg.Wait()

	return nil
}

// Apply starts the epoch's worker and returns.
func (a *applier) Apply(ctx context.Context, act *Activation) error {
	select {
	case <-a.started:
	case <-ctx.Done():
		return ctx.Err()
	}
	key := client.ObjectKeyFromObject(act.Deployment)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil {
		// The agent stops. The next one finds the epoch Accepted and records
		// it as ApplyFailed.
		return nil
	}
	if w := a.workers[key]; w != nil {
		return fmt.Errorf("deployment %s is still applying epoch %d", key.Name, w.epoch)
	}
	w := &applyWorker{epoch: act.Deployment.Spec.ActivationEpoch, wake: make(chan struct{}, 1)}
	a.workers[key] = w
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer func() {
			a.mu.Lock()
			delete(a.workers, key)
			a.mu.Unlock()
		}()
		logger := log.FromContext(a.ctx).WithValues("deployment", key, "epoch", w.epoch)
		a.run(log.IntoContext(a.ctx, logger), key, w, act)
	}()

	return nil
}

// Applying reports whether a worker of this agent holds the epoch.
func (a *applier) Applying(key types.NamespacedName, epoch int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	w := a.workers[key]

	return w != nil && w.epoch == epoch
}

// run applies one epoch. Every outcome is written to the journal, which
// queues the deployment, and the activation reconciler reports it. If the
// agent stops on the way, the epoch stays where the journal has it.
func (a *applier) run(ctx context.Context, key types.NamespacedName, w *applyWorker, act *Activation) {
	d := act.Deployment
	epoch := d.Spec.ActivationEpoch
	settings := *d.Spec.Activation

	commit, reason, why, err := a.plan(ctx, act)
	if err != nil {
		// Without the check the extension stays out, which is safe.
		log.FromContext(ctx).Error(err, "check the recovery target")
	}
	a.reportRecovery(ctx, key, epoch, commit, reason, why)
	if ctx.Err() != nil {
		return
	}

	failure := a.set(ctx, act.Session, applyRequest(act.Rendered, commit), seconds(settings.ApplyTimeoutSeconds))
	if ctx.Err() != nil {
		// The agent stops. The next one finds the epoch Accepted and records it
		// as ApplyFailed, since the element may hold it.
		return
	}
	if failure != "" {
		a.record(ctx, act, func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
			return applyFailed(j, epoch, fmt.Sprintf("the Set of epoch %d to element %s %s, so the element may or may not hold it: the agent never sends it again, and recovery compares the element with the revision",
				epoch, d.Name, failure), now)
		})

		return
	}
	if !a.record(ctx, act, func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
		return advanced(j, epoch, cometv1alpha1.ActivationStageAccepted, cometv1alpha1.ActivationStageApplied, "", now)
	}) {
		return
	}
	log.FromContext(ctx).Info("applied an epoch")

	judge, configured, err := a.judge(act)
	peersOf := func() []cometv1alpha1.EstablishedPeer {
		return judge.establishedPeers(configured, act.Journal.Spec.EstablishedPeers)
	}
	if err != nil {
		log.FromContext(ctx).Error(err, "read the health table and the peers")
		judge = &healthJudge{broken: fmt.Sprintf("the agent could not read the health table of Platform %s or the BGP neighbors of ConfigRevision %s",
			act.Platform.Name, act.Revision.Name)}
		// Nothing was learned about the peers.
		peersOf = func() []cometv1alpha1.EstablishedPeer { return act.Journal.Spec.EstablishedPeers }
	}
	session, why := a.stabilize(ctx, key, w, act, judge)
	if ctx.Err() != nil {
		return
	}
	if why == "" && commit != nil {
		why = a.confirm(ctx, session, commit, seconds(settings.ApplyTimeoutSeconds))
	}
	if ctx.Err() != nil {
		return
	}
	peers := peersOf()
	if why != "" {
		log.FromContext(ctx).Info("an applied epoch is unhealthy", "reason", why)
		a.record(ctx, act, func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
			return unhealthyJournal(j, epoch, why, peers, now)
		})

		return
	}
	if a.record(ctx, act, func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
		return committedJournal(j, epoch, peers, now)
	}) {
		log.FromContext(ctx).Info("committed an epoch")
	}
}

func seconds(n int32) time.Duration { return time.Duration(n) * time.Second }

// commitID names the commit of a deployment's epoch, so that a later leader
// can confirm or cancel it.
func commitID(d *cometv1alpha1.ConfigDeployment) string {
	return fmt.Sprintf("comet-%s-%d", d.UID, d.Spec.ActivationEpoch)
}

// rollbackDuration is how long the element waits for the confirmation: the
// stabilization window, and the apply timeout for the Set and the confirm.
func rollbackDuration(s cometv1alpha1.ActivationSettings) time.Duration {
	return seconds(s.StabilizationSeconds) + seconds(s.ApplyTimeoutSeconds)
}

// plan decides whether the Set carries the commit-confirmed extension. It
// does only where the platform declares it and the promotion has an eligible
// recovery target: otherwise the element's own rollback could restore a
// revision that originates a revoked prefix. Without the extension it returns
// the RequiresAgentRecovery reason and why.
func (a *applier) plan(ctx context.Context, act *Activation) (commit *gnmi_ext.Commit, reason, why string, err error) {
	d := act.Deployment
	if !act.Platform.Spec.CommitConfirmed {
		return nil, cometv1alpha1.DeploymentReasonCommitConfirmedUnsupported,
			fmt.Sprintf("Platform %s does not declare commit-confirmed", act.Platform.Name), nil
	}
	var target *cometv1alpha1.ConfigRevision
	if r := d.Spec.Recovery; r != nil && r.TargetRevisionRef != nil {
		target = &cometv1alpha1.ConfigRevision{}
		err := a.live.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: r.TargetRevisionRef.Name}, target)
		if apierrors.IsNotFound(err) {
			target = nil
		} else if err != nil {
			return nil, cometv1alpha1.DeploymentReasonNoEligibleRecovery,
				fmt.Sprintf("the agent could not read the recovery target of epoch %d", d.Spec.ActivationEpoch), err
		}
	}
	why, err = recoveryEligibility(d, target, revokedPrefixes(d))
	if err != nil {
		why = fmt.Sprintf("the agent could not check the recovery target of epoch %d", d.Spec.ActivationEpoch)
	}
	if why != "" {
		return nil, cometv1alpha1.DeploymentReasonNoEligibleRecovery, why, err
	}

	return &gnmi_ext.Commit{
		Id: commitID(d),
		Action: &gnmi_ext.Commit_Commit{Commit: &gnmi_ext.CommitRequest{
			RollbackDuration: durationpb.New(rollbackDuration(*d.Spec.Activation)),
		}},
	}, "", "", nil
}

// applyRequest is the rendered request with the commit-confirmed extension,
// if commit is set. The rendered request is left as it is, and the extension
// is outside what the rendered digest covers.
func applyRequest(r *render.Rendered, commit *gnmi_ext.Commit) *gpb.SetRequest {
	req := proto.Clone(r.Request).(*gpb.SetRequest)
	if commit != nil {
		req.Extension = append(req.Extension, &gnmi_ext.Extension{Ext: &gnmi_ext.Extension_Commit{Commit: commit}})
	}

	return req
}

// errTimedOut ends a call that ran out of its time on the agent's clock.
var errTimedOut = errors.New("timed out")

// withTimeout is context.WithTimeout on the agent's clock.
func (a *applier) withTimeout(ctx context.Context, d time.Duration) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	timer := a.config.clock.NewTimer(d)
	go func() {
		select {
		case <-timer.C():
			cancel(errTimedOut)
		case <-ctx.Done():
		}
	}()

	return ctx, func() {
		timer.Stop()
		cancel(nil)
	}
}

// set sends one Set and returns "" on success, or how it failed, without the
// element's text: it was refused, timed out or lost its connection.
func (a *applier) set(ctx context.Context, session *gnmi.Session, req *gpb.SetRequest, timeout time.Duration) string {
	call, cancel := a.withTimeout(ctx, timeout)
	defer cancel()
	err := session.Set(call, req)
	switch {
	case err == nil:
		return ""
	case errors.Is(context.Cause(call), errTimedOut):
		return fmt.Sprintf("got no answer within the apply timeout of %s", timeout)
	case errors.Is(err, gnmi.ErrNoAnswer):
		return "lost its connection before the element answered"
	default:
		log.FromContext(ctx).Info("the element refused a Set", "error", err)

		return "was refused by the element"
	}
}

// confirm confirms a commit-confirmed commit and returns "", or why the
// element did not take the confirmation. Without it the element rolls back
// when the rollback duration ends.
func (a *applier) confirm(ctx context.Context, session *gnmi.Session, commit *gnmi_ext.Commit, timeout time.Duration) string {
	req := &gpb.SetRequest{Extension: []*gnmi_ext.Extension{{Ext: &gnmi_ext.Extension_Commit{Commit: &gnmi_ext.Commit{
		Id: commit.GetId(), Action: &gnmi_ext.Commit_Confirm{Confirm: &gnmi_ext.CommitConfirm{}},
	}}}}}
	if failure := a.set(ctx, session, req, timeout); failure != "" {
		return fmt.Sprintf("the confirmation of commit %s %s, so the element rolls the change back once the rollback duration ends", commit.GetId(), failure)
	}

	return ""
}

// judge builds the health judge of the activation, and returns the peers of
// the revision's config.
func (a *applier) judge(act *Activation) (*healthJudge, []peer, error) {
	settings := act.Deployment.Spec.Activation
	details, err := declarationDetails(act.Platform.Status.Declaration)
	if err != nil {
		return nil, nil, err
	}
	configured, err := revisionPeers(act.Revision)
	if err != nil {
		return nil, nil, err
	}

	return newHealthJudge(details.GetHealth(), settings.RequiredInterfaces, requiredPeers(configured, settings.RequiredPeers),
		act.Journal.Spec.EstablishedPeers), configured, nil
}

// windowEnd is how a stabilization window ended.
type windowEnd int

const (
	windowHealthy windowEnd = iota
	windowUnhealthy
	// windowLost means a subscription ended, so health was not watched to
	// the end. The window starts again.
	windowLost
)

// stabilize watches health until it has held for the stabilization window,
// and returns the session it ended on and "", or why health failed. A lost
// subscription starts the window again, and a lost session waits for the
// next one, which gets the out-of-band check first.
func (a *applier) stabilize(ctx context.Context, key types.NamespacedName, w *applyWorker, act *Activation, judge *healthJudge) (*gnmi.Session, string) {
	session := act.Session
	backoff := wait.Backoff{Duration: resubscribeMin, Factor: 2, Cap: resubscribeMax, Steps: 1 << 30}
	gap := false
	for ctx.Err() == nil {
		if session.Err() != nil {
			session = a.waitSession(ctx, key, w)
			if session == nil {
				return nil, ""
			}
			gap = true
		}
		if gap {
			// The element was out of sight, and can have moved in band.
			result, err := runCheck(ctx, a.config.clock, a.check, session, act.Platform.Spec.NeverOwnedPaths)
			if err != nil {
				log.FromContext(ctx).Info("could not check out-of-band management", "error", err)
				if !a.sleep(ctx, backoff.Step()) {
					return nil, ""
				}

				continue
			}
			if result.status != metav1.ConditionTrue {
				return session, fmt.Sprintf("element %s is no longer managed out of band: %s", act.Deployment.Name, result.message)
			}
		}
		end, why := a.window(ctx, key, session, act, judge)
		switch end {
		case windowHealthy:
			return session, ""
		case windowUnhealthy:
			return session, why
		}
		gap = true
		if session.Err() == nil && !a.sleep(ctx, backoff.Step()) {
			return nil, ""
		}
	}

	return nil, ""
}

// sleep waits for d on the agent's clock, and reports false if ctx ended.
func (a *applier) sleep(ctx context.Context, d time.Duration) bool {
	timer := a.config.clock.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C():
		return true
	case <-ctx.Done():
		return false
	}
}

// waitSession waits for a verified session to the element, and returns nil if
// ctx ends first.
func (a *applier) waitSession(ctx context.Context, key types.NamespacedName, w *applyWorker) *gnmi.Session {
	for {
		if st, _, ok := a.sessions.verified(key); ok {
			return st.session
		}
		select {
		case <-w.wake:
		case <-ctx.Done():
			return nil
		}
	}
}

// healthEvent is what the subscriptions of a window report.
type healthEvent struct {
	leaf          *gnmi.Leaf
	healthSynced  bool
	configSynced  bool
	configChanged bool
	ended         bool
}

// window runs one stabilization window on a session: a subscription to the
// health table's leaves and one to the owned config, then the timer. Every
// event is judged, so health fails at once, and the window succeeds only when
// the timer ends with health intact.
func (a *applier) window(ctx context.Context, key types.NamespacedName, session *gnmi.Session, act *Activation, judge *healthJudge) (windowEnd, string) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	owned, never, err := ownedPaths(act.Platform)
	if err != nil {
		return windowUnhealthy, fmt.Sprintf("the owned paths of Platform %s cannot be read", act.Platform.Name)
	}
	events := make(chan healthEvent)
	send := func(e healthEvent) {
		select {
		case events <- e:
		case <-ctx.Done():
		}
	}
	var subscriptions sync.WaitGroup
	defer subscriptions.Wait()
	defer cancel()
	judge.restart()
	paths := judge.paths()
	healthSynced := len(paths) == 0 || judge.broken != ""
	if !healthSynced {
		subscriptions.Go(func() {
			err := session.WatchLeaves(ctx, paths, func() { send(healthEvent{healthSynced: true}) }, func(l gnmi.Leaf) { send(healthEvent{leaf: &l}) })
			log.FromContext(ctx).V(1).Info("the health subscription ended", "error", err)
			send(healthEvent{ended: true})
		})
	} else {
		judge.sync()
	}
	subscriptions.Go(func() {
		err := session.WatchOwned(ctx, owned, never, func() { send(healthEvent{configSynced: true}) }, func() { send(healthEvent{configChanged: true}) })
		log.FromContext(ctx).V(1).Info("the config subscription ended", "error", err)
		send(healthEvent{ended: true})
	})

	configSynced := false
	var timer clock.Timer
	var expired <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return windowLost, ""
		case <-expired:
			if pending, why := judge.verdict(); !pending && why == "" {
				return windowHealthy, ""
			}
		case e := <-events:
			switch {
			case e.ended:
				return windowLost, ""
			case e.leaf != nil:
				judge.observe(*e.leaf)
				if a.config.observed != nil {
					a.config.observed(key, *e.leaf)
				}
			case e.healthSynced:
				healthSynced = true
				judge.sync()
			case e.configSynced:
				// Changes the subscription missed come after the read
				// the comparison makes.
				configSynced = true
				if why := a.drift(ctx, session, act); why != "" {
					judge.configChanged(why)
				}
			case e.configChanged:
				if why := a.drift(ctx, session, act); why != "" {
					judge.configChanged(why)
				}
			}
		}
		if pending, why := judge.verdict(); !pending && why != "" {
			return windowUnhealthy, why
		}
		if timer == nil && healthSynced && configSynced {
			timer = a.config.clock.NewTimer(seconds(act.Deployment.Spec.Activation.StabilizationSeconds))
			expired = timer.C()
			if a.config.stabilizing != nil {
				a.config.stabilizing(key, act.Deployment.Spec.ActivationEpoch)
			}
		}
	}
}

// drift compares the element's owned config with the applied request and
// returns "" while they match, or what changed. A change to operational state
// does not count. A read that fails counts as a change it could not rule out.
func (a *applier) drift(ctx context.Context, session *gnmi.Session, act *Activation) string {
	owned, never, err := ownedPaths(act.Platform)
	if err != nil {
		return fmt.Sprintf("the owned paths of Platform %s cannot be read", act.Platform.Name)
	}
	readCtx, cancel := a.withTimeout(ctx, readTimeout)
	config, err := session.ReadOwned(readCtx, owned, never)
	cancel()
	if err != nil {
		return fmt.Sprintf("the agent could not read the owned config of element %s to check that only it changed it", act.Deployment.Name)
	}
	provider, ok := a.providers.live(act.Platform)
	if !ok {
		return fmt.Sprintf("the agent has no connection to provider %s to compare the owned config of element %s", act.Platform.Spec.Provider, act.Deployment.Name)
	}
	in := act.input
	in.Interfaces = config.Interfaces
	difference, err := render.Diff(ctx, bounded{provider}, in, act.Rendered, config.Updates)
	if err != nil {
		return fmt.Sprintf("the owned config of element %s no longer matches what the agent applied", act.Deployment.Name)
	}
	if difference.Class != cometv1alpha1.ChangeClassNoChange {
		return fmt.Sprintf("the owned config of element %s changed after the agent applied epoch %d, at %s",
			act.Deployment.Name, act.Deployment.Spec.ActivationEpoch, changedPaths(difference))
	}

	return ""
}

// changedPaths names the first paths of a difference.
func changedPaths(d *render.Difference) string {
	const shown = 3
	var names []string
	for i, p := range d.Paths {
		if i == shown {
			names = append(names, fmt.Sprintf("and %d more", len(d.Paths)-shown))

			break
		}
		names = append(names, p.Path)
	}
	if len(names) == 0 {
		return "an owned path"
	}

	return fmt.Sprint(names)
}

// record writes the journal as change makes it from the journal read from the
// API server, retrying while another writer wins the lock. It reports whether
// the write landed. It gives up when the journal no longer holds the epoch as
// change expects, or is bound elsewhere, and so does the worker.
func (a *applier) record(ctx context.Context, act *Activation, change func(*cometv1alpha1.ActivationJournal, metav1.Time) (*cometv1alpha1.ActivationJournal, error)) bool {
	backoff := wait.Backoff{Duration: resubscribeMin, Factor: 2, Cap: resubscribeMax, Steps: 1 << 30}
	for attempt := 1; ctx.Err() == nil; attempt++ {
		var j cometv1alpha1.ActivationJournal
		err := a.live.Get(ctx, client.ObjectKeyFromObject(act.Deployment), &j)
		if err == nil && j.Spec.DeploymentUID != string(act.Deployment.UID) {
			err = errStage
		}
		var next *cometv1alpha1.ActivationJournal
		if err == nil {
			next, err = change(&j, metav1.NewTime(a.config.clock.Now()))
		}
		if err == nil {
			err = a.client.Update(ctx, next)
		}
		switch {
		case err == nil:
			return true
		case errors.Is(err, errStage) || apierrors.IsNotFound(err):
			log.FromContext(ctx).Info("the journal moved on without this agent", "error", err)

			return false
		case apierrors.IsConflict(err) && attempt < maxJournalAttempts:
			continue
		}
		log.FromContext(ctx).Error(err, "write the journal")
		if !a.sleep(ctx, backoff.Step()) {
			return false
		}
	}

	return false
}

// reportRecovery writes RequiresAgentRecovery for the epoch: False when the
// element reverts on its own, True when only the agent can undo the epoch.
func (a *applier) reportRecovery(ctx context.Context, key types.NamespacedName, epoch int64, commit *gnmi_ext.Commit, reason, why string) {
	o := outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonCommitConfirmed,
		fmt.Sprintf("the agent sends epoch %d with the commit-confirmed extension, so the element rolls it back on its own unless the agent confirms it", epoch)}
	if commit == nil {
		o = outcome{metav1.ConditionTrue, reason,
			fmt.Sprintf("the agent sends epoch %d without the commit-confirmed extension, because %s: only the agent can undo it", epoch, why)}
	}
	for attempt := 1; attempt <= maxReportAttempts && ctx.Err() == nil; attempt++ {
		var d cometv1alpha1.ConfigDeployment
		if err := a.live.Get(ctx, key, &d); err != nil || d.Spec.ActivationEpoch != epoch {
			return
		}
		before := d.DeepCopy()
		meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{
			Type: cometv1alpha1.DeploymentConditionRequiresAgentRecovery, Status: o.status, Reason: o.reason,
			Message: fmt.Sprintf("%.*s", maxConditionMessage, o.message), ObservedGeneration: d.Generation,
		})
		if equality.Semantic.DeepEqual(before.Status, d.Status) {
			return
		}
		err := a.client.Status().Patch(ctx, &d, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
		if !apierrors.IsConflict(err) {
			if err != nil {
				log.FromContext(ctx).Error(err, "report RequiresAgentRecovery")
			}

			return
		}
	}
}
