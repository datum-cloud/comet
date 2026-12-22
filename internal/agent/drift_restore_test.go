// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"bytes"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/revisions"
)

// standing creates a DriftRestore authorization that selects deployments by
// name.
func (f *stagingFixture) standing(t *testing.T, name string, deployments ...string) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	a := &cometv1alpha1.ReleaseAuthorization{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.key.Namespace, Name: name},
		Spec: cometv1alpha1.ReleaseAuthorizationSpec{
			Type: cometv1alpha1.ReleaseTypeDriftRestore, ReleaseID: name, Sequence: 1,
			DeploymentSelector: &cometv1alpha1.DeploymentSelector{Names: deployments},
		},
	}
	if err := f.Create(t.Context(), a); err != nil {
		t.Fatal(err)
	}

	return a
}

// driftWithLoopback changes an owned leaf by hand and adds a loopback, waits
// for the drift, and returns the rendered digest of the committed revision
// staged against the element as it is now.
func driftWithLoopback(t *testing.T, f *stagingFixture, revision, renderedBefore string) string {
	t.Helper()
	f.setLeaf(t, descriptionPath, "changed by hand")
	f.changeOutOfBand(t, lo0Path, `{"name": "lo0", "config": {"name": "lo0", "type": "iana-if-type:softwareLoopback", "description": "added by hand"}}`)
	f.waitDrifted(t, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonOutOfBandChange)
	var rendered string
	until(t, "the committed revision is staged against the drifted element", func() bool {
		d := f.deployment(t)
		s := d.Status.Staged
		if s == nil || s.Revision != revision || d.Status.ObservedGeneration != d.Generation || stagedCondition(d).Status != metav1.ConditionTrue {
			return false
		}
		rendered = s.RenderedDigest

		// The rendered digest covers the interfaces the element has, so the
		// loopback changes it.
		return rendered != renderedBefore && s.Class != cometv1alpha1.ChangeClassNoChange
	})

	return rendered
}

// restorePromotion is the next epoch as comet-controller writes it for a
// drift restore: no recovery target.
type restorePromotion struct {
	revision, digest, rendered string
	authorization              cometv1alpha1.ObjectIdentity
}

func (f *stagingFixture) promoteRestore(t *testing.T, p restorePromotion) int64 {
	t.Helper()
	settings := healthSettings
	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) {
		s.ActivationEpoch++
		s.ActiveRevisionRef = &cometv1alpha1.RolloutObjectReference{Name: p.revision}
		s.ActivationDependencyDigest, s.RenderedDigest = p.digest, p.rendered
		s.AuthorizationRef = &p.authorization
		s.Activation = &settings
		s.Recovery = nil
	})

	return f.deployment(t).Spec.ActivationEpoch
}

