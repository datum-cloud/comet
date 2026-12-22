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

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// +kubebuilder:rbac:groups=comet.datumapis.com,resources=networkelements,verbs=get;list;watch

// elementList returns the namespace's network elements.
func (r *releaseReconciler) elementList(ctx context.Context, namespace string) ([]cometv1alpha1.NetworkElement, error) {
	var list cometv1alpha1.NetworkElementList
	if err := r.live.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list network elements: %w", err)
	}

	return list.Items, nil
}

// domainMembers returns the live members of each failure domain the release's
// targets are in.
func (r *releaseReconciler) domainMembers(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization) (map[domainKey][]string, error) {
	elements, err := r.elementList(ctx, release.Namespace)
	if err != nil {
		return nil, err
	}

	return domainMembers(release, elements), nil
}

// unknownSite is the site recorded for a domain none of whose members exists
// any more, so that its status entry stays valid.
const unknownSite = "unknown"

// recordSites gives each status.domains entry that a controller from before
// domains had sites recorded without one the site of its first member that
// still exists. Without it no status write of the release would pass the
// schema, and a pending release would see its domains as changed.
func (r *releaseReconciler) recordSites(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization) error {
	if !slices.ContainsFunc(release.Status.Domains, func(d cometv1alpha1.DomainStatus) bool { return d.Site == "" }) {
		return nil
	}
	elements, err := r.elementList(ctx, release.Namespace)
	if err != nil {
		return err
	}
	site := make(map[string]string, len(elements))
	for i := range elements {
		site[elements[i].Name] = elements[i].Spec.Site
	}
	for i := range release.Status.Domains {
		d := &release.Status.Domains[i]
		for _, member := range d.Members {
			if d.Site == "" {
				d.Site = site[member]
			}
		}
		d.Site = cmp.Or(d.Site, unknownSite)
	}

	return nil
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

// advanceDomains runs a Release's failure domains: every domain in progress,
// then the pending ones that the rollout policy's maxUnavailable lets start
// at their site, in name order per site. It takes at most one step: a
// promotion, a start or a change of a domain. It returns false once every
// domain is Complete, and the targets in no domain are next.
func (r *releaseReconciler) advanceDomains(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization,
	deployments map[string]*cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization, progress string) (bool, reconcile.Result, error) {
	if withdraws(release) {
		return false, reconcile.Result{}, nil
	}
	var result reconcile.Result
	inProgress := false
	for i := range release.Status.Domains {
		domain := &release.Status.Domains[i]
		if domain.Phase != cometv1alpha1.DomainPhaseInProgress {
			continue
		}
		inProgress = true
		stepped, waits, err := r.runDomain(ctx, release, domain, deployments, authorizations, progress)
		// A silent agent holds up every domain.
		if err != nil || stepped || release.Status.Phase == cometv1alpha1.ReleasePhaseUnknown {
			return true, waits, err
		}
		result = earliest(result, waits)
	}
	if !slices.ContainsFunc(release.Status.Domains, func(d cometv1alpha1.DomainStatus) bool { return d.Phase != cometv1alpha1.DomainPhaseComplete }) {
		return false, reconcile.Result{}, nil
	}
	if stopping(release) {
		return true, result, nil
	}

	elements, err := r.elementList(ctx, release.Namespace)
	if err != nil {
		return true, reconcile.Result{}, err
	}
	byName := make(map[string]*cometv1alpha1.NetworkElement, len(elements))
	for i := range elements {
		byName[elements[i].Name] = &elements[i]
	}
	busy := domainsInProgress(release, authorizations, deployments, byName)
	held := map[string]bool{}
	var reason, why string
	for i := range release.Status.Domains {
		domain := &release.Status.Domains[i]
		if domain.Phase != cometv1alpha1.DomainPhasePending || held[domain.Site] {
			continue
		}
		stepped, waits, err := r.startDomain(ctx, release, domain, deployments, authorizations, elements, busy, progress)
		if err != nil || stepped {
			return true, reconcile.Result{}, err
		}
		// A domain that waits for room at its site holds the later ones
		// there, so they start in name order as room frees up. One that
		// waits for its members does not.
		if waits.budget {
			held[domain.Site] = true
		}
		if why == "" {
			reason, why = waits.reason, waits.message
		}
	}
	// A domain in progress says what it waits for itself.
	if !inProgress && why != "" {
		waiter(release, progress)(reason, why)
	}

	return true, result, nil
}

// earliest returns the result that runs again first. Zero means no timer.
func earliest(a, b reconcile.Result) reconcile.Result {
	if a.RequeueAfter == 0 || b.RequeueAfter != 0 && b.RequeueAfter < a.RequeueAfter {
		return b
	}

	return a
}

// domainWait is what a pending failure domain waits for. budget is set
// when it waits for room at its site.
type domainWait struct {
	reason, message string
	budget          bool
}

// startDomain starts a domain once every member can take the change and its
// site has room under the rollout policy's maxUnavailable. It reports whether
// it took a step, or what the domain waits for, and fails the release if the
// domain can never start.
func (r *releaseReconciler) startDomain(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization, domain *cometv1alpha1.DomainStatus,
	deployments map[string]*cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization,
	elements []cometv1alpha1.NetworkElement, busy map[domainKey]bool, progress string) (bool, domainWait, error) {
	// An emergency withdrawal goes first.
	if withdrawal := blockingWithdrawal(release, authorizations); withdrawal != nil {
		return false, domainWait{reason: cometv1alpha1.ReleaseReasonWaitingForRelease, message: "waiting for emergency withdrawal " + withdrawal.Name}, nil
	}

	// A drift restore in the domain ends first: its member is activating.
	if member := restoringMember(domain.Members, deployments, authorizations); member != "" {
		return false, domainWait{reason: cometv1alpha1.ReleaseReasonWaitingForActivation,
			message: fmt.Sprintf("failure domain %s cannot start: a drift restore of %s is in progress", keyOf(domain), member)}, nil
	}

	never := membershipChange(release.Status.Domains, domainMembers(release, elements))
	if never == nil {
		never = notTargeted(release)
	}
	var refused *targetError
	if errors.As(never, &refused) {
		r.stop(release, deployments, domain.Members[0], refused.reason, refused.message)

		return true, domainWait{}, nil
	}

	targets := targetsByName(release)
	var enrollments []*cometv1alpha1.Enrollment
	var changing []string
	objectsOf := map[string]*targetObjects{}
	var reason, why string
	for _, member := range domain.Members {
		target := targets[member]
		objects, err := r.targetObjects(ctx, release.Namespace, target)
		if err != nil {
			return false, domainWait{}, err
		}
		objectsOf[member] = objects
		// A member that has the release's revision is not promoted. It still
		// has to be Ready and healthy. One that an emergency withdrawal took
		// over is left to it in a domain of one, and in a larger domain keeps
		// the domain from changing all or nothing.
		phase := memberPhaseOf(objects.deployment, release, target, authorizations)
		switch {
		case phase == memberSuperseded && len(domain.Members) > 1:
			r.stop(release, deployments, member, cometv1alpha1.ReleaseReasonSuperseded, fmt.Sprintf(
				"failure domain %s cannot start: %s committed the revision of emergency withdrawal %s, so the domain cannot change all or nothing; cut a new release from its members' committed revisions",
				keyOf(domain), member, objects.deployment.Spec.AuthorizationRef.Name))

			return true, domainWait{}, nil
		case phase != memberCommitted && phase != memberSuperseded:
			if err := checkTarget(release, target, objects); err != nil {
				if !errors.As(err, &refused) {
					return false, domainWait{}, err
				}
				r.stop(release, deployments, member, refused.reason, refused.message)

				return true, domainWait{}, nil
			}
			changing = append(changing, member)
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
	waits := func(reason, why string) (bool, domainWait, error) {
		if len(domain.Members) > 1 || reason != cometv1alpha1.ReleaseReasonWaitingForStaging {
			why = fmt.Sprintf("failure domain %s cannot start: %s", keyOf(domain), why)
		}

		return false, domainWait{reason: reason, message: why}, nil
	}
	if policies := policyConflict(enrollments); policies != "" {
		return waits(cometv1alpha1.ReleaseReasonWaitingForDomain, "the enrollments in it name different rollout policies: "+policies)
	}
	policy, err := r.domainPolicy(ctx, enrollments)
	var missing *missingPolicyError
	if errors.As(err, &missing) {
		return waits(cometv1alpha1.ReleaseReasonWaitingForPolicy, missing.Error())
	}
	if err != nil {
		return false, domainWait{}, err
	}
	for _, member := range changing {
		if err := r.checkNamed(ctx, release, targets[member], objectsOf[member], policy); err != nil {
			if !errors.As(err, &refused) {
				return false, domainWait{}, err
			}
			r.stop(release, deployments, member, refused.reason, refused.message)

			return true, domainWait{}, nil
		}
	}
	if n, limit := inProgressAt(busy, domain.Site), maxUnavailable(policy); n >= limit {
		allows := "the default rollout policy allows"
		if policy.Name != "" {
			allows = fmt.Sprintf("rollout policy %s allows", policy.Name)
		}
		_, wait, err := waits(cometv1alpha1.ReleaseReasonWaitingForDomain, fmt.Sprintf("site %s has %d failure domains in progress, and %s %d", domain.Site, n, allows, limit))
		wait.budget = true

		return false, wait, err
	}
	if why != "" {
		return waits(reason, why)
	}

	domain.Phase = cometv1alpha1.DomainPhaseInProgress
	promoting(release, fmt.Sprintf("%s; failure domain %s started", progress, keyOf(domain)))

	return true, domainWait{}, nil
}

// domainPolicy returns the rollout policy that a domain's enrollments agree
// on. A domain with no enrollment left has the schema's defaults.
func (r *releaseReconciler) domainPolicy(ctx context.Context, enrollments []*cometv1alpha1.Enrollment) (*cometv1alpha1.RolloutPolicy, error) {
	for _, e := range enrollments {
		if e != nil && e.DeletionTimestamp.IsZero() {
			return r.policy(ctx, e)
		}
	}

	return &cometv1alpha1.RolloutPolicy{}, nil
}

// checkNamed returns a targetError if a Release does not name in
// spec.failureDomains the failure domain of a target whose staged change
// needs it.
func (r *releaseReconciler) checkNamed(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget,
	objects *targetObjects, policy *cometv1alpha1.RolloutPolicy) error {
	if release.Spec.Type != cometv1alpha1.ReleaseTypeRelease || objects.element == nil {
		return nil
	}
	var platform *cometv1alpha1.Platform
	if name := resolvedPlatform(objects.element); name != "" {
		var err error
		if platform, err = find[cometv1alpha1.Platform](ctx, r.live, client.ObjectKey{Namespace: objects.element.Namespace, Name: name}); err != nil {
			return err
		}
	}

	return unnamedDomain(release, target, objects, policy, platform)
}

// runDomain moves a domain in progress on by at most one promotion, and
// reports whether it took a step. Members activate in name order, each after
// the one before has committed. The first failure, or loss of health of a
// member that committed, is recorded before anything else happens, so that it
// holds after the member is healthy again.
func (r *releaseReconciler) runDomain(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization, domain *cometv1alpha1.DomainStatus,
	deployments map[string]*cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization, progress string) (bool, reconcile.Result, error) {
	targets := targetsByName(release)
	phases := make([]memberPhase, len(domain.Members))
	for i, member := range domain.Members {
		phases[i] = memberPhaseOf(deployments[member], release, targets[member], authorizations)
	}
	if domain.FailedMember != "" {
		// A member's own failure replaces a cause taken from another domain or
		// target, so that the domain names the member that failed in it, and a
		// Degraded one is left to a repair rather than splitting the domain.
		if !slices.Contains(domain.Members, domain.FailedMember) {
			for i, member := range domain.Members {
				if phases[i] == memberFailed || phases[i] == memberLost {
					domain.FailedMember = member

					break
				}
			}
		}

		return r.returnDomain(ctx, release, domain, phases, deployments, authorizations, progress)
	}

	failed := func(member, why string) (bool, reconcile.Result, error) {
		if repairs(release) {
			stopRepair(release, domain, member, why, r.clock.Now(), deployments)

			return true, reconcile.Result{}, nil
		}
		domain.FailedMember = member
		r.failing(release, domain, deployments, targets[member])
		promoting(release, fmt.Sprintf("%s; %s, so failure domain %s returns", progress, why, keyOf(domain)))

		return true, reconcile.Result{}, nil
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
			result, err := r.watchAgent(ctx, release, deployments[member], progress)

			return false, result, err
		case memberWaiting:
			busy := busyFor(release, domain, inFlight(deployments, authorizations))

			return r.next(ctx, release, targets[member], authorizations, busy, progress, func(refused *targetError) {
				if repairs(release) {
					stopRepair(release, domain, member, refused.message, r.clock.Now(), deployments)

					return
				}
				// A domain of one fails as a single target does.
				if len(domain.Members) == 1 {
					domain.Phase = cometv1alpha1.DomainPhaseRolledBack
					r.stop(release, deployments, member, refused.reason, refused.message)

					return
				}
				domain.FailedMember = member
				r.failing(release, domain, deployments, targets[member])
				promoting(release, fmt.Sprintf("%s; %s, so failure domain %s returns", progress, refused.message, keyOf(domain)))
			})
		}
	}

	domain.Phase = cometv1alpha1.DomainPhaseComplete
	promoting(release, fmt.Sprintf("%s; failure domain %s is complete", progress, keyOf(domain)))

	return true, reconcile.Result{}, nil
}

// returnDomain returns, in reverse order and one at a time, every member that
// committed under the release, once no epoch of the domain is in flight. The
// failure that started it may be a member's or, if no member failed, that of
// a target in no domain or of another domain's member; the release fails once
// no domain is in progress.
func (r *releaseReconciler) returnDomain(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization, domain *cometv1alpha1.DomainStatus,
	phases []memberPhase, deployments map[string]*cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization, progress string) (bool, reconcile.Result, error) {
	progress = fmt.Sprintf("%s; failure domain %s returns after %s failed", progress, keyOf(domain), domain.FailedMember)
	for i, member := range domain.Members {
		if phases[i] == memberActivating || phases[i] == memberReturning {
			result, err := r.watchAgent(ctx, release, deployments[member], progress)

			return false, result, err
		}
	}

	targets := targetsByName(release)
	for i := len(domain.Members) - 1; i >= 0; i-- {
		member := domain.Members[i]
		d := deployments[member]
		switch {
		case phases[i] == memberReturnFailed:
			r.splitDomain(release, domain, deployments, fmt.Sprintf("the return of %s to its previous revision did not commit", member))

			return true, reconcile.Result{}, nil
		case phases[i] == memberCommitted && promotedUnder(d, release) && returns(domain):
			back := returnTarget(d, targets[member])
			if back == nil {
				r.splitDomain(release, domain, deployments, fmt.Sprintf("%s has no previous revision to return to, because its epoch under the release had no recovery target", member))

				return true, reconcile.Result{}, nil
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

		return true, reconcile.Result{}, nil
	}

	// Every member that committed is back. The one that failed is on its
	// recovery target, untouched, or Degraded for a repair. A domain of one
	// fails as a single target does. The failed one may be in no domain or
	// in another domain, whose deployment and target this release still has.
	failed, target := deployments[domain.FailedMember], targets[domain.FailedMember]
	domain.Phase = cometv1alpha1.DomainPhaseRolledBack
	switch {
	case !slices.Contains(domain.Members, domain.FailedMember):
		if len(domain.Members) == 1 && (phases[0] == memberCommitted || phases[0] == memberSuperseded) {
			domain.Phase = cometv1alpha1.DomainPhaseComplete
		}
		r.stop(release, deployments, domain.FailedMember, cometv1alpha1.ReleaseReasonTargetFailed, describeFailure(failed, target))
	case len(domain.Members) == 1:
		r.stop(release, deployments, domain.FailedMember, cometv1alpha1.ReleaseReasonTargetFailed, describeFailure(failed, target))
	default:
		r.stop(release, deployments, domain.FailedMember, cometv1alpha1.ReleaseReasonDomainRolledBack,
			fmt.Sprintf("failure domain %s rolled back after %s failed", keyOf(domain), domain.FailedMember))
	}

	return true, reconcile.Result{}, nil
}

// nextReturn promotes a member's return to its previous revision once the agent
// has staged that revision, and reports whether it took a step. A return that
// can never be promoted splits the domain. A pause holds it.
func (r *releaseReconciler) nextReturn(ctx context.Context, release *cometv1alpha1.ReleaseAuthorization, domain *cometv1alpha1.DomainStatus, back *cometv1alpha1.ReleaseTarget,
	deployments map[string]*cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization, progress string) (bool, reconcile.Result, error) {
	waitFor := waiter(release, progress)
	objects, err := r.targetObjects(ctx, release.Namespace, back)
	if err != nil {
		return false, reconcile.Result{}, err
	}
	if d, e := objects.deployment, objects.enrollment; d != nil && (d.Spec.Paused || e != nil && e.Spec.Paused) {
		waitFor(cometv1alpha1.ReleaseReasonWaitingForDomain, d.Name+" is paused, which holds its return")

		return false, reconcile.Result{}, nil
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
	var promoted bool
	if err == nil {
		busy := busyFor(release, domain, inFlight(deployments, authorizations))
		promoted, result.RequeueAfter, err = r.promoteNext(ctx, returning, back, objects, busy, waitFor)
	}
	var refused *targetError
	var missing *missingPolicyError
	switch {
	case errors.As(err, &refused):
		r.splitDomain(release, domain, deployments, fmt.Sprintf("%s cannot return to revision %s: %s", back.Deployment, back.Revision, refused.message))

		return true, reconcile.Result{}, nil
	case errors.As(err, &missing):
		waitFor(cometv1alpha1.ReleaseReasonWaitingForPolicy, missing.Error())

		return false, reconcile.Result{}, nil
	default:
		return promoted, result, err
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

// splitDomain ends the domain Split, and the release with it once no other
// domain is in progress. Recovery is not verified, and the DomainSplit
// condition names the domain for alerting.
func (r *releaseReconciler) splitDomain(release *cometv1alpha1.ReleaseAuthorization, domain *cometv1alpha1.DomainStatus,
	deployments map[string]*cometv1alpha1.ConfigDeployment, why string) {
	domain.Phase = cometv1alpha1.DomainPhaseSplit
	// The members a repair takes back are recorded before anything else.
	recordSplit(release, domain, deployments)
	message := fmt.Sprintf("failure domain %s is split: %s", keyOf(domain), why)
	meta.SetStatusCondition(&release.Status.Conditions, metav1.Condition{
		Type: cometv1alpha1.ReleaseConditionDomainSplit, Status: metav1.ConditionTrue, Reason: cometv1alpha1.ReleaseReasonDomainSplit,
		Message: message + "; its members may run different revisions, and status.leftBehind names the ones a repair takes back", ObservedGeneration: release.Generation,
	})
	r.stop(release, deployments, domain.FailedMember, cometv1alpha1.ReleaseReasonDomainSplit, message)
}

// stop records a failure that ends the release. A release never ends with a
// failure domain in progress: every domain in progress first returns the
// members that committed, as for a failure of its own, and nothing new starts.
// The Failing condition keeps the first failure until the last domain is
// over, and the release then fails with it, unless a domain is Split, which
// needs a person and decides the reason. cause names the member or target
// that failed.
func (r *releaseReconciler) stop(release *cometv1alpha1.ReleaseAuthorization, deployments map[string]*cometv1alpha1.ConfigDeployment, cause, reason, message string) {
	// A repair returns nothing: it fails at once.
	if repairs(release) {
		stopOthers(release)
		fail(release, r.clock.Now(), deployments, reason, message)
		if split(release) {
			release.Status.RecoveryVerified = false
		}

		return
	}
	if meta.FindStatusCondition(release.Status.Conditions, cometv1alpha1.ReleaseConditionFailing) == nil {
		meta.SetStatusCondition(&release.Status.Conditions, metav1.Condition{
			Type: cometv1alpha1.ReleaseConditionFailing, Status: metav1.ConditionTrue, Reason: reason, Message: message, ObservedGeneration: release.Generation,
		})
	}
	first := *meta.FindStatusCondition(release.Status.Conditions, cometv1alpha1.ReleaseConditionFailing)
	if returning := returnOthers(release, nil, cause); len(returning) > 0 {
		promoting(release, fmt.Sprintf("%s; failure domains %s return before the release fails", first.Message, strings.Join(returning, ", ")))

		return
	}

	reason, message = first.Reason, first.Message
	if s := meta.FindStatusCondition(release.Status.Conditions, cometv1alpha1.ReleaseConditionDomainSplit); s != nil && reason != cometv1alpha1.ReleaseReasonDomainSplit {
		reason, message = cometv1alpha1.ReleaseReasonDomainSplit, s.Message
	}
	meta.RemoveStatusCondition(&release.Status.Conditions, cometv1alpha1.ReleaseConditionFailing)
	fail(release, r.clock.Now(), deployments, reason, message)
	if split(release) {
		release.Status.RecoveryVerified = false
	}
}

// failing records that a member of a domain in progress failed. Every other
// domain in progress returns too, and the Failing condition records the
// reason the domain will end with, so that the release fails with it whichever
// domain is over last.
func (r *releaseReconciler) failing(release *cometv1alpha1.ReleaseAuthorization, domain *cometv1alpha1.DomainStatus,
	deployments map[string]*cometv1alpha1.ConfigDeployment, target *cometv1alpha1.ReleaseTarget) {
	if len(returnOthers(release, domain, domain.FailedMember)) == 0 ||
		meta.FindStatusCondition(release.Status.Conditions, cometv1alpha1.ReleaseConditionFailing) != nil {
		return
	}
	reason, message := cometv1alpha1.ReleaseReasonDomainRolledBack, fmt.Sprintf("failure domain %s rolled back after %s failed", keyOf(domain), domain.FailedMember)
	if len(domain.Members) == 1 {
		reason, message = cometv1alpha1.ReleaseReasonTargetFailed, describeFailure(deployments[domain.FailedMember], target)
	}
	meta.SetStatusCondition(&release.Status.Conditions, metav1.Condition{
		Type: cometv1alpha1.ReleaseConditionFailing, Status: metav1.ConditionTrue, Reason: reason, Message: message, ObservedGeneration: release.Generation,
	})
}

// returnOthers has every domain in progress but the one given return the
// members that committed, because cause failed, and names them. A domain that
// returns already keeps its own failure.
func returnOthers(release *cometv1alpha1.ReleaseAuthorization, domain *cometv1alpha1.DomainStatus, cause string) []string {
	var names []string
	for i := range release.Status.Domains {
		d := &release.Status.Domains[i]
		if d == domain || d.Phase != cometv1alpha1.DomainPhaseInProgress {
			continue
		}
		d.FailedMember = cmp.Or(d.FailedMember, cause)
		names = append(names, keyOf(d).String())
	}

	return names
}

// withdrawalBusy leaves out of busy the deployments whose agent is silent and
// that are in another failure domain than the withdrawal's target, so that one
// dead agent does not hold up a withdrawal elsewhere. An agent that has never
// reported is not taken to be silent. It also returns when the next of the
// others it keeps goes silent, or zero.
func (r *releaseReconciler) withdrawalBusy(ctx context.Context, target *cometv1alpha1.ReleaseTarget,
	deployments map[string]*cometv1alpha1.ConfigDeployment, busy []string) ([]string, time.Duration, error) {
	domainOf := func(name string) (domainKey, error) {
		element, err := find[cometv1alpha1.NetworkElement](ctx, r.live, client.ObjectKey{Namespace: deployments[name].Namespace, Name: name})
		if err != nil {
			return domainKey{}, err
		}

		return failureDomain(element), nil
	}
	var mine domainKey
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
		if name != target.Deployment && (mine == (domainKey{}) || domain != mine) && d.Status.HeartbeatTime != nil {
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
