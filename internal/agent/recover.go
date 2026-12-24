// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/gnmi/proto/gnmi_ext"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/internal/render"
	"go.datum.net/comet/internal/revisions"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// defaultRecoveryTimeout bounds each Set of a recovery whose deployment no
// longer holds the epoch's activation settings, such as after a rebind.
const defaultRecoveryTimeout = 30 * time.Second

// recoverer is the part of the agent's own Applier that recovers. An Applier
// without it, as in tests of acceptance alone, leaves pending epochs as they
// are, and the reconciler adopts and compares nothing.
type recoverer interface {
	// Recover starts recovering an epoch of the journal, which is bound to
	// deployment UID uid and holds the epoch Applied or ApplyFailed, unless
	// a worker already holds it. It returns at once.
	Recover(ctx context.Context, key types.NamespacedName, uid string, epoch int64) error
}

// Recover starts a worker that recovers the epoch.
func (a *applier) Recover(ctx context.Context, key types.NamespacedName, uid string, epoch int64) error {
	select {
	case <-a.started:
	case <-ctx.Done():
		return ctx.Err()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx.Err() != nil {
		// The next leader finds the epoch pending and recovers it.
		return nil
	}
	if w := a.workers[key]; w != nil && w.epoch >= epoch {
		// It holds the epoch already, or one after it, which waits for no
		// earlier epoch.
		return nil
	}
	a.spawnLocked(key, epoch, true, func(ctx context.Context, w *applyWorker) {
		a.recover(ctx, key, w, uid, epoch)
	})

	return nil
}

// recover restores the epoch's recovery target on the element, as
// [Applying an epoch](docs/design.md#applying-an-epoch) says, and journals
// the outcome. It never sends the epoch's own revision again, and it runs
// whatever the deployment's source now is, because an epoch left pending
// would hold the element as Managed.
func (a *applier) recover(ctx context.Context, key types.NamespacedName, w *applyWorker, uid string, epoch int64) {
	if a.config.recovering != nil && !a.config.recovering(ctx, key, epoch) {
		return
	}
	backoff := wait.Backoff{Duration: resubscribeMin, Factor: 2, Cap: resubscribeMax, Steps: 1 << 30}
	r := &recovery{key: key, uid: uid, epoch: epoch, w: w}
	for ctx.Err() == nil {
		done, again := a.recoverStep(ctx, r)
		if done {
			return
		}
		if !again && !a.backOff(ctx, key, backoff.Step()) {
			return
		}
	}
}

// backOff waits for d on the agent's clock before a recovery worker's next
// attempt, and reports false if ctx ended.
func (a *applier) backOff(ctx context.Context, key types.NamespacedName, d time.Duration) bool {
	timer := a.config.clock.NewTimer(d)
	defer timer.Stop()
	if a.config.backingOff != nil {
		a.config.backingOff(key)
	}
	select {
	case <-timer.C():
		return true
	case <-ctx.Done():
		return false
	}
}

// recovery is what one recovery worker has done so far.
type recovery struct {
	key   types.NamespacedName
	uid   string
	epoch int64
	w     *applyWorker
	// sent is set once the target's Set went out. The worker sends it once:
	// after that only a read decides.
	sent bool
	// target is the recovery target that was sent. Once it is, the worker
	// no longer checks whether it is eligible: the element holds it anyway.
	target *cometv1alpha1.ConfigRevision
	// ineligible is why the target sent is no longer eligible, or "".
	ineligible string
	// refused is set when the element refused the target's Set. It applied
	// nothing, so reading again would find the same element, and the outcome
	// says the Set was refused.
	refused bool
	// verifyUntil is when a read that still differs stops being retried.
	// The Set got no answer, so the element may still be applying it: the
	// worker reads again with backoff until then. It is the zero time for a
	// Set that succeeded or was refused, which a single read decides.
	verifyUntil time.Time
	// waiting is set while the element is not known to be managed out of
	// band, so the agent reports it once and not at every attempt.
	waiting bool
}

// commitIDOf is commitID for an epoch of a deployment UID that the journal
// names, which outlives the deployment in a rebind.
func commitIDOf(uid string, epoch int64) string {
	return fmt.Sprintf("comet-%s-%d", uid, epoch)
}

// recoverStep makes one attempt. It reports done once the outcome is
// journaled or the journal moved on, and again to try once more at once.
func (a *applier) recoverStep(ctx context.Context, r *recovery) (done, again bool) {
	logger := log.FromContext(ctx)
	var j cometv1alpha1.ActivationJournal
	if err := a.live.Get(ctx, r.key, &j); err != nil {
		logger.Info("could not read the journal to recover an epoch", "error", err)

		return apierrors.IsNotFound(err), false
	}
	entry := journalEpoch(&j, r.epoch)
	if j.Spec.DeploymentUID != r.uid || entry == nil ||
		(entry.Stage != cometv1alpha1.ActivationStageApplied && entry.Stage != cometv1alpha1.ActivationStageApplyFailed) {
		return true, false
	}
	if entry.NotSent {
		// The element never held the epoch, so it runs what it ran before:
		// there is nothing to restore, not even a commit to cancel. Recovery
		// sends nothing and reads nothing, and the comparison with the
		// committed revision still reports a drift.
		return a.settle(ctx, r, cometv1alpha1.ActivationStageRecovered,
			fmt.Sprintf("%s. Recovery sent element %s nothing for it", entry.Detail, r.key.Name)), false
	}
	var d *cometv1alpha1.ConfigDeployment
	var live cometv1alpha1.ConfigDeployment
	if err := a.live.Get(ctx, r.key, &live); err == nil {
		d = &live
	} else if !apierrors.IsNotFound(err) {
		logger.Info("could not read the deployment to recover an epoch", "error", err)

		return false, false
	}

	target, why, err := a.recoveryTarget(ctx, &j, entry, d)
	if err != nil {
		logger.Info("could not read the recovery target", "error", err)

		return false, false
	}
	if r.sent {
		// The element holds the target already: a read decides, and the
		// outcome says why it would no longer be sent.
		target, r.ineligible = r.target, why
	} else if why != "" {
		// Nothing is sent, not even a cancel: the element's own rollback
		// would restore the target.
		return a.settle(ctx, r, cometv1alpha1.ActivationStageDegraded,
			degradedDetail(cometv1alpha1.DeploymentReasonNoEligibleRecovery, fmt.Sprintf("%s, so the agent restored nothing after epoch %d failed", why, r.epoch))), false
	}

	st, ok := a.waitState(ctx, r.key, r.w)
	if !ok {
		return true, false
	}
	platform, elementUID, err := a.platformOf(ctx, r.key)
	if why := replaced(r.key, j.Spec.NetworkElementRef.UID, elementUID); elementUID != "" && why != "" {
		// The session reaches whatever now has the element's name: the target
		// was made for another one.
		return a.settle(ctx, r, cometv1alpha1.ActivationStageDegraded,
			degradedDetail(cometv1alpha1.DeploymentReasonNoEligibleRecovery, fmt.Sprintf("%s, so the agent sent it nothing after epoch %d failed", why, r.epoch))), false
	}
	if err != nil {
		logger.Info("could not read the element's platform to recover an epoch", "error", err)

		return false, false
	}
	provider, ok := a.providers.live(platform)
	if !ok {
		logger.Info("no provider to render the recovery target", "platform", platform.Name)

		return false, false
	}
	// Recovery sends a Set, so the element must still be managed out of band.
	result, err := runCheck(ctx, a.config.clock, a.check, st.session, platform.Spec.NeverOwnedPaths)
	if err != nil || result.status != metav1.ConditionTrue {
		logger.Info("the element is not known to be managed out of band, so recovery waits", "error", err, "message", result.message)
		if !r.waiting {
			r.waiting = true
			a.warnWaiting(&j, d, r)
		}

		return false, false
	}
	r.waiting = false
	timeout := defaultRecoveryTimeout
	if d != nil && d.Spec.Activation != nil {
		timeout = seconds(d.Spec.Activation.ApplyTimeoutSeconds)
	}
	if platform.Spec.CommitConfirmed && !r.sent && a.config.clock.Now().Before(rollbackDeadline(entry, d, r.uid)) {
		// A pending commit makes the element refuse any other Set. Cancelling
		// it restores the config the element ran before. Only an answer that
		// the element holds no such commit shows that none is pending: it was
		// never sent, or the element rolled it back. After the deadline the
		// element has rolled back any commit it still held, and a read decides.
		if !a.cancelCommit(ctx, st.session, r, timeout) {
			// Try again with backoff, on this session or the next, before
			// anything else is sent.
			return ctx.Err() != nil, false
		}
	}

	in, err := revisionInput(platform, target, st.identity.OSVersion)
	if err != nil {
		logger.Info("could not read the declaration to render the recovery target", "error", err)

		return false, false
	}
	rendered, difference, err := a.compare(ctx, st.session, provider, in)
	if refused, ok := errors.AsType[*render.RefusedError](err); ok {
		return a.settle(ctx, r, cometv1alpha1.ActivationStageDegraded, degradedDetail(cometv1alpha1.DeploymentReasonRecoveryUnverified,
			fmt.Sprintf("ConfigRevision %s, the recovery target of epoch %d, cannot be rendered for element %s as it is now (%d reasons), so the agent did not restore it",
				target.Name, r.epoch, r.key.Name, len(refused.Reasons)))), false
	}
	if err != nil {
		logger.Info("could not compare the element with the recovery target", "error", err)

		return false, false
	}
	since := ""
	if r.ineligible != "" {
		since = fmt.Sprintf(". Since it was sent, %s", r.ineligible)
	}
	switch {
	case difference.Class == cometv1alpha1.ChangeClassNoChange:
		logger.Info("the element is on the recovery target", "revision", target.Name, "sent", r.sent)
		detail := ""
		if since != "" {
			detail = entry.Detail + since
		}

		return a.settle(ctx, r, cometv1alpha1.ActivationStageRecovered, detail), false
	case r.sent && !r.refused && a.config.clock.Now().Before(r.verifyUntil):
		// The Set got no answer, so the element may still be applying it.
		logger.Info("the element still differs from the recovery target after a Set that got no answer, so the agent reads again", "revision", target.Name)

		return false, false
	case r.sent:
		note := ""
		if r.refused {
			note = fmt.Sprintf(". The Set of the target %s", setRefused)
		}

		return a.settle(ctx, r, cometv1alpha1.ActivationStageDegraded, degradedDetail(cometv1alpha1.DeploymentReasonRecoveryUnverified,
			fmt.Sprintf("the agent sent ConfigRevision %s, the recovery target of epoch %d, and element %s still differs from it at %s%s%s",
				target.Name, r.epoch, r.key.Name, changedPaths(difference), since, note))), false
	}
	r.sent, r.target = true, target
	req := proto.Clone(rendered.Request).(*gpb.SetRequest)
	if failure, _ := a.send(ctx, st.session, req, timeout); failure != "" {
		logger.Info("the Set of the recovery target failed", "failure", failure)
		if failure == setRefused {
			r.refused = true
		} else {
			r.verifyUntil = a.config.clock.Now().Add(timeout)
		}
	}

	// A read decides, whatever the Set's answer was.
	return false, true
}

// cancelCommit cancels the epoch's commit, and reports whether no commit of
// the epoch is pending now: the element cancelled it, or answered that it
// holds no such commit.
func (a *applier) cancelCommit(ctx context.Context, session *gnmi.Session, r *recovery, timeout time.Duration) bool {
	call, cancel := a.withTimeout(ctx, timeout)
	defer cancel()
	err := session.Set(call, cancelRequest(r.uid, r.epoch))
	switch {
	case err == nil:
		return true
	case errors.Is(err, gnmi.ErrNoAnswer) || errors.Is(context.Cause(call), errTimedOut):
		log.FromContext(ctx).Info("the cancel of a pending commit went unanswered", "epoch", r.epoch)

		return false
	}
	switch gnmi.Code(err) {
	case codes.FailedPrecondition, codes.NotFound:
		return true
	}
	log.FromContext(ctx).Info("the element refused the cancel of a pending commit", "epoch", r.epoch, "code", gnmi.Code(err).String())

	return false
}

// maxRollbackDuration is the longest rollback duration the activation
// settings allow.
const maxRollbackDuration = (3600 + 900) * time.Second

// rollbackDeadline is a time by which the element has rolled back any commit
// of the epoch that it still holds: the rollback duration after the epoch's
// stage was recorded, which is after its commit was sent. The deployment
// holds the epoch's settings while it is at the epoch, because they change
// only with a new one. Otherwise the longest rollback duration they allow
// is used.
func rollbackDeadline(entry *cometv1alpha1.JournalEpoch, d *cometv1alpha1.ConfigDeployment, uid string) time.Time {
	duration := maxRollbackDuration
	if d != nil && string(d.UID) == uid && d.Spec.ActivationEpoch == entry.Epoch && d.Spec.Activation != nil {
		duration = rollbackDuration(*d.Spec.Activation)
	}

	// The recorded time keeps whole seconds only.
	return entry.UpdatedAt.Add(duration + time.Second)
}

// settle journals the recovery's outcome. write gives up only when the
// journal moved on or the agent stops, so the worker is done either way.
func (a *applier) settle(ctx context.Context, r *recovery, to cometv1alpha1.ActivationStage, why string) bool {
	if a.write(ctx, r.key, r.uid, func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
		return settled(j, r.epoch, to, why, now)
	}) {
		log.FromContext(ctx).Info("recovered an epoch", "stage", to)
		if a.config.recovered != nil {
			a.config.recovered(r.key, r.epoch)
		}
	}

	return true
}

