// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// waitIntent waits for the element's IntentResolved condition, for its
// current generation, with a message that contains every one of messages.
func (f *fixture) waitIntent(t *testing.T, reason string, messages ...string) *cometv1alpha1.NetworkElement {
	t.Helper()
	var e cometv1alpha1.NetworkElement
	f.wait(t, &e, func() bool {
		c := meta.FindStatusCondition(e.Status.Conditions, cometv1alpha1.NetworkElementIntentResolved)

		return c != nil && c.Reason == reason && c.ObservedGeneration == e.Generation &&
			(c.Status == metav1.ConditionTrue) == (reason == cometv1alpha1.ReasonResolved) &&
			!slices.ContainsFunc(messages, func(m string) bool { return !strings.Contains(c.Message, m) })
	})

	return &e
}

// waitRevision waits until the element's current revision exists, is the only
// one, and satisfies match.
func (f *fixture) waitRevision(t *testing.T, match func(*cometv1alpha1.ConfigRevision) error) *cometv1alpha1.ConfigRevision {
	t.Helper()
	var rev cometv1alpha1.ConfigRevision
	eventually(t, func() error {
		var e cometv1alpha1.NetworkElement
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: "element-1"}, &e); err != nil {
			return err
		}
		ref := e.Status.CurrentRevisionRef
		if ref == nil {
			return errors.New("no currentRevisionRef")
		}
		rev = cometv1alpha1.ConfigRevision{}
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: ref.Name}, &rev); err != nil {
			return err
		}
		if ref.Digest != rev.Spec.ActivationDependencyDigest {
			return fmt.Errorf("currentRevisionRef has digest %s, and the revision %s", ref.Digest, rev.Spec.ActivationDependencyDigest)
		}
		if names := revisionNames(t, f, f.ns); len(names) != 1 {
			return fmt.Errorf("revisions are %v, want only %s", names, ref.Name)
		}

		return match(&rev)
	})

	return &rev
}

func anyRevision(*cometv1alpha1.ConfigRevision) error { return nil }

// holds matches a revision whose configuration contains text.
func holds(text string) func(*cometv1alpha1.ConfigRevision) error {
	return func(rev *cometv1alpha1.ConfigRevision) error {
		configuration, err := providerv1alpha1.Canonicalize(rev.Spec.Configuration.Raw)
		if err != nil {
			return err
		}
		if !strings.Contains(string(configuration), text) {
			return fmt.Errorf("configuration %s does not contain %s", configuration, text)
		}

		return nil
	}
}

// ready creates a platform that covers every field of the kinds the tests
// use, and an element on it, changed by mutate.
func (f *fixture) ready(t *testing.T, mutate func(*cometv1alpha1.NetworkElement)) *cometv1alpha1.NetworkElement {
	t.Helper()
	f.platform(t, "router-os-1")
	f.declare(t, "router-os-1", intentCoverage())

	return f.element(t, mutate)
}

func intentCoverage() *cometv1alpha1.PlatformDeclaration {
	return testDeclaration("BGPNeighbor.spec", "BGPPeerGroup.spec", "PrefixSet.spec")
}

func unchanged(*cometv1alpha1.NetworkElement) {}

// patch changes obj as its writer. The agent checks a changed element again.
func (f *fixture) patch(t *testing.T, obj client.Object, mutate func()) {
	t.Helper()
	before, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		t.Fatalf("%T is not a client object", obj)
	}
	mutate()
	if err := f.writer(obj).Patch(t.Context(), obj, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}
	if _, ok := obj.(*cometv1alpha1.NetworkElement); ok {
		f.setOutOfBand(t, metav1.ConditionTrue, cometv1alpha1.ReasonManagementOutOfBand, "passed")
	}
}

// writer returns the client of obj's writer.
func (f *fixture) writer(obj client.Object) client.Client {
	return f.clients[obj.GetLabels()[cometv1alpha1.ManagedByLabel]]
}

