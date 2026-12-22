// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

const (
	baseline = cometv1alpha1.ConfigSourceBaseline
	shadow   = cometv1alpha1.ConfigSourceShadow
	managed  = cometv1alpha1.ConfigSourceManaged
)

var handoff = &cometv1alpha1.SourceHandoff{BaselineTag: "baseline-1"}

// currentOn is a revision of element on platform, which element's status names
// as current and resolved. Its digest repeats one hex digit.
func currentOn(element *cometv1alpha1.NetworkElement, platform *cometv1alpha1.Platform, digit string) *cometv1alpha1.ConfigRevision {
	rev := oldRevision(element.Namespace, digit)
	rev.Spec.Target = revisionTarget(element)
	rev.Spec.Platform = revisionPlatform(platform)
	element.Status.CurrentRevisionRef = &cometv1alpha1.RevisionReference{Name: rev.Name, Digest: rev.Spec.ActivationDependencyDigest}
	meta.SetStatusCondition(&element.Status.Conditions, metav1.Condition{
		Type: cometv1alpha1.NetworkElementIntentResolved, Status: metav1.ConditionTrue, Reason: cometv1alpha1.ReasonResolved, ObservedGeneration: element.Generation,
	})

	return rev
}

func fakePlatform() *cometv1alpha1.Platform {
	platform := testPlatform("router-os-1")
	platform.Namespace, platform.UID = elementKey.Namespace, "platform-uid"

	return platform
}

func fakeEnrollment(source cometv1alpha1.ConfigSource) *cometv1alpha1.Enrollment {
	return &cometv1alpha1.Enrollment{
		ObjectMeta: metav1.ObjectMeta{Namespace: elementKey.Namespace, Name: elementKey.Name, UID: "enrollment-uid", Generation: 1},
		Spec:       cometv1alpha1.EnrollmentSpec{Source: source},
	}
}

func storedDeployment(t *testing.T, c client.Reader) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	var d cometv1alpha1.ConfigDeployment
	if err := c.Get(t.Context(), elementKey, &d); err != nil {
		t.Fatal(err)
	}

	return &d
}

func candidateName(d *cometv1alpha1.ConfigDeployment) string {
	if d.Spec.CandidateRevisionRef == nil {
		return ""
	}

	return d.Spec.CandidateRevisionRef.Name
}

// TestCandidateDeletedBeforeStore changes the element's intent, and has cleanup
// delete the earlier revision, just before the deployment that names it is
// stored.
func TestCandidateDeletedBeforeStore(t *testing.T) {
	for _, exists := range []bool{false, true} {
		t.Run(map[bool]string{false: "create", true: "patch"}[exists], func(t *testing.T) {
			element, platform := readyElement(), fakePlatform()
			first := currentOn(element, platform, "a")
			second := currentOn(element.DeepCopy(), platform, "b")
			objects := []client.Object{element, platform, first, fakeEnrollment(shadow)}
			if exists {
				objects = append(objects, newDeployment(element))
			}
			stored := fakeClient(objects...)
			moved := false
			move := func(ctx context.Context) error {
				if moved {
					return nil
				}
				moved = true
				if err := stored.Create(ctx, second); err != nil {
					return err
				}
				var live cometv1alpha1.NetworkElement
				if err := stored.Get(ctx, elementKey, &live); err != nil {
					return err
				}
				live.Status.CurrentRevisionRef = &cometv1alpha1.RevisionReference{Name: second.Name, Digest: second.Spec.ActivationDependencyDigest}
				if err := stored.Status().Update(ctx, &live); err != nil {
					return err
				}

				return stored.Delete(ctx, first)
			}
			racing := interceptor.NewClient(stored, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if err := move(ctx); err != nil {
						return err
					}

					return c.Create(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if err := move(ctx); err != nil {
						return err
					}

					return c.Patch(ctx, obj, patch, opts...)
				},
				// The cache still shows the element as it was.
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if e, ok := obj.(*cometv1alpha1.NetworkElement); ok {
						element.DeepCopyInto(e)

						return nil
					}

					return c.Get(ctx, key, obj, opts...)
				},
			})

			r := &enrollmentReconciler{client: racing, live: stored}
			if _, err := r.Reconcile(t.Context(), reconcile.Request{NamespacedName: elementKey}); err != nil {
				t.Fatal(err)
			}
			if !moved {
				t.Fatal("the revision was not deleted during the run")
			}
			if got := candidateName(storedDeployment(t, stored)); got != second.Name {
				t.Errorf("candidate = %q, want %s, the element's current revision", got, second.Name)
			}
		})
	}
}

