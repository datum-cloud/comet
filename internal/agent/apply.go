// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/gnmi/proto/gnmi_ext"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/internal/render"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

const (
	// resubscribeMin and resubscribeMax bound the wait before the agent
	// subscribes again after a subscription ended on a live session.
	resubscribeMin = time.Second
	resubscribeMax = 30 * time.Second
	// maxEstablishedPeers is the most peers the journal's establishedPeers
	// holds, as its schema says.
	maxEstablishedPeers = 256

	// maxJournalAttempts bounds the updates of one journal write that lose
	// the lock to another writer.
	maxJournalAttempts = 5

	// setRefused is how send reports a Set that the element refused.
	setRefused = "was refused by the element"
)

// applyConfig is how setup builds the applier. comet-agent's production setup
// builds none yet.
type applyConfig struct {
	// clock runs the apply timeout, the stabilization window, the hold-down
	// after the commit and the waits before subscribing again. Tests pass a
	// fake one.
	clock clock.Clock
	// holdDown is how long the health of a committed epoch must fail without
	// a break before Ready reports Unhealthy. Zero means defaultHoldDown, and
	// setup refuses a value below zero.
	holdDown time.Duration
	// flapCount is how many failure starts of a committed epoch's health
	// within flapWindow make Ready report Unhealthy at once, however short
	// each failure. Zero means defaultFlapCount, and setup refuses one or a
	// value below zero.
	flapCount int
	// flapWindow is the window flapCount counts in, and how long health must
	// then hold before Ready turns True again. Zero means defaultFlapWindow,
	// and setup refuses a value below zero.
	flapWindow time.Duration
	// holding runs when the hold-down of a committed epoch starts. Tests
	// step the fake clock after it.
	holding func(types.NamespacedName)
	// stabilizing runs when a stabilization window starts, with the epoch.
	// Tests step the fake clock after it.
	stabilizing func(types.NamespacedName, int64)
	// observed runs after the judge has taken a leaf of the health table, so
	// a test steps the clock only once the leaf it changed is judged. After
	// the commit it runs once the watch has also acted on the verdict, so a
	// hold-down the leaf starts or ends is already started or ended.
	observed func(types.NamespacedName, gnmi.Leaf)
	// compared runs after the window has compared the owned config, with
	// whether it could judge it, so a test steps the clock only after.
	compared func(types.NamespacedName, bool)
	// lost runs when a window has ended because a subscription did, after
	// its timers stopped and before the next window starts.
	lost func(types.NamespacedName, int64)
	// opened runs once a window has opened its subscriptions and armed its
	// limit, before it has synced.
	opened func(types.NamespacedName, int64)
	// finished runs once a worker has written its last journal update, before
	// it stops. A test holds a worker there to accept the next epoch while it
	// still runs.
	finished func(types.NamespacedName, int64)
	// recovering runs before a recovery worker reads or sends anything, with
	// the epoch. It returns false to stop the worker. Tests hold recovery
	// there to see the stage an epoch failed at.
	recovering func(context.Context, types.NamespacedName, int64) bool
	// backingOff runs once a recovery worker has armed the timer it waits on
	// before its next attempt. Tests step the fake clock after it.
	backingOff func(types.NamespacedName)
	// recovered runs once a recovery worker has written its outcome.
	recovered func(types.NamespacedName, int64)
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
	// events records why a recovery waits. It may be nil.
	events events.EventRecorder
	// reporter, metrics and heartbeats may be nil.
	reporter   *epochReporter
	metrics    *agentMetrics
	heartbeats *heartbeats

	started chan struct{}
	mu      sync.Mutex
	ctx     context.Context
	workers map[types.NamespacedName]*applyWorker
	// queues are queued a deployment whose worker stopped.
	queues []workqueue.TypedRateLimitingInterface[reconcile.Request]
	wg     sync.WaitGroup
}

// applyWorker is the epoch one deployment is applying or recovering.
type applyWorker struct {
	epoch int64
	// recovering is set for a worker that recovers the epoch.
	recovering bool
	// wake is signalled when the element's session opens or ends.
	wake chan struct{}
	// done closes once the worker has written its last journal update and
	// stopped.
	done chan struct{}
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
	epoch := act.Deployment.Spec.ActivationEpoch
	previous := a.workers[key]
	switch {
	case previous != nil && previous.epoch == epoch:
		return nil
	case previous != nil && previous.epoch > epoch:
		return fmt.Errorf("deployment %s is applying epoch %d, after epoch %d", key.Name, previous.epoch, epoch)
	}
	a.spawnLocked(key, epoch, false, func(ctx context.Context, w *applyWorker) {
		a.run(ctx, key, w, act)
		if a.config.finished != nil {
			a.config.finished(key, w.epoch)
		}
	})

	return nil
}