// createAs creates obj as writer's.
func (f *fixture) createAs(t *testing.T, writer string, obj client.Object) {
	t.Helper()
	setWriter(obj, writer)
	if err := f.clients[writer].Create(t.Context(), obj); err != nil {
		t.Fatal(err)
	}
}

// remove deletes obj as its writer.
func (f *fixture) remove(t *testing.T, obj client.Object) {
	t.Helper()
	if err := f.writer(obj).Delete(t.Context(), obj); err != nil {
		t.Fatal(err)
	}
}

func TestRevisions(t *testing.T) {
	env := startController(t)

	for name, test := range map[string]func(*testing.T, *fixture){
		"content and managed-by label":    testRevisionContent,
		"no intent":                       testNoIntent,
		"unchanged intent":                testUnchangedIntent,
		"leaf changed and restored":       testLeafRestored,
		"dangling peer group":             testDanglingPeerGroup,
		"inherited hold time":             testInheritedHoldTime,
		"unresolved intent keeps the ref": testUnresolvedKeepsRef,
		"platform not declared":           testNotDeclared,
		"no serial":                       testNoSerial,
		"element not ready":               testNotReady,
		"uncovered after admission":       testUncoveredLater,
		"burst ends on the final state":   testBurst,
		"element moved platform":          testMovedPlatform,
		"element deleted":                 testElementDeleted,
		"revision deleted":                testRevisionDeleted,
		"name conflict":                   testNameConflict,
		"too large":                       testTooLarge,
	} {
		t.Run(name, func(t *testing.T) { test(t, newFixture(t, env)) })
	}
}