// TestPromotionNotOverwritten promotes a revision after the controller has read
// the deployment, and pauses the enrollment. The write from the stale read must
// fail, and the next must keep the promotion.
func TestPromotionNotOverwritten(t *testing.T) {
	element := readyElement()
	rev := oldRevision(elementKey.Namespace, "a")
	stale := newDeployment(element)
	stale.Spec.Source = managed
	enrollment := fakeEnrollment(managed)
	enrollment.Spec.Paused = true
	stored := fakeClient(element, stale, enrollment)
	stale = storedDeployment(t, stored)

	promoted := stale.DeepCopy()
	promoted.Spec.ActivationEpoch = 1
	promoted.Spec.ActiveRevisionRef = revisionRef(rev)
	promoted.Spec.ActivationDependencyDigest = rev.Spec.ActivationDependencyDigest
	promoted.Spec.RenderedDigest = rev.Spec.ActivationDependencyDigest
	promoted.Spec.AuthorizationRef = &cometv1alpha1.ObjectIdentity{Name: "release-1", UID: "release-uid"}
	promoted.Spec.Activation = &cometv1alpha1.ActivationSettings{StabilizationSeconds: 60, ApplyTimeoutSeconds: 60}
	promoted.Spec.Recovery = &cometv1alpha1.Recovery{RevokedPrefixes: []string{"192.0.2.0/24"}}
	if err := stored.Update(t.Context(), promoted); err != nil {
		t.Fatal(err)
	}

	lagging := interceptor.NewClient(stored, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if d, ok := obj.(*cometv1alpha1.ConfigDeployment); ok {
				stale.DeepCopyInto(d)

				return nil
			}

			return c.Get(ctx, key, obj, opts...)
		},
	})
	request := reconcile.Request{NamespacedName: elementKey}
	if _, err := (&enrollmentReconciler{client: lagging, live: stored}).Reconcile(t.Context(), request); !apierrors.IsConflict(err) {
		t.Errorf("reconcile from a stale read = %v, want a conflict", err)
	}
	if _, err := (&enrollmentReconciler{client: stored, live: stored}).Reconcile(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	got, want := storedDeployment(t, stored), promoted.DeepCopy()
	want.Spec.Paused = true
	if !equalSpec(got, want) {
		t.Errorf("spec = %+v, want the promotion kept and paused: %+v", got.Spec, want.Spec)
	}
}

// TestCreateReadsElementLive checks that a new deployment names the element
// that exists, not the one the cache still shows.
func TestCreateReadsElementLive(t *testing.T) {
	recreated := readyElement()
	recreated.UID = "new-uid"
	live := fakeClient(recreated, fakeEnrollment(shadow))
	cache := interceptor.NewClient(live, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if e, ok := obj.(*cometv1alpha1.NetworkElement); ok {
				readyElement().DeepCopyInto(e)

				return nil
			}

			return c.Get(ctx, key, obj, opts...)
		},
	})
	if _, err := (&enrollmentReconciler{client: cache, live: live}).Reconcile(t.Context(), reconcile.Request{NamespacedName: elementKey}); err != nil {
		t.Fatal(err)
	}
	if got := storedDeployment(t, live).Spec.NetworkElementRef.UID; got != "new-uid" {
		t.Errorf("the deployment names element UID %s, want new-uid", got)
	}
}

