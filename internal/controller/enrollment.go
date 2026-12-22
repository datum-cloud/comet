// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"fmt"
	"maps"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// +kubebuilder:rbac:groups=comet.datumapis.com,resources=enrollments,verbs=get;list;watch
// +kubebuilder:rbac:groups=comet.datumapis.com,resources=enrollments/status,verbs=get;patch
// +kubebuilder:rbac:groups=comet.datumapis.com,resources=configdeployments,verbs=create;patch
// +kubebuilder:rbac:groups=comet.datumapis.com,resources=rolloutpolicies,verbs=get;list;watch
// +kubebuilder:rbac:groups=comet.datumapis.com,resources=activationjournals,verbs=get

// enrollmentReconciler creates each enrolled element's ConfigDeployment, copies
// the operator's fields into it and sets its candidate. An enrollment, its
// element and its deployment share one name, which is the reconcile key.
//
// It never writes a field of a promotion, which the releaseReconciler does, and
// never deletes a deployment.
type enrollmentReconciler struct {
	client client.Client
	// live reads from the API server, past the cache.
	live client.Reader
	// events records the warning of a restore that no authorization gives. A
	// nil recorder records nothing.
	events events.EventRecorder
	// warned holds the warning last recorded for each deployment. The one
	// worker alone reads and writes it.
	warned map[types.NamespacedName]string
}

func (r *enrollmentReconciler) setup(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("enrollment").
		// The enrollment's labels are copied to the deployment.
		For(&cometv1alpha1.Enrollment{}, builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.LabelChangedPredicate{}, recreated))).
		Watches(&cometv1alpha1.NetworkElement{}, &handler.EnqueueRequestForObject{}, builder.WithPredicates(changed(candidateInputs))).
		// This also finds a deployment whose enrollment was deleted while no
		// controller ran.
		Watches(&cometv1alpha1.ConfigDeployment{}, &handler.EnqueueRequestForObject{}, builder.WithPredicates(changed(deploymentInputs))).
		// A started release holds its targets' candidates.
		Watches(&cometv1alpha1.ReleaseAuthorization{}, handler.EnqueueRequestsFromMapFunc(releaseElements), builder.WithPredicates(changed(releaseProgress))).
		// A revision's spec never changes.
		WatchesMetadata(&cometv1alpha1.ConfigRevision{}, handler.EnqueueRequestsFromMapFunc(revisionElements), builder.WithPredicates(recreated)).
		// Every enrollment in a failure domain must name one rollout policy.
		// An element can leave a domain as well as join one, so a change
		// looks at the whole namespace.
		Watches(&cometv1alpha1.Enrollment{}, handler.EnqueueRequestsFromMapFunc(r.namespaceEnrollments),
			builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, recreated))).
		Watches(&cometv1alpha1.NetworkElement{}, handler.EnqueueRequestsFromMapFunc(r.namespaceEnrollments), builder.WithPredicates(changed(failureDomain))).
		// A drifted deployment's candidate depends on its rollout policy and on
		// the standing DriftRestore that the policy names.
		Watches(&cometv1alpha1.RolloutPolicy{}, handler.EnqueueRequestsFromMapFunc(r.namespaceEnrollments),
			builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, recreated))).
		Watches(&cometv1alpha1.ReleaseAuthorization{}, handler.EnqueueRequestsFromMapFunc(r.namespaceEnrollments), builder.WithPredicates(standing, changed(restoreInputs))).
		Complete(r)
}

func (r *enrollmentReconciler) namespaceEnrollments(ctx context.Context, obj client.Object) []reconcile.Request {
	var list cometv1alpha1.EnrollmentList
	if err := r.client.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "list enrollments")

		return nil
	}
	requests := make([]reconcile.Request, len(list.Items))
	for i := range list.Items {
		requests[i] = reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])}
	}

	return requests
}

