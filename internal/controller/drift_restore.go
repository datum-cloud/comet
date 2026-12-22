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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// This file restores drift, as docs/design.md#drift says. A rollout policy
// with driftAction Restore names a standing DriftRestore authorization. Under
// it the release reconciler promotes a drifted deployment's committed revision
// as a new epoch, and nothing else. The enrollment reconciler makes that
// revision the candidate, so that the agent stages it, and copies the
// enrollment's labels, which the authorization can select by.
//
// A restore is never retried: it starts only after an epoch that ended
// Committed or Recovered, and only for a drift that the agent detected after
// the committed revision was committed.

// Event reasons of a drift restore. Each regards the deployment, and its note
// names the authorization and the epoch.
const (
	eventRestoreStarted       = "RestoreStarted"
	eventRestoreCommitted     = "RestoreCommitted"
	eventRestoreFailed        = "RestoreFailed"
	eventRestoreRefused       = "RestoreRefused"
	eventRestoreNotAuthorized = "RestoreNotAuthorized"
)

// ownLabelPrefix is the prefix of the label keys comet sets itself. They are
// not copied from an enrollment, and a copy never removes them.
const ownLabelPrefix = "comet.datumapis.com/"

// restores reports whether the authorization is a standing DriftRestore.
func restores(a *cometv1alpha1.ReleaseAuthorization) bool {
	return a.Spec.Type == cometv1alpha1.ReleaseTypeDriftRestore
}

// standing admits only DriftRestore authorizations.
var standing = predicate.NewPredicateFuncs(func(obj client.Object) bool {
	a, ok := obj.(*cometv1alpha1.ReleaseAuthorization)

	return ok && restores(a)
})

// restoreInput is the part of a DriftRestore that decides which deployments
// it restores.
type restoreInput struct {
	phase    cometv1alpha1.ReleasePhase
	deleted  bool
	selector string
}

func restoreInputs(a *cometv1alpha1.ReleaseAuthorization) restoreInput {
	s := restoreInput{phase: a.Status.Phase, deleted: !a.DeletionTimestamp.IsZero()}
	if selector := a.Spec.DeploymentSelector; selector != nil {
		s.selector = fmt.Sprintf("%q %s", selector.Names, metav1.FormatLabelSelector(selector.LabelSelector))
	}

	return s
}

// deploymentLabels returns the labels of a deployment whose enrollment has
// the labels given: the deployment's own under comet's prefix, and the
// enrollment's others.
func deploymentLabels(stored, enrollment map[string]string) map[string]string {
	out := map[string]string{}
	for key, value := range stored {
		if strings.HasPrefix(key, ownLabelPrefix) {
			out[key] = value
		}
	}
	for key, value := range enrollment {
		if !strings.HasPrefix(key, ownLabelPrefix) {
			out[key] = value
		}
	}

	return out
}

// restoreSelects reports whether the DriftRestore's selector matches the deployment,
// by name or by the labels copied from its enrollment. A selector that cannot
// be read selects nothing.
func restoreSelects(a *cometv1alpha1.ReleaseAuthorization, d *cometv1alpha1.ConfigDeployment) bool {
	s := a.Spec.DeploymentSelector
	if s == nil {
		return false
	}
	if s.LabelSelector == nil {
		return slices.Contains(s.Names, d.Name)
	}
	selector, err := metav1.LabelSelectorAsSelector(s.LabelSelector)

	return err == nil && !selector.Empty() && selector.Matches(labels.Set(d.Labels))
}

