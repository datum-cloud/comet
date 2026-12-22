// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// +kubebuilder:rbac:groups=comet.datumapis.com,resources=configrevisions,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=comet.datumapis.com,resources=configdeployments;activationjournals;releaseauthorizations,verbs=get;list;watch

// revisionElementIndex maps an element to its revisions.
const revisionElementIndex = "spec.target.name"

// revisionReconciler resolves each element's intent into a ConfigRevision,
// and deletes the element's revisions that nothing uses. In the element's
// status it writes only currentRevisionRef and the IntentResolved condition.
//
// Both jobs are in one reconciler because no two runs for one element
// overlap. So a revision is never collected between its creation and the
// write that points currentRevisionRef at it.
type revisionReconciler struct {
	client client.Client
	// live reads from the API server, past the cache.
	live   client.Reader
	scheme *runtime.Scheme
}

func (r *revisionReconciler) setup(mgr ctrl.Manager) error {
	err := mgr.GetFieldIndexer().IndexField(context.Background(), revisionMetadata(), revisionElementIndex, indexRevision)
	if err != nil {
		return fmt.Errorf("index revisions by element: %w", err)
	}

	b := ctrl.NewControllerManagedBy(mgr).
		Named("revision").
		For(&cometv1alpha1.NetworkElement{}, builder.WithPredicates(changed(elementInputs))).
		Watches(&cometv1alpha1.Platform{}, handler.EnqueueRequestsFromMapFunc(r.platformElements),
			builder.WithPredicates(predicate.Or(declarationChanged, recreated))).
		// Deployments and journals are named after their element. The agent
		// writes both often, and only the revisions they name matter here.
		Watches(&cometv1alpha1.ConfigDeployment{}, &handler.EnqueueRequestForObject{}, builder.WithPredicates(changed(deploymentRevisions))).
		Watches(&cometv1alpha1.ActivationJournal{}, &handler.EnqueueRequestForObject{}, builder.WithPredicates(changed(journalRevisions))).
		Watches(&cometv1alpha1.ReleaseAuthorization{}, handler.EnqueueRequestsFromMapFunc(releaseElements), builder.WithPredicates(changed(releaseRevisions))).
		// This also finds the revisions of an element deleted while no
		// controller ran. Only metadata is cached, since a revision can be
		// large.
		WatchesMetadata(&cometv1alpha1.ConfigRevision{}, handler.EnqueueRequestsFromMapFunc(revisionElements))
	for _, intent := range cometv1alpha1.IntentKinds() {
		b = b.Watches(intent, handler.EnqueueRequestsFromMapFunc(intentElement),
			builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, recreated)))
	}

	return b.Complete(r)
}

// Reconcile resolves one element's intent, then collects its revisions.
func (r *revisionReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	var element cometv1alpha1.NetworkElement
	switch err := r.client.Get(ctx, req.NamespacedName, &element); {
	case apierrors.IsNotFound(err):
		return reconcile.Result{}, r.collect(ctx, req.NamespacedName)
	case err != nil:
		return reconcile.Result{}, err
	}
	if !element.DeletionTimestamp.IsZero() || !statusCurrent(&element) {
		// The next write to the element, or its removal, triggers another run.
		return reconcile.Result{}, nil
	}

	before := element.DeepCopy()
	if err := r.resolve(ctx, &element); err != nil {
		return reconcile.Result{}, err
	}
	if !equality.Semantic.DeepEqual(before.Status, element.Status) {
		if err := patchStatus(ctx, r.client, before, &element); err != nil {
			return reconcile.Result{}, err
		}
	}

	return reconcile.Result{}, r.collect(ctx, req.NamespacedName)
}

// statusCurrent reports whether the element reconciler has resolved the
// element's current spec.
func statusCurrent(element *cometv1alpha1.NetworkElement) bool {
	ready := meta.FindStatusCondition(element.Status.Conditions, cometv1alpha1.NetworkElementReady)

	return ready != nil && ready.ObservedGeneration == element.Generation && element.Status.ObservedGeneration == element.Generation
}

// unresolvedError is why an element's intent gives no revision. It is
// reported in the IntentResolved condition, not retried.
type unresolvedError struct{ reason, message string }

func (e *unresolvedError) Error() string { return e.reason + ": " + e.message }

