// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"fmt"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// TestEnrollments runs the whole controller, with the test as the deployment
// repo and the agent.
func TestEnrollments(t *testing.T) {
	env := startController(t)

	for name, test := range map[string]func(*testing.T, *fixture){
		"created only when enrolled":            testCreatedWhenEnrolled,
		"managed after NoChange":                testManagedAfterNoChange,
		"NoChange before intent went and came":  testEarlierNoChange,
		"observed generation alone":             testObservedGeneration,
		"staged result taken back":              testStagedTakenBack,
		"enrollment deleted and recreated":      testEnrollmentRecreated,
		"conflict on a running deployment":      testConflictUnpaused,
		"no element":                            testNoElement,
		"element recreated":                     testElementRecreated,
		"candidate follows intent":              testCandidateFollowsIntent,
		"unresolved intent":                     testUnresolvedCandidate,
		"element not ready":                     testElementNotReadyKeepsDeployment,
		"session lost":                          testLostSessionKeepsDeployment,
		"baseline has no candidate":             testBaselineCandidate,
		"deployment deleted and created again":  testDeploymentRecreated,
		"another writer's enrollment condition": testEnrollmentForeignCondition,
	} {
		t.Run(name, func(t *testing.T) { test(t, newFixture(t, env)) })
	}
}

// enroll creates the element's enrollment.
func (f *fixture) enroll(t *testing.T, source cometv1alpha1.ConfigSource) *cometv1alpha1.Enrollment {
	t.Helper()
	e := &cometv1alpha1.Enrollment{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "element-1"},
		Spec:       cometv1alpha1.EnrollmentSpec{Source: source, RolloutPolicyRef: cometv1alpha1.RolloutObjectReference{Name: "default"}},
	}
	if err := f.Create(t.Context(), e); err != nil {
		t.Fatal(err)
	}

	return e
}

// waitAccepted waits until the controller has acted on the enrollment's current
// spec with this reason, and its status fits the element's deployment. It
// returns the deployment, or nil if there is none.
func (f *fixture) waitAccepted(t *testing.T, e *cometv1alpha1.Enrollment, reason string) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	var d *cometv1alpha1.ConfigDeployment
	eventually(t, func() error {
		var got cometv1alpha1.Enrollment
		if err := f.Get(t.Context(), client.ObjectKeyFromObject(e), &got); err != nil {
			return err
		}
		c := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.EnrollmentConditionAccepted)
		if c == nil || c.Reason != reason || c.ObservedGeneration != got.Generation || got.Status.ObservedGeneration != got.Generation {
			return fmt.Errorf("generation %d has status %+v, want reason %s", got.Generation, got.Status, reason)
		}
		if (c.Status == metav1.ConditionTrue) != (reason == cometv1alpha1.EnrollmentReasonAccepted) {
			return fmt.Errorf("condition = %+v", c)
		}
		var err error
		if d, err = find[cometv1alpha1.ConfigDeployment](t.Context(), f, client.ObjectKeyFromObject(e)); err != nil {
			return err
		}
		want := cometv1alpha1.EnrollmentStatus{}
		if d != nil {
			want.EffectiveSource = d.Spec.Source
			want.DeploymentRef = &cometv1alpha1.ObjectIdentity{Name: d.Name, UID: string(d.UID)}
		}
		if got.Status.EffectiveSource != want.EffectiveSource || !equality.Semantic.DeepEqual(got.Status.DeploymentRef, want.DeploymentRef) {
			return fmt.Errorf("status = %+v, want it to name the deployment as %+v", got.Status, want)
		}

		return nil
	})

	return d
}

