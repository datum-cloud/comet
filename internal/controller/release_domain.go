// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// +kubebuilder:rbac:groups=comet.datumapis.com,resources=networkelements,verbs=get;list;watch

// domainMembers returns the live members of each failure domain the release's
// targets are in.
func (r *releaseReconciler) domainMembers(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization) (map[string][]string, error) {
	var list cometv1alpha1.NetworkElementList
	if err := r.live.List(ctx, &list, client.InNamespace(release.Namespace)); err != nil {
		return nil, fmt.Errorf("list network elements: %w", err)
	}

	return domainMembers(release, list.Items), nil
}

// checkDomains returns a targetError if a failure domain of a Release that is
// to start can never start under it. A release whose domains were too large to
// record when it was first seen records them now, if they fit.
func (r *releaseReconciler) checkDomains(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization) error {
	live, err := r.domainMembers(ctx, release)
	if err != nil {
		return err
	}
	if err := checkDomainSizes(live); err != nil {
		return err
	}
	if release.Status.Domains == nil {
		release.Status.Domains = recordDomains(live)
	}
	if err := membershipChange(release.Status.Domains, live); err != nil {
		return err
	}

	return notTargeted(release)
}

// advanceDomains runs a Release's failure domains one at a time, in name order.
// It returns false once every domain is Complete, and the targets in no domain
// are next.
func (r *releaseReconciler) advanceDomains(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization,
	deployments map[string]*cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization, progress string) (bool, reconcile.Result, error) {
	if withdraws(release) {
		return false, reconcile.Result{}, nil
	}
	for i := range release.Status.Domains {
		domain := &release.Status.Domains[i]
		switch domain.Phase {
		case cometv1alpha1.DomainPhaseComplete:
			continue
		case cometv1alpha1.DomainPhasePending:
			return true, reconcile.Result{}, r.startDomain(ctx, release, domain, deployments, authorizations, progress)
		case cometv1alpha1.DomainPhaseInProgress:
			result, err := r.runDomain(ctx, release, domain, deployments, authorizations, progress)

			return true, result, err
		default:
			// RolledBack and Split fail the release in the same write.
			return true, reconcile.Result{}, nil
		}
	}

	return false, reconcile.Result{}, nil
}

// startDomain starts a domain once every member can take the change. It waits
// while one cannot yet, and fails the release if one never can.
func (r *releaseReconciler) startDomain(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization, domain *cometv1alpha1.DomainStatus,
	deployments map[string]*cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization, progress string) error {
	waitFor := waiter(release, progress)
	// An emergency withdrawal goes first.
	if withdrawal := blockingWithdrawal(release, authorizations); withdrawal != nil {
		waitFor(cometv1alpha1.ReleaseReasonWaitingForRelease, "waiting for emergency withdrawal "+withdrawal.Name)

		return nil
	}

	live, err := r.domainMembers(ctx, release)
	if err != nil {
		return err
	}
	never := membershipChange(release.Status.Domains, live)
	if never == nil {
		never = notTargeted(release)
	}
	var refused *targetError
	if errors.As(never, &refused) {
		fail(release, r.clock.Now(), deployments, refused.reason, refused.message)

		return nil
	}

	targets := targetsByName(release)
	var enrollments []*cometv1alpha1.Enrollment
	var reason, why string
	for _, member := range domain.Members {
		target := targets[member]
		objects, err := r.targetObjects(ctx, release.Namespace, target)
		if err != nil {
			return err
		}
		// A member that has the release's revision is not promoted. It still
		// has to be Ready and healthy. One that an emergency withdrawal took
		// over is left to it in a domain of one, and in a larger domain keeps
		// the domain from changing all or nothing.
		phase := memberPhaseOf(objects.deployment, release, target, authorizations)
		switch {
		case phase == memberSuperseded && len(domain.Members) > 1:
			fail(release, r.clock.Now(), deployments, cometv1alpha1.ReleaseReasonSuperseded, fmt.Sprintf(
				"failure domain %s cannot start: %s committed the revision of emergency withdrawal %s, so the domain cannot change all or nothing; cut a new release from its members' committed revisions",
				domain.Name, member, objects.deployment.Spec.AuthorizationRef.Name))

			return nil
		case phase != memberCommitted && phase != memberSuperseded:
			if err := checkTarget(release, target, objects); err != nil {
				if !errors.As(err, &refused) {
					return err
				}
				fail(release, r.clock.Now(), deployments, refused.reason, refused.message)

				return nil
			}
		}
		enrollments = append(enrollments, objects.enrollment)
		switch {
		case why != "":
		case !repairs(release):
			reason, why = notReady(release, target, objects, authorizations)
		// A repair starts on a domain that is not all healthy. It checks only
		// the members it changes.
		case phase != memberCommitted:
			reason, why = cometv1alpha1.ReleaseReasonWaitingForDomain, repairNotReady(member, objects.element)
			if why == "" {
				reason, why = cometv1alpha1.ReleaseReasonWaitingForStaging, awaitingStaging(objects.deployment, target)
			}
		}
	}
	if policies := policyConflict(enrollments); policies != "" {
		reason, why = cometv1alpha1.ReleaseReasonWaitingForDomain, fmt.Sprintf("the enrollments in it name different rollout policies: %s", policies)
	}
	if why != "" {
		if len(domain.Members) > 1 || reason != cometv1alpha1.ReleaseReasonWaitingForStaging {
			why = fmt.Sprintf("failure domain %s cannot start: %s", domain.Name, why)
		}
		waitFor(reason, why)

		return nil
	}

	domain.Phase = cometv1alpha1.DomainPhaseInProgress
	promoting(release, fmt.Sprintf("%s; failure domain %s started", progress, domain.Name))

	return nil
}