// spawnLocked starts a worker that holds the deployment's epoch, and runs do
// on it. A worker of an earlier epoch can still be writing its outcome, which
// is what let this epoch be accepted or recovered. The new worker holds the
// epoch from now on, so Applying reports it, and do starts once the old one
// has stopped. Once do returns, the deployment is queued, so the reconciler
// sees that no worker holds the epoch any more. a.mu is held.
func (a *applier) spawnLocked(key types.NamespacedName, epoch int64, recovering bool, do func(context.Context, *applyWorker)) {
	previous := a.workers[key]
	w := &applyWorker{epoch: epoch, recovering: recovering, wake: make(chan struct{}, 1), done: make(chan struct{})}
	a.workers[key] = w
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		defer close(w.done)
		defer func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.workers[key] == w {
				delete(a.workers, key)
			}
			for _, q := range a.queues {
				q.Add(reconcile.Request{NamespacedName: key})
			}
		}()
		if previous != nil {
			select {
			case <-previous.done:
			case <-a.ctx.Done():
				return
			}
		}
		logger := log.FromContext(a.ctx).WithValues("deployment", key, "epoch", w.epoch, "recovering", recovering)
		do(log.IntoContext(a.ctx, logger), w)
	}()
}

// source queues a deployment each time one of its workers stops.
func (a *applier) source() source.Source {
	return source.Func(func(_ context.Context, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.queues = append(a.queues, queue)

		return nil
	})
}

// Applying reports whether a worker of this agent is sending the epoch's Set
// or judging its health. A worker that recovers the epoch does neither.
func (a *applier) Applying(key types.NamespacedName, epoch int64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	w := a.workers[key]

	return w != nil && w.epoch == epoch && !w.recovering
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

	judge, configured, known, err := a.judge(act)
	if err != nil {
		log.FromContext(ctx).Error(err, "read the health table and the peers")
		judge = &healthJudge{broken: fmt.Sprintf("the agent could not read the health table of Platform %s or the BGP neighbors of ConfigRevision %s",
			act.Platform.Name, act.Revision.Name)}
	}
	peersOf := func() []cometv1alpha1.EstablishedPeer {
		if !known {
			// Without the config's peers the agent cannot tell which left it.
			return act.Journal.Spec.EstablishedPeers
		}
		// A judge that could not read the health table learned nothing,
		// but still drops the peers that left the config.
		return judge.establishedPeers(configured, act.Journal.Spec.EstablishedPeers)
	}
	// The peers already Established must be Established again when the
	// window ends, so the agent reads them first. It sends no Set whose
	// health it cannot judge, nor one whose peers the journal cannot record,
	// nor one on another session than the epoch was checked on.
	session := act.Session
	why = a.seed(ctx, act, judge, seconds(settings.ApplyTimeoutSeconds))
	if why == "" {
		why = tooManyPeers(len(peersOf()), d.Name, epoch)
	}
	if why != "" {
		if ctx.Err() == nil {
			a.record(ctx, act, func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
				return notSentJournal(j, epoch, notSent(why, epoch), now)
			})
		}

		return
	}
	if ctx.Err() != nil {
		// The agent stops before the Set. The next one finds the epoch
		// Accepted and records it as ApplyFailed.
		return
	}

	// The element rolls a commit-confirmed change back once its rollback
	// duration ends, counted from about when it takes the Set. The window and
	// the confirmation end by then, on the agent's clock.
	deadline := ctx
	if commit != nil {
		var cancel func()
		deadline, cancel = a.withTimeout(ctx, rollbackDuration(settings))
		defer cancel()
	}
	// Drift must be judged by the time the element would roll back, with or
	// without commit-confirmed.
	judgeBy := a.config.clock.Now().Add(rollbackDuration(settings))
	sent := a.config.clock.Now()
	failure := a.set(ctx, session, applyRequest(act.Rendered, commit), seconds(settings.ApplyTimeoutSeconds))
	if ctx.Err() != nil {
		// The agent stops. The next one finds the epoch Accepted and records it
		// as ApplyFailed, since the element may hold it.
		return
	}
	answered := a.config.clock.Now()
	a.metrics.applied(answered.Sub(sent))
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

	session, why = a.stabilize(deadline, key, w, act, session, judge, judgeBy)
	if ctx.Err() != nil {
		return
	}
	if why == "" && deadline.Err() != nil {
		why = rolledBack(commit)
	}
	peers, tooMany := capPeers(peersOf(), d.Name, epoch)
	if why == "" {
		why = tooMany
	}
	if why == "" && commit != nil {
		why = a.confirm(deadline, key, w, act, session, commit, seconds(settings.ApplyTimeoutSeconds))
	}
	if ctx.Err() != nil {
		return
	}
	if why != "" {
		log.FromContext(ctx).Info("an applied epoch is unhealthy", "reason", why)
		if a.record(ctx, act, func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
			return unhealthyJournal(j, epoch, why, peers, now)
		}) {
			a.metrics.stabilized(a.config.clock.Since(answered))
		}

		return
	}
	if a.record(ctx, act, func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
		return committedJournal(j, epoch, peers, now)
	}) {
		a.metrics.stabilized(a.config.clock.Since(answered))
		log.FromContext(ctx).Info("committed an epoch")
	}
}