// TestCandidate checks each reason to keep the candidate a deployment has.
func TestCandidate(t *testing.T) {
	type (
		el   = *cometv1alpha1.NetworkElement
		plat = *cometv1alpha1.Platform
	)
	resolved := func(e el) *metav1.Condition {
		return meta.FindStatusCondition(e.Status.Conditions, cometv1alpha1.NetworkElementIntentResolved)
	}
	// Each case changes the element or its platform after the revision was
	// built for them.
	for name, tc := range map[string]struct {
		change func(el, plat)
		taken  bool
	}{
		"resolved":              {func(el, plat) {}, true},
		"element not ready yet": {func(e el, _ plat) { e.Status.Conditions[0].Status = metav1.ConditionFalse }, true},
		"no current revision":   {func(e el, _ plat) { e.Status.CurrentRevisionRef = nil }, false},
		"never resolved":        {func(e el, _ plat) { e.Status.Conditions = nil }, false},
		"not resolved":          {func(e el, _ plat) { resolved(e).Status = metav1.ConditionFalse }, false},
		"resolved for an earlier generation": {
			func(e el, _ plat) { e.Generation++ }, false,
		},
		"another UID":    {func(e el, _ plat) { e.UID = "new-uid" }, false},
		"another serial": {func(e el, _ plat) { e.Spec.Serial = "SN0002" }, false},
		"no platform":    {func(e el, _ plat) { e.Status.Resolved = nil }, false},
		"another platform": {
			func(e el, _ plat) {
				e.Status.Resolved.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: "router-os-2"}
			}, false,
		},
		"platform recreated":         {func(_ el, p plat) { p.UID = "new-uid" }, false},
		"another semantics version":  {func(_ el, p plat) { p.Spec.SemanticsVersion = "2.0.0" }, false},
		"the revision was collected": {func(e el, _ plat) { e.Status.CurrentRevisionRef.Name = "element-1-cccccccccc" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			element, platform := readyElement(), fakePlatform()
			rev := currentOn(element, platform, "a")
			tc.change(element, platform)
			other := fakePlatform()
			other.Name, other.UID = "router-os-2", "other-uid"
			c := fakeClient(platform, other, rev)
			held := revisionRef(oldRevision(elementKey.Namespace, "b"))
			d := newDeployment(element)
			d.Spec.CandidateRevisionRef = held
			got, err := (&enrollmentReconciler{client: c, live: c}).candidate(t.Context(), fakeEnrollment(cometv1alpha1.ConfigSourceManaged), element, d)
			if err != nil {
				t.Fatal(err)
			}
			want := held.Name
			if tc.taken {
				want = rev.Name
			}
			if got.Name != want {
				t.Errorf("candidate = %s, want %s", got.Name, want)
			}
		})
	}
}

// TestCandidateHeldByRelease checks that a started release keeps its target's
// candidate when the element's intent moves on.
func TestCandidateHeldByRelease(t *testing.T) {
	m := member(elementKey.Name)
	platform := fakePlatform()
	m.element.Status.Resolved = readyElement().Status.Resolved
	current := currentOn(m.element, platform, "b")
	release := testRelease("release-1", 1, m)
	for phase, want := range map[cometv1alpha1.ReleasePhase]string{
		cometv1alpha1.ReleasePhasePending:   current.Name,
		cometv1alpha1.ReleasePhaseStarted:   m.revision.Name,
		cometv1alpha1.ReleasePhaseCompleted: current.Name,
	} {
		release.Status.Phase = phase
		c := fakeClient(platform, current, m.revision, release.DeepCopy())
		// The deployment can have moved on before the release started.
		m.deployment.Spec.CandidateRevisionRef = revisionRef(current)
		got, err := (&enrollmentReconciler{client: c, live: c}).candidate(t.Context(), fakeEnrollment(cometv1alpha1.ConfigSourceManaged), m.element, m.deployment)
		if err != nil {
			t.Fatal(err)
		}
		if got.Name != want {
			t.Errorf("candidate during %s = %s, want %s", phase, got.Name, want)
		}
	}
}