// ready returns the enrollment's Ready condition: False with ElementNotFound if
// the element does not exist or is being deleted, and False with
// PolicyConflict if the enrolled elements of its failure domain name different
// rollout policies.
func (r *enrollmentReconciler) ready(ctx context.Context, enrollment *cometv1alpha1.Enrollment) (metav1.Condition, error) {
	agreed := metav1.Condition{Status: metav1.ConditionTrue, Reason: cometv1alpha1.EnrollmentReasonReady, Message: "the element can take part in a rollout"}
	element, err := find[cometv1alpha1.NetworkElement](ctx, r.client, client.ObjectKeyFromObject(enrollment))
	if err != nil {
		return metav1.Condition{}, err
	}
	if element == nil || !element.DeletionTimestamp.IsZero() {
		return notAccepted(cometv1alpha1.EnrollmentReasonElementNotFound,
			fmt.Sprintf("network element %s does not exist or is being deleted, so it cannot take part in a rollout", enrollment.Name)), nil
	}
	domain := failureDomain(element)
	if domain == (domainKey{}) {
		return agreed, nil
	}
	var elements cometv1alpha1.NetworkElementList
	if err := r.client.List(ctx, &elements, client.InNamespace(enrollment.Namespace)); err != nil {
		return metav1.Condition{}, fmt.Errorf("list network elements: %w", err)
	}
	var enrollments cometv1alpha1.EnrollmentList
	if err := r.client.List(ctx, &enrollments, client.InNamespace(enrollment.Namespace)); err != nil {
		return metav1.Condition{}, fmt.Errorf("list enrollments: %w", err)
	}
	inDomain := map[string]bool{}
	for i := range elements.Items {
		inDomain[elements.Items[i].Name] = failureDomain(&elements.Items[i]) == domain
	}
	var peers []*cometv1alpha1.Enrollment
	for i := range enrollments.Items {
		if e := &enrollments.Items[i]; inDomain[e.Name] {
			peers = append(peers, e)
		}
	}
	if policies := policyConflict(peers); policies != "" {
		return notAccepted(cometv1alpha1.EnrollmentReasonPolicyConflict, fmt.Sprintf(
			"the enrolled elements of failure domain %s name rollout policies %s; give them all one policy, and the rollout manager starts the domain", domain, policies)), nil
	}

	return agreed, nil
}

// Reconcile brings one element's deployment in step with its enrollment.
func (r *enrollmentReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	enrollment, err := find[cometv1alpha1.Enrollment](ctx, r.client, req.NamespacedName)
	if err != nil {
		return reconcile.Result{}, err
	}
	deployment, err := find[cometv1alpha1.ConfigDeployment](ctx, r.client, req.NamespacedName)
	if err != nil {
		return reconcile.Result{}, err
	}
	if enrollment == nil || !enrollment.DeletionTimestamp.IsZero() {
		if deployment == nil {
			return reconcile.Result{}, nil
		}
		_, err := r.store(ctx, deployment, paused(deployment))

		return reconcile.Result{}, err
	}

	deployment, accepted, err := r.deploy(ctx, enrollment, deployment)
	if err != nil {
		return reconcile.Result{}, err
	}
	before := enrollment.DeepCopy()
	status := &enrollment.Status
	status.ObservedGeneration = enrollment.Generation
	status.EffectiveSource, status.DeploymentRef = "", nil
	if deployment != nil {
		status.EffectiveSource = deployment.Spec.Source
		status.DeploymentRef = &cometv1alpha1.ObjectIdentity{Name: deployment.Name, UID: string(deployment.UID)}
	}
	accepted.Type = cometv1alpha1.EnrollmentConditionAccepted
	accepted.ObservedGeneration = enrollment.Generation
	meta.SetStatusCondition(&status.Conditions, accepted)
	ready, err := r.ready(ctx, enrollment)
	if err != nil {
		return reconcile.Result{}, err
	}
	ready.Type = cometv1alpha1.EnrollmentConditionReady
	ready.ObservedGeneration = enrollment.Generation
	meta.SetStatusCondition(&status.Conditions, ready)
	if equality.Semantic.DeepEqual(before.Status, enrollment.Status) {
		return reconcile.Result{}, nil
	}

	return reconcile.Result{}, patchStatus(ctx, r.client, before, enrollment)
}

