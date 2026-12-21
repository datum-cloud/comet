// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// TestWithdrawals runs the whole controller, with the test as the deployment
// repo and the agent.
func TestWithdrawals(t *testing.T) {
	env := startController(t)

	for name, test := range map[string]func(*testing.T, *fixture){
		"beside a release": testWithdrawalBesideRelease,
		"second waits":     testSecondWithdrawal,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, env)
			f.platform(t, "router-os-1")
			f.declare(t, "router-os-1", testDeclaration("BGPNetwork.spec"))
			f.policy(t)
			test(t, f)
		})
	}
}

// withdrawalOf returns an EmergencyWithdrawal of the prefix with the
// deployments' candidates.
func (f *fixture) withdrawalOf(t *testing.T, name string, sequence int64, elements ...string) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	w := f.releaseOf(t, name, sequence, elements...)
	w.Spec.Type, w.Spec.WithdrawnPrefixes = cometv1alpha1.ReleaseTypeEmergencyWithdrawal, []string{withdrawnPrefix}

	return w
}

// testWithdrawalBesideRelease withdraws a prefix at element-1, which the
// release has finished with, while the release is on element-2.
func testWithdrawalBesideRelease(t *testing.T, f *fixture) {
	n := &cometv1alpha1.BGPNetwork{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "element-1-network"},
		Spec: cometv1alpha1.BGPNetworkSpec{
			NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: "element-1"}, AddressFamily: "ipv4",
			Prefixes: []cometv1alpha1.IPPrefix{withdrawnPrefix, keptPrefix},
		},
	}
	if err := f.Create(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	f.member(t, "element-1")
	f.member(t, "element-2")
	release := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1", "element-2"))
	f.waitEpoch(t, "element-1", 1)
	f.report(t, "element-1", applied)
	f.waitEpoch(t, "element-2", 1)

	before := candidateName(f.deploymentOf(t, "element-1"))
	f.patch(t, n, func() { n.Spec.Prefixes = []cometv1alpha1.IPPrefix{keptPrefix} })
	d := f.waitDeploymentOf(t, "element-1", "a new candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != before })
	withdrawn := candidateName(d)
	f.stageOn(t, "element-1", withdrawn, cometv1alpha1.ChangeClassNonDisruptive)
	withdrawal := f.authorize(t, f.withdrawalOf(t, "withdrawal-1", 2, "element-1"))
	f.waitRelease(t, withdrawal, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForActivation)
	f.wantEpoch(t, "element-1", 1)
	f.waitRelease(t, release, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonPromoting)

	f.report(t, "element-2", applied)
	d = f.waitEpoch(t, "element-1", 2)
	if r := d.Spec.Recovery; d.Spec.AuthorizationRef.UID != string(withdrawal.UID) || activeRevision(d) != withdrawn ||
		r == nil || r.TargetRevisionRef != nil || !slices.Equal(r.RevokedPrefixes, []string{withdrawnPrefix}) {
		t.Errorf("spec = %+v, recovery = %+v, want the withdrawal's revision, no recovery target and %s revoked", d.Spec, r, withdrawnPrefix)
	}
	f.report(t, "element-1", applied)
	f.waitRelease(t, withdrawal, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.waitRelease(t, release, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.wantEpoch(t, "element-1", 2)

	// The prefix cannot come back with a later release.
	f.patch(t, n, func() { n.Spec.Prefixes = []cometv1alpha1.IPPrefix{withdrawnPrefix, keptPrefix} })
	f.waitDeploymentOf(t, "element-1", "the first candidate again", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) == before })
	f.waitRelease(t, f.authorize(t, f.releaseOf(t, "release-3", 3, "element-1")), cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonRevokedPrefix)
}

// testSecondWithdrawal also deletes a withdrawal in each state.
func testSecondWithdrawal(t *testing.T, f *fixture) {
	f.member(t, "element-1")
	release := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1"))
	f.waitEpoch(t, "element-1", 1)
	f.report(t, "element-1", applied)
	f.waitRelease(t, release, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	staged := f.deploymentOf(t, "element-1").Status.Staged
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { d.Status.Staged = nil })
	first := f.authorize(t, f.withdrawalOf(t, "withdrawal-1", 2, "element-1"))
	f.waitRelease(t, first, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForStaging)
	second := f.authorize(t, f.withdrawalOf(t, "withdrawal-2", 3, "element-1"))
	f.waitRelease(t, second, cometv1alpha1.ReleasePhasePending, cometv1alpha1.ReleaseReasonWaitingForRelease)
	third := f.authorize(t, f.withdrawalOf(t, "withdrawal-3", 4, "element-1"))
	f.waitRelease(t, third, cometv1alpha1.ReleasePhasePending, cometv1alpha1.ReleaseReasonWaitingForRelease)
	wantRefused(t, "delete of a started withdrawal", f.clients[deploymentRepo], func(c client.Client) error {
		return c.Delete(t.Context(), first.DeepCopy())
	}, "is Started; it can be deleted once")
	f.remove(t, third)

	f.stageOn(t, "element-1", staged.Revision, cometv1alpha1.ChangeClassNoChange)
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", applied)
	f.waitRelease(t, first, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.waitRelease(t, second, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForStaging)
	f.remove(t, first)
}
