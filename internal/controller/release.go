// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// +kubebuilder:rbac:groups=comet.datumapis.com,resources=releaseauthorizations/status,verbs=get;patch
// +kubebuilder:rbac:groups=comet.datumapis.com,resources=rolloutpolicies,verbs=get;list;watch

// releaseReconciler runs Release and EmergencyWithdrawal authorizations: it
// starts one of each at a time, promotes their targets one deployment at a time
// in name order, and records the outcome.
//
// It decides everything on live reads, because a promotion or a start that the
// cache does not show yet would be made twice. The lock on a write covers one
// deployment only, so nothing else may promote at the same time. That takes
// one worker, which is the default, on one replica: the manager runs the
// controller on the leader only, and comet-controller requires leader election.
type releaseReconciler struct {
	client client.Client
	// live reads from the API server, past the cache.
	live  client.Reader
	clock clock.PassiveClock

	// events reports a release's progress, and may be nil in tests.
	events events.EventRecorder
	// stuckAfter is how long a promoted target may wait for the agent to
	// accept its epoch before the release reports it as stuck.
	stuckAfter time.Duration

	// restoring holds the drift restores seen in flight, by deployment UID,
	// restoreRefusals the last refusal reported for each, and restoreDelays
	// the epoch of the last restore after which a wait was reported. All
	// serve events only, and the one worker alone reads and writes them.
	restoring       map[types.UID]restoreSeen
	restoreRefusals map[types.UID]string
	restoreDelays   map[types.UID]int64

	// promoted holds when this controller promoted, or first saw activating,
	// the latest epoch of each deployment that had no heartbeat then, by
	// deployment UID. It dates the silence of an agent that has not written
	// one. The one worker alone reads and writes it.
	promoted map[types.UID]promotedEpoch
}

// promotedEpoch is when an epoch started to activate.
type promotedEpoch struct {
	epoch int64
	at    time.Time
}

func (r *releaseReconciler) setup(mgr ctrl.Manager) error {
	outstanding := handler.EnqueueRequestsFromMapFunc(r.outstandingReleases)
	specChanged := builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, recreated))

	return ctrl.NewControllerManagedBy(mgr).
		Named("release").
		For(&cometv1alpha1.ReleaseAuthorization{}).
		// The end of one release lets the next start.
		Watches(&cometv1alpha1.ReleaseAuthorization{}, outstanding, builder.WithPredicates(changed(releaseProgress))).
		// Every report matters, because a heartbeat ends a silence.
		Watches(&cometv1alpha1.ConfigDeployment{}, outstanding).
		Watches(&cometv1alpha1.Enrollment{}, outstanding, specChanged).
		Watches(&cometv1alpha1.RolloutPolicy{}, outstanding, specChanged).
		// A domain starts on its members' readiness and membership.
		Watches(&cometv1alpha1.NetworkElement{}, outstanding, builder.WithPredicates(changed(elementRolloutState))).
		Complete(r)
}

// rolloutElementState is what a release reads from a network element.
type rolloutElementState struct {
	domain    domainKey
	lifecycle cometv1alpha1.Lifecycle
	ready     bool
}

func elementRolloutState(element *cometv1alpha1.NetworkElement) rolloutElementState {
	return rolloutElementState{failureDomain(element), element.Spec.Lifecycle, meta.IsStatusConditionTrue(element.Status.Conditions, cometv1alpha1.NetworkElementReady)}
}

// releaseState is what other objects' reconcilers read from a release's status:
// its phase, its recovery and where its failure domains stand.
type releaseState struct {
	phase      cometv1alpha1.ReleasePhase
	verified   bool
	domains    string
	leftBehind int
}

func releaseProgress(release *cometv1alpha1.ReleaseAuthorization) releaseState {
	var domains strings.Builder
	for _, d := range release.Status.Domains {
		fmt.Fprintf(&domains, "%s@%s=%s/%s;", d.Name, d.Site, d.Phase, d.FailedMember)
	}

	return releaseState{release.Status.Phase, release.Status.RecoveryVerified, domains.String(), len(release.Status.LeftBehind)}
}

func (r *releaseReconciler) outstandingReleases(ctx context.Context, obj client.Object) []reconcile.Request {
	var releases cometv1alpha1.ReleaseAuthorizationList
	if err := r.client.List(ctx, &releases, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "list release authorizations")

		return nil
	}
	var requests []reconcile.Request
	for i := range releases.Items {
		// A standing DriftRestore is not outstanding, and restores on the
		// same changes.
		if a := &releases.Items[i]; a.Outstanding() || restores(a) && a.DeletionTimestamp.IsZero() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&releases.Items[i])})
		}
	}

	return requests
}