// deploy stores the deployment the enrollment asks for. It returns the stored
// deployment, which is nil if there is none, and the Accepted condition.
func (r *enrollmentReconciler) deploy(ctx context.Context, enrollment *cometv1alpha1.Enrollment, deployment *cometv1alpha1.ConfigDeployment) (*cometv1alpha1.ConfigDeployment, metav1.Condition, error) {
	key := client.ObjectKeyFromObject(enrollment)
	reader := client.Reader(r.client)
	if deployment == nil {
		// networkElementRef is immutable, so a deployment created for an
		// element that is already replaced would never fit the new one.
		reader = r.live
	}
	for {
		element, err := find[cometv1alpha1.NetworkElement](ctx, reader, key)
		if err != nil {
			return nil, metav1.Condition{}, err
		}
		desired, accepted, err := r.desired(ctx, enrollment, element, deployment)
		if err != nil || desired == nil {
			return nil, accepted, err
		}
		stored, err := r.store(ctx, deployment, desired)
		if err != nil {
			return nil, accepted, err
		}
		missing, err := r.newCandidateMissing(ctx, deployment, stored)
		if err != nil || !missing {
			return stored, accepted, err
		}
		// Cleanup deleted the revision before the deployment named it, so the
		// element's intent gives another one by now.
		deployment, reader = stored, r.live
	}
}

// desired returns the deployment the enrollment asks for, given the element
// and the stored deployment, each nil if it does not exist. It returns nil if
// there is to be none.
func (r *enrollmentReconciler) desired(ctx context.Context, enrollment *cometv1alpha1.Enrollment, element *cometv1alpha1.NetworkElement, stored *cometv1alpha1.ConfigDeployment) (*cometv1alpha1.ConfigDeployment, metav1.Condition, error) {
	if element == nil || !element.DeletionTimestamp.IsZero() {
		accepted := notAccepted(cometv1alpha1.EnrollmentReasonElementNotFound, fmt.Sprintf("network element %s does not exist or is being deleted", enrollment.Name))
		if stored == nil {
			return nil, accepted, nil
		}

		return paused(stored), accepted, nil
	}
	if stored == nil {
		stored = newDeployment(element)
	}
	if uid := stored.Spec.NetworkElementRef.UID; uid != string(element.UID) {
		return paused(stored), notAccepted(cometv1alpha1.EnrollmentReasonElementRecreated,
			fmt.Sprintf("the deployment belongs to an earlier network element of this name, with UID %s, and stays paused; the element now has UID %s", uid, element.UID)), nil
	}
	if sourceConflicts(stored.Spec.Source, &enrollment.Spec) {
		return paused(stored), notAccepted(cometv1alpha1.EnrollmentReasonSourceConflict,
			fmt.Sprintf("the deployment is on %s and cannot move to %s; it stays paused until the enrollment is on Managed, or on Baseline with sourceHandoff",
				stored.Spec.Source, enrollment.Spec.Source)), nil
	}

	var candidate *cometv1alpha1.RolloutObjectReference
	if enrollment.Spec.Source != cometv1alpha1.ConfigSourceBaseline {
		var err error
		if candidate, err = r.candidate(ctx, enrollment, element, stored); err != nil {
			return nil, metav1.Condition{}, err
		}
	}
	desired, accepted := follow(stored, &enrollment.Spec, candidate)
	desired.Labels = deploymentLabels(stored.Labels, enrollment.Labels)

	return desired, accepted, nil
}