// resolve sets the element's IntentResolved condition and, if its intent
// gives a revision, makes sure that exists and points currentRevisionRef at
// it.
func (r *revisionReconciler) resolve(ctx context.Context, element *cometv1alpha1.NetworkElement) error {
	cond := metav1.Condition{
		Type:               cometv1alpha1.NetworkElementIntentResolved,
		ObservedGeneration: element.Generation,
	}
	rev, err := r.build(ctx, element)
	if err == nil {
		err = r.ensure(ctx, element, rev)
	}
	var unresolved *unresolvedError
	switch {
	case errors.As(err, &unresolved):
		cond.Status = metav1.ConditionFalse
		cond.Reason = unresolved.reason
		cond.Message = unresolved.message
	case err != nil:
		return err
	default:
		cond.Status = metav1.ConditionTrue
		cond.Reason = cometv1alpha1.ReasonResolved
		cond.Message = "currentRevisionRef names the revision of the element's intent"
		element.Status.CurrentRevisionRef = &cometv1alpha1.RevisionReference{Name: rev.Name, Digest: rev.Spec.ActivationDependencyDigest}
	}
	meta.SetStatusCondition(&element.Status.Conditions, cond)

	return nil
}

// build returns the revision of the element's intent, or an unresolvedError.
func (r *revisionReconciler) build(ctx context.Context, element *cometv1alpha1.NetworkElement) (*cometv1alpha1.ConfigRevision, error) {
	if element.Spec.Serial == "" {
		return nil, &unresolvedError{cometv1alpha1.ReasonSerialMissing, "spec.serial is not set"}
	}
	if ready := meta.FindStatusCondition(element.Status.Conditions, cometv1alpha1.NetworkElementReady); ready == nil || ready.Status != metav1.ConditionTrue {
		message := "the network element is not ready"
		if ready != nil {
			message += ": " + ready.Reason
		}

		return nil, &unresolvedError{cometv1alpha1.ReasonElementNotReady, message}
	}
	platform, err := r.readyPlatform(ctx, element)
	if err != nil {
		return nil, err
	}

	items, err := r.gather(ctx, element)
	if err != nil {
		return nil, err
	}
	// The Covered condition can be out of date, so coverage is checked again.
	var uncovered []string
	for _, item := range items {
		fields, err := uncoveredFields(platform, item.kind, item.obj)
		if err != nil {
			return nil, err
		}
		for _, f := range fields {
			uncovered = append(uncovered, item.String()+" "+f)
		}
	}
	if len(uncovered) > 0 {
		return nil, &unresolvedError{cometv1alpha1.ReasonNotCovered, joinCapped(uncovered)}
	}
	if dangling := danglingReferences(items); len(dangling) > 0 {
		return nil, &unresolvedError{cometv1alpha1.ReasonReferenceNotFound, joinCapped(dangling)}
	}
	if contradicting := contradictions(items); len(contradicting) > 0 {
		return nil, &unresolvedError{cometv1alpha1.ReasonIntentContradiction, joinCapped(contradicting)}
	}

	rev, err := buildRevision(element, platform, items)
	if err != nil {
		return nil, err
	}
	switch message, err := revisionTooLarge(rev); {
	case err != nil:
		return nil, err
	case message != "":
		return nil, &unresolvedError{cometv1alpha1.ReasonRevisionTooLarge, message}
	}

	return rev, nil
}

// readyPlatform returns the element's platform, or an unresolvedError if that
// is missing or not ready.
func (r *revisionReconciler) readyPlatform(ctx context.Context, element *cometv1alpha1.NetworkElement) (*cometv1alpha1.Platform, error) {
	name := resolvedPlatform(element)
	if name == "" {
		return nil, &unresolvedError{cometv1alpha1.ReasonPlatformNotReady, "the network element has no resolved platform"}
	}
	var platform cometv1alpha1.Platform
	switch err := r.client.Get(ctx, client.ObjectKey{Namespace: element.Namespace, Name: name}, &platform); {
	case apierrors.IsNotFound(err):
		return nil, &unresolvedError{cometv1alpha1.ReasonPlatformNotReady, fmt.Sprintf("platform %s does not exist", name)}
	case err != nil:
		return nil, fmt.Errorf("get platform %s: %w", name, err)
	}
	if ready := platformReadiness(&platform); ready.Status != metav1.ConditionTrue {
		return nil, &unresolvedError{cometv1alpha1.ReasonPlatformNotReady, fmt.Sprintf("platform %s is not ready: %s", name, ready.Reason)}
	}

	return &platform, nil
}

// gather lists the element's intent of every kind, sorted, so that messages
// list problems in the same order each time.
func (r *revisionReconciler) gather(ctx context.Context, element *cometv1alpha1.NetworkElement) ([]intentItem, error) {
	var items []intentItem
	for _, empty := range cometv1alpha1.IntentKinds() {
		gvk, err := apiutil.GVKForObject(empty, r.scheme)
		if err != nil {
			return nil, err
		}
		objects, err := listIntent(ctx, r.client, r.scheme, gvk, client.ObjectKeyFromObject(element))
		if err != nil {
			return nil, err
		}
		for _, obj := range objects {
			items = append(items, intentItem{kind: gvk.Kind, obj: obj})
		}
	}
	slices.SortFunc(items, compareItems)

	return items, nil
}

