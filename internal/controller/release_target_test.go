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
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// member is an element on Managed that has nothing promoted, and whose agent
// has staged its revision, which is oldRevision a, as NoChange.
func member(name string) *targetObjects {
	element := readyElement()
	element.Name, element.UID = name, types.UID(name+"-uid")
	element.Spec.Lifecycle = cometv1alpha1.LifecycleActive
	enrollment := fakeEnrollment(managed)
	enrollment.Name = name
	enrollment.Spec.RolloutPolicyRef.Name = "default"
	revision := revisionOf(element, "a")

	d := newDeployment(element)
	d.UID, d.Generation = types.UID(name+"-deployment-uid"), 3
	d.Spec.Source = managed
	d.Spec.CandidateRevisionRef = revisionRef(revision)
	o := &targetObjects{deployment: d, enrollment: enrollment, element: element, revision: revision}
	stageRevision(d, revision, cometv1alpha1.ChangeClassNoChange)

	return o
}

func revisionOf(element *cometv1alpha1.NetworkElement, digit string) *cometv1alpha1.ConfigRevision {
	rev := oldRevision(element.Namespace, digit)
	rev.Name = element.Name + "-" + rev.Spec.ActivationDependencyDigest[:revisionDigits]
	rev.Spec.Target = revisionTarget(element)

	return rev
}

// stageRevision reports rev as staged, as the agent does: in one write with the
// generation of the deployment it was staged for.
func stageRevision(d *cometv1alpha1.ConfigDeployment, rev *cometv1alpha1.ConfigRevision, class cometv1alpha1.ChangeClass) {
	d.Status.Staged = &cometv1alpha1.StagedRevision{
		Revision: rev.Name, Digest: rev.Spec.ActivationDependencyDigest, RenderedDigest: renderedDigest(rev.Name), Class: class, ValidatedAt: metav1.Now(),
	}
	d.Status.ObservedGeneration = d.Generation
	setStaged(d, metav1.ConditionTrue, "Staged", "the candidate is staged")
}

// setStaged writes the Staged condition for the deployment's generation. The
// agent takes it back when the element changes, and keeps status.staged.
func setStaged(d *cometv1alpha1.ConfigDeployment, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{
		Type: cometv1alpha1.DeploymentConditionStaged, Status: status, Reason: reason, Message: message, ObservedGeneration: d.Generation,
	})
}

func (o *targetObjects) list() []client.Object {
	return []client.Object{o.deployment, o.enrollment, o.element, o.revision}
}

// commit has the agent commit rev as epoch one, under an earlier release.
func (o *targetObjects) commit(rev *cometv1alpha1.ConfigRevision) {
	activate(o.deployment, rev, 1, "earlier-uid")
	applied(o.deployment)
}

func activate(d *cometv1alpha1.ConfigDeployment, rev *cometv1alpha1.ConfigRevision, epoch int64, authorization string) {
	d.Spec.ActivationEpoch = epoch
	d.Spec.ActiveRevisionRef = revisionRef(rev)
	d.Spec.ActivationDependencyDigest = rev.Spec.ActivationDependencyDigest
	d.Spec.RenderedDigest = renderedDigest(rev.Name)
	d.Spec.AuthorizationRef = &cometv1alpha1.ObjectIdentity{Name: "release", UID: authorization}
	d.Spec.Activation = &cometv1alpha1.ActivationSettings{StabilizationSeconds: 60, ApplyTimeoutSeconds: 60}
}

// applied reports the active epoch as committed.
func applied(d *cometv1alpha1.ConfigDeployment) {
	reportStage(d, cometv1alpha1.ActivationStageCommitted)
	d.Status.AppliedEpoch = d.Spec.ActivationEpoch
	d.Status.AppliedRevision = activeRevision(d)
	d.Status.AppliedDigest = d.Spec.ActivationDependencyDigest
}