// restoreAuthorization returns the standing authorization that the policy
// names for a restore of the deployment. It returns nil and no warning when
// the policy only reports drift, and nil and a warning when the authorization
// it names is missing, of another type or does not select the deployment.
func restoreAuthorization(d *cometv1alpha1.ConfigDeployment, policy *cometv1alpha1.RolloutPolicy,
	authorizations []cometv1alpha1.ReleaseAuthorization) (*cometv1alpha1.ReleaseAuthorization, string) {
	if policy == nil || policy.Spec.DriftAction != cometv1alpha1.DriftActionRestore || policy.Spec.DriftRestoreAuthorizationRef == nil {
		return nil, ""
	}
	name := policy.Spec.DriftRestoreAuthorizationRef.Name
	names := fmt.Sprintf("rollout policy %s has driftAction Restore and names ReleaseAuthorization %s", policy.Name, name)
	i := slices.IndexFunc(authorizations, func(a cometv1alpha1.ReleaseAuthorization) bool { return a.Name == name })
	switch {
	case i < 0 || !authorizations[i].DeletionTimestamp.IsZero():
		return nil, names + ", which does not exist"
	case !restores(&authorizations[i]):
		return nil, fmt.Sprintf("%s, which is a %s and not a DriftRestore", names, authorizations[i].Spec.Type)
	case !restoreSelects(&authorizations[i], d):
		return nil, fmt.Sprintf("%s, whose deploymentSelector does not select deployment %s", names, d.Name)
	}

	return &authorizations[i], ""
}

func drifted(d *cometv1alpha1.ConfigDeployment) bool {
	return meta.IsStatusConditionTrue(d.Status.Conditions, cometv1alpha1.DeploymentConditionDrifted)
}

// restoreInFlight reports whether an epoch that a DriftRestore promoted is in
// flight at the deployment.
func restoreInFlight(d *cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization) bool {
	return d != nil && d.Spec.ActivationEpoch > 0 && activeOutcome(d).inFlight() &&
		slices.ContainsFunc(authorizations, func(a cometv1alpha1.ReleaseAuthorization) bool { return restores(&a) && promotedUnder(d, &a) })
}

// restoreHeld reports whether a DriftRestore's epoch at the deployment still
// holds its candidate: one in flight, and one that the agent refused. Another
// candidate is a new generation of the deployment, for which the agent's
// refusal reads as no report yet, so the epoch would look in flight again.
// The next release that promotes there ends the hold.
func restoreHeld(d *cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization) bool {
	if restoreInFlight(d, authorizations) {
		return true
	}

	return d.Spec.ActivationEpoch > 0 && activeOutcome(d) == epochRefused && !notSent(d) &&
		slices.ContainsFunc(authorizations, func(a cometv1alpha1.ReleaseAuthorization) bool { return restores(&a) && promotedUnder(d, &a) })
}

// restoringMember names a member whose drift restore is in flight, or
// returns "".
func restoringMember(members []string, deployments map[string]*cometv1alpha1.ConfigDeployment, authorizations []cometv1alpha1.ReleaseAuthorization) string {
	for _, member := range members {
		if restoreInFlight(deployments[member], authorizations) {
			return member
		}
	}

	return ""
}

// restoreCommit returns the commit that a restore of the drifted deployment
// would promote, or nil and why there is none. journal is the element's
// ActivationJournal, read from the API server, or nil.
//
// The deployment must be Drifted on Managed, and not paused, retired or
// Degraded. Its last epoch must have ended Committed or Recovered: one that
// failed, that the agent refused or never sent, is not followed by a restore,
// so a restore is never retried. The journal's committed entry must be under
// the deployment's UID above managedFromEpoch, and be the commit that status
// reports. The drift must have been detected after that commit: a Drifted
// condition from before it, which the agent has not compared again yet, or a
// difference that a commit did not remove, restores nothing.
func restoreCommit(d *cometv1alpha1.ConfigDeployment, enrollment *cometv1alpha1.Enrollment, journal *cometv1alpha1.ActivationJournal) (*commit, string) {
	degraded := meta.IsStatusConditionTrue(d.Status.Conditions, cometv1alpha1.DeploymentConditionDegraded)
	switch {
	case !drifted(d) || d.Status.Drift == nil:
		return nil, "it is not Drifted"
	case d.Spec.Source != cometv1alpha1.ConfigSourceManaged:
		return nil, fmt.Sprintf("it is on %s, not Managed", d.Spec.Source)
	case enrollment == nil || !enrollment.DeletionTimestamp.IsZero():
		return nil, "its enrollment is gone, which pauses it"
	case enrollment.Spec.Source != cometv1alpha1.ConfigSourceManaged:
		return nil, fmt.Sprintf("its enrollment moves it to %s", enrollment.Spec.Source)
	case d.Spec.Paused || enrollment.Spec.Paused:
		return nil, "it is paused"
	case d.Spec.Recovery != nil && d.Spec.Recovery.Retired:
		return nil, "it is retired"
	case degraded:
		return nil, "it is Degraded"
	case d.Spec.ActivationEpoch == 0:
		return nil, "it has not been promoted"
	}
	if outcome := activeOutcome(d); outcome != epochCommitted && outcome != epochRecovered {
		return nil, fmt.Sprintf("epoch %d did not end Committed or Recovered", d.Spec.ActivationEpoch)
	}
	c := committed(d)
	if c == nil {
		return nil, "it has committed nothing since it last moved to Managed"
	}
	if journal == nil || journal.Spec.DeploymentUID != string(d.UID) {
		return nil, "its element has no ActivationJournal bound to it"
	}
	entry := journal.Spec.Committed
	switch {
	case entry == nil || entry.DeploymentUID != string(d.UID) || entry.Epoch <= d.Spec.ManagedFromEpoch:
		return nil, "the journal's committed entry is from before it was last managed, or from another deployment"
	case entry.Epoch != c.epoch || entry.Revision != c.revision || entry.ActivationDependencyDigest != c.digest:
		return nil, fmt.Sprintf("the journal's committed entry is epoch %d, and status reports epoch %d", entry.Epoch, c.epoch)
	case !d.Status.Drift.DetectedAt.After(entry.CommittedAt.Time):
		return nil, fmt.Sprintf("its drift was detected before epoch %d was committed", entry.Epoch)
	}

	return &commit{epoch: entry.Epoch, revision: entry.Revision, digest: entry.ActivationDependencyDigest}, ""
}

