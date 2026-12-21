// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// The unit tests here need reads that fail or lag, which an API server does
// not produce on demand.

var elementKey = client.ObjectKey{Namespace: "comet-system", Name: "element-1"}

// readyElement is an element the element reconciler has resolved.
func readyElement() *cometv1alpha1.NetworkElement {
	reach := fullReach()

	return &cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Namespace: elementKey.Namespace, Name: elementKey.Name, UID: "element-uid", Generation: 1},
		Spec:       cometv1alpha1.NetworkElementSpec{Site: "site-a", Serial: "SN0001", FailureDomain: "rack-1", Reach: &reach},
		Status: cometv1alpha1.NetworkElementStatus{
			ObservedGeneration: 1,
			Resolved:           &cometv1alpha1.ResolvedReach{ElementReach: reach},
			Conditions: []metav1.Condition{{
				Type: cometv1alpha1.NetworkElementReady, Status: metav1.ConditionTrue, Reason: cometv1alpha1.ReasonResolved, ObservedGeneration: 1,
			}},
		},
	}
}

// oldRevision is a revision of the element that its intent does not give. Its
// digest repeats one hex digit.
func oldRevision(namespace, digit string) *cometv1alpha1.ConfigRevision {
	digest := strings.Repeat(digit, 64)

	return &cometv1alpha1.ConfigRevision{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace,
			Name:      elementKey.Name + "-" + digest[:revisionDigits],
			UID:       types.UID("uid-" + digit),
			Labels:    map[string]string{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByCometController},
		},
		Spec: cometv1alpha1.ConfigRevisionSpec{
			Target:                     cometv1alpha1.RevisionTarget{Name: elementKey.Name, UID: "old-uid", Serial: "SN0001"},
			Platform:                   cometv1alpha1.RevisionPlatform{Name: "router-os-1", UID: "platform-uid", SemanticsVersion: "1.0.0"},
			Configuration:              runtime.RawExtension{Raw: []byte(`{"resources":[]}`)},
			SemanticsDigest:            digest,
			ActivationDependencyDigest: digest,
		},
	}
}

func fakeClient(objects ...client.Object) client.WithWatch {
	scheme := runtime.NewScheme()
	if err := cometv1alpha1.AddToScheme(scheme); err != nil {
		panic(err)
	}
	b := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&cometv1alpha1.NetworkElement{}, &cometv1alpha1.Enrollment{}, &cometv1alpha1.ReleaseAuthorization{}).
		WithIndex(&cometv1alpha1.ConfigRevision{}, revisionElementIndex, indexRevision)
	for _, intent := range cometv1alpha1.IntentKinds() {
		b = b.WithIndex(intent, intentElementIndex, indexIntent)
	}

	return b.Build()
}

// fakeReconciler reads the same objects from its cache and from the API
// server.
func fakeReconciler(objects ...client.Object) *revisionReconciler {
	c := fakeClient(objects...)

	return &revisionReconciler{client: c, live: c, scheme: c.Scheme()}
}

func revisionNames(t *testing.T, c client.Reader, namespace string) []string {
	t.Helper()
	var list cometv1alpha1.ConfigRevisionList
	if err := c.List(t.Context(), &list, client.InNamespace(namespace)); err != nil {
		t.Fatal(err)
	}
	var names []string
	for i := range list.Items {
		names = append(names, list.Items[i].Name)
	}

	return names
}

// TestGCStaleCache checks that a revision the cache shows as unused is kept
// when the API server holds an object that names it.
func TestGCStaleCache(t *testing.T) {
	rev := oldRevision(elementKey.Namespace, "a")
	element := readyElement()
	element.Status.CurrentRevisionRef = &cometv1alpha1.RevisionReference{Name: rev.Name, Digest: rev.Spec.ActivationDependencyDigest}
	deployment := &cometv1alpha1.ConfigDeployment{ObjectMeta: metav1.ObjectMeta{Namespace: elementKey.Namespace, Name: elementKey.Name}}
	deployment.Spec.CandidateRevisionRef = &cometv1alpha1.RolloutObjectReference{Name: rev.Name}
	journal := &cometv1alpha1.ActivationJournal{ObjectMeta: deployment.ObjectMeta}
	journal.Spec.Committed = &cometv1alpha1.JournalCommit{Revision: rev.Name}
	release := &cometv1alpha1.ReleaseAuthorization{ObjectMeta: metav1.ObjectMeta{Namespace: elementKey.Namespace, Name: "release-1"}}
	release.Spec.Deployments = []cometv1alpha1.ReleaseTarget{{Deployment: elementKey.Name, Revision: rev.Name}}

	for name, live := range map[string][]client.Object{
		"element":    {element},
		"deployment": {deployment},
		"journal":    {journal},
		"release":    {release},
		"nothing":    nil,
	} {
		t.Run(name, func(t *testing.T) {
			r := fakeReconciler(rev.DeepCopy())
			r.live = fakeClient(live...)
			if err := r.collect(t.Context(), elementKey); err != nil {
				t.Fatal(err)
			}
			if got, want := len(revisionNames(t, r.client, elementKey.Namespace)), min(1, len(live)); got != want {
				t.Errorf("%d revisions left, want %d", got, want)
			}
		})
	}
}