func seconds(n int32) time.Duration { return time.Duration(n) * time.Second }

// capPeers returns the established peers the journal can record, and why the
// epoch fails its health check if there are more. Then the commit could never
// be written: the epoch is not committed, and recovery takes it over.
func capPeers(peers []cometv1alpha1.EstablishedPeer, element string, epoch int64) ([]cometv1alpha1.EstablishedPeer, string) {
	if len(peers) <= maxEstablishedPeers {
		return peers, ""
	}

	return peers[:maxEstablishedPeers], fmt.Sprintf("element %s has %d established BGP peers, more than the %d the journal records, so the agent cannot commit epoch %d",
		element, len(peers), maxEstablishedPeers, epoch)
}

// notSent is the detail of an epoch that ends before its Set, for why.
func notSent(why string, epoch int64) string {
	return fmt.Sprintf("%s, so the agent sent nothing to the element: the element does not hold epoch %d, and the agent never sends it", why, epoch)
}

// tooManyPeers says why an epoch is not sent when the element has more
// established peers before its Set than the journal can record, or "".
func tooManyPeers(n int, element string, epoch int64) string {
	if n <= maxEstablishedPeers {
		return ""
	}

	return fmt.Sprintf("element %s has %d established BGP peers before the Set of epoch %d, more than the %d the journal records", element, n, epoch, maxEstablishedPeers)
}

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
	return a.sendResult(ctx, session, req, timeout).failure
}

// sendResult is how one Set went.
type sendResult struct {
	// failure is "" on success, or how the Set failed, without the element's
	// text.
	failure string
	// lost is set if the connection broke before the element answered.
	lost bool
	// timedOut is set if the call ran out of time on the agent's clock.
	timedOut bool
	// code is the gRPC code of an element's refusal, and Unknown otherwise.
	code codes.Code
}

// unanswered reports whether the element may or may not have taken the Set:
// it did not answer.
func (r sendResult) unanswered() bool { return r.lost || r.timedOut }

// sendResult sends one Set and reports how it went.
func (a *applier) sendResult(ctx context.Context, session *gnmi.Session, req *gpb.SetRequest, timeout time.Duration) sendResult {
	call, cancel := a.withTimeout(ctx, timeout)
	defer cancel()
	err := session.Set(call, req)
	switch {
	case err == nil:
		return sendResult{}
	case errors.Is(context.Cause(call), errTimedOut):
		return sendResult{failure: fmt.Sprintf("got no answer within the apply timeout of %s", timeout), timedOut: true}
	case errors.Is(err, gnmi.ErrNoAnswer):
		return sendResult{failure: "lost its connection before the element answered", lost: true}
	default:
		log.FromContext(ctx).Info("the element refused a Set", "error", err)

		return sendResult{failure: setRefused, code: gnmi.Code(err)}
	}
}