// Reconcile advances one release by at most one start or one promotion.
func (r *releaseReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	release, err := find[cometv1alpha1.ReleaseAuthorization](ctx, r.live, req.NamespacedName)
	if err != nil || release == nil {
		return reconcile.Result{}, err
	}
	if restores(release) {
		if !release.DeletionTimestamp.IsZero() {
			return reconcile.Result{}, nil
		}

		return r.restoreDrift(ctx, release)
	}
	// A started release is deleted only together with its namespace.
	if !release.Outstanding() || !release.DeletionTimestamp.IsZero() {
		return reconcile.Result{}, nil
	}

	before := release.DeepCopy()
	if err := r.recordSites(ctx, release); err != nil {
		return reconcile.Result{}, err
	}
	var result reconcile.Result
	switch {
	case release.Status.Phase == "":
		// The schema lets a release be cancelled only once it is Pending. This
		// write triggers another run. A Release records its failure domains'
		// members as they are now, and start refuses a domain whose members
		// change since, or that is too large to record.
		release.Status.Phase = cometv1alpha1.ReleasePhasePending
		if !withdraws(release) {
			members, err := r.domainMembers(ctx, release)
			if err != nil {
				return reconcile.Result{}, err
			}
			if checkDomainSizes(members) == nil {
				release.Status.Domains = recordDomains(members)
			}
		}
	case release.Status.Phase == cometv1alpha1.ReleasePhasePending:
		result, err = r.start(ctx, release)
	case running(release):
		result, err = r.advance(ctx, release)
	default:
		err = r.verifyRecovery(ctx, release)
	}
	if err != nil {
		return reconcile.Result{}, err
	}
	result.RequeueAfter = sooner(result.RequeueAfter, r.trackWait(ctx, release))
	if equality.Semantic.DeepEqual(before.Status, release.Status) {
		return result, nil
	}
	if err := patchStatus(ctx, r.client, before, release); err != nil {
		return result, err
	}
	r.reportEvents(before, release)

	return result, nil
}

// start starts a pending release if nothing holds it back, and cancels it if it
// can never start.
func (r *releaseReconciler) start(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization) (reconcile.Result, error) {
	var wait reconcile.Result
	if deadline := release.Spec.StartDeadline; deadline != nil {
		left := deadline.Sub(r.clock.Now())
		if left <= 0 {
			cancel(release, cometv1alpha1.ReleaseReasonStartDeadlinePassed, "the start deadline "+deadline.UTC().Format(time.RFC3339)+" has passed")

			return reconcile.Result{}, nil
		}
		wait.RequeueAfter = left
	}

	authorizations, err := r.authorizations(ctx, release.Namespace)
	if err != nil {
		return reconcile.Result{}, err
	}
	if other := supersededBy(release, authorizations); other != nil {
		cancel(release, cometv1alpha1.ReleaseReasonSuperseded,
			fmt.Sprintf("%s, with sequence %d, has already started, and sequences only rise", other.Name, other.Spec.Sequence))

		return reconcile.Result{}, nil
	}
	if other := heldBackBy(release, authorizations); other != nil {
		progressing(release, metav1.ConditionFalse, cometv1alpha1.ReleaseReasonWaitingForRelease, "waiting for "+other.Name)

		return wait, nil
	}
	if repairs(release) {
		deployments, err := r.deployments(ctx, release.Namespace)
		if err != nil {
			return reconcile.Result{}, err
		}
		if other := unrecorded(authorizations, deployments); other != nil {
			progressing(release, metav1.ConditionFalse, cometv1alpha1.ReleaseReasonWaitingForRelease, "waiting for "+other.Name+" to record the members it left behind")

			return wait, nil
		}
	}

	epochs, err := r.checkRelease(ctx, release, authorizations)
	if err == nil && repairs(release) {
		err = r.checkRepair(ctx, release, authorizations)
	}
	if err == nil && !withdraws(release) {
		err = r.checkDomains(ctx, release)
	}
	var refused *targetError
	var missing *missingPolicyError
	switch {
	case errors.As(err, &refused):
		cancel(release, refused.reason, refused.message)

		return reconcile.Result{}, nil
	case errors.As(err, &missing):
		progressing(release, metav1.ConditionFalse, cometv1alpha1.ReleaseReasonWaitingForPolicy, missing.Error())

		return wait, nil
	case err != nil:
		return reconcile.Result{}, err
	}

	at := startTime(r.clock.Now(), authorizations)
	release.Status.Phase = cometv1alpha1.ReleasePhaseStarted
	release.Status.StartedAt = &at
	release.Status.StartEpochs = epochs
	progressing(release, metav1.ConditionTrue, cometv1alpha1.ReleaseReasonPromoting, committedOf(0, release))

	return reconcile.Result{}, nil
}