func testRevisionContent(t *testing.T, f *fixture) {
	n := f.neighbor(t, nil)
	e := f.ready(t, unchanged)
	rev := f.waitRevision(t, holds(`"kind":"BGPNeighbor"`))

	if got := rev.Labels[cometv1alpha1.ManagedByLabel]; got != "comet-controller" {
		t.Errorf("managed-by label = %q, want comet-controller", got)
	}
	if len(rev.OwnerReferences) != 0 {
		t.Errorf("owner references = %+v, want none", rev.OwnerReferences)
	}
	if want := (cometv1alpha1.RevisionTarget{Name: "element-1", UID: string(e.UID), Serial: "SN0001"}); rev.Spec.Target != want {
		t.Errorf("target = %+v, want %+v", rev.Spec.Target, want)
	}
	var config cometv1alpha1.RevisionConfiguration
	if err := json.Unmarshal(rev.Spec.Configuration.Raw, &config); err != nil {
		t.Fatal(err)
	}
	if len(config.Resources) != 1 || config.Resources[0].Name != n.Name || config.Resources[0].APIVersion != "comet.datumapis.com/v1alpha1" {
		t.Errorf("resources = %+v, want the neighbor", config.Resources)
	}
	// The digest can be computed again from what the API server stored.
	configuration, err := providerv1alpha1.Canonicalize(rev.Spec.Configuration.Raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := hexDigest(configuration); got != rev.Spec.SemanticsDigest {
		t.Errorf("digest of the stored configuration = %s, want %s", got, rev.Spec.SemanticsDigest)
	}
	if len(rev.Spec.Inputs) != 1 || rev.Spec.Inputs[0].UID != string(n.UID) {
		t.Errorf("inputs = %+v, want the neighbor", rev.Spec.Inputs)
	}
}

func testNoIntent(t *testing.T, f *fixture) {
	f.ready(t, unchanged)
	f.waitIntent(t, cometv1alpha1.ReasonResolved)
	f.waitRevision(t, holds(`{"resources":[]}`))
}

func testUnchangedIntent(t *testing.T, f *fixture) {
	n := f.neighbor(t, nil)
	e := f.ready(t, unchanged)
	first := f.waitRevision(t, holds(`"peerASN":64501`))

	f.patch(t, n, func() { n.Labels["example.com/team"] = "network" })
	// The failure domain is not in the revision. The new generation shows
	// when the element has been resolved again.
	f.patch(t, e, func() { e.Spec.FailureDomain = "rack-2" })
	eventually(t, func() error {
		got := f.waitIntent(t, cometv1alpha1.ReasonResolved)
		if got.Generation != e.Generation {
			return fmt.Errorf("generation %d, want %d", got.Generation, e.Generation)
		}

		return nil
	})
	if again := f.waitRevision(t, anyRevision); again.UID != first.UID {
		t.Errorf("revision %s was replaced by %s", first.Name, again.Name)
	}
}

func testLeafRestored(t *testing.T, f *fixture) {
	n := f.neighbor(t, nil)
	f.ready(t, unchanged)
	first := f.waitRevision(t, holds(`"peerASN":64501`))

	f.patch(t, n, func() { n.Spec.PeerASN = 64502 })
	second := f.waitRevision(t, holds(`"peerASN":64502`))
	if second.Name == first.Name {
		t.Errorf("both revisions are named %s", first.Name)
	}

	f.patch(t, n, func() { n.Spec.PeerASN = 64501 })
	if again := f.waitRevision(t, holds(`"peerASN":64501`)); again.Name != first.Name {
		t.Errorf("currentRevisionRef names %s, want the first revision, %s", again.Name, first.Name)
	}
}

func inGroup(n *cometv1alpha1.BGPNeighbor) {
	n.Spec.PeerGroupRef = &cometv1alpha1.LocalObjectRef{Name: "spines"}
}

func testDanglingPeerGroup(t *testing.T, f *fixture) {
	f.neighbor(t, inGroup)
	f.ready(t, unchanged)
	e := f.waitIntent(t, cometv1alpha1.ReasonReferenceNotFound, "BGPNeighbor/element-1-peer", "spec.peerGroupRef", "BGPPeerGroup spines")
	f.wantNoRevision(t, e)
	if !meta.IsStatusConditionTrue(e.Status.Conditions, cometv1alpha1.NetworkElementReady) {
		t.Error("a dangling reference made the element not ready")
	}

	f.peerGroup(t, nil)
	f.waitIntent(t, cometv1alpha1.ReasonResolved)
	f.waitRevision(t, holds(`"kind":"BGPPeerGroup"`))
}

// testInheritedHoldTime checks that a keepalive that is not less than the
// hold time the neighbor inherits gives no revision, and that correcting it
// does.
func testInheritedHoldTime(t *testing.T, f *fixture) {
	n := f.neighbor(t, func(n *cometv1alpha1.BGPNeighbor) {
		inGroup(n)
		n.Spec.KeepaliveTime = &metav1.Duration{Duration: 90 * time.Second}
	})
	f.peerGroup(t, func(g *cometv1alpha1.BGPPeerGroup) {
		g.Spec.HoldTime = &metav1.Duration{Duration: 60 * time.Second}
	})
	f.ready(t, unchanged)
	e := f.waitIntent(t, cometv1alpha1.ReasonIntentContradiction,
		"BGPNeighbor/element-1-peer spec.keepaliveTime", "spec.holdTime 1m0s from BGPPeerGroup/spines")
	f.wantNoRevision(t, e)

	f.patch(t, n, func() { n.Spec.KeepaliveTime = &metav1.Duration{Duration: 20 * time.Second} })
	f.waitIntent(t, cometv1alpha1.ReasonResolved)
	f.waitRevision(t, holds(`"keepaliveTime":"20s"`))
}

func (f *fixture) peerGroup(t *testing.T, mutate func(*cometv1alpha1.BGPPeerGroup)) {
	t.Helper()
	group := &cometv1alpha1.BGPPeerGroup{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "spines"},
		Spec:       cometv1alpha1.BGPPeerGroupSpec{NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: "element-1"}},
	}
	if mutate != nil {
		mutate(group)
	}
	if err := f.Create(t.Context(), group); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) wantNoRevision(t *testing.T, e *cometv1alpha1.NetworkElement) {
	t.Helper()
	if e.Status.CurrentRevisionRef != nil {
		t.Errorf("currentRevisionRef = %+v, want none", e.Status.CurrentRevisionRef)
	}
	var revisions cometv1alpha1.ConfigRevisionList
	if err := f.List(t.Context(), &revisions, client.InNamespace(f.ns)); err != nil {
		t.Fatal(err)
	}
	for _, rev := range revisions.Items {
		// One of an earlier case's element can still be waiting for cleanup.
		if rev.Spec.Target.UID == string(e.UID) {
			t.Errorf("revision %s exists, want none", rev.Name)
		}
	}
}