// restoreBlocked returns why a restore of the member cannot start in its
// failure domain now, or "". The domain must not be in progress under any
// authorization. Every other member must have a deployment that is healthy,
// not paused and has no epoch in flight; one that is only Drifted is healthy.
// The site must have room under the policy's maxUnavailable.
func restoreBlocked(member string, domain domainKey, policy *cometv1alpha1.RolloutPolicy, busy map[domainKey]bool, elements []cometv1alpha1.NetworkElement,
	deployments map[string]*cometv1alpha1.ConfigDeployment, enrollments map[string]*cometv1alpha1.Enrollment) string {
	if busy[domain] {
		return fmt.Sprintf("failure domain %s is in progress", domain)
	}
	for i := range elements {
		e := &elements[i]
		if e.Name == member || failureDomain(e) != domain || cmp.Or(e.Spec.Lifecycle, cometv1alpha1.LifecycleActive) != cometv1alpha1.LifecycleActive {
			continue
		}
		d, enrollment := deployments[e.Name], enrollments[e.Name]
		switch {
		case d == nil:
			return fmt.Sprintf("member %s of failure domain %s has no deployment", e.Name, domain)
		case d.Spec.Paused || enrollment != nil && enrollment.Spec.Paused:
			return fmt.Sprintf("member %s of failure domain %s is paused", e.Name, domain)
		case !healthy(d):
			return fmt.Sprintf("member %s of failure domain %s is not healthy", e.Name, domain)
		case d.Spec.ActivationEpoch > 0 && activeOutcome(d).inFlight():
			return fmt.Sprintf("member %s of failure domain %s is activating", e.Name, domain)
		}
	}
	if n, limit := inProgressAt(busy, domain.site), maxUnavailable(policy); n >= limit {
		return fmt.Sprintf("site %s has %d failure domains in progress, and rollout policy %s allows %d", domain.site, n, policy.Name, limit)
	}

	return ""
}

// restoreSeen is a restore that the reconciler saw in flight.
type restoreSeen struct {
	namespace string
	epoch     int64
}