// supersededBy returns an authorization that has started with the same or a
// higher sequence than the release, or nil. Nothing supersedes an emergency
// withdrawal, which may be issued beside a release of any sequence.
func supersededBy(release *cometv1alpha1.ReleaseAuthorization, others []cometv1alpha1.ReleaseAuthorization) *cometv1alpha1.ReleaseAuthorization {
	if withdraws(release) {
		return nil
	}
	for i := range others {
		other := &others[i]
		if other.UID != release.UID && other.Spec.Type != cometv1alpha1.ReleaseTypeDriftRestore && started(other) && other.Spec.Sequence >= release.Spec.Sequence {
			return other
		}
	}

	return nil
}

// heldBackBy returns an authorization that the release has to wait for, or nil.
// Pending ones of one type go in sequence order, since each is outstanding for
// the other. A Release also waits for every withdrawal. A withdrawal waits only
// for one that is running: the elements a failed one never reached still
// originate its prefixes. A repair does not wait for one that failed, which it
// repairs, nor for a pending Release that is no repair, which waits for the
// failed one.
func heldBackBy(release *cometv1alpha1.ReleaseAuthorization, others []cometv1alpha1.ReleaseAuthorization) *cometv1alpha1.ReleaseAuthorization {
	for i := range others {
		other := &others[i]
		if other.UID == release.UID || !other.Outstanding() {
			continue
		}
		if repairs(release) && (other.Status.Phase == cometv1alpha1.ReleasePhaseFailed || !started(other) && !withdraws(other) && !repairs(other)) {
			continue
		}
		first := !started(other) && other.Spec.Sequence < release.Spec.Sequence
		if withdraws(release) {
			if withdraws(other) && (running(other) || first) {
				return other
			}

			continue
		}
		if started(other) || withdraws(other) || first {
			return other
		}
	}

	return nil
}

// outstandingWithdrawal returns an emergency withdrawal that has started and is
// still outstanding, or nil. There can be one that is running and any number
// that failed, and a Release stands back until the last of them is over.
func outstandingWithdrawal(authorizations []cometv1alpha1.ReleaseAuthorization) *cometv1alpha1.ReleaseAuthorization {
	for i := range authorizations {
		if a := &authorizations[i]; withdraws(a) && started(a) && a.Outstanding() {
			return a
		}
	}

	return nil
}

// checkRelease returns a targetError if a target cannot be promoted, and a
// missingPolicyError if one has no rollout policy. Otherwise it returns the
// activation epoch of each target's deployment, read live, for the release's
// start.
func (r *releaseReconciler) checkRelease(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization,
	authorizations []cometv1alpha1.ReleaseAuthorization) ([]cometv1alpha1.StartEpoch, error) {
	var revisions []*cometv1alpha1.ConfigRevision
	var epochs []cometv1alpha1.StartEpoch
	var missing error
	for _, target := range sortedTargets(release) {
		objects, err := r.targetObjects(ctx, release.Namespace, target)
		if err != nil {
			return nil, err
		}
		if err := checkTarget(release, target, objects); err != nil {
			return nil, err
		}
		if err := checkSequence(objects.deployment, release, authorizations); err != nil {
			return nil, err
		}
		revisions = append(revisions, objects.revision)
		epochs = append(epochs, cometv1alpha1.StartEpoch{Deployment: target.Deployment, Epoch: objects.deployment.Spec.ActivationEpoch})

		policy, err := r.policy(ctx, objects.enrollment)
		var none *missingPolicyError
		if errors.As(err, &none) {
			missing = err

			continue
		}
		if err != nil {
			return nil, err
		}
		if _, err := activationSettings(policy, objects.revision); err != nil {
			return nil, err
		}
		if err := r.checkNamed(ctx, release, target, objects, policy); err != nil {
			return nil, err
		}
	}
	if len(release.Spec.InputManifest) > 0 {
		if err := checkManifest(release, revisions); err != nil {
			return nil, err
		}
	}

	return epochs, missing
}