// TestAwaitingNoChange starts from a deployment on Shadow whose candidate is
// staged as NoChange, and changes what makes that result current. Each change
// must also trigger a reconcile.
func TestAwaitingNoChange(t *testing.T) {
	type dep = *cometv1alpha1.ConfigDeployment
	rev := oldRevision(elementKey.Namespace, "a")
	outOfDate := "the staged result for candidate " + rev.Name + " is out of date"
	notStaged := "the agent has not staged candidate " + rev.Name + " yet"
	long := strings.Repeat("x", 32768)
	for name, tc := range map[string]struct {
		change func(dep)
		want   string
	}{
		"result of an earlier generation": {func(d dep) { d.Status.ObservedGeneration-- }, outOfDate},
		"condition of an earlier generation": {func(d dep) {
			d.Status.Conditions[0].ObservedGeneration--
		}, outOfDate},
		"no condition": {func(d dep) { d.Status.Conditions = nil }, outOfDate},
		"condition unknown": {func(d dep) {
			setStaged(d, metav1.ConditionUnknown, "NoSession", "no session to the element")
		}, outOfDate + ": NoSession: no session to the element"},
		"condition false": {func(d dep) {
			setStaged(d, metav1.ConditionFalse, "Paused", "the deployment is paused")
		}, outOfDate + ": Paused: the deployment is paused"},
		"candidate refused": {func(d dep) {
			d.Status.Staged = nil
			setStaged(d, metav1.ConditionFalse, "CompileRefused", "the provider refuses it")
		}, notStaged + ": CompileRefused: the provider refuses it"},
		// The message must fit in the enrollment's condition.
		"longest message": {func(d dep) {
			setStaged(d, metav1.ConditionUnknown, "ReadFailed", long)
		}, outOfDate + ": ReadFailed: " + long[:4096]},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDeployment(readyElement())
			d.Generation = 3
			d.Spec.Source, d.Spec.CandidateRevisionRef = shadow, revisionRef(rev)
			stageRevision(d, rev, cometv1alpha1.ChangeClassNoChange)
			if got := awaitingNoChange(d, revisionRef(rev)); got != "" {
				t.Fatalf("a current NoChange waits: %s", got)
			}
			before := deploymentInputs(d)
			tc.change(d)
			if got := awaitingNoChange(d, revisionRef(rev)); got != tc.want {
				t.Errorf("waits for %q, want %q", got, tc.want)
			}
			if deploymentInputs(d) == before {
				t.Error("the change does not trigger a reconcile")
			}
		})
	}
}