// runDomain moves a domain in progress on by at most one promotion. Members
// activate in name order, each after the one before has committed. The first
// failure, or loss of health of a member that committed, is recorded before
// anything else happens, so that it holds after the member is healthy again.
func (r *releaseReconciler) runDomain(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization, domain *cometv1alpha1.DomainStatus,
	deployments map[string]*cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization, progress string) (reconcile.Result, error) {
	targets := targetsByName(release)
	phases := make([]memberPhase, len(domain.Members))
	for i, member := range domain.Members {
		phases[i] = memberPhaseOf(deployments[member], release, targets[member], authorizations)
	}
	if domain.FailedMember != "" {
		return r.returnDomain(ctx, release, domain, phases, deployments, authorizations, progress)
	}

	failed := func(member, why string) (reconcile.Result, error) {
		if repairs(release) {
			stopRepair(release, domain, member, why, r.clock.Now(), deployments)

			return reconcile.Result{}, nil
		}
		domain.FailedMember = member
		promoting(release, fmt.Sprintf("%s; %s, so failure domain %s returns", progress, why, domain.Name))

		return reconcile.Result{}, nil
	}
	for i, member := range domain.Members {
		d := deployments[member]
		switch phases[i] {
		case memberCommitted:
			// A repair watches only the members it changed.
			if (!repairs(release) || promotedUnder(d, release)) && unhealthy(d) {
				return failed(member, member+" is not healthy after it committed")
			}
		case memberSuperseded:
			// A domain of one leaves its member to the withdrawal.
			if len(domain.Members) > 1 {
				return failed(member, fmt.Sprintf("%s committed the revision of emergency withdrawal %s", member, d.Spec.AuthorizationRef.Name))
			}
		case memberWaiting, memberActivating:
		default:
			return failed(member, describeFailure(d, targets[member]))
		}
	}
	for i, member := range domain.Members {
		switch phases[i] {
		case memberActivating:
			return r.watchAgent(ctx, release, deployments[member], progress)
		case memberWaiting:
			return r.next(ctx, release, targets[member], authorizations, inFlight(deployments, authorizations), progress, func(refused *targetError) {
				if repairs(release) {
					stopRepair(release, domain, member, refused.message, r.clock.Now(), deployments)

					return
				}
				// A domain of one fails as a single target does.
				if len(domain.Members) == 1 {
					domain.Phase = cometv1alpha1.DomainPhaseRolledBack
					fail(release, r.clock.Now(), deployments, refused.reason, refused.message)

					return
				}
				domain.FailedMember = member
				promoting(release, fmt.Sprintf("%s; %s, so failure domain %s returns", progress, refused.message, domain.Name))
			})
		}
	}

	domain.Phase = cometv1alpha1.DomainPhaseComplete
	promoting(release, fmt.Sprintf("%s; failure domain %s is complete", progress, domain.Name))

	return reconcile.Result{}, nil
}