// advance records where a running release's targets stand, and promotes the
// next one if it can.
func (r *releaseReconciler) advance(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization) (reconcile.Result, error) {
	deployments, err := r.deployments(ctx, release.Namespace)
	if err != nil {
		return reconcile.Result{}, err
	}
	authorizations, err := r.authorizations(ctx, release.Namespace)
	if err != nil {
		return reconcile.Result{}, err
	}
	var waiting, inProgress *cometv1alpha1.ReleaseTarget
	var waitings []*cometv1alpha1.ReleaseTarget
	var superseded []string
	done := 0
	for _, target := range sortedTargets(release) {
		d := deployments[target.Deployment]
		state := stateOf(d, release, target, authorizations)
		switch {
		case state == targetCommitted:
			done++
		case state == targetSuperseded:
			superseded = append(superseded, target.Deployment)
		// A member of a failure domain goes with its domain.
		case inDomain(release, target.Deployment):
		case state == targetFailed:
			// A release never ends with a domain in progress: the domains
			// return first, and the release fails once they are over.
			r.stop(release, deployments, target.Deployment, cometv1alpha1.ReleaseReasonTargetFailed, describeFailure(d, target))
			if !running(release) {
				return reconcile.Result{}, nil
			}
		case state == targetActivating:
			inProgress = cmp.Or(inProgress, target)
		case state == targetWaiting:
			waiting = cmp.Or(waiting, target)
			waitings = append(waitings, target)
		}
	}
	var overtaken []string
	if withdraws(release) {
		waiting = nil
		for _, target := range waitings {
			left, err := r.overtaken(ctx, release, target, deployments, authorizations)
			if err != nil {
				return reconcile.Result{}, err
			}
			if !left {
				// The targets after it are looked at once it is done.
				waiting = target

				break
			}
			overtaken = append(overtaken, target.Deployment)
		}
		if len(overtaken) > 0 {
			meta.SetStatusCondition(&release.Status.Conditions, metav1.Condition{
				Type: cometv1alpha1.ReleaseConditionOvertaken, Status: metav1.ConditionTrue, Reason: cometv1alpha1.ReleaseReasonNotOnlyWithdrawal,
				Message: overtakenMessage(overtaken), ObservedGeneration: release.Generation,
			})
		}
	}
	progress := committedOf(done, release)
	if len(superseded) > 0 {
		progress += "; left to an emergency withdrawal: " + joinCapped(superseded)
	}
	// Failure domains go first, then the targets in none.
	if handled, result, err := r.advanceDomains(ctx, release, deployments, authorizations, progress); handled || err != nil {
		return result, err
	}

	switch {
	case inProgress != nil:
		return r.watchAgent(ctx, release, deployments[inProgress.Deployment], progress)
	case waiting != nil:
		if withdrawal := blockingWithdrawal(release, authorizations); withdrawal != nil && !withdraws(release) {
			release.Status.Phase = cometv1alpha1.ReleasePhaseStarted
			progressing(release, metav1.ConditionTrue, cometv1alpha1.ReleaseReasonWaitingForRelease, progress+"; waiting for emergency withdrawal "+withdrawal.Name)

			return reconcile.Result{}, nil
		}
		refused := func(refused *targetError) { fail(release, r.clock.Now(), deployments, refused.reason, refused.message) }
		busy := inFlight(deployments, authorizations)
		if !withdraws(release) {
			_, result, err := r.next(ctx, release, waiting, authorizations, busy, progress, refused)

			return result, err
		}
		if other, domain := domainInProgress(waiting.Deployment, authorizations); other != nil {
			waiter(release, progress)(cometv1alpha1.ReleaseReasonWaitingForActivation,
				fmt.Sprintf("failure domain %s of %s is in progress under release %s", domain, waiting.Deployment, other.Name))

			return reconcile.Result{}, nil
		}
		busy, wake, err := r.withdrawalBusy(ctx, waiting, deployments, busy)
		if err != nil {
			return reconcile.Result{}, err
		}
		_, result, err := r.next(ctx, release, waiting, authorizations, busy, progress, refused)
		// The withdrawal passes a deployment elsewhere once its agent is
		// silent, which no event reports.
		if len(busy) > 0 && wake > 0 && (result.RequeueAfter == 0 || wake < result.RequeueAfter) {
			result.RequeueAfter = wake
		}

		return result, err
	case len(overtaken) > 0:
		// The withdrawal is over at every other target.
		fail(release, r.clock.Now(), deployments, cometv1alpha1.ReleaseReasonNotOnlyWithdrawal, progress+"; "+overtakenMessage(overtaken))

		return reconcile.Result{}, nil
	default:
		now := metav1.NewTime(r.clock.Now())
		release.Status.Phase = cometv1alpha1.ReleasePhaseCompleted
		release.Status.FinishedAt = &now
		progressing(release, metav1.ConditionFalse, cometv1alpha1.ReleaseReasonCompleted, progress)

		return reconcile.Result{}, nil
	}
}