// candidate returns the revision the agent is to stage for the deployment. A
// started release that has not finished with the deployment decides it.
// After it a drift restore does, with the deployment's committed revision:
// docs/design.md#drift. Otherwise it is held, the candidate the deployment
// has, unless currentRevisionRef names another revision that is safe to take:
// docs/design.md#resolving-intent.
func (r *enrollmentReconciler) candidate(ctx context.Context, enrollment *cometv1alpha1.Enrollment, element *cometv1alpha1.NetworkElement, stored *cometv1alpha1.ConfigDeployment) (*cometv1alpha1.RolloutObjectReference, error) {
	held := stored.Spec.CandidateRevisionRef
	var releases cometv1alpha1.ReleaseAuthorizationList
	if err := r.client.List(ctx, &releases, client.InNamespace(element.Namespace)); err != nil {
		return nil, fmt.Errorf("list release authorizations: %w", err)
	}
	if name := heldRevision(stored, releases.Items); name != "" {
		// Its release keeps the revision from cleanup. If it is missing all the
		// same, the release fails.
		return &cometv1alpha1.RolloutObjectReference{Name: name}, nil
	}
	name, err := r.restoreCandidate(ctx, enrollment, stored, releases.Items)
	if err != nil {
		return nil, err
	}
	if name != "" {
		return &cometv1alpha1.RolloutObjectReference{Name: name}, nil
	}

	current := element.Status.CurrentRevisionRef
	resolved := meta.FindStatusCondition(element.Status.Conditions, cometv1alpha1.NetworkElementIntentResolved)
	if current == nil || resolved == nil || resolved.Status != metav1.ConditionTrue || resolved.ObservedGeneration != element.Generation {
		return held, nil
	}
	if held != nil && held.Name == current.Name {
		return held, nil
	}

	// The element can already be on another platform than the one its intent
	// was last resolved for, or on another of the same name.
	platform, err := find[cometv1alpha1.Platform](ctx, r.client, client.ObjectKey{Namespace: element.Namespace, Name: resolvedPlatform(element)})
	if err != nil || platform == nil {
		return held, err
	}
	// Read live, because the cache holds only the metadata of revisions.
	revision, err := find[cometv1alpha1.ConfigRevision](ctx, r.live, client.ObjectKey{Namespace: element.Namespace, Name: current.Name})
	if err != nil || revision == nil {
		return held, err
	}
	if revision.Spec.Target != revisionTarget(element) || revision.Spec.Platform != revisionPlatform(platform) {
		return held, nil
	}

	return &cometv1alpha1.RolloutObjectReference{Name: current.Name}, nil
}

// newCandidateMissing reports whether after, the stored deployment, names a
// candidate that before did not and that does not exist.
func (r *enrollmentReconciler) newCandidateMissing(ctx context.Context, before, after *cometv1alpha1.ConfigDeployment) (bool, error) {
	candidate := after.Spec.CandidateRevisionRef
	if candidate == nil || before != nil && equality.Semantic.DeepEqual(before.Spec.CandidateRevisionRef, candidate) {
		return false, nil
	}
	err := r.live.Get(ctx, client.ObjectKey{Namespace: after.Namespace, Name: candidate.Name}, revisionMetadata())
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("check that revision %s exists: %w", candidate.Name, err)
	}

	return false, nil
}

// store creates desired if stored is nil, and else changes stored to it. The
// lock makes a change decided on a stale read fail and be retried. The patch
// holds only the fields that differ, so none of a promotion.
func (r *enrollmentReconciler) store(ctx context.Context, stored, desired *cometv1alpha1.ConfigDeployment) (*cometv1alpha1.ConfigDeployment, error) {
	if stored == nil {
		if err := r.client.Create(ctx, desired); err != nil {
			return nil, fmt.Errorf("create deployment: %w", err)
		}

		return desired, nil
	}
	if equality.Semantic.DeepEqual(stored.Spec, desired.Spec) && maps.Equal(stored.Labels, desired.Labels) {
		return stored, nil
	}
	if err := r.client.Patch(ctx, desired, client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{})); err != nil {
		return nil, fmt.Errorf("patch deployment: %w", err)
	}

	return desired, nil
}