// warnWaiting records a Warning event that recovery waits for the element to
// be known to be managed out of band, on the deployment, or on the journal
// once the deployment is gone. The conditions keep saying why the epoch
// failed.
func (a *applier) warnWaiting(j *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, r *recovery) {
	if a.events == nil {
		return
	}
	var regarding runtime.Object = j
	if d != nil {
		regarding = d
	}
	a.events.Eventf(regarding, nil, corev1.EventTypeWarning, eventRecoveryWaiting, "Recover",
		"the agent recovers epoch %d once element %s is known to be managed out of band; OutOfBandManagement on the element says why it is not",
		r.epoch, r.key.Name)
}

// eventRecoveryWaiting is the reason of the event warnWaiting records.
const eventRecoveryWaiting = "RecoveryWaiting"

// cancelRequest cancels the commit-confirmed commit of a deployment's epoch.
func cancelRequest(uid string, epoch int64) *gpb.SetRequest {
	return &gpb.SetRequest{Extension: []*gnmi_ext.Extension{{Ext: &gnmi_ext.Extension_Commit{Commit: &gnmi_ext.Commit{
		Id: commitIDOf(uid, epoch), Action: &gnmi_ext.Commit_Cancel{Cancel: &gnmi_ext.CommitCancel{}},
	}}}}}
}