// overtaken reports whether a Release changed the revision at a withdrawal's
// target after the withdrawal started, forward or in a return, so that the
// withdrawal would now change more than the withdrawn prefixes. A
// NotOnlyWithdrawal refusal at a target that no Release has promoted since
// is the withdrawal's own, and fails it there.
func (r *releaseReconciler) overtaken(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget,
	deployments map[string]*cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization) (bool, error) {
	d := deployments[target.Deployment]
	if d == nil || string(d.UID) != target.DeploymentUID || !promotedByReleaseSince(d, release, authorizations) {
		return false, nil
	}
	objects, err := r.targetObjects(ctx, release.Namespace, target)
	if err != nil {
		return false, err
	}
	var refused *targetError

	return errors.As(checkTarget(release, target, objects), &refused) && refused.reason == cometv1alpha1.ReleaseReasonNotOnlyWithdrawal, nil
}

// promotedByReleaseSince reports whether a Release promoted the deployment at
// an epoch above the one it had when the withdrawal started. A deployment
// without a start epoch, or whose last promotion's authorization is gone,
// does not count.
func promotedByReleaseSince(d *cometv1alpha1.ConfigDeployment, withdrawal *cometv1alpha1.ReleaseAuthorization, authorizations []cometv1alpha1.ReleaseAuthorization) bool {
	i := slices.IndexFunc(withdrawal.Status.StartEpochs, func(e cometv1alpha1.StartEpoch) bool { return e.Deployment == d.Name })
	if i < 0 || d.Spec.ActivationEpoch <= withdrawal.Status.StartEpochs[i].Epoch || d.Spec.AuthorizationRef == nil || promotedUnder(d, withdrawal) {
		return false
	}

	return slices.ContainsFunc(authorizations, func(a cometv1alpha1.ReleaseAuthorization) bool {
		return string(a.UID) == d.Spec.AuthorizationRef.UID && a.Spec.Type == cometv1alpha1.ReleaseTypeRelease
	})
}

func overtakenMessage(targets []string) string {
	return fmt.Sprintf("a release changed the revision at %s after the withdrawal started, so the withdrawal leaves it untouched; "+
		"cut a new withdrawal from the revision committed there now", joinCapped(targets))
}

// watchAgent handles a release whose target is activating: the release is
// Unknown while the agent is silent.
func (r *releaseReconciler) watchAgent(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization, d *cometv1alpha1.ConfigDeployment, progress string) (reconcile.Result, error) {
	timeout, err := r.heartbeatTimeout(ctx, d)
	if err != nil {
		return reconcile.Result{}, err
	}
	// An agent that writes no heartbeat is taken to have reported last when
	// its epoch was promoted. Its epochs still move the release on.
	var last time.Time
	if d.Status.HeartbeatTime != nil {
		last = d.Status.HeartbeatTime.Time
		delete(r.promoted, d.UID)
	} else {
		last = r.activatingSince(d)
	}
	left := timeout - r.clock.Since(last)
	if left <= 0 {
		silent(release, d)

		return reconcile.Result{}, nil
	}
	promoting(release, fmt.Sprintf("%s; %s is activating", progress, d.Name))

	return reconcile.Result{RequeueAfter: left}, nil
}

// activatingSince returns when the deployment's active epoch was promoted, as
// this controller recorded it. A controller that did not promote the epoch,
// such as one that restarted, counts from when it first sees it activate.
func (r *releaseReconciler) activatingSince(d *cometv1alpha1.ConfigDeployment) time.Time {
	if seen, ok := r.promoted[d.UID]; ok && seen.epoch == d.Spec.ActivationEpoch {
		return seen.at
	}
	r.notePromoted(d, d.Spec.ActivationEpoch)

	return r.promoted[d.UID].at
}

// notePromoted records that the deployment's epoch started to activate now.
func (r *releaseReconciler) notePromoted(d *cometv1alpha1.ConfigDeployment, epoch int64) {
	if r.promoted == nil {
		r.promoted = map[types.UID]promotedEpoch{}
	}
	r.promoted[d.UID] = promotedEpoch{epoch: epoch, at: r.clock.Now()}
}