// restoreDrift runs a standing DriftRestore. It sets the phase to Started when
// it first sees the authorization and never ends it. After that it promotes
// at most one restore per run, at the first deployment in name order that
// qualifies, on live reads like every promotion.
func (r *releaseReconciler) restoreDrift(ctx context.Context, a *cometv1alpha1.ReleaseAuthorization) (reconcile.Result, error) {
	authorizations, err := r.authorizations(ctx, a.Namespace)
	if err != nil {
		return reconcile.Result{}, err
	}
	if a.Status.Phase == "" {
		before := a.DeepCopy()
		at := startTime(r.clock.Now(), authorizations)
		a.Status.Phase = cometv1alpha1.ReleasePhaseStarted
		a.Status.StartedAt = &at
		progressing(a, metav1.ConditionTrue, cometv1alpha1.ReleaseReasonStanding,
			"a standing authorization: it restores drift at the deployments it selects whose rollout policy names it, and never completes")

		// The write triggers another run.
		return reconcile.Result{}, patchStatus(ctx, r.client, before, a)
	}
	if a.Status.Phase != cometv1alpha1.ReleasePhaseStarted {
		return reconcile.Result{}, nil
	}

	deployments, err := r.deployments(ctx, a.Namespace)
	if err != nil {
		return reconcile.Result{}, err
	}
	r.reportRestores(a, deployments)
	wait, err := r.countRestores(ctx, authorizations, deployments)
	if err != nil {
		return reconcile.Result{}, err
	}
	elements, err := r.elementList(ctx, a.Namespace)
	if err != nil {
		return reconcile.Result{}, err
	}
	state := &restoreState{authorizations: authorizations, deployments: deployments, elements: elements,
		byName: make(map[string]*cometv1alpha1.NetworkElement, len(elements)), enrollments: map[string]*cometv1alpha1.Enrollment{},
		policies: map[string]*cometv1alpha1.RolloutPolicy{}, waiting: map[domainKey]string{}}
	for i := range elements {
		state.byName[elements[i].Name] = &elements[i]
	}
	var enrollments cometv1alpha1.EnrollmentList
	if err := r.live.List(ctx, &enrollments, client.InNamespace(a.Namespace)); err != nil {
		return reconcile.Result{}, fmt.Errorf("list enrollments: %w", err)
	}
	for i := range enrollments.Items {
		state.enrollments[enrollments.Items[i].Name] = &enrollments.Items[i]
	}
	var policies cometv1alpha1.RolloutPolicyList
	if err := r.live.List(ctx, &policies, client.InNamespace(a.Namespace)); err != nil {
		return reconcile.Result{}, fmt.Errorf("list rollout policies: %w", err)
	}
	for i := range policies.Items {
		state.policies[policies.Items[i].Name] = &policies.Items[i]
	}
	state.busy = domainsInProgress(a, authorizations, deployments, state.byName)

	names := make([]string, 0, len(deployments))
	for name := range deployments {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		promoted, err := r.restoreNext(ctx, a, deployments[name], state)
		if err != nil || promoted {
			// The promotion triggers another run, which reads it in flight.
			return reconcile.Result{}, err
		}
	}

	// A delayed restore and a reset window end on a deadline, which no watch
	// reports.
	return reconcile.Result{RequeueAfter: sooner(wait, state.delayed)}, nil
}

// restoreState is what one run of a DriftRestore read from the API server.
type restoreState struct {
	authorizations []cometv1alpha1.ReleaseAuthorization
	deployments    map[string]*cometv1alpha1.ConfigDeployment
	elements       []cometv1alpha1.NetworkElement
	byName         map[string]*cometv1alpha1.NetworkElement
	enrollments    map[string]*cometv1alpha1.Enrollment
	policies       map[string]*cometv1alpha1.RolloutPolicy
	// busy holds the failure domains in progress under any authorization.
	busy map[domainKey]bool
	// waiting names, by failure domain, the first member in name order that
	// this run found waiting for its restore.
	waiting map[domainKey]string
	// delayed is how long until the first delayed restore may start, or 0.
	delayed time.Duration
}