// confirm confirms a commit-confirmed commit and returns "", or why the
// element did not take the confirmation. Without it the element rolls back
// when the rollback duration ends. ctx ends at the element's rollback
// deadline.
//
// A confirmation that got no answer, because the connection broke or the call
// timed out, may have been taken. It is sent again after a backoff, on the
// same session if that is still up and on the element's next one if not,
// until ctx ends: the commit ID derives from the deployment and the epoch, so
// any session can name it. Each Set has ended before the next goes out. If
// the element then answers that it holds no such commit, the earlier attempt
// may have confirmed it, so the owned config decides: the element holds the
// applied request, or the commit was rolled back.
func (a *applier) confirm(ctx context.Context, key types.NamespacedName, w *applyWorker, act *Activation, session *gnmi.Session, commit *gnmi_ext.Commit, timeout time.Duration) string {
	req := &gpb.SetRequest{Extension: []*gnmi_ext.Extension{{Ext: &gnmi_ext.Extension_Commit{Commit: &gnmi_ext.Commit{
		Id: commit.GetId(), Action: &gnmi_ext.Commit_Confirm{Confirm: &gnmi_ext.CommitConfirm{}},
	}}}}}
	backoff := wait.Backoff{Duration: resubscribeMin, Factor: 2, Cap: resubscribeMax, Steps: 1 << 30}
	unanswered := false
	for {
		if ctx.Err() != nil {
			// Never confirm late: the element may have rolled back already.
			return rolledBack(commit)
		}
		if session == nil || session.Err() != nil {
			if session = a.waitSession(ctx, key, w); session == nil {
				return rolledBack(commit)
			}
		}
		r := a.sendResult(ctx, session, req, timeout)
		switch {
		case r.failure == "":
			return ""
		case ctx.Err() != nil:
			return rolledBack(commit)
		case r.unanswered():
			log.FromContext(ctx).Info("the confirmation got no answer, and goes out again after a backoff", "failure", r.failure)
			unanswered = true
			a.sleepOn(ctx, session, backoff.Step())

			continue
		case unanswered && (r.code == codes.NotFound || r.code == codes.FailedPrecondition):
			// The element holds no such commit: an earlier attempt took the
			// confirmation, or the element rolled the commit back.
			changed, judged := a.drift(ctx, session, act)
			if ctx.Err() != nil {
				return rolledBack(commit)
			}
			if !judged {
				a.sleepOn(ctx, session, backoff.Step())

				continue
			}
			if changed == "" {
				log.FromContext(ctx).Info("the element holds no pending commit, and holds the applied config: an earlier confirmation took")

				return ""
			}
		}

		return fmt.Sprintf("the confirmation of commit %s %s, so the element rolls the change back once the rollback duration ends", commit.GetId(), r.failure)
	}
}

// rolledBack says that the element's rollback came due before the agent
// confirmed the commit.
func rolledBack(commit *gnmi_ext.Commit) string {
	return fmt.Sprintf("the rollback duration of commit %s ended before the agent confirmed it, so the element rolled the change back on its own", commit.GetId())
}

// judge builds the health judge of the activation, and returns the peers of
// the revision's config.
//
// The peers of the config come first: if only the health table cannot be
// read, they are still known, and known is true.
func (a *applier) judge(act *Activation) (judge *healthJudge, configured []peer, known bool, err error) {
	settings := act.Deployment.Spec.Activation
	configured, err = revisionPeers(act.Revision)
	if err != nil {
		return nil, nil, false, err
	}
	details, err := declarationDetails(act.Platform.Status.Declaration)
	if err != nil {
		return nil, configured, true, err
	}

	return newHealthJudge(details.GetHealth(), settings.RequiredInterfaces, requiredPeers(configured, settings.RequiredPeers),
		act.Journal.Spec.EstablishedPeers), configured, true, nil
}