// waiter returns a function that records what a running release waits for.
func waiter(release *cometv1alpha1.ReleaseAuthorization, progress string) func(reason, message string) {
	return func(reason, message string) {
		release.Status.Phase = cometv1alpha1.ReleasePhaseStarted
		progressing(release, metav1.ConditionTrue, reason, progress+"; "+message)
	}
}

// next promotes the target, or says what it waits for, and reports whether it
// took a step. busy names the deployments with an epoch in flight. refused
// handles a target that can never be promoted.
func (r *releaseReconciler) next(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget,
	authorizations []cometv1alpha1.ReleaseAuthorization, busy []string, progress string, refused func(*targetError)) (bool, reconcile.Result, error) {
	waitFor := waiter(release, progress)

	var result reconcile.Result
	var promoted bool
	objects, err := r.targetObjects(ctx, release.Namespace, target)
	if err != nil {
		return false, reconcile.Result{}, err
	}
	err = checkTarget(release, target, objects)
	if err == nil {
		err = checkSequence(objects.deployment, release, authorizations)
	}
	if err == nil {
		err = checkWithdrawnSince(release, target, authorizations)
	}
	var policy *cometv1alpha1.RolloutPolicy
	if err == nil {
		policy, err = r.policy(ctx, objects.enrollment)
	}
	if err == nil {
		// The agent may have staged the target only after the release started.
		err = r.checkNamed(ctx, release, target, objects, policy)
	}
	promoting := release
	if err == nil && repairs(release) {
		var why string
		if promoting, why, err = r.repairStep(ctx, release, target, objects, authorizations); err == nil && why != "" {
			waitFor(cometv1alpha1.ReleaseReasonWaitingForDomain, why)

			return false, reconcile.Result{}, nil
		}
	}
	if err == nil {
		promoted, result.RequeueAfter, err = r.promoteNext(ctx, promoting, target, objects, busy, waitFor)
	}
	var never *targetError
	var missing *missingPolicyError
	switch {
	case errors.As(err, &never):
		refused(never)

		return true, reconcile.Result{}, nil
	case errors.As(err, &missing):
		waitFor(cometv1alpha1.ReleaseReasonWaitingForPolicy, missing.Error())

		return false, reconcile.Result{}, nil
	case err != nil:
		return false, reconcile.Result{}, err
	default:
		return promoted, result, nil
	}
}

// promoteNext promotes a target that checkTarget accepts once nothing else is
// activating, its agent reports and it is staged, and reports whether it did.
// It also returns when to look at the heartbeat again, or zero.
func (r *releaseReconciler) promoteNext(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget,
	objects *targetObjects, busy []string, waitFor func(reason, message string)) (bool, time.Duration, error) {
	policy, err := r.policy(ctx, objects.enrollment)
	if err != nil {
		return false, 0, err
	}
	settings, err := activationSettings(policy, objects.revision)
	if err != nil {
		return false, 0, err
	}
	d := objects.deployment
	heartbeat := d.Status.HeartbeatTime
	var left time.Duration
	if heartbeat != nil {
		left = policyTimeout(policy) - r.clock.Since(heartbeat.Time)
	}
	unstaged := awaitingStaging(d, target)
	switch {
	case len(busy) > 0:
		waitFor(cometv1alpha1.ReleaseReasonWaitingForActivation, joinCapped(busy)+" is still activating")
	case heartbeat != nil && left <= 0:
		silent(release, d)
	case unstaged != "":
		waitFor(cometv1alpha1.ReleaseReasonWaitingForStaging, unstaged)

		return false, left, nil
	default:
		if err := r.promote(ctx, release, target, objects, settings); err != nil {
			return false, 0, err
		}
		r.notePromoted(d, d.Spec.ActivationEpoch+1)
		r.reportPromotion(release, target, d)
		// The write triggers another run, which sets the heartbeat timer.
		waitFor(cometv1alpha1.ReleaseReasonPromoting, d.Name+" is activating")

		return true, 0, nil
	}

	return false, 0, nil
}

// inFlight names the deployments with an epoch in flight, in order. An epoch
// whose authorization is over is not in flight: it ended, or the agent refused
// it, and no longer says so once the deployment has a new generation. An epoch
// whose authorization is gone, as when an operator deletes a standing
// DriftRestore, is in flight until it settles: nothing says it is over.
func inFlight(deployments map[string]*cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization) []string {
	var names []string
	for name, d := range deployments {
		if d.Spec.ActivationEpoch > 0 && activeOutcome(d).inFlight() && (orphaned(d, authorizations) || slices.ContainsFunc(authorizations, func(release cometv1alpha1.ReleaseAuthorization) bool {
			return promotedUnder(d, &release) && (release.Outstanding() || release.Spec.Type == cometv1alpha1.ReleaseTypeDriftRestore)
		})) {
			names = append(names, name)
		}
	}
	slices.Sort(names)

	return names
}