// recoveryTarget returns the epoch's recovery target, read from the API
// server, and why it is not eligible, or "". The prefixes no recovery may
// originate are the epoch's own and those the deployment's spec revokes now,
// read live.
//
// While the deployment still promotes the epoch, its spec names the target's
// digest and whether it retires the element. Once it has moved on or was
// recreated, only the journal holds the epoch: its target must then be named
// after its own digest, as every revision is, and the epoch retired nothing,
// because a retired element is not promoted again.
func (a *applier) recoveryTarget(ctx context.Context, j *cometv1alpha1.ActivationJournal, entry *cometv1alpha1.JournalEpoch, d *cometv1alpha1.ConfigDeployment) (*cometv1alpha1.ConfigRevision, string, error) {
	var target *cometv1alpha1.ConfigRevision
	if entry.RecoveryTarget != "" {
		target = &cometv1alpha1.ConfigRevision{}
		err := a.live.Get(ctx, types.NamespacedName{Namespace: j.Namespace, Name: entry.RecoveryTarget}, target)
		if apierrors.IsNotFound(err) {
			target = nil
		} else if err != nil {
			return nil, "", err
		}
	}
	promotion := d
	if d == nil || string(d.UID) != j.Spec.DeploymentUID || d.Spec.ActivationEpoch != entry.Epoch {
		promotion = &cometv1alpha1.ConfigDeployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: j.Namespace, Name: j.Name},
			Spec:       cometv1alpha1.ConfigDeploymentSpec{NetworkElementRef: j.Spec.NetworkElementRef, ActivationEpoch: entry.Epoch},
		}
		if entry.RecoveryTarget != "" {
			r := &cometv1alpha1.Recovery{TargetRevisionRef: &cometv1alpha1.RolloutObjectReference{Name: entry.RecoveryTarget}}
			if target != nil {
				digest := target.Spec.ActivationDependencyDigest
				if name, ok := revisions.Name(j.Spec.NetworkElementRef.Name, digest); !ok || target.Name != name {
					return target, fmt.Sprintf("the recovery target, ConfigRevision %s, is not named after its digest %s", target.Name, digest), nil
				}
				r.TargetDependencyDigest = digest
			}
			promotion.Spec.Recovery = r
		}
	}
	revoked := slices.Clone(entry.RevokedPrefixes)
	if d != nil {
		for _, p := range revokedPrefixes(d) {
			if !slices.Contains(revoked, p) {
				revoked = append(revoked, p)
			}
		}
	}
	why, err := recoveryEligibility(promotion, target, revoked)
	if err != nil {
		// What cannot be checked is not restored.
		log.FromContext(ctx).Info("could not check the recovery target", "error", err)
		why = fmt.Sprintf("the agent could not check whether the recovery target, ConfigRevision %s, originates a revoked prefix", entry.RecoveryTarget)
	}

	return target, why, nil
}