// newDeployment returns the element's deployment as it is before the
// enrollment is copied into it.
func newDeployment(element *cometv1alpha1.NetworkElement) *cometv1alpha1.ConfigDeployment {
	return &cometv1alpha1.ConfigDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: element.Namespace,
			Name:      element.Name,
			Labels:    map[string]string{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByCometController},
		},
		Spec: cometv1alpha1.ConfigDeploymentSpec{
			NetworkElementRef: cometv1alpha1.ObjectIdentity{Name: element.Name, UID: string(element.UID)},
			Source:            cometv1alpha1.ConfigSourceBaseline,
		},
	}
}

// paused returns a copy of deployment that is paused and otherwise the same.
func paused(deployment *cometv1alpha1.ConfigDeployment) *cometv1alpha1.ConfigDeployment {
	deployment = deployment.DeepCopy()
	deployment.Spec.Paused = true

	return deployment
}

// sourceConflicts reports whether a deployment on source from cannot move to
// the enrollment's source, even in steps. Only Managed has such a limit.
func sourceConflicts(from cometv1alpha1.ConfigSource, enrollment *cometv1alpha1.EnrollmentSpec) bool {
	if from != cometv1alpha1.ConfigSourceManaged {
		return false
	}

	return enrollment.Source == cometv1alpha1.ConfigSourceShadow ||
		enrollment.Source == cometv1alpha1.ConfigSourceBaseline && enrollment.SourceHandoff == nil
}

// follow returns stored with the enrollment's fields copied into it, and with
// candidate. An enrollment on Managed keeps the deployment on Shadow until the
// agent has staged the candidate it already has as NoChange, that result is
// current, and the enrollment does not pause the deployment.
func follow(stored *cometv1alpha1.ConfigDeployment, enrollment *cometv1alpha1.EnrollmentSpec, candidate *cometv1alpha1.RolloutObjectReference) (*cometv1alpha1.ConfigDeployment, metav1.Condition) {
	enrollment = enrollment.DeepCopy()
	desired := stored.DeepCopy()
	desired.Spec.Source = enrollment.Source
	desired.Spec.SourceHandoff = enrollment.SourceHandoff
	desired.Spec.Paused = enrollment.Paused
	desired.Spec.Rebind = enrollment.Rebind
	desired.Spec.CandidateRevisionRef = candidate

	if enrollment.Source == cometv1alpha1.ConfigSourceManaged && stored.Spec.Source != cometv1alpha1.ConfigSourceManaged {
		waiting := awaitingNoChange(stored, candidate)
		if enrollment.Paused {
			// A result can be current now, but the agent stages nothing once
			// the pause lands, so nothing would check the element after it.
			waiting = "the enrollment pauses it, and the agent stages nothing for a paused deployment"
		}
		if waiting != "" {
			desired.Spec.Source = cometv1alpha1.ConfigSourceShadow

			return desired, notAccepted(cometv1alpha1.EnrollmentReasonAwaitingNoChange, "the deployment stays on Shadow: "+waiting)
		}
		desired.Spec.ManagedFromEpoch = stored.Spec.ActivationEpoch
	}

	return desired, metav1.Condition{
		Status: metav1.ConditionTrue, Reason: cometv1alpha1.EnrollmentReasonAccepted, Message: "the enrollment is copied into the element's deployment",
	}
}