func testUnresolvedKeepsRef(t *testing.T, f *fixture) {
	n := f.neighbor(t, nil)
	f.ready(t, unchanged)
	first := f.waitRevision(t, holds(`"peerASN":64501`))

	f.patch(t, n, func() { inGroup(n) })
	f.waitIntent(t, cometv1alpha1.ReasonReferenceNotFound)
	if got := f.waitRevision(t, anyRevision); got.UID != first.UID {
		t.Errorf("current revision is %s, want %s kept", got.Name, first.Name)
	}
}

func testNotDeclared(t *testing.T, f *fixture) {
	f.platform(t, "router-os-1")
	f.element(t, unchanged)
	f.wantNoRevision(t, f.waitIntent(t, cometv1alpha1.ReasonPlatformNotReady, "router-os-1", cometv1alpha1.ReasonDeclarationMissing))

	f.declare(t, "router-os-1", intentCoverage())
	f.waitRevision(t, anyRevision)
}

func testNoSerial(t *testing.T, f *fixture) {
	e := f.ready(t, func(e *cometv1alpha1.NetworkElement) { e.Spec.Serial = "" })
	f.wantNoRevision(t, f.waitIntent(t, cometv1alpha1.ReasonSerialMissing, "spec.serial"))

	f.patch(t, e, func() { e.Spec.Serial = "SN0002" })
	if rev := f.waitRevision(t, anyRevision); rev.Spec.Target.Serial != "SN0002" {
		t.Errorf("target serial = %s, want SN0002", rev.Spec.Target.Serial)
	}
}

func testNotReady(t *testing.T, f *fixture) {
	f.ready(t, func(e *cometv1alpha1.NetworkElement) { e.Spec.Reach.CredentialsRef = nil })
	f.wantNoRevision(t, f.waitIntent(t, cometv1alpha1.ReasonElementNotReady, cometv1alpha1.ReasonFieldUnresolved))
}

func testUncoveredLater(t *testing.T, f *fixture) {
	f.neighbor(t, setBFD)
	f.platform(t, "router-os-1")
	f.element(t, unchanged)
	f.waitIntent(t, cometv1alpha1.ReasonPlatformNotReady)

	f.declare(t, "router-os-1", neighborCoverage(false))
	f.wantNoRevision(t, f.waitIntent(t, cometv1alpha1.ReasonNotCovered, "BGPNeighbor/element-1-peer "+bfdRefusal))
}

func testBurst(t *testing.T, f *fixture) {
	n := f.neighbor(t, nil)
	f.ready(t, unchanged)
	for asn := int64(64502); asn <= 64530; asn++ {
		f.patch(t, n, func() { n.Spec.PeerASN = asn })
	}
	f.waitRevision(t, holds(`"peerASN":64530`))
}

func testMovedPlatform(t *testing.T, f *fixture) {
	e := f.ready(t, unchanged)
	first := f.waitRevision(t, anyRevision)

	f.platform(t, "router-os-2")
	f.patch(t, e, func() { e.Spec.Reach.PlatformRef.Name = "router-os-2" })
	f.waitIntent(t, cometv1alpha1.ReasonPlatformNotReady, "router-os-2")
	if got := f.waitRevision(t, anyRevision); got.UID != first.UID {
		t.Errorf("current revision is %s, want %s kept", got.Name, first.Name)
	}

	f.declare(t, "router-os-2", intentCoverage())
	f.waitIntent(t, cometv1alpha1.ReasonResolved)
	if got := f.waitRevision(t, anyRevision); got.Spec.Platform.Name != "router-os-2" {
		t.Errorf("platform = %+v, want router-os-2", got.Spec.Platform)
	}
}

