// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

func testPolicy() *cometv1alpha1.RolloutPolicy {
	stabilization := int32(0)

	return &cometv1alpha1.RolloutPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: elementKey.Namespace, Name: "default"},
		Spec:       cometv1alpha1.RolloutPolicySpec{StabilizationSeconds: &stabilization, ApplyTimeoutSeconds: 30, HeartbeatTimeoutSeconds: 60},
	}
}

func TestActivationSettings(t *testing.T) {
	peer := func(address string) cometv1alpha1.BGPNeighborSpec {
		return cometv1alpha1.BGPNeighborSpec{Address: address}
	}
	port := func(name string) cometv1alpha1.InterfaceSpec {
		return cometv1alpha1.InterfaceSpec{Name: cometv1alpha1.InterfaceName(name)}
	}
	rev := oldRevision(elementKey.Namespace, "a")
	setResources(t, rev,
		peer("192.0.2.9"), peer("192.0.2.1"), peer("192.0.2.2"), peer("192.0.2.3"), peer("192.0.2.1"), // a to e
		port("uplink-2"), port("uplink-1"), port("access-1"), // f to h
	)
	policy := testPolicy()
	policy.Spec.OptionalPeers = []cometv1alpha1.RolloutObjectReference{{Name: "object-c"}}
	policy.Spec.MaintenancePeers = []cometv1alpha1.RolloutObjectReference{{Name: "object-d"}}
	// The policy can name another element's interface.
	policy.Spec.RequiredInterfaces = []string{"object-g", "object-f", "element-2-uplink"}
	got, err := activationSettings(policy, rev)
	if err != nil {
		t.Fatal(err)
	}
	want := &cometv1alpha1.ActivationSettings{
		ApplyTimeoutSeconds: 30, RequiredPeers: []string{"192.0.2.1", "192.0.2.9"}, RequiredInterfaces: []string{"uplink-1", "uplink-2"},
	}
	if !equality.Semantic.DeepEqual(got, want) {
		t.Errorf("settings = %+v, want %+v", got, want)
	}

	var peers []any
	for i := range maxRequiredPeers + 1 {
		peers = append(peers, peer(fmt.Sprintf("192.0.2.%d", i+1)))
	}
	setResources(t, rev, peers[1:]...)
	_, err = activationSettings(testPolicy(), rev)
	wantRefusal(t, err, "")
	setResources(t, rev, peers...)
	_, err = activationSettings(testPolicy(), rev)
	wantRefusal(t, err, cometv1alpha1.ReleaseReasonTooManyRequiredPeers)
}