// ensure makes sure rev exists. It trusts the cache only for a revision
// currentRevisionRef already names, so the reference never moves to one that
// was deleted.
func (r *revisionReconciler) ensure(ctx context.Context, element *cometv1alpha1.NetworkElement, rev *cometv1alpha1.ConfigRevision) error {
	key := client.ObjectKeyFromObject(rev)
	if ref := element.Status.CurrentRevisionRef; ref != nil && ref.Name == rev.Name && ref.Digest == rev.Spec.ActivationDependencyDigest {
		if err := r.client.Get(ctx, key, revisionMetadata()); !apierrors.IsNotFound(err) {
			return err
		}
	}
	err := r.client.Create(ctx, rev.DeepCopy())
	if !apierrors.IsAlreadyExists(err) {
		return err
	}

	var stored cometv1alpha1.ConfigRevision
	if err := r.live.Get(ctx, key, &stored); err != nil {
		return fmt.Errorf("get existing revision %s: %w", rev.Name, err)
	}
	if !sameRevision(&stored, rev) {
		return &unresolvedError{cometv1alpha1.ReasonRevisionConflict,
			fmt.Sprintf("ConfigRevision %s exists with other content and is not changed; this stays until the intent changes or that ConfigRevision is removed", rev.Name)}
	}

	return nil
}

// collect deletes the element's revisions that nothing uses. The cache only
// nominates them: a revision is deleted only if no object the API server
// holds now names it, and an error deletes nothing.
func (r *revisionReconciler) collect(ctx context.Context, element client.ObjectKey) error {
	revisions := &metav1.PartialObjectMetadataList{}
	revisions.SetGroupVersionKind(cometv1alpha1.GroupVersion.WithKind("ConfigRevisionList"))
	if err := r.client.List(ctx, revisions, client.InNamespace(element.Namespace), client.MatchingFields{revisionElementIndex: element.Name}); err != nil {
		return fmt.Errorf("list revisions: %w", err)
	}
	unused := slices.DeleteFunc(revisions.Items, func(rev metav1.PartialObjectMetadata) bool {
		return rev.Labels[cometv1alpha1.ManagedByLabel] != cometv1alpha1.ManagedByCometController || !rev.DeletionTimestamp.IsZero()
	})
	for _, reader := range []client.Reader{r.client, r.live} {
		if len(unused) == 0 {
			return nil
		}
		used, err := usedRevisions(ctx, reader, element)
		if err != nil {
			return err
		}
		unused = slices.DeleteFunc(unused, func(rev metav1.PartialObjectMetadata) bool { return slices.Contains(used, rev.Name) })
	}

	for i := range unused {
		rev := &unused[i]
		err := r.client.Delete(ctx, rev, client.Preconditions{UID: &rev.UID, ResourceVersion: &rev.ResourceVersion})
		if client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete revision %s: %w", rev.Name, err)
		}
	}

	return nil
}

// usedRevisions names every revision that an object which can name one of the
// element's revisions does name. docs/design.md#revision-cleanup lists them;
// a new field that names a revision is added here and there.
func usedRevisions(ctx context.Context, c client.Reader, key client.ObjectKey) ([]string, error) {
	var used []string

	var element cometv1alpha1.NetworkElement
	if err := c.Get(ctx, key, &element); client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("get network element: %w", err)
	}
	if ref := element.Status.CurrentRevisionRef; ref != nil {
		used = append(used, ref.Name)
	}

	var deployment cometv1alpha1.ConfigDeployment
	if err := c.Get(ctx, key, &deployment); client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("get deployment: %w", err)
	}
	used = append(used, deploymentRevisions(&deployment)...)

	var journal cometv1alpha1.ActivationJournal
	if err := c.Get(ctx, key, &journal); client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("get activation journal: %w", err)
	}
	used = append(used, journalRevisions(&journal)...)

	var releases cometv1alpha1.ReleaseAuthorizationList
	if err := c.List(ctx, &releases, client.InNamespace(key.Namespace)); err != nil {
		return nil, fmt.Errorf("list release authorizations: %w", err)
	}
	for i := range releases.Items {
		used = append(used, releaseRevisions(&releases.Items[i])...)
	}

	return used, nil
}