// testElementDeleted checks that a deployment keeps a revision after its
// element is gone, and that nothing else does.
func testElementDeleted(t *testing.T, f *fixture) {
	e := f.ready(t, unchanged)
	rev := f.waitRevision(t, anyRevision)
	d := f.deployment(t, func(d *cometv1alpha1.ConfigDeployment) { d.Spec.CandidateRevisionRef = revisionRef(rev) })
	if err := f.Delete(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	unused := f.oldRevision(t, "b")
	f.waitCollected(t, unused)
	if names := revisionNames(t, f, f.ns); !slices.Equal(names, []string{rev.Name}) {
		t.Errorf("revisions = %v, want %s", names, rev.Name)
	}

	f.remove(t, d)
	f.waitCollected(t, rev)
}

func testRevisionDeleted(t *testing.T, f *fixture) {
	f.ready(t, unchanged)
	first := f.waitRevision(t, anyRevision)
	f.remove(t, first)
	if again := f.waitRevision(t, anyRevision); again.Name != first.Name || again.UID == first.UID {
		t.Errorf("revision is %s (%s), want %s recreated", again.Name, again.UID, first.Name)
	}
}

// testNameConflict puts another object in the place of the revision the
// element's intent gives.
func testNameConflict(t *testing.T, f *fixture) {
	e := f.ready(t, func(e *cometv1alpha1.NetworkElement) { e.Spec.Serial = "" })
	f.waitIntent(t, cometv1alpha1.ReasonSerialMissing)
	var platform cometv1alpha1.Platform
	if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: "router-os-1"}, &platform); err != nil {
		t.Fatal(err)
	}
	expected := e.DeepCopy()
	expected.Spec.Serial = "SN0001"
	foreign, err := buildRevision(expected, &platform, nil)
	if err != nil {
		t.Fatal(err)
	}
	foreign.Spec.Configuration = runtime.RawExtension{Raw: []byte(`{"resources":["other"]}`)}
	// The deployment keeps the revision from cleanup.
	d := f.deployment(t, func(d *cometv1alpha1.ConfigDeployment) { d.Spec.CandidateRevisionRef = revisionRef(foreign) })
	f.createAs(t, cometController, foreign)

	f.patch(t, e, func() { e.Spec.Serial = "SN0001" })
	got := f.waitIntent(t, cometv1alpha1.ReasonRevisionConflict,
		foreign.Name, "stays until the intent changes or that ConfigRevision is removed")
	if got.Status.CurrentRevisionRef != nil {
		t.Errorf("currentRevisionRef = %+v, want none", got.Status.CurrentRevisionRef)
	}
	version := foreign.ResourceVersion
	if err := f.Get(t.Context(), client.ObjectKeyFromObject(foreign), foreign); err != nil || foreign.ResourceVersion != version {
		t.Errorf("the foreign revision went from version %s to %s, error %v", version, foreign.ResourceVersion, err)
	}

	f.remove(t, d)
	f.waitIntent(t, cometv1alpha1.ReasonResolved)
	f.waitRevision(t, holds(`{"resources":[]}`))
}