// restoreNext promotes the deployment's committed revision under the
// authorization if every condition of a restore holds, and reports whether it
// did. A condition that does not hold is no failure: the change that makes it
// hold runs the authorization again.
func (r *releaseReconciler) restoreNext(ctx context.Context, a *cometv1alpha1.ReleaseAuthorization, d *cometv1alpha1.ConfigDeployment, s *restoreState) (bool, error) {
	logger := log.FromContext(ctx).WithValues("deployment", d.Name).V(1)
	enrollment := s.enrollments[d.Name]
	if !drifted(d) || enrollment == nil {
		return false, nil
	}
	policy := s.policies[enrollment.Spec.RolloutPolicyRef.Name]
	if named, _ := restoreAuthorization(d, policy, s.authorizations); named == nil || named.UID != a.UID {
		return false, nil
	}
	journal, err := find[cometv1alpha1.ActivationJournal](ctx, r.live, client.ObjectKeyFromObject(d))
	if err != nil {
		return false, err
	}
	c, why := restoreCommit(d, enrollment, journal)
	if c == nil {
		logger.Info("the drift is not restored", "reason", why)

		return false, nil
	}
	element := s.byName[d.Name]
	if element == nil || !element.DeletionTimestamp.IsZero() || cmp.Or(element.Spec.Lifecycle, cometv1alpha1.LifecycleActive) != cometv1alpha1.LifecycleActive ||
		!meta.IsStatusConditionTrue(element.Status.Conditions, cometv1alpha1.NetworkElementReady) {
		logger.Info("the drift is not restored", "reason", "its network element is not Active and Ready")

		return false, nil
	}
	// A release goes first, and overwrites the drift itself.
	if revision := heldRevision(d, s.authorizations); revision != "" {
		logger.Info("the drift is not restored", "reason", "a started release still has the deployment to finish")

		return false, nil
	}
	if other, _ := domainInProgress(d.Name, s.authorizations); other != nil {
		logger.Info("the drift is not restored", "reason", "release "+other.Name+" has its failure domain in progress")

		return false, nil
	}
	// A restore that follows others in a row waits for its delay. It holds no
	// other member meanwhile.
	if now := r.clock.Now(); restoreWait(d, now) > 0 {
		s.delayed = sooner(s.delayed, restoreWait(d, now))
		r.reportRestoreDelayed(a, d, now)
		logger.Info("the drift is not restored yet", "reason", "its restore waits for the delay after the last one")

		return false, nil
	}
	// The members of one failure domain are restored in name order, so a
	// member that still waits holds the ones after it.
	domain := failureDomain(element)
	if earlier := s.waiting[domain]; earlier != "" {
		logger.Info("the drift is not restored yet", "reason", "member "+earlier+" of its failure domain is restored first")

		return false, nil
	}
	s.waiting[domain] = d.Name
	if why := restoreBlocked(d.Name, domain, policy, s.busy, s.elements, s.deployments, s.enrollments); why != "" {
		logger.Info("the drift is not restored yet", "reason", why)

		return false, nil
	}
	target := &cometv1alpha1.ReleaseTarget{Deployment: d.Name, DeploymentUID: string(d.UID), Revision: c.revision, ActivationDependencyDigest: c.digest}
	// The enrollment reconciler makes the committed revision the candidate. A
	// staged result that shows no change is from before the drift, or the
	// drift is gone: its rendered digest is not the one to promote.
	if why := awaitingStaging(d, target); why != "" || d.Status.Staged.Class == cometv1alpha1.ChangeClassNoChange {
		logger.Info("the drift is not restored yet", "reason", cmp.Or(why, "the staged result shows no change"))

		return false, nil
	}
	objects, err := r.targetObjects(ctx, a.Namespace, target)
	if err != nil {
		return false, err
	}
	if objects.deployment == nil || objects.deployment.ResourceVersion != d.ResourceVersion {
		// The change runs the authorization again.
		return false, nil
	}
	err = checkTarget(a, target, objects)
	var settings *cometv1alpha1.ActivationSettings
	if err == nil {
		settings, err = activationSettings(policy, objects.revision)
	}
	if err == nil {
		// The committed revision is the active one, so the promotion names no
		// recovery target, which the schema would refuse.
		err = r.promote(ctx, a, target, objects, settings)
	}
	var refused *targetError
	if errors.As(err, &refused) {
		// It is never promoted, so it holds no other member.
		delete(s.waiting, domain)
		r.reportRestoreRefused(a, d, refused)

		return false, nil
	}
	if err != nil {
		return false, err
	}
	r.restoreStarted(a, d, c)

	return true, nil
}