// settle has the controller look at the enrollment again, once its cache holds
// the current element and deployment, and waits until it has. So what the
// deployment looks like after is what the controller wants, not what it has
// not got to yet.
func (f *fixture) settle(t *testing.T, e *cometv1alpha1.Enrollment, reason string) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	eventually(t, func() error {
		for _, obj := range []client.Object{&cometv1alpha1.NetworkElement{}, &cometv1alpha1.ConfigDeployment{}} {
			version := func(c client.Reader) (string, error) {
				err := c.Get(t.Context(), client.ObjectKeyFromObject(e), obj)

				return obj.GetResourceVersion(), client.IgnoreNotFound(err)
			}
			live, err := version(f)
			if err != nil {
				return err
			}
			obj.SetResourceVersion("")
			cached, err := version(f.cached)
			if err != nil {
				return err
			}
			if live != cached {
				return fmt.Errorf("the cache holds version %q of %T, want %q", cached, obj, live)
			}
		}

		return nil
	})
	// The controller copies nothing from this field.
	f.patch(t, e, func() { e.Spec.RolloutPolicyRef.Name += "x" })

	return f.waitAccepted(t, e, reason)
}

// waitDeployment waits until the element's deployment satisfies match.
func (f *fixture) waitDeployment(t *testing.T, what string, match func(*cometv1alpha1.ConfigDeployment) bool) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	var d cometv1alpha1.ConfigDeployment
	eventually(t, func() error {
		d = cometv1alpha1.ConfigDeployment{}
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: "element-1"}, &d); err != nil {
			return err
		}
		if !match(&d) {
			return fmt.Errorf("deployment spec = %+v, want %s", d.Spec, what)
		}

		return nil
	})

	return &d
}

func (f *fixture) waitCandidate(t *testing.T, name string) {
	t.Helper()
	f.waitDeployment(t, "candidate "+name, func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) == name })
}

// stage reports name as staged for element-1's deployment.
func (f *fixture) stage(t *testing.T, name string, class cometv1alpha1.ChangeClass) {
	t.Helper()
	f.stageOn(t, "element-1", name, class)
}

// stageOn reports a revision, which need not exist, as staged for a deployment.
func (f *fixture) stageOn(t *testing.T, deployment, name string, class cometv1alpha1.ChangeClass) {
	t.Helper()
	rev, err := find[cometv1alpha1.ConfigRevision](t.Context(), f, client.ObjectKey{Namespace: f.ns, Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if rev == nil {
		rev = oldRevision(f.ns, "d")
		rev.Name = name
	}
	f.report(t, deployment, func(d *cometv1alpha1.ConfigDeployment) { stageRevision(d, rev, class) })
}

func renderedDigest(revision string) string { return hexDigest([]byte("rendered " + revision)) }

// report changes a deployment's status, as the agent does.
func (f *fixture) report(t *testing.T, deployment string, mutate func(*cometv1alpha1.ConfigDeployment)) {
	t.Helper()
	d := f.deploymentOf(t, deployment)
	before := d.DeepCopy()
	mutate(d)
	if err := f.agent.Status().Patch(t.Context(), d, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) deploymentOf(t *testing.T, element string) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	var d cometv1alpha1.ConfigDeployment
	if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: element}, &d); err != nil {
		t.Fatal(err)
	}

	return &d
}

// manage takes the ready element, enrolled on Shadow, to Managed.
func (f *fixture) manage(t *testing.T, e *cometv1alpha1.Enrollment) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	d := f.waitDeployment(t, "a candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != "" })
	f.stage(t, candidateName(d), cometv1alpha1.ChangeClassNoChange)
	f.patch(t, e, func() { e.Spec.Source = managed })
	if d = f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonAccepted); d.Spec.Source != managed || d.Spec.Paused {
		t.Fatalf("deployment spec = %+v, want it Managed and not paused", d.Spec)
	}

	return d
}

func equalSpec(a, b *cometv1alpha1.ConfigDeployment) bool {
	return equality.Semantic.DeepEqual(a.Spec, b.Spec)
}

// onlyPaused fails unless after is before, paused, with the same UID.
func onlyPaused(t *testing.T, before, after *cometv1alpha1.ConfigDeployment) {
	t.Helper()
	if after == nil || after.UID != before.UID {
		t.Fatalf("deployment = %+v, want UID %s kept", after, before.UID)
	}
	if !equalSpec(after, paused(before)) {
		t.Errorf("spec = %+v, want only paused changed in %+v", after.Spec, before.Spec)
	}
}