// returnDomain returns, in reverse order and one at a time, every member that
// committed under the release, once no epoch of the domain is in flight. The
// failure that started it may be a member's or, if no member failed, that of
// a target in no domain; the release fails once the domain is over.
func (r *releaseReconciler) returnDomain(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization, domain *cometv1alpha1.DomainStatus,
	phases []memberPhase, deployments map[string]*cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization, progress string) (reconcile.Result, error) {
	progress = fmt.Sprintf("%s; failure domain %s returns after %s failed", progress, domain.Name, domain.FailedMember)
	for i, member := range domain.Members {
		if phases[i] == memberActivating || phases[i] == memberReturning {
			return r.watchAgent(ctx, release, deployments[member], progress)
		}
	}

	targets := targetsByName(release)
	for i := len(domain.Members) - 1; i >= 0; i-- {
		member := domain.Members[i]
		d := deployments[member]
		switch {
		case phases[i] == memberReturnFailed:
			r.splitDomain(release, domain, deployments, fmt.Sprintf("the return of %s to its previous revision did not commit", member))

			return reconcile.Result{}, nil
		case phases[i] == memberCommitted && promotedUnder(d, release) && returns(domain):
			back := returnTarget(d, targets[member])
			if back == nil {
				r.splitDomain(release, domain, deployments, fmt.Sprintf("%s has no previous revision to return to, because its epoch under the release had no recovery target", member))

				return reconcile.Result{}, nil
			}

			return r.nextReturn(ctx, release, domain, back, deployments, authorizations, progress)
		}
	}
	// A member left on no confirmed revision, or whose revision cannot be
	// read, splits a domain of more than one. The failed member may be
	// Degraded, which a repair deals with, but not gone, recreated or handed
	// back: it may have committed the new revision.
	for i, member := range domain.Members {
		if phases[i] != memberLost || len(domain.Members) == 1 {
			continue
		}
		d := deployments[member]
		if member == domain.FailedMember && d != nil && string(d.UID) == targets[member].DeploymentUID && activeOutcome(d) == epochDegraded {
			continue
		}
		r.splitDomain(release, domain, deployments, describeFailure(d, targets[member])+", so the revision its element runs is not known")

		return reconcile.Result{}, nil
	}

	// Every member that committed is back. The one that failed is on its
	// recovery target, untouched, or Degraded for a repair. A domain of one
	// fails as a single target does.
	failed, target := deployments[domain.FailedMember], targets[domain.FailedMember]
	switch {
	case !slices.Contains(domain.Members, domain.FailedMember):
		domain.Phase = cometv1alpha1.DomainPhaseRolledBack
		if len(domain.Members) == 1 && (phases[0] == memberCommitted || phases[0] == memberSuperseded) {
			domain.Phase = cometv1alpha1.DomainPhaseComplete
		}
		fail(release, r.clock.Now(), deployments, cometv1alpha1.ReleaseReasonTargetFailed, describeFailure(failed, target))
	case len(domain.Members) == 1:
		domain.Phase = cometv1alpha1.DomainPhaseRolledBack
		fail(release, r.clock.Now(), deployments, cometv1alpha1.ReleaseReasonTargetFailed, describeFailure(failed, target))
	default:
		domain.Phase = cometv1alpha1.DomainPhaseRolledBack
		fail(release, r.clock.Now(), deployments, cometv1alpha1.ReleaseReasonDomainRolledBack,
			fmt.Sprintf("failure domain %s rolled back after %s failed", domain.Name, domain.FailedMember))
	}

	return reconcile.Result{}, nil
}

// nextReturn promotes a member's return to its previous revision once the agent
// has staged that revision. A return that can never be promoted splits the
// domain. A pause holds it.
func (r *releaseReconciler) nextReturn(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization, domain *cometv1alpha1.DomainStatus, back *cometv1alpha1.ReleaseTarget,
	deployments map[string]*cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization, progress string) (reconcile.Result, error) {
	waitFor := waiter(release, progress)
	objects, err := r.targetObjects(ctx, release.Namespace, back)
	if err != nil {
		return reconcile.Result{}, err
	}
	if d, e := objects.deployment, objects.enrollment; d != nil && (d.Spec.Paused || e != nil && e.Spec.Paused) {
		waitFor(cometv1alpha1.ReleaseReasonWaitingForDomain, d.Name+" is paused, which holds its return")

		return reconcile.Result{}, nil
	}
	returning := returnAuthorization(release)
	err = checkTarget(returning, back, objects)
	if err == nil {
		// The prefixes the release restored are revoked again by the return.
		err = originatesRestored(release, back, objects, "the return")
	}
	if err == nil {
		err = checkSequence(objects.deployment, release, authorizations)
	}
	if err == nil {
		err = checkWithdrawnSince(release, back, authorizations)
	}
	var result reconcile.Result
	if err == nil {
		result.RequeueAfter, err = r.promoteNext(ctx, returning, back, objects, inFlight(deployments, authorizations), waitFor)
	}
	var refused *targetError
	var missing *missingPolicyError
	switch {
	case errors.As(err, &refused):
		r.splitDomain(release, domain, deployments, fmt.Sprintf("%s cannot return to revision %s: %s", back.Deployment, back.Revision, refused.message))

		return reconcile.Result{}, nil
	case errors.As(err, &missing):
		waitFor(cometv1alpha1.ReleaseReasonWaitingForPolicy, missing.Error())

		return reconcile.Result{}, nil
	default:
		return result, err
	}
}