// restoreStarted records a promotion that has been written, and emits its
// event.
func (r *releaseReconciler) restoreStarted(a *cometv1alpha1.ReleaseAuthorization, d *cometv1alpha1.ConfigDeployment, c *commit) {
	epoch := d.Spec.ActivationEpoch + 1
	if r.restoring == nil {
		r.restoring = map[types.UID]restoreSeen{}
	}
	r.restoring[d.UID] = restoreSeen{namespace: d.Namespace, epoch: epoch}
	delete(r.restoreRefusals, d.UID)
	delete(r.restoreDelays, d.UID)
	if r.events != nil {
		r.events.Eventf(d, a, corev1.EventTypeNormal, eventRestoreStarted, "RestoreDrift", "%s",
			capNote(fmt.Sprintf("%s: promoted the committed revision %s of deployment %s again at epoch %d, to restore its drift", describeRelease(a), c.revision, d.Name, epoch)))
	}
}

// reportRestoreRefused emits one event for a restore that the controller
// cannot promote, such as one whose committed revision originates a prefix
// that is revoked since. It says so once per reason while the controller
// runs.
func (r *releaseReconciler) reportRestoreRefused(a *cometv1alpha1.ReleaseAuthorization, d *cometv1alpha1.ConfigDeployment, refused *targetError) {
	if r.restoreRefusals == nil {
		r.restoreRefusals = map[types.UID]string{}
	}
	if r.restoreRefusals[d.UID] == refused.Error() {
		return
	}
	r.restoreRefusals[d.UID] = refused.Error()
	if r.events != nil {
		r.events.Eventf(d, a, corev1.EventTypeWarning, eventRestoreRefused, "RestoreDrift", "%s",
			capNote(fmt.Sprintf("%s: the restore of deployment %s at epoch %d is refused with reason %s, and nothing is promoted: %s",
				describeRelease(a), d.Name, d.Spec.ActivationEpoch+1, refused.reason, refused.message)))
	}
}

// reportRestores emits one event for each restore under the authorization
// that ended since the reconciler saw it in flight. It holds those in memory:
// a restore that ends while no controller runs is not reported, and none is
// reported twice.
func (r *releaseReconciler) reportRestores(a *cometv1alpha1.ReleaseAuthorization, deployments map[string]*cometv1alpha1.ConfigDeployment) {
	if r.restoring == nil {
		r.restoring = map[types.UID]restoreSeen{}
	}
	live := map[types.UID]bool{}
	for _, d := range deployments {
		live[d.UID] = true
		if !promotedUnder(d, a) || d.Spec.ActivationEpoch == 0 {
			continue
		}
		outcome := activeOutcome(d)
		seen, ok := r.restoring[d.UID]
		switch {
		case outcome.inFlight():
			r.restoring[d.UID] = restoreSeen{namespace: d.Namespace, epoch: d.Spec.ActivationEpoch}
		case ok && seen.epoch == d.Spec.ActivationEpoch:
			delete(r.restoring, d.UID)
			r.reportRestoreOutcome(a, d, outcome)
		}
	}
	for uid, seen := range r.restoring {
		if d := deployments[nameOf(deployments, uid)]; seen.namespace == a.Namespace && (!live[uid] || d != nil && d.Spec.ActivationEpoch != seen.epoch) {
			delete(r.restoring, uid)
		}
	}
}

func nameOf(deployments map[string]*cometv1alpha1.ConfigDeployment, uid types.UID) string {
	for name, d := range deployments {
		if d.UID == uid {
			return name
		}
	}

	return ""
}

func (r *releaseReconciler) reportRestoreOutcome(a *cometv1alpha1.ReleaseAuthorization, d *cometv1alpha1.ConfigDeployment, outcome epochOutcome) {
	if r.events == nil {
		return
	}
	eventType, reason := corev1.EventTypeWarning, eventRestoreFailed
	// A restore has no recovery target, so one that fails leaves the element
	// Degraded, and no release starts in its failure domain until it is
	// healthy again. No repair covers it either, so the note names the one
	// way out, before the failure, which a long note cuts first.
	what := fmt.Sprintf("failed, and it is not retried. A restore has no recovery target, so the element is left Degraded and no release starts in its failure domain. "+
		"To clear it, set the Enrollment to source Baseline with a sourceHandoff, load that baseline on the element and return it to Managed. The failure: %s",
		describeFailure(d, &cometv1alpha1.ReleaseTarget{DeploymentUID: string(d.UID)}))
	switch outcome {
	case epochCommitted:
		eventType, reason = corev1.EventTypeNormal, eventRestoreCommitted
		what = fmt.Sprintf("committed revision %s again", activeRevision(d))
	case epochRefused:
		reason = eventRestoreRefused
		what = "was refused by the agent, so the element did not change, and it is not retried"
		if notSent(d) {
			what = "ended before the agent sent it, so the element did not change, and it is not retried"
		}
	}
	r.events.Eventf(d, a, eventType, reason, "RestoreDrift", "%s",
		capNote(fmt.Sprintf("%s: the restore of deployment %s at epoch %d %s", describeRelease(a), d.Name, d.Spec.ActivationEpoch, what)))
}