// verifyRecovery looks again at a failed release.
func (r *releaseReconciler) verifyRecovery(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization) error {
	deployments, err := r.deployments(ctx, release.Namespace)
	if err != nil {
		return err
	}
	elements, err := r.elements(ctx, release.Namespace)
	if err != nil {
		return err
	}
	// The members it left behind wait for repairs.
	recordDegraded(release, deployments)
	release.Status.RecoveryVerified = recoveredAll(release, deployments, elements)
	if release.Status.RecoveryVerified && meta.IsStatusConditionTrue(release.Status.Conditions, cometv1alpha1.ReleaseConditionDomainSplit) {
		meta.SetStatusCondition(&release.Status.Conditions, metav1.Condition{
			Type: cometv1alpha1.ReleaseConditionDomainSplit, Status: metav1.ConditionFalse, Reason: cometv1alpha1.ReleaseReasonRepaired,
			Message: "repairs dealt with every member the split left behind", ObservedGeneration: release.Generation,
		})
	}

	return nil
}

// authorizations returns the namespace's releases, withdrawals and drift
// restores.
func (r *releaseReconciler) authorizations(ctx context.Context, namespace string) ([]cometv1alpha1.ReleaseAuthorization, error) {
	var list cometv1alpha1.ReleaseAuthorizationList
	if err := r.live.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list release authorizations: %w", err)
	}

	return list.Items, nil
}

// deployments returns the namespace's deployments by name.
func (r *releaseReconciler) deployments(ctx context.Context, namespace string) (map[string]*cometv1alpha1.ConfigDeployment, error) {
	var list cometv1alpha1.ConfigDeploymentList
	if err := r.live.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list deployments: %w", err)
	}
	deployments := make(map[string]*cometv1alpha1.ConfigDeployment, len(list.Items))
	for i := range list.Items {
		deployments[list.Items[i].Name] = &list.Items[i]
	}

	return deployments, nil
}

func (r *releaseReconciler) targetObjects(ctx context.Context, namespace string, target *cometv1alpha1.ReleaseTarget) (*targetObjects, error) {
	// A deployment, its enrollment and its element share one name.
	key := client.ObjectKey{Namespace: namespace, Name: target.Deployment}
	var o targetObjects
	var err error
	if o.deployment, err = find[cometv1alpha1.ConfigDeployment](ctx, r.live, key); err != nil {
		return nil, err
	}
	if o.enrollment, err = find[cometv1alpha1.Enrollment](ctx, r.live, key); err != nil {
		return nil, err
	}
	if o.element, err = find[cometv1alpha1.NetworkElement](ctx, r.live, key); err != nil {
		return nil, err
	}
	if o.revision, err = find[cometv1alpha1.ConfigRevision](ctx, r.live, client.ObjectKey{Namespace: namespace, Name: target.Revision}); err != nil {
		return nil, err
	}
	if o.deployment == nil {
		return &o, nil
	}
	if last := committed(o.deployment); last != nil {
		if o.previous, err = find[cometv1alpha1.ConfigRevision](ctx, r.live, client.ObjectKey{Namespace: namespace, Name: last.revision}); err != nil {
			return nil, err
		}
	}

	return &o, nil
}

// missingPolicyError is an enrollment whose rollout policy does not exist.
type missingPolicyError struct{ enrollment, policy string }

func (e *missingPolicyError) Error() string {
	return fmt.Sprintf("rollout policy %s of enrollment %s does not exist", e.policy, e.enrollment)
}

func (r *releaseReconciler) policy(ctx context.Context, enrollment *cometv1alpha1.Enrollment) (*cometv1alpha1.RolloutPolicy, error) {
	name := enrollment.Spec.RolloutPolicyRef.Name
	policy, err := find[cometv1alpha1.RolloutPolicy](ctx, r.live, client.ObjectKey{Namespace: enrollment.Namespace, Name: name})
	if err == nil && policy == nil {
		return nil, &missingPolicyError{enrollment.Name, name}
	}

	return policy, err
}

func policyTimeout(policy *cometv1alpha1.RolloutPolicy) time.Duration {
	return time.Duration(policy.Spec.HeartbeatTimeoutSeconds) * time.Second
}

// defaultHeartbeatTimeout is the schema's default.
const defaultHeartbeatTimeout = time.Minute