func testCreatedWhenEnrolled(t *testing.T, f *fixture) {
	element := f.ready(t, unchanged)
	f.waitIntent(t, cometv1alpha1.ReasonResolved)
	// A revision is collected only after the element's intent was handled, so
	// the controller has seen the element.
	f.waitCollected(t, f.oldRevision(t, "b"))
	if err := f.Get(t.Context(), elementKey, &cometv1alpha1.ConfigDeployment{}); !apierrors.IsNotFound(err) {
		t.Fatalf("get deployment = %v, want none before the enrollment", err)
	}

	e := &cometv1alpha1.Enrollment{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "element-1"},
		Spec: cometv1alpha1.EnrollmentSpec{
			Source: baseline, SourceHandoff: handoff, Paused: true,
			Rebind:           &cometv1alpha1.Rebind{FromDeploymentUID: "old-uid", ApprovedBy: "operator", ApprovedAt: metav1.Now().Rfc3339Copy()},
			RolloutPolicyRef: cometv1alpha1.RolloutObjectReference{Name: "default"},
		},
	}
	if err := f.Create(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	d := f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonAccepted)
	want := cometv1alpha1.ConfigDeploymentSpec{
		NetworkElementRef: cometv1alpha1.ObjectIdentity{Name: "element-1", UID: string(element.UID)},
		Source:            baseline, SourceHandoff: handoff, Paused: true, Rebind: e.Spec.Rebind,
	}
	if !equality.Semantic.DeepEqual(d.Spec, want) {
		t.Errorf("spec = %+v, want %+v", d.Spec, want)
	}
	if got := d.Labels[cometv1alpha1.ManagedByLabel]; got != "comet-controller" || len(d.OwnerReferences) != 0 {
		t.Errorf("managed-by label = %q and owner references = %v, want comet-controller and none", got, d.OwnerReferences)
	}

	f.patch(t, e, func() { e.Spec.Paused, e.Spec.Rebind, e.Spec.SourceHandoff = false, nil, nil })
	got := f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonAccepted)
	want.Paused, want.Rebind, want.SourceHandoff = false, nil, nil
	if got.UID != d.UID || !equality.Semantic.DeepEqual(got.Spec, want) {
		t.Errorf("spec = %+v, want %+v on the same deployment", got.Spec, want)
	}
}

func testManagedAfterNoChange(t *testing.T, f *fixture) {
	const awaiting = cometv1alpha1.EnrollmentReasonAwaitingNoChange
	onShadow := func(d *cometv1alpha1.ConfigDeployment, when string) {
		t.Helper()
		if d.Spec.Source != shadow {
			t.Fatalf("source = %s %s, want Shadow", d.Spec.Source, when)
		}
	}
	n := f.neighbor(t, nil)
	f.ready(t, unchanged)
	first := f.waitRevision(t, holds(`"peerASN":64501`))
	e := f.enroll(t, shadow)
	f.waitCandidate(t, first.Name)

	f.patch(t, e, func() { e.Spec.Source = managed })
	onShadow(f.waitAccepted(t, e, awaiting), "with nothing staged")
	f.stage(t, first.Name, cometv1alpha1.ChangeClassNonDisruptive)
	onShadow(f.settle(t, e, awaiting), "with a change staged")

	f.patch(t, n, func() { n.Spec.PeerASN = 64502 })
	second := f.waitDeployment(t, "another candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != first.Name })
	f.stage(t, first.Name, cometv1alpha1.ChangeClassNoChange)
	onShadow(f.settle(t, e, awaiting), "with NoChange staged for an earlier candidate")

	f.stage(t, candidateName(second), cometv1alpha1.ChangeClassNoChange)
	if d := f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonAccepted); d.Spec.Source != managed || candidateName(d) != candidateName(second) {
		t.Errorf("spec = %+v, want Managed with candidate %s", d.Spec, candidateName(second))
	}
}