// deploymentRevisions names the revisions a deployment uses. Some may be "".
func deploymentRevisions(d *cometv1alpha1.ConfigDeployment) []string {
	refs := []*cometv1alpha1.RolloutObjectReference{d.Spec.CandidateRevisionRef, d.Spec.ActiveRevisionRef}
	if d.Spec.Recovery != nil {
		refs = append(refs, d.Spec.Recovery.TargetRevisionRef)
	}
	var out []string
	for _, ref := range refs {
		if ref != nil {
			out = append(out, ref.Name)
		}
	}
	out = append(out, d.Status.AppliedRevision)
	if d.Status.Staged != nil {
		out = append(out, d.Status.Staged.Revision)
	}
	for _, e := range d.Status.Epochs {
		out = append(out, e.Revision, e.RecoveryTarget)
	}

	return out
}

// journalRevisions names the revisions a journal uses. Some may be "". When a
// deployment is recreated, only the journal still names the revision the
// element runs.
func journalRevisions(j *cometv1alpha1.ActivationJournal) []string {
	var out []string
	if j.Spec.Committed != nil {
		out = append(out, j.Spec.Committed.Revision)
	}
	for _, e := range j.Spec.Epochs {
		out = append(out, e.Revision, e.RecoveryTarget)
	}

	return out
}

// releaseRevisions names the revisions a release may still activate.
func releaseRevisions(release *cometv1alpha1.ReleaseAuthorization) []string {
	if !release.Outstanding() {
		return nil
	}
	var out []string
	for _, target := range release.Spec.Deployments {
		out = append(out, target.Revision)
	}
	// The revision a repair takes a member back to.
	for _, member := range release.Status.LeftBehind {
		out = append(out, member.Revision)
	}

	return out
}

// elementState is what the reconciler reads from an element. The agent writes
// the rest of the status often.
type elementState struct {
	generation, observedGeneration int64
	deleted                        bool
	platform                       string
	ready                          metav1.Condition
	current                        cometv1alpha1.RevisionReference
}

func elementInputs(element *cometv1alpha1.NetworkElement) elementState {
	s := elementState{
		generation:         element.Generation,
		observedGeneration: element.Status.ObservedGeneration,
		deleted:            !element.DeletionTimestamp.IsZero(),
		platform:           resolvedPlatform(element),
	}
	if c := meta.FindStatusCondition(element.Status.Conditions, cometv1alpha1.NetworkElementReady); c != nil {
		s.ready = *c
	}
	if ref := element.Status.CurrentRevisionRef; ref != nil {
		s.current = *ref
	}

	return s
}

// changed admits an update of a T only if it changes what state reads, or
// replaces the object with another of the same name.
func changed[T client.Object, S any](state func(T) S) predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok := e.ObjectOld.(T)
		after, ok2 := e.ObjectNew.(T)

		return !ok || !ok2 || before.GetUID() != after.GetUID() || !reflect.DeepEqual(state(before), state(after))
	}}
}

// recreated admits an update that replaces an object with another of the same
// name. A watch that was interrupted reports a delete and a create that way.
var recreated = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool { return e.ObjectOld.GetUID() != e.ObjectNew.GetUID() },
}

func (r *revisionReconciler) platformElements(ctx context.Context, platform client.Object) []reconcile.Request {
	var requests []reconcile.Request
	for _, element := range elementsOnPlatform(ctx, r.client, platform) {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&element)})
	}

	return requests
}

func intentElement(_ context.Context, obj client.Object) []reconcile.Request {
	intent, ok := obj.(cometv1alpha1.IntentObject)
	if !ok {
		return nil
	}

	return elementRequest(obj.GetNamespace(), intent.GetNetworkElementRef().Name)
}

func revisionElements(_ context.Context, rev client.Object) []reconcile.Request {
	return elementRequest(rev.GetNamespace(), revisionElement(rev.GetName()))
}

// releaseElements maps a release to its targets' elements. A deployment is
// named after its element.
func releaseElements(_ context.Context, obj client.Object) []reconcile.Request {
	release, ok := obj.(*cometv1alpha1.ReleaseAuthorization)
	if !ok {
		return nil
	}
	var requests []reconcile.Request
	for _, target := range release.Spec.Deployments {
		requests = append(requests, elementRequest(release.Namespace, target.Deployment)...)
	}

	return requests
}

func elementRequest(namespace, name string) []reconcile.Request {
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: namespace, Name: name}}}
}

func indexRevision(rev client.Object) []string { return []string{revisionElement(rev.GetName())} }

// revisionMetadata is an empty ConfigRevision for metadata-only reads, which
// share the cache of the reconciler's watch.
func revisionMetadata() *metav1.PartialObjectMetadata {
	rev := &metav1.PartialObjectMetadata{}
	rev.SetGroupVersionKind(cometv1alpha1.GroupVersion.WithKind("ConfigRevision"))

	return rev
}