// heartbeatTimeout returns the timeout for a deployment that is activating,
// whose enrollment or policy can be gone by now.
func (r *releaseReconciler) heartbeatTimeout(ctx context.Context, d *cometv1alpha1.ConfigDeployment) (time.Duration, error) {
	enrollment, err := find[cometv1alpha1.Enrollment](ctx, r.live, client.ObjectKeyFromObject(d))
	if err != nil {
		return 0, err
	}
	if enrollment == nil {
		return defaultHeartbeatTimeout, nil
	}
	policy, err := r.policy(ctx, enrollment)
	var missing *missingPolicyError
	if errors.As(err, &missing) {
		return defaultHeartbeatTimeout, nil
	}
	if err != nil {
		return 0, err
	}

	return policyTimeout(policy), nil
}

// sortedTargets returns the release's targets in name order.
func sortedTargets(release *cometv1alpha1.ReleaseAuthorization) []*cometv1alpha1.ReleaseTarget {
	targets := make([]*cometv1alpha1.ReleaseTarget, len(release.Spec.Deployments))
	for i := range release.Spec.Deployments {
		targets[i] = &release.Spec.Deployments[i]
	}
	slices.SortFunc(targets, func(a, b *cometv1alpha1.ReleaseTarget) int { return strings.Compare(a.Deployment, b.Deployment) })

	return targets
}

func describeFailure(d *cometv1alpha1.ConfigDeployment, target *cometv1alpha1.ReleaseTarget) string {
	if d == nil || string(d.UID) != target.DeploymentUID {
		return fmt.Sprintf("deployment %s with UID %s is gone", target.Deployment, target.DeploymentUID)
	}
	how := "failed"
	switch activeOutcome(d) {
	case epochRefused:
		how = "was refused by the agent"
		if notSent(d) {
			how = "ended before the agent sent it, so the element did not change"
		}
	case epochAbandoned:
		how = "had not committed when the element left Managed"
	}

	return fmt.Sprintf("epoch %d of deployment %s %s", d.Spec.ActivationEpoch, d.Name, how)
}

func committedOf(done int, release *cometv1alpha1.ReleaseAuthorization) string {
	return fmt.Sprintf("%d of %d targets committed", done, len(release.Spec.Deployments))
}

func cancel(release *cometv1alpha1.ReleaseAuthorization, reason, message string) {
	release.Status.Phase = cometv1alpha1.ReleasePhaseCancelled
	progressing(release, metav1.ConditionFalse, reason, message)
}

// fail ends the release. Recovery is checked in the same write, since a target
// that was refused before its promotion needs none. A repair that fails also
// raises its RepairFailed condition.
func fail(release *cometv1alpha1.ReleaseAuthorization, now time.Time, deployments map[string]*cometv1alpha1.ConfigDeployment, reason, message string) {
	finished := metav1.NewTime(now)
	release.Status.Phase = cometv1alpha1.ReleasePhaseFailed
	release.Status.FinishedAt = &finished
	recordDegraded(release, deployments)
	release.Status.RecoveryVerified = recoveredAll(release, deployments, nil)
	progressing(release, metav1.ConditionFalse, reason, message+"; nothing more is promoted")
	if repairs(release) {
		meta.SetStatusCondition(&release.Status.Conditions, metav1.Condition{
			Type: cometv1alpha1.ReleaseConditionRepairFailed, Status: metav1.ConditionTrue, Reason: cometv1alpha1.ReleaseReasonRepairFailed,
			Message: message + "; the repair is not retried: cut a new one", ObservedGeneration: release.Generation,
		})
	}
}

func silent(release *cometv1alpha1.ReleaseAuthorization, d *cometv1alpha1.ConfigDeployment) {
	release.Status.Phase = cometv1alpha1.ReleasePhaseUnknown
	progressing(release, metav1.ConditionUnknown, cometv1alpha1.ReleaseReasonAgentSilent, "no report from the agent of "+d.Name+" within the heartbeat timeout; nothing is promoted until it reports")
}

func promoting(release *cometv1alpha1.ReleaseAuthorization, message string) {
	release.Status.Phase = cometv1alpha1.ReleasePhaseStarted
	progressing(release, metav1.ConditionTrue, cometv1alpha1.ReleaseReasonPromoting, message)
}

func progressing(release *cometv1alpha1.ReleaseAuthorization, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&release.Status.Conditions, metav1.Condition{
		Type: cometv1alpha1.ReleaseConditionProgressing, Status: status, Reason: reason, Message: message, ObservedGeneration: release.Generation,
	})
}
