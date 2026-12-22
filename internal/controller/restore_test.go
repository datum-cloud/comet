// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// otherRevoked is revoked at every target in these tests, and no release
// restores it.
const otherRevoked = "203.0.113.0/24"

// restoring is a member whose deployment has revoked withdrawnPrefix and
// otherRevoked, and a Release of a revision that originates withdrawnPrefix
// again and restores it.
func restoring(t *testing.T) (*cometv1alpha1.ReleaseAuthorization, *targetObjects) {
	t.Helper()
	m := member("element-1")
	setResources(t, m.revision, network(withdrawnPrefix, keptPrefix))
	m.revoke(withdrawnPrefix, otherRevoked)
	release := testRelease("release-1", 1, m)
	release.Spec.RestoredPrefixes = []string{withdrawnPrefix}

	return release, m
}

// TestRestoredPrefixes changes one thing at a time in a target of a release
// that restores a revoked prefix.
func TestRestoredPrefixes(t *testing.T) {
	type (
		rel = *cometv1alpha1.ReleaseAuthorization
		obj = *targetObjects
	)
	const (
		notRevoked = cometv1alpha1.ReleaseReasonPrefixNotRevoked
		revoked    = cometv1alpha1.ReleaseReasonRevokedPrefix
	)
	restore := func(prefixes ...string) func(rel, obj) {
		return func(r rel, _ obj) { r.Spec.RestoredPrefixes = prefixes }
	}
	revokedAs := func(prefixes ...string) func(rel, obj) {
		return func(_ rel, o obj) { o.deployment.Spec.Recovery.RevokedPrefixes = prefixes }
	}
	for name, tc := range map[string]struct {
		change func(rel, obj)
		want   string
	}{
		"restores the revoked entry":           {func(rel, obj) {}, ""},
		"restores nothing":                     {restore(), revoked},
		"restores it with host bits set":       {restore("192.0.2.1/24"), ""},
		"restores both":                        {restore(withdrawnPrefix, otherRevoked), ""},
		"restores a prefix not revoked":        {restore(withdrawnPrefix, keptPrefix), notRevoked},
		"restores a prefix inside a revoked":   {func(r rel, o obj) { restore("192.0.2.0/25")(r, o) }, notRevoked},
		"restores a prefix around a revoked":   {func(r rel, o obj) { revokedAs("192.0.2.0/25")(r, o); restore(withdrawnPrefix)(r, o) }, notRevoked},
		"nothing revoked":                      {func(_ rel, o obj) { o.deployment.Spec.Recovery = nil }, notRevoked},
		"another revoked prefix is originated": {func(_ rel, o obj) { setResources(t, o.revision, network(withdrawnPrefix, otherRevoked)) }, revoked},
		"a revoked prefix around it stays": {func(r rel, o obj) {
			revokedAs("192.0.2.0/25", withdrawnPrefix)(r, o)
			restore("192.0.2.0/25")(r, o)
			setResources(t, o.revision, network("192.0.2.0/25", keptPrefix))
		}, revoked},
		"lifted earlier, by another release": {revokedAs(otherRevoked), notRevoked},
		"lifted by this release": {func(r rel, o obj) {
			inPhase(r, cometv1alpha1.ReleasePhaseStarted)
			revokedAs(otherRevoked)(r, o)
			activate(o.deployment, o.revision, 1, string(r.UID))
		}, ""},
		// A withdrawal of another prefix has promoted the deployment since, and
		// rolled back, so the release takes the target up again.
		"lifted by this release, then promoted by a withdrawal": {func(r rel, o obj) {
			inPhase(r, cometv1alpha1.ReleasePhaseStarted)
			revokedAs(otherRevoked, keptPrefix)(r, o)
			setResources(t, o.revision, network(withdrawnPrefix))
			activate(o.deployment, o.revision, 2, "withdrawal-uid")
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			release, m := restoring(t)
			tc.change(release, m)
			wantRefusal(t, checkTarget(release, &release.Spec.Deployments[0], m), tc.want)
		})
	}
}