// waitState waits for a verified session to the element, and reports false
// if ctx ends first.
func (a *applier) waitState(ctx context.Context, key types.NamespacedName, w *applyWorker) (state, bool) {
	for {
		if st, _, ok := a.sessions.verified(key); ok {
			return st, true
		}
		select {
		case <-w.wake:
		case <-ctx.Done():
			return state{}, false
		}
	}
}

// platformOf reads the platform the element resolves to from the API server.
func (a *applier) platformOf(ctx context.Context, key types.NamespacedName) (*cometv1alpha1.Platform, types.UID, error) {
	var element cometv1alpha1.NetworkElement
	if err := a.live.Get(ctx, key, &element); err != nil {
		return nil, "", err
	}
	name := resolvedPlatform(&element)
	if name == "" {
		return nil, element.UID, fmt.Errorf("element %s resolves to no platform", key.Name)
	}
	var platform cometv1alpha1.Platform
	if err := a.live.Get(ctx, types.NamespacedName{Namespace: key.Namespace, Name: name}, &platform); err != nil {
		return nil, element.UID, err
	}

	return &platform, element.UID, nil
}

// replaced says that the element named key is not the one the journal was
// made for, or "".
func replaced(key types.NamespacedName, want string, got types.UID) string {
	if want == "" || string(got) == want {
		return ""
	}

	return fmt.Sprintf("element %s was replaced: the ActivationJournal was made for UID %s, and the element now has UID %s", key.Name, want, got)
}

// compare reads the element's owned config, renders the revision for the
// element as it is now and compares the two, with every call on the agent's
// clock.
func (a *applier) compare(ctx context.Context, session *gnmi.Session, provider providerv1alpha1.ProviderClient, in render.Input) (*render.Rendered, *render.Difference, error) {
	owned, never, err := ownedPaths(in.Platform)
	if err != nil {
		return nil, nil, err
	}
	readCtx, cancel := a.withTimeout(ctx, readTimeout)
	config, err := session.ReadOwned(readCtx, owned, never)
	cancel()
	if err != nil {
		return nil, nil, fmt.Errorf("read the owned config: %w", err)
	}

	return compareRevision(ctx, clocked{ProviderClient: provider, a: a}, config, in)
}