// awaitingNoChange returns why the deployment cannot move to Managed with
// candidate, or "" if it can.
func awaitingNoChange(stored *cometv1alpha1.ConfigDeployment, candidate *cometv1alpha1.RolloutObjectReference) string {
	if candidate == nil {
		return "it has no candidate revision, because the element's intent has not resolved"
	}
	waiting := fmt.Sprintf("the agent has not staged candidate %s yet", candidate.Name)
	staged, had := stored.Status.Staged, stored.Spec.CandidateRevisionRef
	if stored.Spec.Source != cometv1alpha1.ConfigSourceShadow || had == nil || had.Name != candidate.Name {
		// The agent's Staged condition is not about candidate.
		return waiting
	}
	now, refusal := stagedNow(stored)
	switch {
	case staged == nil || staged.Revision != candidate.Name:
	case !now:
		waiting = fmt.Sprintf("the staged result for candidate %s is out of date", candidate.Name)
	case staged.Class != cometv1alpha1.ChangeClassNoChange:
		return fmt.Sprintf("candidate %s is staged as %s, not NoChange", candidate.Name, staged.Class)
	default:
		return ""
	}
	if refusal != "" {
		waiting += ": " + refusal
	}

	return waiting
}

func notAccepted(reason, message string) metav1.Condition {
	return metav1.Condition{Status: metav1.ConditionFalse, Reason: reason, Message: message}
}

// candidateState is what the reconciler reads from an element. Ready is not
// part of it: an element that is not ready only keeps its candidate, through
// IntentResolved.
type candidateState struct {
	generation, resolvedGeneration int64
	deleted                        bool
	resolved                       metav1.ConditionStatus
	platform                       string
	current                        cometv1alpha1.RevisionReference
}

func candidateInputs(element *cometv1alpha1.NetworkElement) candidateState {
	s := candidateState{
		generation: element.Generation,
		deleted:    !element.DeletionTimestamp.IsZero(),
		platform:   resolvedPlatform(element),
	}
	if c := meta.FindStatusCondition(element.Status.Conditions, cometv1alpha1.NetworkElementIntentResolved); c != nil {
		s.resolved, s.resolvedGeneration = c.Status, c.ObservedGeneration
	}
	if ref := element.Status.CurrentRevisionRef; ref != nil {
		s.current = *ref
	}

	return s
}

// deploymentState is what the reconciler reads from a deployment. The agent
// writes the rest of the status often.
type deploymentState struct {
	generation int64
	staged     string
	class      cometv1alpha1.ChangeClass
	// observedGeneration and condition, the Staged condition without its time,
	// tell whether staged is current.
	observedGeneration int64
	condition          metav1.Condition
	// outcome of the active epoch ends a release's hold on the candidate.
	outcome epochOutcome
	// drifted, detectedAt and degraded decide a drift restore's candidate.
	drifted, degraded bool
	detectedAt        metav1.Time
}

func deploymentInputs(deployment *cometv1alpha1.ConfigDeployment) deploymentState {
	s := deploymentState{
		generation:         deployment.Generation,
		observedGeneration: deployment.Status.ObservedGeneration,
		outcome:            activeOutcome(deployment),
		drifted:            drifted(deployment),
		degraded:           meta.IsStatusConditionTrue(deployment.Status.Conditions, cometv1alpha1.DeploymentConditionDegraded),
	}
	if drift := deployment.Status.Drift; drift != nil {
		s.detectedAt = drift.DetectedAt
	}
	if staged := deployment.Status.Staged; staged != nil {
		s.staged, s.class = staged.Revision, staged.Class
	}
	if c := meta.FindStatusCondition(deployment.Status.Conditions, cometv1alpha1.DeploymentConditionStaged); c != nil {
		s.condition = *c
		s.condition.LastTransitionTime = metav1.Time{}
	}

	return s
}

// find returns the object, or nil if it does not exist.
func find[T any, P interface {
	*T
	client.Object
}](ctx context.Context, c client.Reader, key client.ObjectKey) (P, error) {
	obj := P(new(T))
	if err := c.Get(ctx, key, obj); apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("get %T %s: %w", obj, key.Name, err)
	}

	return obj, nil
}