func testTooLarge(t *testing.T, f *fixture) {
	entries := make([]cometv1alpha1.PrefixSetEntry, 1024)
	for i := range entries {
		entries[i] = cometv1alpha1.PrefixSetEntry{Prefix: cometv1alpha1.IPPrefix(fmt.Sprintf("2001:db8:1111:2222:3333:4444:%x:0/112", i+0x1000)), GE: ptr.To[int32](112), LE: ptr.To[int32](128)}
	}
	for i := range 16 {
		set := &cometv1alpha1.PrefixSet{
			ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: fmt.Sprintf("set-%02d", i)},
			Spec:       cometv1alpha1.PrefixSetSpec{NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: "element-1"}, Mode: "IPv6", Prefixes: entries},
		}
		if err := f.Create(t.Context(), set); err != nil {
			t.Fatal(err)
		}
	}
	f.ready(t, unchanged)
	f.wantNoRevision(t, f.waitIntent(t, cometv1alpha1.ReasonRevisionTooLarge, "16 objects", "PrefixSet/set-"))
}

func revisionRef(rev *cometv1alpha1.ConfigRevision) *cometv1alpha1.RolloutObjectReference {
	return &cometv1alpha1.RolloutObjectReference{Name: rev.Name}
}

// oldRevision creates a revision that the element's intent does not give.
func (f *fixture) oldRevision(t *testing.T, digit string) *cometv1alpha1.ConfigRevision {
	t.Helper()
	rev := oldRevision(f.ns, digit)
	rev.UID = ""
	f.createAs(t, cometController, rev)

	return rev
}

func (f *fixture) waitCollected(t *testing.T, rev *cometv1alpha1.ConfigRevision) {
	t.Helper()
	eventually(t, func() error {
		if names := revisionNames(t, f, f.ns); slices.Contains(names, rev.Name) {
			return fmt.Errorf("%s is among %v, want it deleted", rev.Name, names)
		}

		return nil
	})
}

// deployment creates the element's deployment, changed by mutate.
func (f *fixture) deployment(t *testing.T, mutate func(*cometv1alpha1.ConfigDeployment)) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	d := &cometv1alpha1.ConfigDeployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "element-1"},
		Spec: cometv1alpha1.ConfigDeploymentSpec{
			NetworkElementRef: cometv1alpha1.ObjectIdentity{Name: "element-1", UID: "element-uid"},
			Source:            cometv1alpha1.ConfigSourceShadow,
		},
	}
	mutate(d)
	f.createAs(t, cometController, d)

	return d
}

// promote enrolls the element and promotes active on its deployment, with
// recovery as the revision to fall back to if set. A deployment without an
// enrollment is paused, and could not be promoted.
func (f *fixture) promote(t *testing.T, active, recovery *cometv1alpha1.ConfigRevision) client.Object {
	t.Helper()
	d := f.manage(t, f.enroll(t, cometv1alpha1.ConfigSourceShadow))
	f.patch(t, d, func() {
		d.Spec.ActivationEpoch = 1
		d.Spec.ActiveRevisionRef = revisionRef(active)
		d.Spec.ActivationDependencyDigest = active.Spec.ActivationDependencyDigest
		d.Spec.RenderedDigest = active.Spec.ActivationDependencyDigest
		d.Spec.AuthorizationRef = &cometv1alpha1.ObjectIdentity{Name: "release-1", UID: "release-uid"}
		d.Spec.Activation = &cometv1alpha1.ActivationSettings{StabilizationSeconds: 60, ApplyTimeoutSeconds: 60}
		if recovery != nil {
			d.Spec.Recovery = &cometv1alpha1.Recovery{TargetRevisionRef: revisionRef(recovery), TargetDependencyDigest: recovery.Spec.ActivationDependencyDigest}
		}
	})

	return d
}

// deploymentStatus creates the element's deployment with a status.
func (f *fixture) deploymentStatus(t *testing.T, status cometv1alpha1.ConfigDeploymentStatus) client.Object {
	t.Helper()
	d := f.deployment(t, func(*cometv1alpha1.ConfigDeployment) {})
	before := d.DeepCopy()
	d.Status = status
	if err := f.agent.Status().Patch(t.Context(), d, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}

	return d
}