// seed reads the peers the element reports Established before the Set, on a
// health subscription that has synced, and hands them to the judge as seeded.
// The judge watches only peers that stay in the revision's config, so a peer
// the revision removes is never seeded. A subscription that ends on a live
// session is opened again with backoff, within timeout.
//
// The epoch was checked on act.Session alone: the platform's OS version, the
// out-of-band check and the rendered digest all hold for it. So a session
// that ends ends the epoch before its Set, and the Set never goes out on the
// next one.
//
// seed returns "", or why the epoch ends before its Set. It returns "" too if
// ctx ends.
func (a *applier) seed(ctx context.Context, act *Activation, judge *healthJudge, timeout time.Duration) string {
	session := act.Session
	paths := judge.peerPaths()
	if judge.broken != "" || len(paths) == 0 {
		return ""
	}
	element, epoch := act.Deployment.Name, act.Deployment.Spec.ActivationEpoch
	ended := fmt.Sprintf("the session to element %s that epoch %d was checked on ended before its Set", element, epoch)
	call, cancel := a.withTimeout(ctx, timeout)
	defer cancel()
	backoff := wait.Backoff{Duration: resubscribeMin, Factor: 2, Cap: resubscribeMax, Steps: 1 << 30}
	for call.Err() == nil {
		if session == nil || session.Err() != nil {
			return ended
		}
		judge.restart()
		judge.seeding = true
		synced := false
		watch, stop := context.WithCancel(call)
		err := session.WatchLeaves(watch, paths, func() {
			// The current values are in: the peers are known.
			synced = true
			judge.seed()
			stop()
		}, judge.observe)
		stop()
		// The window watches on a subscription of its own.
		judge.seeding = false
		judge.restart()
		if synced {
			return ""
		}
		if session.Err() != nil {
			return ended
		}
		if call.Err() == nil {
			log.FromContext(ctx).V(1).Info("the health subscription ended before it synced", "error", err)
			a.sleepOn(call, session, backoff.Step())
		}
	}
	if ctx.Err() != nil {
		return ""
	}

	return fmt.Sprintf("the health subscription to element %s did not sync within the apply timeout of %s before the Set of epoch %d",
		element, timeout, epoch)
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
//
// judgeBy is when, on the agent's clock, a config change still not judged
// fails health: the stabilization window and one apply timeout after the Set.
func (a *applier) stabilize(ctx context.Context, key types.NamespacedName, w *applyWorker, act *Activation, session *gnmi.Session, judge *healthJudge, judgeBy time.Time) (*gnmi.Session, string) {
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
		end, why := a.window(ctx, key, session, act, judge, judgeBy)
		switch end {
		case windowHealthy:
			return session, ""
		case windowUnhealthy:
			return session, why
		}
		if a.config.lost != nil {
			a.config.lost(key, act.Deployment.Spec.ActivationEpoch)
		}
		gap = true
		// A subscription can end just before its session does: the session's
		// end cuts the backoff short, and the agent waits for the next one.
		if session.Err() == nil {
			if !a.sleepOn(ctx, session, backoff.Step()) {
				return nil, ""
			}
			if session.Err() == nil {
				a.metrics.resync(subscriptionStabilization)
			}
		}
	}

	return nil, ""
}