// TestDriftRestore runs an agent that applies against one API server, fake
// targets and the reference provider. Each case has its own element, which
// has committed one revision and then drifted.
func TestDriftRestore(t *testing.T) {
	env := newRecoverEnv(t, false)
	env.start(t)

	t.Run("restores-the-committed-revision", func(t *testing.T) {
		f := recoverElement(t, env, "restored")
		revA, renderedA := commitFirst(t, env, f)
		f.waitInSync(t)
		committedTree := f.target.TreeJSON()
		rendered := driftWithLoopback(t, f, revA, renderedA)
		if tree := string(f.target.TreeJSON()); !strings.Contains(tree, `"lo0"`) || !strings.Contains(tree, "changed by hand") {
			t.Fatalf("the element does not hold the drift: %s", tree)
		}

		a := f.standing(t, "restored-standing", f.key.Name)
		epoch := f.promoteRestore(t, restorePromotion{revision: revA, digest: digestOf(revA), rendered: rendered, authorization: identity(a)})
		env.waitWindow(t, f, epoch)
		env.clock.Step(stabilization * time.Second)
		f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)

		// One Set for the first commit, and one for the restore.
		wantSets(t, f, 2)
		if tree := f.target.TreeJSON(); !bytes.Equal(tree, committedTree) {
			t.Errorf("the element after the restore:\n%s\nwant it as the committed revision left it:\n%s", tree, committedTree)
		}
		f.waitInSync(t)
		if c := f.journal(t).Spec.Committed; c == nil || c.Epoch != epoch || c.Revision != revA {
			t.Errorf("journal commit = %+v, want epoch %d of %s", c, epoch, revA)
		}
		f.wantNotDegraded(t)
	})

	for _, tc := range []struct {
		name string
		// change makes the promotion one that the authorization does not
		// permit. revB is another revision of the element, which is staged.
		change func(t *testing.T, f *stagingFixture, p *restorePromotion, revB, renderedA string)
		reason string
		says   string
	}{
		{
			name: "another-revision",
			change: func(t *testing.T, f *stagingFixture, p *restorePromotion, revB, _ string) {
				p.revision, p.digest, p.rendered = revB, digestOf(revB), f.stage(t, revB)
			},
			reason: cometv1alpha1.DeploymentReasonPromotionRefused, says: "permits only the committed revision",
		},
		{
			name: "another-dependency-digest",
			change: func(_ *testing.T, _ *stagingFixture, p *restorePromotion, revB, _ string) {
				// The schema ties a revision's name to the first digits of
				// its digest, so only the rest can differ.
				p.digest = p.digest[:revisions.NameDigits] + digestOf(revB)[revisions.NameDigits:]
			},
			reason: cometv1alpha1.DeploymentReasonPromotionRefused, says: "permits only the committed revision",
		},
		{
			name: "stale-rendered-digest",
			change: func(_ *testing.T, _ *stagingFixture, p *restorePromotion, _, renderedA string) {
				// Staged before the loopback was added.
				p.rendered = renderedA
			},
			reason: cometv1alpha1.DeploymentReasonDigestMismatch, says: "rendered",
		},
		{
			name: "authorization-with-another-uid",
			change: func(_ *testing.T, _ *stagingFixture, p *restorePromotion, _, _ string) {
				p.authorization.UID = "another-uid"
			},
			reason: cometv1alpha1.DeploymentReasonPromotionRefused, says: "has UID",
		},
		{
			name: "selector-does-not-match",
			change: func(t *testing.T, f *stagingFixture, p *restorePromotion, _, _ string) {
				p.authorization = identity(f.standing(t, f.key.Name+"-elsewhere", "another-deployment"))
			},
			reason: cometv1alpha1.DeploymentReasonPromotionRefused, says: "does not select the deployment",
		},
	} {
		t.Run("refuses-"+tc.name, func(t *testing.T) {
			f := recoverElement(t, env, tc.name)
			revA, renderedA := commitFirst(t, env, f)
			f.waitInSync(t)
			revB := f.applyRevision(t, 9100, bgpIntent()...)
			rendered := driftWithLoopback(t, f, revA, renderedA)
			drifted := f.target.TreeJSON()

			a := f.standing(t, f.key.Name+"-standing", f.key.Name)
			p := restorePromotion{revision: revA, digest: digestOf(revA), rendered: rendered, authorization: identity(a)}
			tc.change(t, f, &p, revB, renderedA)
			epoch := f.promoteRestore(t, p)

			d := f.waitAccepted(t, tc.reason)
			if c := acceptedCondition(d); c.Status != metav1.ConditionFalse || !strings.Contains(c.Message, tc.says) {
				t.Errorf("Accepted = %+v, want False and a message that says %q", c, tc.says)
			}
			// Final: the journal records the refusal, and the epoch is spent.
			if j := f.journal(t).Spec; j.Refused == nil || j.Refused.Epoch != epoch || j.Refused.Reason != tc.reason || j.HighWater != epoch {
				t.Errorf("journal = %+v, want epoch %d refused with %s", j, epoch, tc.reason)
			}
			stays(t, "the element gets no Set for the refused restore", func() bool { return len(f.target.SetRequests()) == 1 })
			if tree := f.target.TreeJSON(); !bytes.Equal(tree, drifted) {
				t.Errorf("the element changed under a refused restore:\n%s\nwant\n%s", tree, drifted)
			}
		})
	}
}