// revisionInput is what renders a revision for the element on its platform.
func revisionInput(platform *cometv1alpha1.Platform, revision *cometv1alpha1.ConfigRevision, osTrain string) (render.Input, error) {
	details, err := declarationDetails(platform.Status.Declaration)
	if err != nil {
		return render.Input{}, err
	}

	return render.Input{Revision: revision, Platform: platform, UnusedPort: details.GetUnusedPort(), OSTrain: osTrain}, nil
}

// compareRevision compares the element's config with the revision, within the
// bounds of a deployment's status. The comparison is render.Compare, which
// the operator CLI calls too.
func compareRevision(ctx context.Context, provider providerv1alpha1.ProviderClient, config *gnmi.OwnedConfig, in render.Input) (*render.Rendered, *render.Difference, error) {
	return render.Compare(ctx, provider, in, config, render.Bounded)
}

// baseline is the last comparison of an element with its committed revision
// while its deployment was on Managed.
type baseline struct {
	uid types.UID
	// session is the session the comparison ran on, or nil for none.
	session *gnmi.Session
	// committed is the epoch of the commit compared with, or 0 for none.
	committed int64
	// recovered is the journal's newest epoch when it was Recovered at the
	// comparison, or 0. Recovery changes the element, so an epoch recovered
	// since is compared again on the same session.
	recovered int64
	// degraded is why the element is Degraded, or nil.
	degraded *outcome
}

// degradedChanged lets through a deployment whose Degraded condition or
// effective source changed. The agent writes both from what it holds in
// memory, with no journal write behind them, so a reconcile that read the
// deployment before its own last patch reached the cache runs once more.
func degradedChanged() predicate.Predicate {
	relevant := func(obj client.Object) []any {
		d, ok := obj.(*cometv1alpha1.ConfigDeployment)
		if !ok {
			return nil
		}

		return []any{meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionDegraded), d.Status.EffectiveSource}
	}

	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		return !equality.Semantic.DeepEqual(relevant(e.ObjectOld), relevant(e.ObjectNew))
	}}
}

// recoveredEpoch is the journal's newest epoch if it was recovered, or 0.
func recoveredEpoch(j *cometv1alpha1.ActivationJournal) int64 {
	if latest := latestEpoch(j); latest != nil && latest.Stage == cometv1alpha1.ActivationStageRecovered {
		return latest.Epoch
	}

	return 0
}

func (r *activationReconciler) baselineOf(key types.NamespacedName) *baseline {
	r.mu.Lock()
	defer r.mu.Unlock()

	return r.baselines[key]
}

func (r *activationReconciler) setBaseline(key types.NamespacedName, b *baseline) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.baselines == nil {
		r.baselines = map[types.NamespacedName]*baseline{}
	}
	r.baselines[key] = b
}

// rebindWaits reports whether the journal, bound to another deployment UID,
// waits for a pending epoch before it is rebound to this deployment.
func rebindWaits(d *cometv1alpha1.ConfigDeployment, j *cometv1alpha1.ActivationJournal, cluster string) bool {
	return j != nil && j.Spec.ClusterID == cluster && j.Spec.DeploymentUID != string(d.UID) &&
		d.Spec.Rebind != nil && d.Spec.Rebind.FromDeploymentUID == j.Spec.DeploymentUID && pendingEpoch(j) != nil
}

// settlePending records as ApplyFailed every Accepted epoch that no worker
// holds and no other agent can be applying (see unfinished), then hands the
// first pending epoch that no worker holds to recovery. It returns the
// journal as written, or nil if another writer won, and how long until an
// epoch another agent accepted passes its deadline, or 0.
func (r *activationReconciler) settlePending(ctx context.Context, key types.NamespacedName, d *cometv1alpha1.ConfigDeployment, journal *cometv1alpha1.ActivationJournal, element string) (*cometv1alpha1.ActivationJournal, time.Duration, error) {
	next, epochs, wait, err := r.unfinished(key, d, journal, element)
	if err != nil {
		return nil, 0, err
	}
	if next != nil {
		err := r.elements.client.Update(ctx, next)
		if apierrors.IsConflict(err) {
			// The other writer's update queues the deployment.
			return nil, 0, nil
		}
		if err != nil {
			return nil, 0, fmt.Errorf("record epochs %v as ApplyFailed: %w", epochs, err)
		}
		r.reporter.written(key, journal, next, "")
		log.FromContext(ctx).Info("accepted epochs were never applied", "epochs", epochs)
		journal = next
	}
	rec, ok := r.config.applier.(recoverer)
	if !ok || journal == nil {
		return journal, wait, nil
	}
	for _, e := range journal.Spec.Epochs {
		if (e.Stage == cometv1alpha1.ActivationStageApplied || e.Stage == cometv1alpha1.ActivationStageApplyFailed) && !r.config.applier.Applying(key, e.Epoch) {
			if err := rec.Recover(ctx, key, journal.Spec.DeploymentUID, e.Epoch); err != nil {
				return nil, 0, fmt.Errorf("recover epoch %d: %w", e.Epoch, err)
			}

			break
		}
	}

	return journal, wait, nil
}