// staysOnShadow fails unless the deployment waits on Shadow, for a reason that
// holds message.
func (f *fixture) staysOnShadow(t *testing.T, e *cometv1alpha1.Enrollment, message string) {
	t.Helper()
	d := f.settle(t, e, cometv1alpha1.EnrollmentReasonAwaitingNoChange)
	if d.Spec.Source != shadow {
		t.Fatalf("source = %s, want Shadow", d.Spec.Source)
	}
	var got cometv1alpha1.Enrollment
	if err := f.Get(t.Context(), client.ObjectKeyFromObject(e), &got); err != nil {
		t.Fatal(err)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.EnrollmentConditionAccepted); !strings.Contains(c.Message, message) {
		t.Errorf("message = %q, want it to hold %q", c.Message, message)
	}
}

func (f *fixture) waitManaged(t *testing.T, e *cometv1alpha1.Enrollment, candidate string) {
	t.Helper()
	if d := f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonAccepted); d.Spec.Source != managed || candidateName(d) != candidate {
		t.Errorf("spec = %+v, want Managed with candidate %s", d.Spec, candidate)
	}
}

// testEarlierNoChange has the agent stage a candidate as NoChange, and changes
// the intent to another and back before it stages again.
func testEarlierNoChange(t *testing.T, f *fixture) {
	n := f.neighbor(t, nil)
	f.ready(t, unchanged)
	first := f.waitRevision(t, holds(`"peerASN":64501`)).Name
	e := f.enroll(t, shadow)
	f.waitCandidate(t, first)
	f.stage(t, first, cometv1alpha1.ChangeClassNoChange)

	f.patch(t, n, func() { n.Spec.PeerASN = 64502 })
	f.waitDeployment(t, "another candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != first })
	f.patch(t, n, func() { n.Spec.PeerASN = 64501 })
	f.waitCandidate(t, first)

	f.patch(t, e, func() { e.Spec.Source = managed })
	f.staysOnShadow(t, e, "the staged result for candidate "+first+" is out of date")

	f.stage(t, first, cometv1alpha1.ChangeClassNoChange)
	f.waitManaged(t, e, first)
}

// testObservedGeneration has a result wait only for status.observedGeneration.
func testObservedGeneration(t *testing.T, f *fixture) {
	f.ready(t, unchanged)
	e := f.enroll(t, shadow)
	candidate := candidateName(f.waitDeployment(t, "a candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != "" }))
	f.stage(t, candidate, cometv1alpha1.ChangeClassNoChange)
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { d.Status.ObservedGeneration-- })
	f.patch(t, e, func() { e.Spec.Source = managed })
	f.staysOnShadow(t, e, "is out of date")

	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { d.Status.ObservedGeneration = d.Generation })
	f.waitManaged(t, e, candidate)
}

// testStagedTakenBack has the element change under a result, so the agent keeps
// the result and its generation and takes back the Staged condition.
func testStagedTakenBack(t *testing.T, f *fixture) {
	f.ready(t, unchanged)
	e := f.enroll(t, shadow)
	candidate := candidateName(f.waitDeployment(t, "a candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != "" }))
	f.stage(t, candidate, cometv1alpha1.ChangeClassNoChange)
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) {
		setStaged(d, metav1.ConditionUnknown, cometv1alpha1.DeploymentReasonNoSession, "no session to the element")
	})
	f.patch(t, e, func() { e.Spec.Source = managed })
	f.staysOnShadow(t, e, "NoSession: no session to the element")

	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) {
		setStaged(d, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonStaged, "the candidate is staged")
	})
	f.waitManaged(t, e, candidate)
}