// TestDeploymentChange checks what each enrollment source does to a deployment
// on each source, unpaused unless the case says so.
func TestDeploymentChange(t *testing.T) {
	const (
		accepted = cometv1alpha1.EnrollmentReasonAccepted
		awaiting = cometv1alpha1.EnrollmentReasonAwaitingNoChange
		conflict = cometv1alpha1.EnrollmentReasonSourceConflict
	)
	current, earlier := "a", "b"
	for name, tc := range map[string]struct {
		from, to cometv1alpha1.ConfigSource
		handoff  *cometv1alpha1.SourceHandoff
		// epoch is the deployment's activation epoch, and managedFrom the
		// managedFromEpoch it is to have.
		epoch, managedFrom int64
		// candidate and staged are digits of revisions, or "".
		candidate, staged string
		class             cometv1alpha1.ChangeClass
		// paused is the enrollment's spec.paused.
		paused bool

		source        cometv1alpha1.ConfigSource
		reason        string
		wantCandidate string
	}{
		"baseline stays":                  {from: baseline, to: baseline, source: baseline, reason: accepted},
		"baseline to shadow":              {from: baseline, to: shadow, source: shadow, reason: accepted, wantCandidate: current},
		"baseline to managed":             {from: baseline, to: managed, source: shadow, reason: awaiting, wantCandidate: current},
		"shadow to baseline":              {from: shadow, to: baseline, candidate: current, source: baseline, reason: accepted},
		"shadow stays":                    {from: shadow, to: shadow, candidate: earlier, source: shadow, reason: accepted, wantCandidate: current},
		"managed, nothing staged":         {from: shadow, to: managed, candidate: current, source: shadow, reason: awaiting, wantCandidate: current},
		"managed, staged as a change":     {from: shadow, to: managed, candidate: current, staged: current, class: cometv1alpha1.ChangeClassNonDisruptive, source: shadow, reason: awaiting, wantCandidate: current},
		"managed, earlier staged":         {from: shadow, to: managed, candidate: current, staged: earlier, class: cometv1alpha1.ChangeClassNoChange, source: shadow, reason: awaiting, wantCandidate: current},
		"managed, candidate moves on":     {from: shadow, to: managed, candidate: earlier, staged: earlier, class: cometv1alpha1.ChangeClassNoChange, source: shadow, reason: awaiting, wantCandidate: current},
		"managed, candidate set just now": {from: shadow, to: managed, candidate: earlier, staged: current, class: cometv1alpha1.ChangeClassNoChange, source: shadow, reason: awaiting, wantCandidate: current},
		"managed, NoChange staged":        {from: shadow, to: managed, candidate: current, staged: current, class: cometv1alpha1.ChangeClassNoChange, source: managed, reason: accepted, wantCandidate: current},
		"managed and paused at once":      {from: shadow, to: managed, paused: true, candidate: current, staged: current, class: cometv1alpha1.ChangeClassNoChange, source: shadow, reason: awaiting, wantCandidate: current},
		"returned to managed":             {from: shadow, to: managed, epoch: 4, managedFrom: 4, candidate: current, staged: current, class: cometv1alpha1.ChangeClassNoChange, source: managed, reason: accepted, wantCandidate: current},
		"managed stays, promoted":         {from: managed, to: managed, epoch: 4, candidate: earlier, source: managed, reason: accepted, wantCandidate: current},
		"managed stays":                   {from: managed, to: managed, candidate: earlier, source: managed, reason: accepted, wantCandidate: current},
		"managed to baseline":             {from: managed, to: baseline, handoff: handoff, candidate: earlier, source: baseline, reason: accepted},
		"managed, no handoff":             {from: managed, to: baseline, candidate: earlier, source: managed, reason: conflict, wantCandidate: earlier},
		"managed to shadow":               {from: managed, to: shadow, candidate: earlier, source: managed, reason: conflict, wantCandidate: earlier},
	} {
		t.Run(name, func(t *testing.T) {
			ref := func(digit string) string { return oldRevision(elementKey.Namespace, digit).Name }
			element, platform := readyElement(), fakePlatform()
			rev := currentOn(element, platform, current)
			d := newDeployment(element)
			d.Generation = 3
			d.Spec.Source, d.Spec.ActivationEpoch = tc.from, tc.epoch
			if tc.candidate != "" {
				d.Spec.CandidateRevisionRef = &cometv1alpha1.RolloutObjectReference{Name: ref(tc.candidate)}
			}
			if tc.staged != "" {
				stageRevision(d, oldRevision(elementKey.Namespace, tc.staged), tc.class)
			}
			enrollment := fakeEnrollment(tc.to)
			enrollment.Spec.SourceHandoff = tc.handoff
			enrollment.Spec.Paused = tc.paused
			enrollment.Spec.Rebind = &cometv1alpha1.Rebind{FromDeploymentUID: "old-uid", ApprovedBy: "operator"}

			c := fakeClient(platform, rev)
			got, cond, err := (&enrollmentReconciler{client: c, live: c}).desired(t.Context(), enrollment, element, d.DeepCopy())
			if err != nil {
				t.Fatal(err)
			}
			want := d.DeepCopy()
			want.Spec.Source, want.Spec.ManagedFromEpoch = tc.source, tc.managedFrom
			want.Spec.CandidateRevisionRef = nil
			if tc.wantCandidate != "" {
				want.Spec.CandidateRevisionRef = &cometv1alpha1.RolloutObjectReference{Name: ref(tc.wantCandidate)}
			}
			if tc.reason == conflict {
				want.Spec.Paused = true
			} else {
				want.Spec.SourceHandoff, want.Spec.Rebind = tc.handoff, enrollment.Spec.Rebind
				want.Spec.Paused = tc.paused
			}
			if !equalSpec(got, want) {
				t.Errorf("spec = %+v, want %+v", got.Spec, want.Spec)
			}
			if cond.Reason != tc.reason || (cond.Status == metav1.ConditionTrue) != (tc.reason == accepted) {
				t.Errorf("condition = %s %s (%s), want %s", cond.Status, cond.Reason, cond.Message, tc.reason)
			}
		})
	}
}