// sleepOn is sleep, which also ends when the session does, and reports false
// only if ctx ended.
func (a *applier) sleepOn(ctx context.Context, session *gnmi.Session, d time.Duration) bool {
	timer := a.config.clock.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C():
		return true
	case <-session.Done():
		return true
	case <-ctx.Done():
		return false
	}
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
//
// A config change the agent cannot judge, because the read fails or the
// provider does not answer, is compared again with backoff until the window's
// limit: judgeBy, or one apply timeout after the window starts if that is
// later. A comparison in this window that is still not judged then fails
// health, as an unknown subject does, and so does a config subscription that
// has not synced.
func (a *applier) window(ctx context.Context, key types.NamespacedName, session *gnmi.Session, act *Activation, judge *healthJudge, judgeBy time.Time) (windowEnd, string) {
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
	// configJudged is false from a config event until a comparison has
	// judged it. The window cannot end healthy meanwhile.
	configJudged := false
	// attempted says a comparison was made in this window. Only one that
	// came back unjudged fails the window at its limit.
	attempted := false
	var timer, retry clock.Timer
	var expired, again <-chan time.Time
	// A window that starts after judgeBy, as one restarted by a late session
	// drop does, gets one apply timeout to sync and compare.
	settings := *act.Deployment.Spec.Activation
	limitIn := max(judgeBy.Sub(a.config.clock.Now()), seconds(settings.ApplyTimeoutSeconds))
	limit := a.config.clock.NewTimer(limitIn)
	limited := limit.C()
	pastLimit := false
	// A health subscription gets one apply timeout more, so a window does
	// not wait for it without end when no commit-confirmed deadline ends
	// the epoch, and a window that starts later gets one of its own.
	healthIn := max(judgeBy.Add(seconds(settings.ApplyTimeoutSeconds)).Sub(a.config.clock.Now()), seconds(settings.ApplyTimeoutSeconds))
	healthLimit := a.config.clock.NewTimer(healthIn)
	healthLimited := healthLimit.C()
	if a.config.opened != nil {
		a.config.opened(key, act.Deployment.Spec.ActivationEpoch)
	}
	defer func() {
		for _, t := range []clock.Timer{timer, retry, limit, healthLimit} {
			if t != nil {
				t.Stop()
			}
		}
	}()
	backoff := wait.Backoff{Duration: resubscribeMin, Factor: 2, Cap: resubscribeMax, Steps: 1 << 30}
	compare := func() {
		why, judged := a.drift(ctx, session, act)
		configJudged = judged
		attempted = true
		if a.config.compared != nil {
			a.config.compared(key, judged)
		}
		switch {
		case why != "":
			judge.configChanged(why)
		case !judged && ctx.Err() == nil:
			if retry != nil {
				retry.Stop()
			}
			retry = a.config.clock.NewTimer(backoff.Step())
			again = retry.C()
		}
	}
	for {
		select {
		case <-ctx.Done():
			return windowLost, ""
		case <-again:
			again = nil
			compare()
		case <-limited:
			limited = nil
			pastLimit = true
		case <-healthLimited:
			healthLimited = nil
			if !healthSynced {
				return windowUnhealthy, fmt.Sprintf("the health subscription to element %s did not sync within %s after the Set of epoch %d, so the agent could not judge its health",
					act.Deployment.Name, a.config.clock.Since(judgeBy.Add(-rollbackDuration(settings))).Round(time.Second), act.Deployment.Spec.ActivationEpoch)
			}
		case <-expired:
			expired = nil
			if pending, why := judge.verdict(); !pending && why == "" && configJudged && len(judge.awaited()) == 0 {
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
				compare()
			case e.configChanged:
				compare()
			}
		}
		if expired == nil && timer != nil && configJudged && len(judge.awaited()) == 0 {
			// The window ended while the config was not judged, or while a
			// peer Established before the Set was not Established: it ends
			// as soon as the config is judged and every such peer is.
			if pending, why := judge.verdict(); !pending && why == "" {
				return windowHealthy, ""
			}
		}
		if pending, why := judge.verdict(); !pending && why != "" {
			return windowUnhealthy, why
		}
		since := func() time.Duration {
			return a.config.clock.Since(judgeBy.Add(-rollbackDuration(settings))).Round(time.Second)
		}
		switch {
		case !pastLimit:
		case !configSynced:
			return windowUnhealthy, fmt.Sprintf("the subscription to the owned config of element %s did not sync within %s of applying epoch %d, so the agent could not judge whether the config changed",
				act.Deployment.Name, since(), act.Deployment.Spec.ActivationEpoch)
		case attempted && !configJudged:
			return windowUnhealthy, fmt.Sprintf("the agent could not judge whether the owned config of element %s changed within %s of applying epoch %d, because the read or the provider did not answer",
				act.Deployment.Name, since(), act.Deployment.Spec.ActivationEpoch)
		case healthSynced && len(judge.awaited()) > 0:
			var names []string
			for _, p := range judge.awaited() {
				names = append(names, p.String())
			}
			return windowUnhealthy, fmt.Sprintf("required peer %s was Established before the Set of epoch %d and is not Established %s after applying it",
				strings.Join(names, ", "), act.Deployment.Spec.ActivationEpoch, since())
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

// drift compares the element's owned config with the applied request. It
// returns what changed, or "" while they match; judged is false when it could
// not compare them, because the read failed or the provider did not answer.
// A request that no longer covers the element's owned config is a change.
// Only a real difference is a change: the caller compares again later. A
// change to operational state does not count.
func (a *applier) drift(ctx context.Context, session *gnmi.Session, act *Activation) (changed string, judged bool) {
	owned, never, err := ownedPaths(act.Platform)
	if err != nil {
		return fmt.Sprintf("the owned paths of Platform %s cannot be read", act.Platform.Name), true
	}
	readCtx, cancel := a.withTimeout(ctx, readTimeout)
	config, err := session.ReadOwned(readCtx, owned, never)
	cancel()
	if err != nil {
		log.FromContext(ctx).Info("could not read the owned config to compare it", "error", err)

		return "", false
	}
	provider, ok := a.providers.live(act.Platform)
	if !ok {
		return "", false
	}
	in := act.input
	in.Interfaces = config.Interfaces
	difference, err := render.Diff(ctx, clocked{ProviderClient: provider, a: a}, in, act.Rendered, config.Updates)
	if refused, ok := errors.AsType[*render.RefusedError](err); ok {
		// The request leaves some owned config in place that it did not
		// leave when the agent applied it: the config changed. Reasons hold
		// no value read from the element.
		return fmt.Sprintf("the owned config of element %s changed after the agent applied epoch %d, and the applied request no longer covers it: %s",
			act.Deployment.Name, act.Deployment.Spec.ActivationEpoch, firstReasons(refused.Reasons)), true
	}
	if err != nil {
		log.FromContext(ctx).Info("could not compare the owned config", "error", err)

		return "", false
	}
	if difference.Class != cometv1alpha1.ChangeClassNoChange {
		return fmt.Sprintf("the owned config of element %s changed after the agent applied epoch %d, at %s",
			act.Deployment.Name, act.Deployment.Spec.ActivationEpoch, changedPaths(difference)), true
	}

	return "", true
}

// clocked bounds each provider call by providerTimeout on the agent's clock.
type clocked struct {
	providerv1alpha1.ProviderClient
	a *applier
}

func (c clocked) Compile(ctx context.Context, req *providerv1alpha1.CompileRequest, opts ...grpc.CallOption) (*providerv1alpha1.CompileResponse, error) {
	ctx, cancel := c.a.withTimeout(ctx, providerTimeout)
	defer cancel()

	return c.ProviderClient.Compile(ctx, req, opts...)
}

func (c clocked) Normalize(ctx context.Context, req *providerv1alpha1.NormalizeRequest, opts ...grpc.CallOption) (*providerv1alpha1.NormalizeResponse, error) {
	ctx, cancel := c.a.withTimeout(ctx, providerTimeout)
	defer cancel()

	return c.ProviderClient.Normalize(ctx, req, opts...)
}

// changedPaths names the first paths of a difference.
// firstReasons joins the first few reasons of a refusal and counts the rest.
func firstReasons(reasons []string) string {
	const shown = 3
	if len(reasons) <= shown {
		return strings.Join(reasons, "; ")
	}

	return fmt.Sprintf("%s; and %d more", strings.Join(reasons[:shown], "; "), len(reasons)-shown)
}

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
// change expects, or is bound elsewhere, and so does the worker. An update that
// fails with an error other than a conflict may still have been stored, with
// only its response lost, so a retry that finds the journal holding exactly
// what that update wrote counts it as landed.
func (a *applier) record(ctx context.Context, act *Activation, change func(*cometv1alpha1.ActivationJournal, metav1.Time) (*cometv1alpha1.ActivationJournal, error)) bool {
	return a.write(ctx, client.ObjectKeyFromObject(act.Deployment), string(act.Deployment.UID), change)
}

// write is record for the journal of key while it is bound to deployment UID
// uid.
func (a *applier) write(ctx context.Context, key types.NamespacedName, uid string, change func(*cometv1alpha1.ActivationJournal, metav1.Time) (*cometv1alpha1.ActivationJournal, error)) bool {
	backoff := wait.Backoff{Duration: resubscribeMin, Factor: 2, Cap: resubscribeMax, Steps: 1 << 30}
	var sent, before *cometv1alpha1.ActivationJournal
	for attempt := 1; ctx.Err() == nil; attempt++ {
		var j cometv1alpha1.ActivationJournal
		err := a.live.Get(ctx, key, &j)
		if err == nil && sent != nil && j.Spec.DeploymentUID == uid && equality.Semantic.DeepEqual(j.Spec, sent.Spec) {
			a.reporter.written(key, before, &j, "")

			return true
		}
		if err == nil && j.Spec.DeploymentUID != uid {
			err = errStage
		}
		var next *cometv1alpha1.ActivationJournal
		if err == nil {
			next, err = change(&j, metav1.NewTime(a.config.clock.Now()))
		}
		if err == nil {
			err = a.client.Update(ctx, next)
			if err != nil && !apierrors.IsConflict(err) {
				sent, before = next, j.DeepCopy()
			}
		}
		switch {
		case err == nil:
			a.reporter.written(key, &j, next, "")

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
		a.heartbeats.stamp(&before.Status, &d.Status)
		err := a.client.Status().Patch(ctx, &d, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
		if !apierrors.IsConflict(err) {
			if err != nil {
				log.FromContext(ctx).Error(err, "report RequiresAgentRecovery")
			} else {
				a.heartbeats.reported(key, &d.Status)
			}

			return
		}
	}
}