// elementView is what the reconciler compares an element on.
type elementView struct {
	st       state
	platform *cometv1alpha1.Platform
	provider providerv1alpha1.ProviderClient
}

// view returns the element's verified session, its platform and its provider,
// or false while one is missing: the session and provider sources queue the
// deployment once they are there.
func (r *activationReconciler) view(ctx context.Context, element *cometv1alpha1.NetworkElement) (*elementView, bool, error) {
	key := client.ObjectKeyFromObject(element)
	st, opened, ok := r.elements.sessions.verified(key)
	if !ok {
		return nil, false, nil
	}
	if current, err := r.elements.current(ctx, element, &opened); err != nil || !current {
		return nil, false, err
	}
	var platform cometv1alpha1.Platform
	name := resolvedPlatform(element)
	if name == "" {
		return nil, false, nil
	}
	if err := r.live.Get(ctx, types.NamespacedName{Namespace: element.Namespace, Name: name}, &platform); err != nil {
		return nil, false, client.IgnoreNotFound(err)
	}
	provider, ok := r.providers.live(&platform)
	if !ok {
		return nil, false, nil
	}

	return &elementView{st: st, platform: &platform, provider: bounded{provider}}, true, nil
}

// differs compares the element with the committed revision, and returns why it
// is Degraded, or nil when it matches. The error is for a comparison that
// could not be made, which is tried again.
func (r *activationReconciler) differs(ctx context.Context, d *cometv1alpha1.ConfigDeployment, v *elementView, c *cometv1alpha1.JournalCommit) (*outcome, error) {
	mismatch := func(what string) *outcome {
		return &outcome{metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommittedMismatch, what +
			": the agent does not trust the element's config until it matches the committed revision again or a release reactivates that revision"}
	}
	difference, incomparable, err := r.committedDifference(ctx, d, v, c)
	if err != nil {
		return nil, err
	}
	if incomparable != "" {
		return mismatch(incomparable), nil
	}
	if difference.Class != cometv1alpha1.ChangeClassNoChange {
		return mismatch(fmt.Sprintf("the owned config of element %s differs from ConfigRevision %s, committed at epoch %d, at %s", d.Name, c.Revision, c.Epoch, changedPaths(difference))), nil
	}

	return nil, nil
}

// committedDifference reads the element's owned config and compares it with
// the committed revision, rendered for the interfaces the element has now. It
// returns the difference, or why the two cannot be compared: the revision is
// gone, has another digest, or cannot be rendered for the element. The error
// is for a comparison that could not be made, which is tried again. The
// comparison of each session and the drift comparison share it.
func (r *activationReconciler) committedDifference(ctx context.Context, d *cometv1alpha1.ConfigDeployment, v *elementView, c *cometv1alpha1.JournalCommit) (difference *render.Difference, incomparable string, err error) {
	var revision cometv1alpha1.ConfigRevision
	err = r.live.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: c.Revision}, &revision)
	if apierrors.IsNotFound(err) {
		return nil, fmt.Sprintf("ConfigRevision %s, committed at epoch %d, does not exist, so element %s cannot be compared with it", c.Revision, c.Epoch, d.Name), nil
	}
	if err != nil {
		return nil, "", err
	}
	if revision.Spec.ActivationDependencyDigest != c.ActivationDependencyDigest {
		return nil, fmt.Sprintf("ConfigRevision %s has digest %s, and epoch %d committed digest %s", c.Revision, revision.Spec.ActivationDependencyDigest, c.Epoch, c.ActivationDependencyDigest), nil
	}
	in, err := revisionInput(v.platform, &revision, v.st.identity.OSVersion)
	if err != nil {
		return nil, "", err
	}
	owned, never, err := ownedPaths(v.platform)
	if err != nil {
		return nil, "", err
	}
	readCtx, cancel := context.WithTimeout(ctx, readTimeout)
	config, err := v.st.session.ReadOwned(readCtx, owned, never)
	cancel()
	if err != nil {
		return nil, "", fmt.Errorf("read the owned config of %s: %w", d.Name, err)
	}
	_, difference, err = compareRevision(ctx, v.provider, config, in)
	if refused, ok := errors.AsType[*render.RefusedError](err); ok {
		return nil, fmt.Sprintf("ConfigRevision %s, committed at epoch %d, cannot be rendered for element %s as it is now (%d reasons)", c.Revision, c.Epoch, d.Name, len(refused.Reasons)), nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("compare %s with %s: %w", d.Name, c.Revision, err)
	}

	return difference, "", nil
}