func (f *fixture) journal(t *testing.T, mutate func(*cometv1alpha1.ActivationJournalSpec)) client.Object {
	t.Helper()
	j := &cometv1alpha1.ActivationJournal{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "element-1"},
		Spec: cometv1alpha1.ActivationJournalSpec{
			NetworkElementRef: cometv1alpha1.ObjectIdentity{Name: "element-1", UID: "element-uid"},
			DeploymentUID:     "deployment-uid",
			ClusterID:         "cluster-1",
			HighWater:         1,
		},
	}
	mutate(&j.Spec)
	f.createAs(t, cometAgent, j)

	return j
}

// release creates a release of rev that stays Pending. On its own the controller
// would cancel it, because the deployment does not exist, so it waits for one
// before it, which has no rollout policy.
func (f *fixture) release(t *testing.T, rev *cometv1alpha1.ConfigRevision) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	f.member(t, "element-2")
	f.waitRelease(t, f.authorize(t, f.releaseOf(t, "release-1", 1, "element-2")), cometv1alpha1.ReleasePhasePending, cometv1alpha1.ReleaseReasonWaitingForPolicy)
	r := &cometv1alpha1.ReleaseAuthorization{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "release-2"},
		Spec: cometv1alpha1.ReleaseAuthorizationSpec{
			Type: cometv1alpha1.ReleaseTypeRelease, ReleaseID: "release-2", Sequence: 2,
			Deployments: []cometv1alpha1.ReleaseTarget{{
				Deployment: "element-1", DeploymentUID: "deployment-uid",
				Revision: rev.Name, ActivationDependencyDigest: rev.Spec.ActivationDependencyDigest,
			}},
		},
	}
	if err := f.Create(t.Context(), r); err != nil {
		t.Fatal(err)
	}

	return r
}