// restoreCandidate names the revision that a drift restore wants staged at
// the deployment, or returns "". A restore whose epoch is in flight, or that
// the agent refused, keeps its revision (see restoreHeld). Otherwise it is
// the committed revision of a drifted deployment that a restore may promote,
// so that the agent stages it with the rendered digest for the element as it
// is now. Once the drift clears, or the restore commits or fails, the
// candidate follows the element's intent again.
//
// It also warns, once per drift, when the policy asks for a restore under an
// authorization that cannot give one.
func (r *enrollmentReconciler) restoreCandidate(ctx context.Context, enrollment *cometv1alpha1.Enrollment, stored *cometv1alpha1.ConfigDeployment,
	authorizations []cometv1alpha1.ReleaseAuthorization) (string, error) {
	key := client.ObjectKeyFromObject(enrollment)
	if restoreHeld(stored, authorizations) {
		return activeRevision(stored), nil
	}
	if !drifted(stored) || stored.Status.Drift == nil || stored.Spec.Source != cometv1alpha1.ConfigSourceManaged {
		delete(r.warned, key)

		return "", nil
	}
	policy, err := find[cometv1alpha1.RolloutPolicy](ctx, r.client, client.ObjectKey{Namespace: enrollment.Namespace, Name: enrollment.Spec.RolloutPolicyRef.Name})
	if err != nil {
		return "", err
	}
	// The selector reads the labels that this run copies from the enrollment.
	labelled := stored.DeepCopy()
	labelled.Labels = deploymentLabels(stored.Labels, enrollment.Labels)
	authorization, warning := restoreAuthorization(labelled, policy, authorizations)
	if warning != "" {
		related := runtime.Object(policy)
		name := policy.Spec.DriftRestoreAuthorizationRef.Name
		if i := slices.IndexFunc(authorizations, func(a cometv1alpha1.ReleaseAuthorization) bool { return a.Name == name }); i >= 0 {
			related = &authorizations[i]
		}
		r.warnNotAuthorized(key, stored, related, warning)
	}
	if warning == "" {
		delete(r.warned, key)
	}
	// The release reconciler starts the authorization, and restores only then.
	if authorization == nil || authorization.Status.Phase != cometv1alpha1.ReleasePhaseStarted {
		return "", nil
	}
	journal, err := find[cometv1alpha1.ActivationJournal](ctx, r.live, key)
	if err != nil {
		return "", err
	}
	c, _ := restoreCommit(stored, enrollment, journal)
	if c == nil {
		return "", nil
	}

	return c.revision, nil
}

// warnNotAuthorized emits one Warning event on a drifted deployment whose
// policy asks for a restore that no authorization gives. It warns again for a
// new drift, another reason, or after a restart, while that still holds. The
// event relates to the authorization that the policy names, or to the policy
// if there is none: the recorder counts events that differ only in their note
// as one.
func (r *enrollmentReconciler) warnNotAuthorized(key types.NamespacedName, d *cometv1alpha1.ConfigDeployment, related runtime.Object, warning string) {
	episode := fmt.Sprintf("%s %s %s", d.UID, d.Status.Drift.DetectedAt.UTC().Format("2006-01-02T15:04:05Z"), warning)
	if r.warned == nil {
		r.warned = map[types.NamespacedName]string{}
	}
	if r.warned[key] == episode {
		return
	}
	r.warned[key] = episode
	if r.events != nil {
		r.events.Eventf(d, related, corev1.EventTypeWarning, eventRestoreNotAuthorized, "RestoreDrift", "%s",
			capNote(fmt.Sprintf("deployment %s is Drifted and is not restored: %s. The drift is only reported", d.Name, warning)))
	}
}