func testEnrollmentRecreated(t *testing.T, f *fixture) {
	f.ready(t, unchanged)
	e := f.enroll(t, shadow)
	before := f.manage(t, e)

	f.remove(t, e)
	onlyPaused(t, before, f.waitDeployment(t, "it paused", func(d *cometv1alpha1.ConfigDeployment) bool { return d.Spec.Paused }))

	e = f.enroll(t, shadow)
	onlyPaused(t, before, f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonSourceConflict))
	onlyPaused(t, before, f.settle(t, e, cometv1alpha1.EnrollmentReasonSourceConflict))

	f.patch(t, e, func() { e.Spec.Source = managed })
	if after := f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonAccepted); after.UID != before.UID || !equalSpec(after, before) {
		t.Errorf("spec = %+v once the conflict cleared, want %+v again", after.Spec, before.Spec)
	}
}

// testConflictUnpaused has the enrollment conflict with a deployment that runs:
// the controller never saw the old enrollment go, so nothing paused it.
func testConflictUnpaused(t *testing.T, f *fixture) {
	f.ready(t, unchanged)
	e := f.enroll(t, shadow)
	before := f.manage(t, e)

	f.remove(t, e)
	e = f.enroll(t, shadow)
	f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonSourceConflict)
	// Unpausing it as the controller leaves the state of a missed deletion,
	// whether or not the controller saw this one.
	d := storedDeployment(t, f)
	f.patch(t, d, func() { d.Spec.Paused = false })
	onlyPaused(t, before, f.waitDeployment(t, "it paused", func(d *cometv1alpha1.ConfigDeployment) bool { return d.Spec.Paused }))

	// The enrollment's own pause outlives the conflict.
	f.patch(t, e, func() { e.Spec.Paused = true })
	f.patch(t, e, func() { e.Spec.Source = managed })
	onlyPaused(t, before, f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonAccepted))
	f.patch(t, e, func() { e.Spec.Paused = false })
	if after := f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonAccepted); !equalSpec(after, before) {
		t.Errorf("spec = %+v, want %+v again", after.Spec, before.Spec)
	}
}

func testNoElement(t *testing.T, f *fixture) {
	e := f.enroll(t, shadow)
	if d := f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonElementNotFound); d != nil {
		t.Fatalf("deployment = %+v, want none", d)
	}
	f.waitEnrollmentReady(t, e, metav1.ConditionFalse, cometv1alpha1.EnrollmentReasonElementNotFound)

	element := f.ready(t, unchanged)
	before := f.waitDeployment(t, "a candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != "" })
	f.waitEnrollmentReady(t, e, metav1.ConditionTrue, cometv1alpha1.EnrollmentReasonReady)
	if err := f.Delete(t.Context(), element); err != nil {
		t.Fatal(err)
	}
	onlyPaused(t, before, f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonElementNotFound))
	f.waitEnrollmentReady(t, e, metav1.ConditionFalse, cometv1alpha1.EnrollmentReasonElementNotFound)
}

func testElementRecreated(t *testing.T, f *fixture) {
	n := f.neighbor(t, nil)
	old := f.ready(t, unchanged)
	e := f.enroll(t, shadow)
	before := f.waitDeployment(t, "a candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != "" })
	if err := f.Delete(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	element := f.element(t, unchanged)
	f.waitIntent(t, cometv1alpha1.ReasonResolved)
	f.patch(t, n, func() { n.Spec.PeerASN = 64502 })
	f.patch(t, e, func() {
		e.Spec.Rebind = &cometv1alpha1.Rebind{FromDeploymentUID: "old-uid", ApprovedBy: "operator", ApprovedAt: metav1.Now()}
	})
	d := f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonElementRecreated)
	// The controller paused it while there was no element, which it can also
	// miss.
	f.patch(t, d, func() { d.Spec.Paused = false })
	f.waitDeployment(t, "it paused", func(d *cometv1alpha1.ConfigDeployment) bool { return d.Spec.Paused })
	d = f.settle(t, e, cometv1alpha1.EnrollmentReasonElementRecreated)
	onlyPaused(t, before, d)

	var got cometv1alpha1.Enrollment
	if err := f.Get(t.Context(), client.ObjectKeyFromObject(e), &got); err != nil {
		t.Fatal(err)
	}
	message := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.EnrollmentConditionAccepted).Message
	if !strings.Contains(message, string(old.UID)) || !strings.Contains(message, string(element.UID)) {
		t.Errorf("message = %q, want both element UIDs", message)
	}

	// An admin deletes the deployment, as the design describes.
	f.remove(t, d)
	after := f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonAccepted)
	if after == nil || after.UID == before.UID || after.Spec.NetworkElementRef.UID != string(element.UID) || after.Spec.Paused {
		t.Errorf("deployment = %+v, want a new one for the new element", after)
	}
}