// returnAuthorization returns the release as a return promotes under it. The
// input manifest pins the release's revisions, not the ones it returns to. A
// return also takes back what the release did to the revoked prefixes: every
// prefix it restored was revoked at each target when it started, so the
// return revokes it again and records that at the return's epoch, as a
// withdrawal of it would. Its name and UID stay the release's.
func returnAuthorization(release *cometv1alpha1.ReleaseAuthorization) *cometv1alpha1.ReleaseAuthorization {
	returning := release.DeepCopy()
	returning.Spec.InputManifest = nil
	returning.Spec.WithdrawnPrefixes = slices.Clone(release.Spec.RestoredPrefixes)
	returning.Spec.RestoredPrefixes = nil

	return returning
}

// originatesRestored returns a targetError if the revision a member returns to
// originates a prefix the release restored, which the return, or the repair
// that replaces it, revokes again.
func originatesRestored(release *cometv1alpha1.ReleaseAuthorization, back *cometv1alpha1.ReleaseTarget, objects *targetObjects, by string) error {
	prefix, err := originatedWithin(objects.revision, release.Spec.RestoredPrefixes)
	if err != nil || prefix == "" {
		return err
	}

	return &targetError{cometv1alpha1.ReleaseReasonRevokedPrefix,
		fmt.Sprintf("deployment %s: revision %s originates %s, which %s revokes again", back.Deployment, back.Revision, prefix, by)}
}

// splitDomain ends the release with the domain Split. Recovery is not
// verified, and the DomainSplit condition names the domain for alerting.
func (r *releaseReconciler) splitDomain(release *cometv1alpha1.ReleaseAuthorization, domain *cometv1alpha1.DomainStatus,
	deployments map[string]*cometv1alpha1.ConfigDeployment, why string) {
	domain.Phase = cometv1alpha1.DomainPhaseSplit
	// The members a repair takes back are recorded before anything else.
	recordSplit(release, domain, deployments)
	message := fmt.Sprintf("failure domain %s is split: %s", domain.Name, why)
	fail(release, r.clock.Now(), deployments, cometv1alpha1.ReleaseReasonDomainSplit, message)
	release.Status.RecoveryVerified = false
	meta.SetStatusCondition(&release.Status.Conditions, metav1.Condition{
		Type: cometv1alpha1.ReleaseConditionDomainSplit, Status: metav1.ConditionTrue, Reason: cometv1alpha1.ReleaseReasonDomainSplit,
		Message: message + "; its members may run different revisions, and status.leftBehind names the ones a repair takes back", ObservedGeneration: release.Generation,
	})
}

// withdrawalBusy leaves out of busy the deployments whose agent is silent and
// that are in another failure domain than the withdrawal's target, so that one
// dead agent does not hold up a withdrawal elsewhere. An agent that has never
// reported is not taken to be silent. It also returns when the next of the
// others it keeps goes silent, or zero.
func (r *releaseReconciler) withdrawalBusy(ctx context.Context, target *cometv1alpha1.ReleaseTarget,
	deployments map[string]*cometv1alpha1.ConfigDeployment, busy []string) ([]string, time.Duration, error) {
	domainOf := func(name string) (string, error) {
		element, err := find[cometv1alpha1.NetworkElement](ctx, r.live, client.ObjectKey{Namespace: deployments[name].Namespace, Name: name})
		if err != nil {
			return "", err
		}

		return failureDomain(element), nil
	}
	var mine string
	if deployments[target.Deployment] != nil {
		var err error
		if mine, err = domainOf(target.Deployment); err != nil {
			return nil, 0, err
		}
	}
	var kept []string
	var wake time.Duration
	for _, name := range busy {
		d := deployments[name]
		domain, err := domainOf(name)
		if err != nil {
			return nil, 0, err
		}
		if name != target.Deployment && (mine == "" || domain != mine) && d.Status.HeartbeatTime != nil {
			timeout, err := r.heartbeatTimeout(ctx, d)
			if err != nil {
				return nil, 0, err
			}
			left := timeout - r.clock.Since(d.Status.HeartbeatTime.Time)
			if left <= 0 {
				continue
			}
			if wake == 0 || left < wake {
				wake = left
			}
		}
		kept = append(kept, name)
	}

	return kept, wake, nil
}