// TestRestoredPromotion checks the revoked prefixes a restoring promotion
// writes, and the recovery target it names.
func TestRestoredPromotion(t *testing.T) {
	release, m := restoring(t)
	committedRevision := revisionOf(m.element, "b")
	m.previous = committedRevision
	m.commit(committedRevision)
	restore, err := recoveryTarget(release, &release.Spec.Deployments[0], m)
	if err != nil {
		t.Fatal(err)
	}
	spec := promotionSpec(m.deployment, release, &release.Spec.Deployments[0], &cometv1alpha1.ActivationSettings{}, restore)
	if got := spec.Recovery.RevokedPrefixes; !slices.Equal(got, []string{otherRevoked}) {
		t.Errorf("revoked prefixes = %v, want %s alone", got, otherRevoked)
	}
	if spec.ActivationEpoch != m.deployment.Spec.ActivationEpoch+1 {
		t.Errorf("epoch = %d, want one above %d", spec.ActivationEpoch, m.deployment.Spec.ActivationEpoch)
	}

	for name, tc := range map[string]struct {
		originates []string
		want       bool
	}{
		"the restored prefix": {[]string{withdrawnPrefix}, true},
		"another revoked one": {[]string{otherRevoked}, false},
		"inside another one":  {[]string{"203.0.113.128/25"}, false},
		"neither of them":     {[]string{keptPrefix}, true},
	} {
		t.Run("recovery target that originates "+name, func(t *testing.T) {
			setResources(t, committedRevision, network(tc.originates...))
			restore, err := recoveryTarget(release, &release.Spec.Deployments[0], m)
			if err != nil {
				t.Fatal(err)
			}
			if got := restore != nil; got != tc.want {
				t.Errorf("recovery target = %v, want one: %t", restore, tc.want)
			}
		})
	}

	t.Run("lifting the last one leaves no recovery", func(t *testing.T) {
		release, m := restoring(t)
		m.deployment.Spec.Recovery.RevokedPrefixes = []string{withdrawnPrefix}
		spec := promotionSpec(m.deployment, release, &release.Spec.Deployments[0], &cometv1alpha1.ActivationSettings{}, nil)
		if spec.Recovery != nil {
			t.Errorf("recovery = %+v, want none", spec.Recovery)
		}
	})
}

// TestRestoreFreesRoom fills a deployment's revoked prefixes, refuses a new
// withdrawal, lifts one under a release of the committed revision, and then
// accepts the withdrawal.
func TestRestoreFreesRoom(t *testing.T) {
	m := originating(t, "element-1")
	m.deployment.Spec.Recovery = &cometv1alpha1.Recovery{}
	for i := range maxRevokedPrefixes {
		m.revoke(fmt.Sprintf("203.0.113.%d/32", i))
	}
	withdrawal := withdrawalOf("withdrawal-1", 2, m)
	wantRefusal(t, checkTarget(withdrawal, &withdrawal.Spec.Deployments[0], m), cometv1alpha1.ReleaseReasonTooManyRevokedPrefixes)

	// A release of the committed revision that lifts one entry.
	lift := testRelease("release-1", 1, m)
	lift.Spec.Deployments[0].Revision = m.previous.Name
	lift.Spec.Deployments[0].ActivationDependencyDigest = m.previous.Spec.ActivationDependencyDigest
	lift.Spec.RestoredPrefixes = []string{"203.0.113.0/32"}
	if got := stateOf(m.deployment, lift, &lift.Spec.Deployments[0], nil); got != targetWaiting {
		t.Fatalf("state of the committed revision under a restoring release = %d, want waiting", got)
	}
	liftObjects := *m
	liftObjects.revision = m.previous
	wantRefusal(t, checkTarget(lift, &lift.Spec.Deployments[0], &liftObjects), "")
	stageRevision(m.deployment, m.previous, cometv1alpha1.ChangeClassNoChange)
	m.deployment.Spec = *promotionSpec(m.deployment, lift, &lift.Spec.Deployments[0], &cometv1alpha1.ActivationSettings{}, nil)
	applied(m.deployment)
	if n := len(m.deployment.Spec.Recovery.RevokedPrefixes); n != maxRevokedPrefixes-1 {
		t.Fatalf("%d revoked prefixes, want %d", n, maxRevokedPrefixes-1)
	}

	stageRevision(m.deployment, m.revision, cometv1alpha1.ChangeClassNonDisruptive)
	wantRefusal(t, checkTarget(withdrawal, &withdrawal.Spec.Deployments[0], m), "")
}

// TestRestoringStateOf gives a restoring release's target a new epoch on the
// revision it has committed.
func TestRestoringStateOf(t *testing.T) {
	release, m := restoring(t)
	m.commit(m.revision)
	target := &release.Spec.Deployments[0]
	if got := stateOf(m.deployment, release, target, nil); got != targetWaiting {
		t.Errorf("state = %d, want waiting", got)
	}
	release.Spec.RestoredPrefixes = nil
	if got := stateOf(m.deployment, release, target, nil); got != targetCommitted {
		t.Errorf("state without a restore = %d, want committed", got)
	}
}