func reportStage(d *cometv1alpha1.ConfigDeployment, stage cometv1alpha1.ActivationStage) {
	d.Status.Epochs = slices.DeleteFunc(d.Status.Epochs, func(e cometv1alpha1.EpochStatus) bool { return e.Epoch == d.Spec.ActivationEpoch })
	d.Status.Epochs = append([]cometv1alpha1.EpochStatus{{Epoch: d.Spec.ActivationEpoch, Revision: activeRevision(d), Stage: stage}}, d.Status.Epochs...)
}

// reportNotSent reports the active epoch Recovered without the agent ever
// having sent it.
func reportNotSent(d *cometv1alpha1.ConfigDeployment) {
	reportStage(d, cometv1alpha1.ActivationStageRecovered)
	d.Status.Epochs[0].NotSent = true
}

func reportRefusal(d *cometv1alpha1.ConfigDeployment, reason string) {
	meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{
		Type: cometv1alpha1.DeploymentConditionAccepted, Status: metav1.ConditionFalse, Reason: reason, ObservedGeneration: d.Generation,
	})
}

// testRelease is a Release of each member's revision.
func testRelease(name string, sequence int64, members ...*targetObjects) *cometv1alpha1.ReleaseAuthorization {
	r := &cometv1alpha1.ReleaseAuthorization{
		ObjectMeta: metav1.ObjectMeta{Namespace: elementKey.Namespace, Name: name, UID: types.UID(name + "-uid"), Generation: 1},
		Spec:       cometv1alpha1.ReleaseAuthorizationSpec{Type: cometv1alpha1.ReleaseTypeRelease, ReleaseID: name, Sequence: sequence},
	}
	for _, m := range members {
		r.Spec.Deployments = append(r.Spec.Deployments, cometv1alpha1.ReleaseTarget{
			Deployment: m.deployment.Name, DeploymentUID: string(m.deployment.UID),
			Revision: m.revision.Name, ActivationDependencyDigest: m.revision.Spec.ActivationDependencyDigest,
		})
	}

	return r
}

// setResources gives the revision one object per spec, of the spec's kind.
func setResources(t *testing.T, rev *cometv1alpha1.ConfigRevision, resources ...any) {
	t.Helper()
	var config cometv1alpha1.RevisionConfiguration
	for i, spec := range resources {
		raw, err := json.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		r := cometv1alpha1.RevisionResource{APIVersion: "comet.datumapis.com/v1alpha1", Name: "object-" + string(rune('a'+i)), Spec: runtime.RawExtension{Raw: raw}}
		switch spec.(type) {
		case cometv1alpha1.BGPNetworkSpec:
			r.Kind = "BGPNetwork"
		case cometv1alpha1.BGPNeighborSpec:
			r.Kind = "BGPNeighbor"
		case cometv1alpha1.InterfaceSpec:
			r.Kind = "Interface"
		default:
			t.Fatalf("no kind for %T", spec)
		}
		config.Resources = append(config.Resources, r)
	}
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	rev.Spec.Configuration.Raw = raw
}

func network(prefixes ...string) cometv1alpha1.BGPNetworkSpec {
	var s cometv1alpha1.BGPNetworkSpec
	for _, p := range prefixes {
		s.Prefixes = append(s.Prefixes, cometv1alpha1.IPPrefix(p))
	}

	return s
}