// adopt writes the journal of a promoted deployment whose journal was lost,
// as [State and recovery](docs/design.md#state-and-recovery) says. It returns
// nil and a verdict while it cannot compare yet.
func (r *activationReconciler) adopt(ctx context.Context, d *cometv1alpha1.ConfigDeployment, cluster string) (*cometv1alpha1.ActivationJournal, *verdict, error) {
	key := client.ObjectKeyFromObject(d)
	missing := func(why string) *verdict {
		return waiting(cometv1alpha1.DeploymentReasonJournalMissing,
			"element %s has no ActivationJournal, and deployment %s is at epoch %d: the agent adopts the element once %s, and accepts no epoch until then",
			d.Name, d.Name, d.Spec.ActivationEpoch, why)
	}
	// Adoption starts from status.applied*, which the cache can hold from
	// before the agent's last report: read the deployment live.
	live := &cometv1alpha1.ConfigDeployment{}
	if err := r.live.Get(ctx, key, live); err != nil {
		return nil, missing("its ConfigDeployment can be read"), client.IgnoreNotFound(err)
	}
	if live.UID != d.UID || live.Spec.ActivationEpoch != d.Spec.ActivationEpoch {
		// The deployment changed since it was read: its change queues it.
		return nil, missing("the agent has read the deployment as it is now"), nil
	}
	d = live
	var element cometv1alpha1.NetworkElement
	if err := r.live.Get(ctx, key, &element); err != nil {
		return nil, missing("its NetworkElement can be read"), client.IgnoreNotFound(err)
	}
	if want := d.Spec.NetworkElementRef.UID; want != "" && string(element.UID) != want {
		// The status describes the element the deployment was made for.
		return nil, missing(fmt.Sprintf("its NetworkElement is the one deployment %s was made for: the deployment names UID %s, and the element has UID %s",
			d.Name, want, element.UID)), nil
	}
	now := metav1.NewTime(r.clock.Now())
	commit, ignored := adoptable(d, now)
	record := &baseline{uid: d.UID}
	switch {
	case d.Spec.Source != cometv1alpha1.ConfigSourceManaged:
		// Nothing is compared off Managed, and a move back to Managed makes
		// every commit up to then one the agent ignores.
		commit = nil
		record = nil
	case commit == nil && !ignored && d.Spec.ActivationEpoch > d.Spec.ManagedFromEpoch:
		record.degraded = &outcome{metav1.ConditionTrue, cometv1alpha1.DeploymentReasonNothingCommitted, fmt.Sprintf(
			"element %s lost its ActivationJournal after deployment %s was promoted on Managed, and no commit since is recorded, so the agent cannot tell what the element runs: return the element through Baseline",
			d.Name, d.Name)}
	case commit != nil:
		v, ok, err := r.view(ctx, &element)
		if err != nil || !ok {
			return nil, missing("the agent holds a verified session to it and a provider for its platform"), err
		}
		record.session, record.committed = v.st.session, commit.Epoch
		record.degraded, err = r.differs(ctx, d, v, commit)
		if err != nil {
			return nil, missing("the agent can compare it with ConfigRevision " + commit.Revision), err
		}
	}
	j := adopted(d, cluster, commit)
	if err := r.elements.client.Create(ctx, j); err != nil {
		// Another agent can have created it. The next attempt reads it.
		return nil, missing("its journal is written"), fmt.Errorf("create the adopted journal: %w", err)
	}
	if record != nil {
		r.setBaseline(key, record)
	}
	log.FromContext(ctx).Info("adopted an element whose journal was lost", "committed", commit != nil, "degraded", record != nil && record.degraded != nil)

	return j, nil, nil
}