// TestGCLiveReadError checks that nothing is deleted unless every object that
// can name a revision was read.
func TestGCLiveReadError(t *testing.T) {
	failure := errors.New("read failed")
	for name, funcs := range map[string]interceptor.Funcs{
		"element": {Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*cometv1alpha1.NetworkElement); ok {
				return failure
			}

			return c.Get(ctx, key, obj, opts...)
		}},
		"deployment": {Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*cometv1alpha1.ConfigDeployment); ok {
				return failure
			}

			return c.Get(ctx, key, obj, opts...)
		}},
		"journal": {Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*cometv1alpha1.ActivationJournal); ok {
				return failure
			}

			return c.Get(ctx, key, obj, opts...)
		}},
		"releases": {List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return failure }},
	} {
		t.Run(name, func(t *testing.T) {
			r := fakeReconciler(oldRevision(elementKey.Namespace, "a"))
			r.live = interceptor.NewClient(fakeClient(), funcs)
			if err := r.collect(t.Context(), elementKey); !errors.Is(err, failure) {
				t.Errorf("error = %v, want %v", err, failure)
			}
			if got := revisionNames(t, r.client, elementKey.Namespace); len(got) != 1 {
				t.Errorf("revisions = %v, want the one there was", got)
			}
		})
	}
}

// TestGCPreconditions checks that a delete applies only to the revision the
// cache showed.
func TestGCPreconditions(t *testing.T) {
	r := fakeReconciler(oldRevision(elementKey.Namespace, "a"))
	deletes := 0
	c, ok := r.client.(client.WithWatch)
	if !ok {
		t.Fatal("not a fake client")
	}
	r.client = interceptor.NewClient(c, interceptor.Funcs{
		Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deletes++
			var o client.DeleteOptions
			o.ApplyOptions(opts)
			if p := o.Preconditions; p == nil || p.UID == nil || *p.UID != "uid-a" || p.ResourceVersion == nil || *p.ResourceVersion != obj.GetResourceVersion() {
				t.Errorf("preconditions = %+v, want the revision's UID and resource version", p)
			}

			return nil
		},
	})
	if err := r.collect(t.Context(), elementKey); err != nil || deletes != 1 {
		t.Errorf("%d deletes, error %v; want 1 and none", deletes, err)
	}
}

// TestGCKeepsForeignRevisions checks that an unused revision the controller
// did not create is kept.
func TestGCKeepsForeignRevisions(t *testing.T) {
	rev := oldRevision(elementKey.Namespace, "a")
	rev.Labels = nil
	r := fakeReconciler(rev)
	if err := r.collect(t.Context(), elementKey); err != nil {
		t.Fatal(err)
	}
	if got := revisionNames(t, r.client, elementKey.Namespace); len(got) != 1 {
		t.Errorf("revisions = %v, want the foreign one kept", got)
	}
}

// TestCreateThenStatusConflict checks that a run whose status write fails
// deletes nothing, and that the next one uses the revision it created.
func TestCreateThenStatusConflict(t *testing.T) {
	platform := testPlatform("router-os-1")
	platform.Namespace = elementKey.Namespace
	platform.Status.Declaration = testDeclaration()
	unused := oldRevision(elementKey.Namespace, "a")
	c := fakeClient(readyElement(), platform, unused)
	conflict := true
	r := &revisionReconciler{live: c, scheme: c.Scheme(), client: interceptor.NewClient(c, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if conflict {
				return apierrors.NewConflict(schema.GroupResource{Resource: "networkelements"}, obj.GetName(), nil)
			}

			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})}

	if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: elementKey}); !apierrors.IsConflict(err) {
		t.Fatalf("error = %v, want a conflict", err)
	}
	names := revisionNames(t, c, elementKey.Namespace)
	if len(names) != 2 || !slices.Contains(names, unused.Name) {
		t.Fatalf("revisions = %v, want the new one and %s", names, unused.Name)
	}

	conflict = false
	if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: elementKey}); err != nil {
		t.Fatal(err)
	}
	var element cometv1alpha1.NetworkElement
	if err := c.Get(t.Context(), elementKey, &element); err != nil {
		t.Fatal(err)
	}
	ref := element.Status.CurrentRevisionRef
	if ref == nil || !slices.Contains(names, ref.Name) || ref.Name == unused.Name {
		t.Errorf("currentRevisionRef = %+v, want the revision the first run created, of %v", ref, names)
	}
	if got := revisionNames(t, c, elementKey.Namespace); len(got) != 1 {
		t.Errorf("revisions = %v, want only the current one", got)
	}
}

// TestDeletedRevisionIsRecreated checks that a revision only the cache still
// holds is not taken to exist when currentRevisionRef moves to it.
func TestDeletedRevisionIsRecreated(t *testing.T) {
	element := readyElement()
	platform := testPlatform("router-os-1")
	platform.Namespace = elementKey.Namespace
	platform.Status.Declaration = testDeclaration()
	rev, err := buildRevision(element, platform, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := fakeClient(element, platform)
	creates := 0
	r := &revisionReconciler{live: c, scheme: c.Scheme(), client: interceptor.NewClient(c, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == rev.Name {
				return nil
			}

			return c.Get(ctx, key, obj, opts...)
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			creates++

			return c.Create(ctx, obj, opts...)
		},
	})}
	if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: elementKey}); err != nil || creates != 1 {
		t.Errorf("%d creates, error %v; want 1 and none", creates, err)
	}
}

// TestStaleElementStatusWaits checks that an element whose status is for an
// earlier spec is left alone.
func TestStaleElementStatusWaits(t *testing.T) {
	element := readyElement()
	element.Generation = 2
	r := fakeReconciler(element, oldRevision(elementKey.Namespace, "a"))
	if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: elementKey}); err != nil {
		t.Fatal(err)
	}
	var got cometv1alpha1.NetworkElement
	if err := r.client.Get(t.Context(), elementKey, &got); err != nil {
		t.Fatal(err)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.NetworkElementIntentResolved); c != nil {
		t.Errorf("IntentResolved = %+v, want it unset", c)
	}
}
