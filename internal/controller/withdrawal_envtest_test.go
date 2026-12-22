// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// TestWithdrawals runs the whole controller, with the test as the deployment
// repo and the agent.
func TestWithdrawals(t *testing.T) {
	env := startController(t)

	for name, test := range map[string]func(*testing.T, *fixture){
		"beside a release":   testWithdrawalBesideRelease,
		"second waits":       testSecondWithdrawal,
		"after a failed one": testWithdrawalAfterFailedOne,
		"unreleased change":  testWithdrawalWithUnreleasedChange,
		"lower sequence":     testLowerWithdrawal,
		"restore":            testRestore,
		"lift only":          testLiftOnly,
		"deleted withdrawal": testRestoreAfterDeletedWithdrawal,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, env)
			f.platform(t, "router-os-1")
			f.declare(t, "router-os-1", testDeclaration("BGPNetwork.spec", "VLAN.spec"))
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

// testWithdrawalAfterFailedOne has a withdrawal fail on its first target. The
// next one, which waited for it, withdraws the prefix at the second.
func testWithdrawalAfterFailedOne(t *testing.T, f *fixture) {
	f.member(t, "element-1")
	f.member(t, "element-2")
	release := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1", "element-2"))
	for _, element := range []string{"element-1", "element-2"} {
		f.waitEpoch(t, element, 1)
		f.report(t, element, applied)
	}
	f.waitRelease(t, release, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	// The promotion changed the generation that the revision was staged for.
	for _, element := range []string{"element-1", "element-2"} {
		f.stageOn(t, element, candidateName(f.deploymentOf(t, element)), cometv1alpha1.ChangeClassNoChange)
	}

	first := f.authorize(t, f.withdrawalOf(t, "withdrawal-1", 2, "element-1", "element-2"))
	f.waitEpoch(t, "element-1", 2)
	second := f.authorize(t, f.withdrawalOf(t, "withdrawal-2", 3, "element-2"))
	f.waitRelease(t, second, cometv1alpha1.ReleasePhasePending, cometv1alpha1.ReleaseReasonWaitingForRelease)
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { reportStage(d, cometv1alpha1.ActivationStageDegraded) })
	if got := f.waitRelease(t, first, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonTargetFailed); got.Status.RecoveryVerified {
		t.Error("recovery is verified on a Degraded element")
	}
	f.waitEpoch(t, "element-2", 2)
	f.report(t, "element-2", applied)
	f.waitRelease(t, second, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	third := f.authorize(t, f.withdrawalOf(t, "withdrawal-3", 4, "element-1"))
	f.waitRelease(t, third, cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonDeploymentDegraded)
}

// testWithdrawalWithUnreleasedChange follows the steps in
// docs/design.md#unreleased-changes on revisions that the controller builds: a
// release that renames a VLAN has not reached element-2, whose intent already
// holds the new name.
func testWithdrawalWithUnreleasedChange(t *testing.T, f *fixture) {
	vlans := map[string]*cometv1alpha1.VLAN{}
	for _, element := range []string{"element-1", "element-2"} {
		vlans[element] = &cometv1alpha1.VLAN{
			ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: element + "-vlan"},
			Spec:       cometv1alpha1.VLANSpec{NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: element}, VLANID: 10, Name: "old"},
		}
		if err := f.Create(t.Context(), vlans[element]); err != nil {
			t.Fatal(err)
		}
	}
	vlan := vlans["element-2"]
	n := &cometv1alpha1.BGPNetwork{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "element-2-network"},
		Spec: cometv1alpha1.BGPNetworkSpec{
			NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: "element-2"}, AddressFamily: "ipv4",
			Prefixes: []cometv1alpha1.IPPrefix{withdrawnPrefix, keptPrefix},
		},
	}
	if err := f.Create(t.Context(), n); err != nil {
		t.Fatal(err)
	}
	f.member(t, "element-1")
	f.member(t, "element-2")
	first := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1", "element-2"))
	for _, element := range []string{"element-1", "element-2"} {
		f.waitEpoch(t, element, 1)
		f.report(t, element, applied)
	}
	f.waitRelease(t, first, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	for _, element := range []string{"element-1", "element-2"} {
		before := candidateName(f.deploymentOf(t, element))
		f.patch(t, vlans[element], func() { vlans[element].Spec.Name = "new" })
		d := f.waitDeploymentOf(t, element, "a new candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != before })
		f.stageOn(t, element, candidateName(d), cometv1alpha1.ChangeClassNonDisruptive)
	}
	release := f.authorize(t, f.releaseOf(t, "release-2", 2, "element-1", "element-2"))
	f.waitEpoch(t, "element-1", 2)

	// Taking out the prefix alone leaves the new name in.
	mixed := f.newRevision(t, "element-2", func() {
		f.patch(t, n, func() { n.Spec.Prefixes = []cometv1alpha1.IPPrefix{keptPrefix} })
	})
	refused := f.waitRelease(t, f.authorize(t, f.withdrawalTo(t, "withdrawal-1", 3, mixed)), cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonNotOnlyWithdrawal)
	message := meta.FindStatusCondition(refused.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing).Message
	for _, part := range []string{"changes VLAN element-2-vlan", "the element's intent probably holds a change that is not committed there"} {
		if !strings.Contains(message, part) {
			t.Errorf("message = %q, want it to contain %q", message, part)
		}
	}

	// The committed configuration without the prefix.
	reverted := f.newRevision(t, "element-2", func() {
		f.patch(t, vlan, func() { vlan.Spec.Name = "old" })
	})
	withdrawal := f.authorize(t, f.withdrawalTo(t, "withdrawal-2", 4, reverted))
	f.waitDeploymentOf(t, "element-2", "the withdrawal's candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) == reverted.Name })
	f.stageOn(t, "element-2", reverted.Name, cometv1alpha1.ChangeClassNonDisruptive)

	// The unreleased name goes back while the withdrawal is under way.
	restored := f.newRevision(t, "element-2", func() {
		f.patch(t, vlan, func() { vlan.Spec.Name = "new" })
	})
	f.wantEpoch(t, "element-2", 1)
	f.report(t, "element-1", applied)
	if d := f.waitEpoch(t, "element-2", 2); activeRevision(d) != reverted.Name {
		t.Fatalf("active revision = %s, want %s", activeRevision(d), reverted.Name)
	}
	f.report(t, "element-2", applied)
	f.waitRelease(t, withdrawal, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	// The withdrawal's higher sequence does not stop the release at element-2.
	f.wantSequence(t, "element-1", 2)
	f.wantSequence(t, "element-2", 4)

	// The release ends without its change at element-2, and the next one
	// brings it there.
	got := f.waitRelease(t, release, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	message = meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing).Message
	if want := "1 of 2 targets committed; left to an emergency withdrawal: element-2"; message != want {
		t.Errorf("message = %q, want %q", message, want)
	}
	f.wantEpoch(t, "element-2", 2)
	f.waitDeploymentOf(t, "element-2", "the restored intent as candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) == restored.Name })
	f.stageOn(t, "element-2", restored.Name, cometv1alpha1.ChangeClassNonDisruptive)
	next := f.authorize(t, f.releaseOf(t, "release-5", 5, "element-2"))
	f.waitEpoch(t, "element-2", 3)
	f.report(t, "element-2", applied)
	f.waitRelease(t, next, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.wantSequence(t, "element-2", 5)
}

// withdrawAt has a release commit a revision of element-1 that originates
// withdrawnPrefix and keptPrefix, then a withdrawal commit one without
// withdrawnPrefix. It returns the element's network and the first revision.
func withdrawAt(t *testing.T, f *fixture) (*cometv1alpha1.BGPNetwork, string) {
	t.Helper()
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
	release := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1"))
	f.waitEpoch(t, "element-1", 1)
	f.report(t, "element-1", applied)
	f.waitRelease(t, release, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	first := candidateName(f.deploymentOf(t, "element-1"))
	f.patch(t, n, func() { n.Spec.Prefixes = []cometv1alpha1.IPPrefix{keptPrefix} })
	d := f.waitDeploymentOf(t, "element-1", "a new candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != first })
	f.stageOn(t, "element-1", candidateName(d), cometv1alpha1.ChangeClassNonDisruptive)
	withdrawal := f.authorize(t, f.withdrawalOf(t, "withdrawal-2", 2, "element-1"))
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", applied)
	f.waitRelease(t, withdrawal, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	if r := f.deploymentOf(t, "element-1").Spec.Recovery; r == nil || !slices.Equal(r.RevokedPrefixes, []string{withdrawnPrefix}) {
		t.Fatalf("recovery = %+v, want %s revoked", r, withdrawnPrefix)
	}

	return n, first
}

// wantNothingRevoked fails unless the deployment has no revoked prefix.
func wantNothingRevoked(t *testing.T, d *cometv1alpha1.ConfigDeployment) {
	t.Helper()
	if r := d.Spec.Recovery; r != nil && len(r.RevokedPrefixes) > 0 {
		t.Errorf("revoked prefixes = %v at epoch %d, want none", r.RevokedPrefixes, d.Spec.ActivationEpoch)
	}
}

// testRestore announces a withdrawn prefix again: a release that originates it
// is refused until it restores the prefix, and a later release needs nothing.
func testRestore(t *testing.T, f *fixture) {
	n, first := withdrawAt(t, f)

	f.patch(t, n, func() { n.Spec.Prefixes = []cometv1alpha1.IPPrefix{withdrawnPrefix, keptPrefix} })
	f.waitDeploymentOf(t, "element-1", "the first candidate again", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) == first })
	f.waitRelease(t, f.authorize(t, f.releaseOf(t, "release-3", 3, "element-1")), cometv1alpha1.ReleasePhaseCancelled, cometv1alpha1.ReleaseReasonRevokedPrefix)

	f.stageOn(t, "element-1", first, cometv1alpha1.ChangeClassNonDisruptive)
	restoring := f.releaseOf(t, "release-4", 4, "element-1")
	restoring.Spec.RestoredPrefixes = []string{withdrawnPrefix}
	restoring = f.authorize(t, restoring)
	d := f.waitEpoch(t, "element-1", 3)
	if activeRevision(d) != first || d.Spec.AuthorizationRef.UID != string(restoring.UID) {
		t.Errorf("active revision = %s under %s, want %s under %s", activeRevision(d), d.Spec.AuthorizationRef.Name, first, restoring.Name)
	}
	wantNothingRevoked(t, d)
	f.report(t, "element-1", applied)
	f.waitRelease(t, restoring, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	// A later release that originates the prefix names nothing.
	before := candidateName(f.deploymentOf(t, "element-1"))
	f.patch(t, n, func() { n.Spec.Prefixes = []cometv1alpha1.IPPrefix{withdrawnPrefix, keptPrefix, "203.0.113.0/24"} })
	d = f.waitDeploymentOf(t, "element-1", "a new candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != before })
	f.stageOn(t, "element-1", candidateName(d), cometv1alpha1.ChangeClassNonDisruptive)
	later := f.authorize(t, f.releaseOf(t, "release-5", 5, "element-1"))
	f.waitEpoch(t, "element-1", 4)
	f.report(t, "element-1", applied)
	f.waitRelease(t, later, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
}

// testLiftOnly lifts a revoked prefix under a release of the revision the
// deployment has committed, which gets a new epoch for it.
func testLiftOnly(t *testing.T, f *fixture) {
	withdrawAt(t, f)
	// The withdrawal's promotion changed the generation its revision was
	// staged for.
	current := candidateName(f.deploymentOf(t, "element-1"))
	f.stageOn(t, "element-1", current, cometv1alpha1.ChangeClassNoChange)
	lift := f.releaseOf(t, "release-3", 3, "element-1")
	lift.Spec.RestoredPrefixes = []string{withdrawnPrefix}
	lift = f.authorize(t, lift)
	d := f.waitEpoch(t, "element-1", 3)
	if activeRevision(d) != current {
		t.Errorf("active revision = %s, want the committed %s", activeRevision(d), current)
	}
	wantNothingRevoked(t, d)
	f.report(t, "element-1", applied)
	f.waitRelease(t, lift, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
}

// testRestoreAfterDeletedWithdrawal follows the sequence in the review of the
// restore: release R restores the prefix at element-1 and element-2. A
// withdrawal that starts after R withdraws the prefix again at element-2,
// commits there and is deleted. R reaches element-2 and is refused, because
// element-2 records that it revoked the prefix after R started.
func testRestoreAfterDeletedWithdrawal(t *testing.T, f *fixture) {
	elements := []string{"element-1", "element-2"}
	networks := map[string]*cometv1alpha1.BGPNetwork{}
	for _, element := range elements {
		networks[element] = &cometv1alpha1.BGPNetwork{
			ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: element + "-network"},
			Spec: cometv1alpha1.BGPNetworkSpec{
				NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: element}, AddressFamily: "ipv4",
				Prefixes: []cometv1alpha1.IPPrefix{withdrawnPrefix, keptPrefix},
			},
		}
		if err := f.Create(t.Context(), networks[element]); err != nil {
			t.Fatal(err)
		}
		f.member(t, element)
	}
	first := f.authorize(t, f.releaseOf(t, "release-1", 1, elements...))
	for _, element := range elements {
		f.waitEpoch(t, element, 1)
		f.report(t, element, applied)
	}
	f.waitRelease(t, first, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	// The prefix is withdrawn at both, at epoch 2.
	originating, withdrawn := map[string]string{}, map[string]string{}
	for _, element := range elements {
		n := networks[element]
		originating[element] = candidateName(f.deploymentOf(t, element))
		f.patch(t, n, func() { n.Spec.Prefixes = []cometv1alpha1.IPPrefix{keptPrefix} })
		d := f.waitDeploymentOf(t, element, "a new candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != originating[element] })
		withdrawn[element] = candidateName(d)
		f.stageOn(t, element, withdrawn[element], cometv1alpha1.ChangeClassNonDisruptive)
	}
	earlier := f.authorize(t, f.withdrawalOf(t, "withdrawal-2", 2, elements...))
	for _, element := range elements {
		f.waitEpoch(t, element, 2)
		f.report(t, element, applied)
	}
	f.waitRelease(t, earlier, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	// R restores it at both. It starts, and is still working through
	// element-1, whose agent has not staged R's revision yet.
	for _, element := range elements {
		n := networks[element]
		f.patch(t, n, func() { n.Spec.Prefixes = []cometv1alpha1.IPPrefix{withdrawnPrefix, keptPrefix} })
		f.waitDeploymentOf(t, element, "the originating candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) == originating[element] })
	}
	restoring := f.releaseOf(t, "release-4", 4, elements...)
	restoring.Spec.RestoredPrefixes = []string{withdrawnPrefix}
	restoring = f.authorize(t, restoring)
	started := f.waitRelease(t, restoring, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForStaging)
	if want := []cometv1alpha1.StartEpoch{{Deployment: "element-1", Epoch: 2}, {Deployment: "element-2", Epoch: 2}}; !slices.Equal(started.Status.StartEpochs, want) {
		t.Errorf("start epochs = %+v, want %+v", started.Status.StartEpochs, want)
	}

	// W starts after R, withdraws the prefix again at element-2, commits there
	// and is deleted.
	var committedRevision cometv1alpha1.ConfigRevision
	if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: withdrawn["element-2"]}, &committedRevision); err != nil {
		t.Fatal(err)
	}
	// Its sequence is below R's, so the sequence check alone would let R
	// promote element-2 again.
	later := f.authorize(t, f.withdrawalTo(t, "withdrawal-3", 3, &committedRevision))
	f.waitDeploymentOf(t, "element-2", "the withdrawal's candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) == committedRevision.Name })
	f.stageOn(t, "element-2", committedRevision.Name, cometv1alpha1.ChangeClassNoChange)
	d := f.waitEpoch(t, "element-2", 3)
	if r := d.Spec.Recovery; r == nil || !slices.Equal(r.Revocations, []cometv1alpha1.Revocation{{Prefix: withdrawnPrefix, Epoch: 3}}) {
		t.Errorf("recovery of element-2 = %+v, want %s revoked at epoch 3", r, withdrawnPrefix)
	}
	f.report(t, "element-2", applied)
	f.waitRelease(t, later, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	// R finishes element-1. The order is fixed: element-1 reaches epoch 3
	// while W still exists, W is deleted, and only then does element-1 commit.
	// R reads W live, so once W is gone it refuses element-2's domain at
	// start, whether element-1 is still activating or has committed by then.
	// Element-1's domain of one keeps its commit, because the failure is
	// element-2's, and R fails once it is over. Deleted before element-1
	// reaches epoch 3, W leaves R with no domain in progress, so R fails
	// before element-1 is promoted. Deleted after element-1 commits, W can
	// leave element-2's domain completed as superseded, and R ends Completed.
	f.stageOn(t, "element-1", originating["element-1"], cometv1alpha1.ChangeClassNonDisruptive)
	f.waitEpoch(t, "element-1", 3)
	f.remove(t, later)
	f.report(t, "element-1", applied)

	// R reaches element-2 with W gone, and does not lift the prefix there.
	f.waitDeploymentOf(t, "element-2", "the originating candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) == originating["element-2"] })
	f.stageOn(t, "element-2", originating["element-2"], cometv1alpha1.ChangeClassNonDisruptive)
	f.waitRelease(t, restoring, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonPrefixWithdrawnSince)
	f.wantEpoch(t, "element-2", 3)
	if r := f.deploymentOf(t, "element-2").Spec.Recovery; r == nil || !slices.Equal(r.RevokedPrefixes, []string{withdrawnPrefix}) {
		t.Errorf("recovery of element-2 = %+v, want %s still revoked", r, withdrawnPrefix)
	}
}

// newRevision changes the element's intent and returns the revision that the
// controller builds from it.
func (f *fixture) newRevision(t *testing.T, element string, change func()) *cometv1alpha1.ConfigRevision {
	t.Helper()
	current := func() (string, error) {
		var e cometv1alpha1.NetworkElement
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: element}, &e); err != nil {
			return "", err
		}
		if e.Status.CurrentRevisionRef == nil {
			return "", errors.New("no currentRevisionRef")
		}

		return e.Status.CurrentRevisionRef.Name, nil
	}
	before, err := current()
	if err != nil {
		t.Fatal(err)
	}
	change()
	rev := &cometv1alpha1.ConfigRevision{}
	eventually(t, func() error {
		name, err := current()
		if err != nil {
			return err
		}
		if name == before {
			return fmt.Errorf("the current revision of %s is still %s", element, name)
		}

		return f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: name}, rev)
	})

	return rev
}

// withdrawalTo returns an EmergencyWithdrawal to a revision that is not the
// deployment's candidate.
func (f *fixture) withdrawalTo(t *testing.T, name string, sequence int64, rev *cometv1alpha1.ConfigRevision) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	w := f.withdrawalOf(t, name, sequence, rev.Spec.Target.Name)
	w.Spec.Deployments[0].Revision, w.Spec.Deployments[0].ActivationDependencyDigest = rev.Name, rev.Spec.ActivationDependencyDigest

	return w
}

// testLowerWithdrawal runs a withdrawal whose sequence is below the one a
// release left on its target.
func testLowerWithdrawal(t *testing.T, f *fixture) {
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
	release := f.authorize(t, f.releaseOf(t, "release-5", 5, "element-1"))
	f.waitEpoch(t, "element-1", 1)
	f.report(t, "element-1", applied)
	f.waitRelease(t, release, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)

	before := candidateName(f.deploymentOf(t, "element-1"))
	f.patch(t, n, func() { n.Spec.Prefixes = []cometv1alpha1.IPPrefix{keptPrefix} })
	d := f.waitDeploymentOf(t, "element-1", "a new candidate", func(d *cometv1alpha1.ConfigDeployment) bool { return candidateName(d) != before })
	f.stageOn(t, "element-1", candidateName(d), cometv1alpha1.ChangeClassNonDisruptive)
	withdrawal := f.authorize(t, f.withdrawalOf(t, "withdrawal-3", 3, "element-1"))
	f.waitEpoch(t, "element-1", 2)
	f.report(t, "element-1", applied)
	f.waitRelease(t, withdrawal, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
	f.wantSequence(t, "element-1", 5)
}