// compareBaseline compares the element with its committed revision once for
// each session, while the deployment is on Managed and no epoch is pending,
// so it finds a baseline reloaded while the session was down. A change while
// the session is up is drift, which compareDrift reports. compareDrift also
// clears a mismatch found here, once the element matches again.
func (r *activationReconciler) compareBaseline(ctx context.Context, d *cometv1alpha1.ConfigDeployment, j *cometv1alpha1.ActivationJournal) error {
	key := client.ObjectKeyFromObject(d)
	if j == nil || j.Spec.DeploymentUID != string(d.UID) || d.Spec.Source != cometv1alpha1.ConfigSourceManaged || pendingEpoch(j) != nil ||
		r.config.applier.Applying(key, d.Spec.ActivationEpoch) {
		return nil
	}
	st, _, ok := r.elements.sessions.verified(key)
	if !ok {
		return nil
	}
	c := usableCommit(j, d)
	var epoch int64
	if c != nil {
		epoch = c.Epoch
	}
	recovered := recoveredEpoch(j)
	prev := r.baselineOf(key)
	if prev != nil && prev.uid == d.UID && prev.session == st.session && prev.recovered == recovered {
		if prev.committed != epoch {
			// A commit on this session: its window found the element on it.
			r.setBaseline(key, &baseline{uid: d.UID, session: st.session, committed: epoch, recovered: recovered})
		}

		return nil
	}
	// The comparison decides Degraded from the deployment's spec, which the
	// cache can hold from before a change: read it live, and compare only if
	// it still asks for a comparison. Its change queues it otherwise.
	live := &cometv1alpha1.ConfigDeployment{}
	if err := r.live.Get(ctx, key, live); err != nil {
		return client.IgnoreNotFound(err)
	}
	if live.UID != d.UID || live.Spec.Source != cometv1alpha1.ConfigSourceManaged || r.config.applier.Applying(key, live.Spec.ActivationEpoch) {
		return nil
	}
	d = live
	if c = usableCommit(j, d); c != nil {
		epoch = c.Epoch
	} else {
		epoch = 0
	}
	// The session reaches whatever has the element's name now: compare only
	// the element the journal was made for.
	element := &cometv1alpha1.NetworkElement{}
	if err := r.live.Get(ctx, key, element); err != nil {
		return client.IgnoreNotFound(err)
	}
	if why := replaced(key, j.Spec.NetworkElementRef.UID, element.UID); why != "" {
		log.FromContext(ctx).Info("the element is not compared with its committed revision", "reason", why)

		return nil
	}
	if c == nil {
		next := &baseline{uid: d.UID, session: st.session, recovered: recovered}
		switch {
		case prev != nil && prev.uid == d.UID:
			if prev.committed == 0 {
				next.degraded = prev.degraded
			}
		default:
			// A restarted agent has no record of its own, and leaves the
			// condition alone until it has compared: with no commit to compare
			// with, NothingCommitted stays until a commit clears it.
			next.degraded = nothingCommitted(d)
		}
		r.setBaseline(key, next)

		return nil
	}
	v, ok, err := r.view(ctx, element)
	if err != nil || !ok || v.st.session != st.session {
		return err
	}
	degraded, err := r.differs(ctx, d, v, c)
	if err != nil {
		return err
	}
	if degraded != nil {
		log.FromContext(ctx).Info("the element differs from its committed revision", "revision", c.Revision)
	}
	r.setBaseline(key, &baseline{uid: d.UID, session: st.session, committed: epoch, recovered: recovered, degraded: degraded})

	return nil
}

// nothingCommitted is the deployment's NothingCommitted condition as status
// holds it, or nil. Adoption sets it when no commit is recorded, and only a
// commit since, which a comparison then judges, clears it: status keeps it
// across a restart or a change of leader.
func nothingCommitted(d *cometv1alpha1.ConfigDeployment) *outcome {
	c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionDegraded)
	if c == nil || c.Status != metav1.ConditionTrue || c.Reason != cometv1alpha1.DeploymentReasonNothingCommitted {
		return nil
	}

	return &outcome{metav1.ConditionTrue, c.Reason, c.Message}
}

// degraded is the Degraded condition for the deployment: from the journal's
// newest epoch if recovery left it Degraded, otherwise from the last
// comparison with the committed revision. known is false when the agent has
// not compared since it started, and the condition stays as it is until it
// has.
func (r *activationReconciler) degraded(d *cometv1alpha1.ConfigDeployment, j *cometv1alpha1.ActivationJournal) (o *outcome, known bool) {
	if j == nil || j.Spec.DeploymentUID != string(d.UID) {
		return nil, false
	}
	if latest := latestEpoch(j); latest != nil && latest.Stage == cometv1alpha1.ActivationStageDegraded {
		return &outcome{metav1.ConditionTrue, degradedReason(latest.Detail), fmt.Sprintf("epoch %d, ConfigRevision %s: %s", latest.Epoch, latest.Revision, latest.Detail)}, true
	}
	var epoch int64
	if c := usableCommit(j, d); c != nil {
		epoch = c.Epoch
	}
	b := r.baselineOf(client.ObjectKeyFromObject(d))
	if b == nil || b.uid != d.UID {
		if c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionDegraded); c != nil &&
			slices.ContainsFunc(degradedPhrases, func(p struct{ reason, phrase string }) bool { return p.reason == c.Reason }) {
			// The epoch recovery left Degraded is no longer the newest.
			return nil, true
		}

		return nil, false
	}
	if b.committed != epoch {
		// A commit since the comparison: its window found the element on it.
		return nil, true
	}
	if b.recovered != recoveredEpoch(j) {
		// Recovery changed the element since: the next comparison decides.
		return nil, false
	}

	return b.degraded, true
}

// effectiveSource is the source the agent acts on: Managed until spec.source
// has left it and the agent has stopped writing the element, with no epoch
// pending in the journal and no worker on one.
func effectiveSource(d *cometv1alpha1.ConfigDeployment, j *cometv1alpha1.ActivationJournal, applying func(int64) bool) cometv1alpha1.ConfigSource {
	if d.Spec.Source == cometv1alpha1.ConfigSourceManaged || applying(d.Spec.ActivationEpoch) {
		return cometv1alpha1.ConfigSourceManaged
	}
	if j != nil {
		for _, e := range j.Spec.Epochs {
			if pendingStage(e.Stage) || applying(e.Epoch) {
				return cometv1alpha1.ConfigSourceManaged
			}
		}
	}

	return d.Spec.Source
}