// TestWithdrawnSince checks which emergency withdrawals keep a release from
// restoring a prefix.
func TestWithdrawnSince(t *testing.T) {
	at := func(seconds int64) *metav1.Time { return &metav1.Time{Time: time.Unix(1700000000+seconds, 0)} }
	for name, tc := range map[string]struct {
		change func(release, withdrawal *cometv1alpha1.ReleaseAuthorization)
		want   string
	}{
		"started after the release": {func(_, _ *cometv1alpha1.ReleaseAuthorization) {}, cometv1alpha1.ReleaseReasonPrefixWithdrawnSince},
		"started after, failed": {func(_, w *cometv1alpha1.ReleaseAuthorization) {
			w.Status.Phase = cometv1alpha1.ReleasePhaseFailed
		}, cometv1alpha1.ReleaseReasonPrefixWithdrawnSince},
		"started in the same second": {func(_, w *cometv1alpha1.ReleaseAuthorization) {
			w.Status.StartedAt = at(0)
		}, cometv1alpha1.ReleaseReasonPrefixWithdrawnSince},
		"started before the release": {func(_, w *cometv1alpha1.ReleaseAuthorization) { w.Status.StartedAt = at(-1) }, ""},
		"not started":                {func(_, w *cometv1alpha1.ReleaseAuthorization) { w.Status.StartedAt = nil }, ""},
		"another prefix":             {func(_, w *cometv1alpha1.ReleaseAuthorization) { w.Spec.WithdrawnPrefixes = []string{otherRevoked} }, ""},
		"another deployment": {func(_, w *cometv1alpha1.ReleaseAuthorization) {
			w.Spec.Deployments[0].Deployment = "element-2"
		}, ""},
		"a recreated deployment": {func(_, w *cometv1alpha1.ReleaseAuthorization) {
			w.Spec.Deployments[0].DeploymentUID = "old-uid"
		}, ""},
		"a release that restores nothing": {func(r, _ *cometv1alpha1.ReleaseAuthorization) { r.Spec.RestoredPrefixes = nil }, ""},
		"another release": {func(_, w *cometv1alpha1.ReleaseAuthorization) {
			w.Spec.Type, w.Spec.WithdrawnPrefixes = cometv1alpha1.ReleaseTypeRelease, nil
			w.Spec.RestoredPrefixes = []string{withdrawnPrefix}
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			release, m := restoring(t)
			release.Status.Phase, release.Status.StartedAt = cometv1alpha1.ReleasePhaseStarted, at(0)
			withdrawal := withdrawalOf("withdrawal-1", 2, m)
			withdrawal.Status.Phase, withdrawal.Status.StartedAt = cometv1alpha1.ReleasePhaseStarted, at(1)
			tc.change(release, withdrawal)
			wantRefusal(t, checkWithdrawnSince(release, &release.Spec.Deployments[0], []cometv1alpha1.ReleaseAuthorization{*release, *withdrawal}), tc.want)
		})
	}
}

// TestRevokedSince checks a started restoring release against the epoch at
// which its target's deployment revoked the prefix.
func TestRevokedSince(t *testing.T) {
	const since = cometv1alpha1.ReleaseReasonPrefixWithdrawnSince
	dated := func(epoch int64) func(*cometv1alpha1.ReleaseAuthorization, *cometv1alpha1.ConfigDeployment) {
		return func(_ *cometv1alpha1.ReleaseAuthorization, d *cometv1alpha1.ConfigDeployment) {
			d.Spec.Recovery.Revocations[0].Epoch = epoch
		}
	}
	for name, tc := range map[string]struct {
		change func(*cometv1alpha1.ReleaseAuthorization, *cometv1alpha1.ConfigDeployment)
		want   string
	}{
		"revoked before the start": {dated(2), ""},
		"revoked at the start":     {dated(3), ""},
		"revoked after the start":  {dated(4), since},
		"another prefix revoked after": {func(_ *cometv1alpha1.ReleaseAuthorization, d *cometv1alpha1.ConfigDeployment) {
			d.Spec.Recovery.Revocations[1].Epoch = 4
		}, ""},
		"no start epoch": {func(r *cometv1alpha1.ReleaseAuthorization, _ *cometv1alpha1.ConfigDeployment) {
			r.Status.StartEpochs = nil
		}, since},
		"no start epoch, prefix lifted already": {func(r *cometv1alpha1.ReleaseAuthorization, d *cometv1alpha1.ConfigDeployment) {
			r.Status.StartEpochs = nil
			d.Spec.Recovery.RevokedPrefixes = []string{otherRevoked}
			d.Spec.Recovery.Revocations = d.Spec.Recovery.Revocations[1:]
		}, ""},
		"no record of the revocation": {func(_ *cometv1alpha1.ReleaseAuthorization, d *cometv1alpha1.ConfigDeployment) {
			d.Spec.Recovery.Revocations = d.Spec.Recovery.Revocations[1:]
		}, since},
		"not started": {func(r *cometv1alpha1.ReleaseAuthorization, d *cometv1alpha1.ConfigDeployment) {
			r.Status = cometv1alpha1.ReleaseAuthorizationStatus{}
			dated(4)(r, d)
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			release, m := restoring(t)
			activate(m.deployment, m.revision, 5, "withdrawal-uid")
			inPhase(release, cometv1alpha1.ReleasePhaseStarted)
			release.Status.StartEpochs = []cometv1alpha1.StartEpoch{{Deployment: m.deployment.Name, Epoch: 3}}
			tc.change(release, m.deployment)
			wantRefusal(t, checkTarget(release, &release.Spec.Deployments[0], m), tc.want)
		})
	}
}