func testCandidateFollowsIntent(t *testing.T, f *fixture) {
	n := f.neighbor(t, nil)
	f.ready(t, unchanged)
	first := f.waitRevision(t, holds(`"peerASN":64501`))
	e := f.enroll(t, shadow)
	f.waitCandidate(t, first.Name)
	f.manage(t, e)

	f.patch(t, n, func() { n.Spec.PeerASN = 64502 })
	f.waitDeployment(t, "another candidate", func(d *cometv1alpha1.ConfigDeployment) bool {
		return candidateName(d) != "" && candidateName(d) != first.Name
	})
	f.patch(t, n, func() { n.Spec.PeerASN = 64501 })
	f.waitCandidate(t, first.Name)
}

// testUnresolvedCandidate enrolls the element while its intent does not
// resolve. Its currentRevisionRef still names a revision then, which must not
// be taken.
func testUnresolvedCandidate(t *testing.T, f *fixture) {
	n := f.neighbor(t, nil)
	f.ready(t, unchanged)
	first := f.waitRevision(t, holds(`"peerASN":64501`))
	f.patch(t, n, func() { inGroup(n) })
	if element := f.waitIntent(t, cometv1alpha1.ReasonReferenceNotFound); element.Status.CurrentRevisionRef == nil {
		t.Fatal("currentRevisionRef is cleared")
	}

	e := f.enroll(t, shadow)
	f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonAccepted)
	if d := f.settle(t, e, cometv1alpha1.EnrollmentReasonAccepted); candidateName(d) != "" {
		t.Errorf("candidate = %s while the intent does not resolve, want none", candidateName(d))
	}

	f.peerGroup(t, nil)
	f.waitIntent(t, cometv1alpha1.ReasonResolved)
	d := f.waitDeployment(t, "a candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != "" })
	if candidateName(d) == first.Name {
		t.Errorf("candidate = %s, want the revision with the peer group", first.Name)
	}
}

// testElementNotReadyKeepsDeployment makes a managed element not ready, as a
// lost session does, and changes its intent.
func testElementNotReadyKeepsDeployment(t *testing.T, f *fixture) {
	n := f.neighbor(t, nil)
	element := f.ready(t, unchanged)
	e := f.enroll(t, shadow)
	before := f.manage(t, e)

	credentials := element.Spec.Reach.CredentialsRef
	f.patch(t, element, func() { element.Spec.Reach.CredentialsRef = nil })
	f.waitIntent(t, cometv1alpha1.ReasonElementNotReady)
	f.patch(t, n, func() { n.Spec.PeerASN = 64502 })
	if after := f.settle(t, e, cometv1alpha1.EnrollmentReasonAccepted); after.Generation != before.Generation {
		t.Errorf("spec went from %+v to %+v while the element is not ready", before.Spec, after.Spec)
	}

	f.patch(t, element, func() { element.Spec.Reach.CredentialsRef = credentials })
	f.waitDeployment(t, "the changed intent as candidate", func(d *cometv1alpha1.ConfigDeployment) bool {
		return candidateName(d) != candidateName(before)
	})
}