// TestPromotionSpec promotes revision b over a commit of revision a.
func TestPromotionSpec(t *testing.T) {
	const revoked = "192.0.2.0/24"
	revokedAtOne := []cometv1alpha1.Revocation{{Prefix: revoked, Epoch: 1}}
	type (
		dep    = *cometv1alpha1.ConfigDeployment
		target = *cometv1alpha1.ReleaseTarget
		rev    = *cometv1alpha1.ConfigRevision
	)
	for name, tc := range map[string]struct {
		change  func(dep, target, rev)
		restore bool
		// other is what the recovery holds beside its target.
		other cometv1alpha1.Recovery
	}{
		"recovery to the commit": {func(dep, target, rev) {}, true, cometv1alpha1.Recovery{}},
		"never committed":        {func(d dep, _ target, _ rev) { d.Status.AppliedEpoch = 0 }, false, cometv1alpha1.Recovery{}},
		"committed before the element returned": {
			func(d dep, _ target, _ rev) { d.Spec.ManagedFromEpoch = 1 }, false, cometv1alpha1.Recovery{},
		},
		"committed under another deployment": {func(d dep, _ target, _ rev) { d.Status.AppliedEpoch = 9 }, false, cometv1alpha1.Recovery{}},
		"same revision":                      {func(d dep, tt target, _ rev) { d.Status.AppliedRevision = tt.Revision }, false, cometv1alpha1.Recovery{}},
		"retire":                             {func(_ dep, tt target, _ rev) { tt.Retire = true }, false, cometv1alpha1.Recovery{Retired: true}},
		"committed on replaced hardware": {
			func(_ dep, _ target, previous rev) { previous.Spec.Target.Serial = "SN0000" }, false, cometv1alpha1.Recovery{},
		},
		"revoked prefixes stay, with their epochs": {func(d dep, _ target, _ rev) {
			d.Spec.Recovery = &cometv1alpha1.Recovery{RevokedPrefixes: []string{revoked}, Revocations: revokedAtOne}
		}, true, cometv1alpha1.Recovery{RevokedPrefixes: []string{revoked}, Revocations: revokedAtOne}},
		"the commit originates a revoked prefix": {func(d dep, _ target, previous rev) {
			d.Spec.Recovery = &cometv1alpha1.Recovery{RevokedPrefixes: []string{revoked}, Revocations: revokedAtOne}
			setResources(t, previous, network(revoked))
		}, false, cometv1alpha1.Recovery{RevokedPrefixes: []string{revoked}, Revocations: revokedAtOne}},
	} {
		t.Run(name, func(t *testing.T) {
			m := member("element-1")
			previous := m.revision
			m.commit(previous)
			m.revision = revisionOf(m.element, "b")
			stageRevision(m.deployment, m.revision, cometv1alpha1.ChangeClassDisruptive)
			release := testRelease("release-1", 1, m)
			target := &release.Spec.Deployments[0]
			tc.change(m.deployment, target, previous)
			settings, err := activationSettings(testPolicy(), m.revision)
			if err != nil {
				t.Fatal(err)
			}
			m.previous = previous
			restore, err := recoveryTarget(release, target, m)
			if err != nil {
				t.Fatal(err)
			}

			want := m.deployment.Spec.DeepCopy()
			want.ActivationEpoch = 2
			want.ActiveRevisionRef = revisionRef(m.revision)
			want.ActivationDependencyDigest = m.revision.Spec.ActivationDependencyDigest
			want.RenderedDigest = renderedDigest(m.revision.Name)
			want.AuthorizationRef = &cometv1alpha1.ObjectIdentity{Name: "release-1", UID: "release-1-uid"}
			want.ReleaseSequence = 1
			want.Activation = settings
			want.Recovery = &tc.other
			if tc.restore {
				want.Recovery.TargetRevisionRef = revisionRef(previous)
				want.Recovery.TargetDependencyDigest = previous.Spec.ActivationDependencyDigest
			}
			if equality.Semantic.DeepEqual(want.Recovery, &cometv1alpha1.Recovery{}) {
				want.Recovery = nil
			}
			if got := promotionSpec(m.deployment, release, target, settings, restore); !equality.Semantic.DeepEqual(got, want) {
				t.Errorf("spec = %+v\nwant %+v\nrecovery = %+v, want %+v", got, want, got.Recovery, want.Recovery)
			}
		})
	}

	// A withdrawal adds its prefixes to the revoked ones, once each, and names
	// the commit as recovery target only if it originates none of them.
	for name, tc := range map[string]struct {
		originates, before, after []string
		restore                   bool
	}{
		"withdrawal":                       {[]string{withdrawnPrefix}, nil, []string{withdrawnPrefix}, false},
		"withdrawal beside a revocation":   {[]string{withdrawnPrefix}, []string{keptPrefix}, []string{keptPrefix, withdrawnPrefix}, false},
		"withdrawal of a revoked prefix":   {[]string{keptPrefix}, []string{withdrawnPrefix}, []string{withdrawnPrefix}, true},
		"withdrawal of nothing originated": {[]string{keptPrefix}, nil, []string{withdrawnPrefix}, true},
	} {
		t.Run(name, func(t *testing.T) {
			m := originating(t, "element-1")
			setResources(t, m.previous, network(tc.originates...))
			if tc.before != nil {
				m.revoke(tc.before...)
			}
			w := withdrawalOf("withdrawal-1", 1, m)
			restore, err := recoveryTarget(w, &w.Spec.Deployments[0], m)
			if err != nil {
				t.Fatal(err)
			}
			got := promotionSpec(m.deployment, w, &w.Spec.Deployments[0], &cometv1alpha1.ActivationSettings{}, restore).Recovery
			want := &cometv1alpha1.Recovery{RevokedPrefixes: tc.after}
			// The withdrawn prefix is dated at the new epoch, even if it was
			// revoked before, and the others keep their epoch.
			for _, p := range tc.after {
				epoch := int64(1)
				if p == withdrawnPrefix {
					epoch = 2
				}
				want.Revocations = append(want.Revocations, cometv1alpha1.Revocation{Prefix: p, Epoch: epoch})
			}
			if tc.restore {
				want.TargetRevisionRef, want.TargetDependencyDigest = revisionRef(m.previous), m.previous.Spec.ActivationDependencyDigest
			}
			if !equality.Semantic.DeepEqual(got, want) {
				t.Errorf("recovery = %+v, want %+v", got, want)
			}
		})
	}

	t.Run("commit's revision is gone", func(t *testing.T) {
		m := member("element-1")
		m.commit(revisionOf(m.element, "b"))
		release := testRelease("release-1", 1, m)
		if restore, err := recoveryTarget(release, &release.Spec.Deployments[0], m); restore != nil || err != nil {
			t.Errorf("recovery target = %+v, %v, want none", restore, err)
		}
	})
}

// TestPromotionReleaseSequence checks that a promotion keeps the higher of the
// stored release sequence and its own, and that a drift restore keeps the
// stored one.
func TestPromotionReleaseSequence(t *testing.T) {
	for name, tc := range map[string]struct {
		typ         cometv1alpha1.ReleaseType
		stored, own int64
		want        int64
	}{
		"none stored":              {cometv1alpha1.ReleaseTypeRelease, 0, 4, 4},
		"a higher release":         {cometv1alpha1.ReleaseTypeRelease, 4, 6, 6},
		"the same release returns": {cometv1alpha1.ReleaseTypeRelease, 5, 5, 5},
		"a higher withdrawal":      {cometv1alpha1.ReleaseTypeEmergencyWithdrawal, 5, 7, 7},
		"a lower withdrawal":       {cometv1alpha1.ReleaseTypeEmergencyWithdrawal, 5, 3, 5},
		"a drift restore":          {cometv1alpha1.ReleaseTypeDriftRestore, 5, 9, 5},
	} {
		t.Run(name, func(t *testing.T) {
			m := member("element-1")
			m.deployment.Spec.ReleaseSequence = tc.stored
			release := testRelease("release-1", tc.own, m)
			release.Spec.Type = tc.typ
			got := promotionSpec(m.deployment, release, &release.Spec.Deployments[0], &cometv1alpha1.ActivationSettings{}, nil)
			if got.ReleaseSequence != tc.want {
				t.Errorf("releaseSequence = %d, want %d", got.ReleaseSequence, tc.want)
			}
		})
	}
}