// TestRestoreAfterDeletedWithdrawal follows the review's sequence: a release
// restores a prefix at two deployments, and a withdrawal that starts after it
// withdraws the prefix at the second, commits and is deleted. The release still
// does not lift the prefix there.
func TestRestoreAfterDeletedWithdrawal(t *testing.T) {
	one, two := member("element-1"), member("element-2")
	for _, m := range []*targetObjects{one, two} {
		m.commit(m.revision)
		m.revoke(withdrawnPrefix)
	}
	release := testRelease("release-1", 2, one, two)
	release.Spec.RestoredPrefixes = []string{withdrawnPrefix}
	w := newRollout(append(members(one, two), release)...)
	w.begin(t, release)
	if got := w.want(t, release, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonPromoting).Status.StartEpochs; !slices.Equal(got,
		[]cometv1alpha1.StartEpoch{{Deployment: "element-1", Epoch: 1}, {Deployment: "element-2", Epoch: 1}}) {
		t.Errorf("start epochs = %+v, want epoch 1 at both", got)
	}
	w.epoch(t, "element-1", 2)

	// The withdrawal promotes element-2 at epoch 2, revoking the prefix again,
	// commits there, and is deleted.
	withdrawal := withdrawalOf("withdrawal-3", 3, two)
	w.change(t, "element-2", func(d *cometv1alpha1.ConfigDeployment) {
		activate(d, two.revision, 2, string(withdrawal.UID))
		d.Spec.Recovery.Revocations[0].Epoch = 2
		applied(d)
		stageRevision(d, two.revision, cometv1alpha1.ChangeClassNoChange)
	})
	w.change(t, "element-1", applied)
	w.step(t, release)
	got := w.want(t, release, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleaseReasonPrefixWithdrawnSince)
	if message := meta.FindStatusCondition(got.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing).Message; !strings.Contains(message, "element-2") {
		t.Errorf("message = %q, want it to name element-2", message)
	}
	w.epoch(t, "element-2", 2)
	if r := w.deployment(t, "element-2").Spec.Recovery; r == nil || !slices.Equal(r.RevokedPrefixes, []string{withdrawnPrefix}) {
		t.Errorf("recovery of element-2 = %+v, want %s still revoked", r, withdrawnPrefix)
	}
}

// TestRestoreRollout runs a release that only lifts a prefix, on the revision
// its target has committed.
func TestRestoreRollout(t *testing.T) {
	m := member("element-1")
	m.commit(m.revision)
	m.revoke(withdrawnPrefix, otherRevoked)
	release := testRelease("release-1", 2, m)
	release.Spec.RestoredPrefixes = []string{withdrawnPrefix}
	w := newRollout(append(members(m), release)...)
	w.begin(t, release)
	w.epoch(t, "element-1", 2)
	if r := w.deployment(t, "element-1").Spec.Recovery; r == nil || !slices.Equal(r.RevokedPrefixes, []string{otherRevoked}) {
		t.Errorf("recovery = %+v, want %s alone revoked", r, otherRevoked)
	}
	w.change(t, "element-1", applied)
	w.step(t, release)
	w.want(t, release, cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleaseReasonCompleted)
}