// testLostSessionKeepsDeployment has the agent lose a managed element's
// session, and changes the element's intent before there is another.
func testLostSessionKeepsDeployment(t *testing.T, f *fixture) {
	n := f.neighbor(t, nil)
	f.ready(t, unchanged)
	e := f.enroll(t, shadow)
	before := f.manage(t, e)

	f.setOutOfBand(t, metav1.ConditionUnknown, cometv1alpha1.ReasonNoSession, "no session")
	f.waitIntent(t, cometv1alpha1.ReasonElementNotReady, cometv1alpha1.ReasonInBandManagement)
	f.patch(t, n, func() { n.Spec.PeerASN = 64502 })
	if after := f.settle(t, e, cometv1alpha1.EnrollmentReasonAccepted); after.UID != before.UID || after.Generation != before.Generation {
		t.Errorf("spec went from %+v to %+v while there is no session", before.Spec, after.Spec)
	}
	if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: candidateName(before)}, &cometv1alpha1.ConfigRevision{}); err != nil {
		t.Errorf("get the candidate revision while there is no session: %v", err)
	}

	f.setOutOfBand(t, metav1.ConditionTrue, cometv1alpha1.ReasonManagementOutOfBand, "passed")
	after := f.waitDeployment(t, "the changed intent as candidate", func(d *cometv1alpha1.ConfigDeployment) bool {
		return candidateName(d) != candidateName(before)
	})
	if after.Spec.Source != managed || after.Spec.Paused {
		t.Errorf("spec = %+v after the session is back, want it Managed and not paused", after.Spec)
	}
}

func testBaselineCandidate(t *testing.T, f *fixture) {
	f.ready(t, unchanged)
	rev := f.waitRevision(t, anyRevision)
	e := f.enroll(t, baseline)
	f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonAccepted)
	if d := f.settle(t, e, cometv1alpha1.EnrollmentReasonAccepted); d.Spec.CandidateRevisionRef != nil {
		t.Errorf("candidate = %s on Baseline, want none", candidateName(d))
	}

	f.patch(t, e, func() { e.Spec.Source = shadow })
	f.waitCandidate(t, rev.Name)
	f.manage(t, e)
	f.patch(t, e, func() { e.Spec.Source, e.Spec.SourceHandoff = baseline, handoff })
	d := f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonAccepted)
	if d.Spec.Source != baseline || !equality.Semantic.DeepEqual(d.Spec.SourceHandoff, handoff) || d.Spec.CandidateRevisionRef != nil {
		t.Errorf("spec = %+v, want Baseline with the handoff and no candidate", d.Spec)
	}
}

// testDeploymentRecreated checks that a deployment created for an enrollment
// that is already on Managed starts on Shadow.
func testDeploymentRecreated(t *testing.T, f *fixture) {
	f.ready(t, unchanged)
	e := f.enroll(t, shadow)
	before := f.manage(t, e)

	f.remove(t, before)
	after := f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonAwaitingNoChange)
	if after == nil || after.UID == before.UID || after.Spec.Source != shadow || candidateName(after) != candidateName(before) {
		t.Errorf("deployment = %+v, want a new one on Shadow", after)
	}
}

func testEnrollmentForeignCondition(t *testing.T, f *fixture) {
	f.ready(t, unchanged)
	e := f.enroll(t, shadow)
	f.waitAccepted(t, e, cometv1alpha1.EnrollmentReasonAccepted)
	var got cometv1alpha1.Enrollment
	if err := f.Get(t.Context(), client.ObjectKeyFromObject(e), &got); err != nil {
		t.Fatal(err)
	}
	before := got.DeepCopy()
	meta.SetStatusCondition(&got.Status.Conditions, metav1.Condition{
		Type: "Reviewed", Status: metav1.ConditionFalse, Reason: "NotReviewed",
	})
	if err := f.clients[cometController].Status().Patch(t.Context(), &got, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}
	f.settle(t, e, cometv1alpha1.EnrollmentReasonAccepted)
	if err := f.Get(t.Context(), client.ObjectKeyFromObject(e), &got); err != nil {
		t.Fatal(err)
	}
	if meta.FindStatusCondition(got.Status.Conditions, "Reviewed") == nil {
		t.Error("the Reviewed condition is gone")
	}
}