// TestRevisionGC gives each object that can name a revision a revision to
// name, and checks that the revision is kept while the object names it and
// deleted after. Another revision, created later and named by nothing, shows
// when the controller has looked.
func TestRevisionGC(t *testing.T) {
	env := startController(t)

	type (
		rev    = *cometv1alpha1.ConfigRevision
		status = cometv1alpha1.ConfigDeploymentStatus
	)
	now := metav1.Now()
	other := func(f *fixture) rev { return oldRevision(f.ns, "c") }
	for name, use := range map[string]func(*testing.T, *fixture, rev) client.Object{
		"deployment candidate": func(t *testing.T, f *fixture, r rev) client.Object {
			return f.deployment(t, func(d *cometv1alpha1.ConfigDeployment) { d.Spec.CandidateRevisionRef = revisionRef(r) })
		},
		"deployment active":          func(t *testing.T, f *fixture, r rev) client.Object { return f.promote(t, r, nil) },
		"deployment recovery target": func(t *testing.T, f *fixture, r rev) client.Object { return f.promote(t, other(f), r) },
		"deployment applied": func(t *testing.T, f *fixture, r rev) client.Object {
			return f.deploymentStatus(t, status{AppliedRevision: r.Name})
		},
		"deployment staged": func(t *testing.T, f *fixture, r rev) client.Object {
			digest := r.Spec.ActivationDependencyDigest

			return f.deploymentStatus(t, status{Staged: &cometv1alpha1.StagedRevision{
				Revision: r.Name, Digest: digest, RenderedDigest: digest, Class: cometv1alpha1.ChangeClassNoChange, ValidatedAt: now,
			}})
		},
		"deployment epoch": func(t *testing.T, f *fixture, r rev) client.Object {
			return f.deploymentStatus(t, status{Epochs: []cometv1alpha1.EpochStatus{{Epoch: 1, Revision: r.Name, Stage: cometv1alpha1.ActivationStageRecovered}}})
		},
		"deployment epoch recovery target": func(t *testing.T, f *fixture, r rev) client.Object {
			return f.deploymentStatus(t, status{Epochs: []cometv1alpha1.EpochStatus{{
				Epoch: 1, Revision: other(f).Name, RecoveryTarget: r.Name, Stage: cometv1alpha1.ActivationStageApplied,
			}}})
		},
		"journal committed": func(t *testing.T, f *fixture, r rev) client.Object {
			digest := r.Spec.ActivationDependencyDigest

			return f.journal(t, func(j *cometv1alpha1.ActivationJournalSpec) {
				j.Committed = &cometv1alpha1.JournalCommit{
					DeploymentUID: "deployment-uid", Epoch: 1, Revision: r.Name, ActivationDependencyDigest: digest, RenderedDigest: digest, CommittedAt: now,
				}
			})
		},
		"journal epoch": func(t *testing.T, f *fixture, r rev) client.Object {
			return f.journal(t, func(j *cometv1alpha1.ActivationJournalSpec) {
				j.Epochs = []cometv1alpha1.JournalEpoch{{
					Epoch: 1, Revision: r.Name, ActivationDependencyDigest: r.Spec.ActivationDependencyDigest, Stage: cometv1alpha1.ActivationStageRecovered, UpdatedAt: now,
				}}
			})
		},
		"journal epoch recovery target": func(t *testing.T, f *fixture, r rev) client.Object {
			return f.journal(t, func(j *cometv1alpha1.ActivationJournalSpec) {
				j.Epochs = []cometv1alpha1.JournalEpoch{{
					Epoch: 1, Revision: other(f).Name, ActivationDependencyDigest: other(f).Spec.ActivationDependencyDigest,
					RecoveryTarget: r.Name, Stage: cometv1alpha1.ActivationStageApplied, UpdatedAt: now,
				}}
			})
		},
		"release target": func(t *testing.T, f *fixture, r rev) client.Object { return f.release(t, r) },
	} {
		t.Run("kept/"+name, func(t *testing.T) {
			f := newFixture(t, env)
			f.ready(t, unchanged)
			current := f.waitRevision(t, anyRevision)

			// The object first, so that the revision is never unused.
			user := use(t, f, oldRevision(f.ns, "a"))
			kept := f.oldRevision(t, "a")
			f.waitCollected(t, f.oldRevision(t, "b"))
			if names := revisionNames(t, f, f.ns); !slices.Contains(names, kept.Name) || !slices.Contains(names, current.Name) {
				t.Fatalf("revisions = %v, want %s and %s kept", names, kept.Name, current.Name)
			}

			f.remove(t, user)
			f.waitCollected(t, kept)
		})
	}

	t.Run("kept/current with no deployment", func(t *testing.T) {
		f := newFixture(t, env)
		f.ready(t, unchanged)
		current := f.waitRevision(t, anyRevision)
		f.waitCollected(t, f.oldRevision(t, "b"))
		if got := f.waitRevision(t, anyRevision); got.UID != current.UID {
			t.Errorf("current revision went from %s to %s", current.UID, got.UID)
		}
	})

	t.Run("unused", func(t *testing.T) {
		f := newFixture(t, env)
		f.ready(t, unchanged)
		f.waitRevision(t, anyRevision)
		f.waitCollected(t, f.oldRevision(t, "a"))
	})

	t.Run("finished release", func(t *testing.T) {
		f := newFixture(t, env)
		f.ready(t, unchanged)
		f.waitRevision(t, anyRevision)
		release := f.release(t, oldRevision(f.ns, "a"))
		kept := f.oldRevision(t, "a")
		f.waitCollected(t, f.oldRevision(t, "b"))
		for _, phase := range []cometv1alpha1.ReleasePhase{cometv1alpha1.ReleasePhasePending, cometv1alpha1.ReleasePhaseCancelled} {
			if names := revisionNames(t, f, f.ns); !slices.Contains(names, kept.Name) {
				t.Fatalf("revisions = %v, want %s kept until the release finishes", names, kept.Name)
			}
			before := release.DeepCopy()
			release.Status.Phase = phase
			if err := f.clients[cometController].Status().Patch(t.Context(), release, client.MergeFrom(before)); err != nil {
				t.Fatal(err)
			}
		}
		f.waitCollected(t, kept)
	})
}