func TestCommitted(t *testing.T) {
	for name, tc := range map[string]struct {
		managedFrom, active, applied int64
		want                         bool
	}{
		"nothing applied":                                 {active: 1},
		"active epoch":                                    {active: 2, applied: 2, want: true},
		"earlier epoch":                                   {active: 2, applied: 1, want: true},
		"committed before the element returned":           {managedFrom: 2, active: 3, applied: 2},
		"committed since the element returned":            {managedFrom: 2, active: 4, applied: 3, want: true},
		"above the active epoch, from another deployment": {active: 1, applied: 7},
	} {
		t.Run(name, func(t *testing.T) {
			d := member("element-1").deployment
			d.Spec.ManagedFromEpoch, d.Spec.ActivationEpoch = tc.managedFrom, tc.active
			d.Status.AppliedEpoch, d.Status.AppliedRevision, d.Status.AppliedDigest = tc.applied, "revision", "digest"
			got := committed(d)
			if (got != nil) != tc.want {
				t.Fatalf("committed = %+v, want one: %t", got, tc.want)
			}
			if tc.want && *got != (commit{tc.applied, "revision", "digest"}) {
				t.Errorf("committed = %+v", got)
			}
		})
	}
}

// TestActiveOutcome checks what the agent's reports make of an epoch that was
// promoted over an earlier commit.
func TestActiveOutcome(t *testing.T) {
	type dep = *cometv1alpha1.ConfigDeployment
	stage := func(s cometv1alpha1.ActivationStage) func(dep) { return func(d dep) { reportStage(d, s) } }
	refusal := func(reason string) func(dep) { return func(d dep) { reportRefusal(d, reason) } }
	for name, tc := range map[string]struct {
		change func(dep)
		want   epochOutcome
	}{
		"no report":         {func(dep) {}, epochActivating},
		"accepted":          {stage(cometv1alpha1.ActivationStageAccepted), epochActivating},
		"applied":           {stage(cometv1alpha1.ActivationStageApplied), epochActivating},
		"committed":         {applied, epochCommitted},
		"apply failed":      {stage(cometv1alpha1.ActivationStageApplyFailed), epochRecovering},
		"recovered":         {stage(cometv1alpha1.ActivationStageRecovered), epochRecovered},
		"degraded":          {stage(cometv1alpha1.ActivationStageDegraded), epochDegraded},
		"promotion refused": {refusal(cometv1alpha1.DeploymentReasonPromotionRefused), epochRefused},
		"digest mismatch":   {refusal(cometv1alpha1.DeploymentReasonDigestMismatch), epochRefused},
		"recovered on another revision": {func(d dep) {
			reportStage(d, cometv1alpha1.ActivationStageRecovered)
			d.Status.AppliedRevision = "element-1-cccccccccc"
		}, epochDegraded},
		"recovered without a target": {func(d dep) {
			reportStage(d, cometv1alpha1.ActivationStageRecovered)
			d.Spec.Recovery = nil
		}, epochDegraded},
		// An epoch the agent never sent changed nothing, as a refused one.
		"recovered, never sent":                   {reportNotSent, epochRefused},
		"recovered, never sent, without a target": {func(d dep) { reportNotSent(d); d.Spec.Recovery = nil }, epochRefused},
		"recovered, never sent, on another revision": {func(d dep) {
			reportNotSent(d)
			d.Status.AppliedRevision = "element-1-cccccccccc"
		}, epochRefused},
		"apply failed, never sent": {func(d dep) {
			reportStage(d, cometv1alpha1.ActivationStageApplyFailed)
			d.Status.Epochs[0].NotSent = true
		}, epochRecovering},
		// These pass, or the refusal is not of this epoch.
		"refused for another reason": {refusal("Paused"), epochActivating},
		"refused for an earlier generation": {func(d dep) {
			reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
			d.Generation++
		}, epochActivating},
		"refusal beside an accepted epoch": {func(d dep) {
			reportStage(d, cometv1alpha1.ActivationStageAccepted)
			reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
		}, epochActivating},
		"refusal beside a commit": {func(d dep) {
			applied(d)
			d.Status.Epochs = nil
			reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
		}, epochCommitted},
		"not ready": {func(d dep) {
			reportStage(d, cometv1alpha1.ActivationStageApplied)
			meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: "NoSession"})
		}, epochActivating},
		// The agent reports no commit of an earlier deployment. One that did
		// would count its epochs, and must not pass for this one's.
		"commit of an earlier deployment": {func(d dep) { d.Status.AppliedEpoch = 9 }, epochActivating},
		"refusal beside a commit of an earlier deployment": {func(d dep) {
			d.Status.AppliedEpoch = 9
			reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
		}, epochRefused},
		"leaving Managed": {func(d dep) { d.Spec.Source = baseline }, epochActivating},
		"leaving Managed, agent still on it": {func(d dep) {
			d.Spec.Source, d.Status.EffectiveSource = baseline, managed
		}, epochActivating},
		"handed back": {func(d dep) { d.Spec.Source, d.Status.EffectiveSource = baseline, baseline }, epochAbandoned},
		"handed back when degraded": {func(d dep) {
			reportStage(d, cometv1alpha1.ActivationStageDegraded)
			d.Spec.Source, d.Status.EffectiveSource = baseline, baseline
		}, epochAbandoned},
		"left Managed and returned": {func(d dep) { d.Spec.ManagedFromEpoch = 2 }, epochAbandoned},
	} {
		t.Run(name, func(t *testing.T) {
			m := member("element-1")
			m.commit(m.revision)
			d := m.deployment
			activate(d, revisionOf(m.element, "b"), 2, "release-1-uid")
			d.Spec.Recovery = &cometv1alpha1.Recovery{TargetRevisionRef: revisionRef(m.revision)}
			tc.change(d)
			if got := activeOutcome(d); got != tc.want {
				t.Errorf("outcome = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestStateOf(t *testing.T) {
	type (
		dep    = *cometv1alpha1.ConfigDeployment
		target = *cometv1alpha1.ReleaseTarget
	)
	for name, tc := range map[string]struct {
		change func(dep, target)
		want   targetState
	}{
		"committed before":               {func(dep, target) {}, targetCommitted},
		"committed before, reactivate":   {func(_ dep, tt target) { tt.Reactivate = true }, targetWaiting},
		"committed before, retire":       {func(_ dep, tt target) { tt.Retire = true }, targetWaiting},
		"another revision committed":     {func(_ dep, tt target) { tt.Revision = "element-1-cccccccccc" }, targetWaiting},
		"another digest committed":       {func(_ dep, tt target) { tt.ActivationDependencyDigest = "c" }, targetWaiting},
		"committed before it left":       {func(d dep, _ target) { d.Spec.ManagedFromEpoch = 1 }, targetWaiting},
		"a later epoch failed":           {func(d dep, _ target) { d.Spec.ActivationEpoch = 2 }, targetWaiting},
		"another deployment":             {func(_ dep, tt target) { tt.DeploymentUID = "old-uid" }, targetFailed},
		"promoted":                       {func(d dep, _ target) { d.Spec.ActivationEpoch, d.Spec.AuthorizationRef.UID = 2, "release-1-uid" }, targetActivating},
		"promoted, reactivate committed": {func(d dep, tt target) { d.Spec.AuthorizationRef.UID, tt.Reactivate = "release-1-uid", true }, targetCommitted},
		"promoted and failed": {func(d dep, _ target) {
			d.Spec.ActivationEpoch, d.Spec.AuthorizationRef.UID = 2, "release-1-uid"
			reportStage(d, cometv1alpha1.ActivationStageApplyFailed)
		}, targetFailed},
	} {
		t.Run(name, func(t *testing.T) {
			m := member("element-1")
			m.commit(m.revision)
			release := testRelease("release-1", 1, m)
			tc.change(m.deployment, &release.Spec.Deployments[0])
			if got := stateOf(m.deployment, release, &release.Spec.Deployments[0], []cometv1alpha1.ReleaseAuthorization{*release}); got != tc.want {
				t.Errorf("state = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestRecovered checks what clears a failed target.
func TestRecovered(t *testing.T) {
	m := member("element-1")
	release := testRelease("release-1", 1, m)
	target := &release.Spec.Deployments[0]
	d := m.deployment
	if !recovered(d, release, target) {
		t.Error("a target that was not promoted needs no recovery")
	}
	activate(d, m.revision, 1, string(release.UID))
	for _, stage := range []cometv1alpha1.ActivationStage{cometv1alpha1.ActivationStageApplyFailed, cometv1alpha1.ActivationStageDegraded} {
		reportStage(d, stage)
		if recovered(d, release, target) {
			t.Errorf("recovered at %s", stage)
		}
	}
	recreated := d.DeepCopy()
	recreated.UID = "new-uid"
	leaving := d.DeepCopy()
	leaving.Spec.Source, leaving.Status.EffectiveSource = baseline, managed
	handedBack := leaving.DeepCopy()
	handedBack.Status.EffectiveSource = baseline
	if recovered(leaving, release, target) {
		t.Error("recovered before the agent reports that the element left Managed")
	}
	if !recovered(nil, release, target) || !recovered(recreated, release, target) || !recovered(handedBack, release, target) {
		t.Error("a deployment that is gone, recreated or handed back still counts as failed")
	}
}

// TestCheckTarget breaks one thing at a time in a target that can be promoted.
func TestCheckTarget(t *testing.T) {
	type (
		rel = *cometv1alpha1.ReleaseAuthorization
		obj = *targetObjects
	)
	target := func(r rel) *cometv1alpha1.ReleaseTarget { return &r.Spec.Deployments[0] }
	pin := func(r rel, o obj, digest string) {
		o.revision.Spec.Inputs = []cometv1alpha1.RevisionInput{{Kind: "BGPNetwork", Name: "object-a", UID: "uid", Generation: 1, Digest: "digest"}}
		r.Spec.InputManifest = []cometv1alpha1.RevisionInput{{Kind: "BGPNetwork", Name: "object-a", UID: "other-uid", Generation: 2, Digest: digest}}
	}
	revoke := func(prefix string) func(rel, obj) {
		return func(_ rel, o obj) {
			o.deployment.Spec.Recovery = &cometv1alpha1.Recovery{RevokedPrefixes: []string{prefix}}
			setResources(t, o.revision, network("198.51.100.0/24"), network("192.0.2.128/25"))
		}
	}
	for name, tc := range map[string]struct {
		change func(rel, obj)
		want   string
	}{
		"valid":                     {func(rel, obj) {}, ""},
		"no deployment":             {func(_ rel, o obj) { o.deployment = nil }, cometv1alpha1.ReleaseReasonDeploymentNotFound},
		"deployment recreated":      {func(_ rel, o obj) { o.deployment.UID = "new-uid" }, cometv1alpha1.ReleaseReasonDeploymentRecreated},
		"deployment on Shadow":      {func(_ rel, o obj) { o.deployment.Spec.Source = shadow }, cometv1alpha1.ReleaseReasonDeploymentNotManaged},
		"enrollment leaves Managed": {func(_ rel, o obj) { o.enrollment.Spec.Source = baseline }, cometv1alpha1.ReleaseReasonDeploymentNotManaged},
		"deployment paused":         {func(_ rel, o obj) { o.deployment.Spec.Paused = true }, cometv1alpha1.ReleaseReasonDeploymentPaused},
		"enrollment paused":         {func(_ rel, o obj) { o.enrollment.Spec.Paused = true }, cometv1alpha1.ReleaseReasonDeploymentPaused},
		"no enrollment":             {func(_ rel, o obj) { o.enrollment = nil }, cometv1alpha1.ReleaseReasonDeploymentPaused},
		"retired":                   {func(_ rel, o obj) { o.deployment.Spec.Recovery = &cometv1alpha1.Recovery{Retired: true} }, cometv1alpha1.ReleaseReasonDeploymentRetired},
		"no element":                {func(_ rel, o obj) { o.element = nil }, cometv1alpha1.ReleaseReasonElementNotActive},
		"element being deleted":     {func(_ rel, o obj) { o.element.DeletionTimestamp = &metav1.Time{Time: time.Unix(1700000000, 0)} }, cometv1alpha1.ReleaseReasonElementNotActive},
		"element decommissioning":   {func(_ rel, o obj) { o.element.Spec.Lifecycle = cometv1alpha1.LifecycleDecommissioning }, cometv1alpha1.ReleaseReasonElementNotActive},
		"no revision":               {func(_ rel, o obj) { o.revision = nil }, cometv1alpha1.ReleaseReasonRevisionNotFound},
		"another element's":         {func(_ rel, o obj) { o.revision.Spec.Target.Name = "element-2" }, cometv1alpha1.ReleaseReasonRevisionOfAnother},
		"another serial":            {func(_ rel, o obj) { o.element.Spec.Serial = "SN0002" }, cometv1alpha1.ReleaseReasonRevisionOfAnother},
		"element recreated": {func(_ rel, o obj) {
			o.element.UID = "new-uid"
			o.revision.Spec.Target.UID = "new-uid"
		}, cometv1alpha1.ReleaseReasonRevisionOfAnother},
		"digest mismatch":            {func(r rel, _ obj) { target(r).ActivationDependencyDigest = "c" }, cometv1alpha1.ReleaseReasonDigestMismatch},
		"reactivate, never applied":  {func(r rel, _ obj) { target(r).Reactivate = true }, cometv1alpha1.ReleaseReasonNotCommitted},
		"reactivate":                 {func(r rel, o obj) { target(r).Reactivate = true; o.commit(o.revision) }, ""},
		"reactivate another":         {func(r rel, o obj) { target(r).Reactivate = true; o.commit(revisionOf(o.element, "b")) }, cometv1alpha1.ReleaseReasonNotCommitted},
		"revoked prefix":             {revoke("192.0.2.128/25"), cometv1alpha1.ReleaseReasonRevokedPrefix},
		"inside a revoked prefix":    {revoke("192.0.2.0/24"), cometv1alpha1.ReleaseReasonRevokedPrefix},
		"part of its prefix revoked": {revoke("192.0.2.128/26"), ""},
		"another prefix revoked":     {revoke("203.0.113.0/24"), ""},
		"inputs pinned":              {func(r rel, o obj) { pin(r, o, "digest") }, ""},
		"an input changed":           {func(r rel, o obj) { pin(r, o, "other") }, cometv1alpha1.ReleaseReasonInputMismatch},
		"an input not pinned": {func(r rel, o obj) {
			pin(r, o, "digest")
			o.revision.Spec.Inputs = append(o.revision.Spec.Inputs, cometv1alpha1.RevisionInput{Kind: "BGPNetwork", Name: "object-b", Digest: "digest"})
		}, cometv1alpha1.ReleaseReasonInputMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			m := member("element-1")
			release := testRelease("release-1", 1, m)
			tc.change(release, m)
			wantRefusal(t, checkTarget(release, target(release), m), tc.want)
		})
	}
}

// wantRefusal fails unless err is a targetError with this reason, or nil if the
// reason is "".
func wantRefusal(t *testing.T, err error, reason string) {
	t.Helper()
	var refused *targetError
	switch {
	case reason == "" && err != nil:
		t.Errorf("refused: %v", err)
	case reason != "" && (!errors.As(err, &refused) || refused.reason != reason):
		t.Errorf("error = %v, want %s", err, reason)
	}
}

func TestCheckManifest(t *testing.T) {
	m := member("element-1")
	release := testRelease("release-1", 1, m)
	m.revision.Spec.Inputs = []cometv1alpha1.RevisionInput{{Kind: "VLAN", Name: "a", Digest: "digest"}}
	release.Spec.InputManifest = m.revision.Spec.Inputs
	revisions := []*cometv1alpha1.ConfigRevision{m.revision}
	wantRefusal(t, checkManifest(release, revisions), "")
	release.Spec.InputManifest = append(slices.Clone(m.revision.Spec.Inputs), cometv1alpha1.RevisionInput{Kind: "VLAN", Name: "b", Digest: "digest"})
	wantRefusal(t, checkManifest(release, revisions), cometv1alpha1.ReleaseReasonInputMismatch)
}

// TestHeldRevision checks when a release decides a deployment's candidate.
func TestHeldRevision(t *testing.T) {
	type (
		rel = *cometv1alpha1.ReleaseAuthorization
		dep = *cometv1alpha1.ConfigDeployment
	)
	for name, tc := range map[string]struct {
		change func(rel, dep)
		held   bool
	}{
		"started":   {func(rel, dep) {}, true},
		"unknown":   {func(r rel, _ dep) { r.Status.Phase = cometv1alpha1.ReleasePhaseUnknown }, true},
		"pending":   {func(r rel, _ dep) { r.Status.Phase = cometv1alpha1.ReleasePhasePending }, false},
		"failed":    {func(r rel, _ dep) { r.Status.Phase = cometv1alpha1.ReleasePhaseFailed }, false},
		"completed": {func(r rel, _ dep) { r.Status.Phase = cometv1alpha1.ReleasePhaseCompleted }, false},
		"emergency withdrawal": {
			func(r rel, _ dep) { r.Spec.Type = cometv1alpha1.ReleaseTypeEmergencyWithdrawal }, true,
		},
		"drift restore":        {func(r rel, _ dep) { r.Spec.Type = cometv1alpha1.ReleaseTypeDriftRestore }, false},
		"another deployment":   {func(_ rel, d dep) { d.Name = "element-2" }, false},
		"deployment recreated": {func(_ rel, d dep) { d.UID = "new-uid" }, false},
		"refused, not recorded yet": {func(r rel, d dep) {
			activate(d, oldRevision(d.Namespace, "a"), 1, string(r.UID))
			reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
		}, true},
		"committed": {func(r rel, d dep) {
			activate(d, oldRevision(d.Namespace, "a"), 1, string(r.UID))
			applied(d)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			m := member("element-1")
			release := testRelease("release-1", 1, m)
			release.Status.Phase = cometv1alpha1.ReleasePhaseStarted
			tc.change(release, m.deployment)
			want := ""
			if tc.held {
				want = m.revision.Name
			}
			if got := heldRevision(m.deployment, []cometv1alpha1.ReleaseAuthorization{*release}); got != want {
				t.Errorf("held = %q, want %q", got, want)
			}
		})
	}
}

// TestCheckSequence checks which releases a deployment's release sequence
// refuses. The release has sequence 5 and started at the second second.
func TestCheckSequence(t *testing.T) {
	at := func(s int64) *metav1.Time { return &metav1.Time{Time: time.Unix(s, 0)} }
	withdrawal := func(started int64) *cometv1alpha1.ReleaseAuthorization {
		w := testRelease("withdrawal-1", 7, member("element-1"))
		w.Spec.Type = cometv1alpha1.ReleaseTypeEmergencyWithdrawal
		w.Status.Phase, w.Status.StartedAt = cometv1alpha1.ReleasePhaseFailed, at(started)
		return w
	}
	underWithdrawal := func(d *cometv1alpha1.ConfigDeployment, _ *cometv1alpha1.ReleaseAuthorization) {
		d.Spec.AuthorizationRef = &cometv1alpha1.ObjectIdentity{Name: "withdrawal-1", UID: "withdrawal-1-uid"}
	}
	for name, tc := range map[string]struct {
		stored         int64
		change         func(*cometv1alpha1.ConfigDeployment, *cometv1alpha1.ReleaseAuthorization)
		authorizations []cometv1alpha1.ReleaseAuthorization
		refused        bool
	}{
		"none stored": {},
		"lower":       {stored: 4},
		"the same":    {stored: 5, refused: true},
		"higher":      {stored: 6, refused: true},
		"pending, under a higher withdrawal": {
			stored: 7, change: func(d *cometv1alpha1.ConfigDeployment, r *cometv1alpha1.ReleaseAuthorization) {
				underWithdrawal(d, r)
				r.Status.Phase, r.Status.StartedAt = cometv1alpha1.ReleasePhasePending, nil
			},
			authorizations: []cometv1alpha1.ReleaseAuthorization{*withdrawal(3)}, refused: true,
		},
		"this release made the last promotion": {
			stored: 5, change: func(d *cometv1alpha1.ConfigDeployment, r *cometv1alpha1.ReleaseAuthorization) {
				d.Spec.AuthorizationRef = &cometv1alpha1.ObjectIdentity{Name: r.Name, UID: string(r.UID)}
			},
		},
		"a withdrawal that started later made it": {
			stored: 7, change: underWithdrawal, authorizations: []cometv1alpha1.ReleaseAuthorization{*withdrawal(3)},
		},
		"a withdrawal that started earlier made it": {
			stored: 7, change: underWithdrawal, authorizations: []cometv1alpha1.ReleaseAuthorization{*withdrawal(1)}, refused: true,
		},
		"the withdrawal that made it is deleted": {stored: 7, change: underWithdrawal, refused: true},
		"an emergency withdrawal": {
			stored: 9, change: func(_ *cometv1alpha1.ConfigDeployment, r *cometv1alpha1.ReleaseAuthorization) {
				r.Spec.Type = cometv1alpha1.ReleaseTypeEmergencyWithdrawal
			},
		},
		"a drift restore": {
			stored: 9, change: func(_ *cometv1alpha1.ConfigDeployment, r *cometv1alpha1.ReleaseAuthorization) {
				r.Spec.Type = cometv1alpha1.ReleaseTypeDriftRestore
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := member("element-1")
			release := testRelease("release-1", 5, m)
			release.Status.Phase, release.Status.StartedAt = cometv1alpha1.ReleasePhaseStarted, at(2)
			d := m.deployment
			d.Spec.ReleaseSequence = tc.stored
			if tc.change != nil {
				tc.change(d, release)
			}
			err := checkSequence(d, release, tc.authorizations)
			var refused *targetError
			switch {
			case !tc.refused && err != nil:
				t.Fatalf("checkSequence = %v, want nil", err)
			case tc.refused && !errors.As(err, &refused):
				t.Fatalf("checkSequence = %v, want a targetError", err)
			case tc.refused && (refused.reason != cometv1alpha1.ReleaseReasonSuperseded || !strings.Contains(refused.message, fmt.Sprintf("sequence %d, at or above this release's 5", tc.stored))):
				t.Errorf("refusal = %+v, want Superseded naming both sequences", refused)
			}
		})
	}
}

// TestDescribeFailure checks that a refused epoch and one the agent never sent
// are told apart in the release's message.
func TestDescribeFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		report func(*cometv1alpha1.ConfigDeployment)
		want   string
	}{
		"refused": {func(d *cometv1alpha1.ConfigDeployment) {
			reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
		}, "epoch 2 of deployment element-1 was refused by the agent"},
		"never sent": {reportNotSent, "epoch 2 of deployment element-1 ended before the agent sent it, so the element did not change"},
		"degraded":   {func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageDegraded) }, "epoch 2 of deployment element-1 failed"},
	} {
		t.Run(name, func(t *testing.T) {
			m := member("element-1")
			m.commit(m.revision)
			d := m.deployment
			activate(d, revisionOf(m.element, "b"), 2, "release-1-uid")
			tc.report(d)
			target := &cometv1alpha1.ReleaseTarget{Deployment: d.Name, DeploymentUID: string(d.UID)}
			if got := describeFailure(d, target); got != tc.want {
				t.Errorf("describeFailure = %q, want %q", got, tc.want)
			}
		})
	}
}
