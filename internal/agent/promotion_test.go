// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

const (
	unitDigestA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	unitDigestB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	unitDigestC = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
)

var (
	revA = "leaf1-" + unitDigestA[:10]
	revB = "leaf1-" + unitDigestB[:10]
)

// unitDeployment is deployment leaf1 on Managed with epoch 3 promoting
// revision B under release r2, with revision A as recovery target.
func unitDeployment() *cometv1alpha1.ConfigDeployment {
	return &cometv1alpha1.ConfigDeployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: "leaf1", UID: "dep-1", Generation: 5},
		Spec: cometv1alpha1.ConfigDeploymentSpec{
			NetworkElementRef:          cometv1alpha1.ObjectIdentity{Name: "leaf1", UID: "el-1"},
			Source:                     cometv1alpha1.ConfigSourceManaged,
			ActivationEpoch:            3,
			ActiveRevisionRef:          &cometv1alpha1.RolloutObjectReference{Name: revB},
			ActivationDependencyDigest: unitDigestB,
			RenderedDigest:             unitDigestC,
			AuthorizationRef:           &cometv1alpha1.ObjectIdentity{Name: "r2", UID: "auth-2"},
			Activation:                 &cometv1alpha1.ActivationSettings{ApplyTimeoutSeconds: 30},
			Recovery: &cometv1alpha1.Recovery{
				TargetRevisionRef: &cometv1alpha1.RolloutObjectReference{Name: revA}, TargetDependencyDigest: unitDigestA,
				RevokedPrefixes: []string{"192.0.2.0/24"},
			},
		},
	}
}

// unitJournal is leaf1's journal, bound to dep-1, with epoch 2 committed:
// revision A under release r1.
func unitJournal() *cometv1alpha1.ActivationJournal {
	return &cometv1alpha1.ActivationJournal{
		ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: "leaf1"},
		Spec: cometv1alpha1.ActivationJournalSpec{
			NetworkElementRef: cometv1alpha1.ObjectIdentity{Name: "leaf1", UID: "el-1"},
			DeploymentUID:     "dep-1", ClusterID: "cluster-1", HighWater: 2,
			Committed: &cometv1alpha1.JournalCommit{
				DeploymentUID: "dep-1", Epoch: 2, Revision: revA, ActivationDependencyDigest: unitDigestA, RenderedDigest: unitDigestC,
			},
			Epochs: []cometv1alpha1.JournalEpoch{
				{Epoch: 1, Revision: revA, ActivationDependencyDigest: unitDigestA, Stage: cometv1alpha1.ActivationStageRecovered},
				{
					Epoch: 2, Revision: revA, ActivationDependencyDigest: unitDigestA, Stage: cometv1alpha1.ActivationStageCommitted,
					AuthorizationRef: &cometv1alpha1.ObjectIdentity{Name: "r1", UID: "auth-1"},
				},
			},
		},
	}
}

// unitRelease is release r2, which names revision B for leaf1.
func unitRelease() *cometv1alpha1.ReleaseAuthorization {
	return &cometv1alpha1.ReleaseAuthorization{
		ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: "r2", UID: "auth-2"},
		Spec: cometv1alpha1.ReleaseAuthorizationSpec{
			Type: cometv1alpha1.ReleaseTypeRelease, ReleaseID: "r2", Sequence: 2,
			Deployments: []cometv1alpha1.ReleaseTarget{
				{Deployment: "other", DeploymentUID: "dep-9", Revision: "other-" + unitDigestA[:10], ActivationDependencyDigest: unitDigestA},
				{Deployment: "leaf1", DeploymentUID: "dep-1", Revision: revB, ActivationDependencyDigest: unitDigestB},
			},
		},
	}
}

func TestJournalVerdict(t *testing.T) {
	for name, tc := range map[string]struct {
		journal    func(*cometv1alpha1.ActivationJournal)
		deployment func(*cometv1alpha1.ConfigDeployment)
		accepted   bool
		reason     string
		final      bool
	}{
		"to check": {},
		"not promoted": {
			deployment: func(d *cometv1alpha1.ConfigDeployment) { d.Spec.ActivationEpoch = 0 },
			reason:     cometv1alpha1.DeploymentReasonWaitingForPromotion,
		},
		// A restart reads the same journal: an epoch it accepted, committed
		// or recovered is never reported refused.
		"accepted before": {
			journal: func(j *cometv1alpha1.ActivationJournal) {
				j.Spec.HighWater = 3
				j.Spec.Epochs = append(j.Spec.Epochs, cometv1alpha1.JournalEpoch{Epoch: 3, Revision: revB, Stage: cometv1alpha1.ActivationStageAccepted})
			},
			accepted: true,
		},
		"committed before": {
			journal: func(j *cometv1alpha1.ActivationJournal) {
				j.Spec.HighWater = 3
				j.Spec.Epochs = append(j.Spec.Epochs, cometv1alpha1.JournalEpoch{Epoch: 3, Revision: revB, Stage: cometv1alpha1.ActivationStageCommitted})
			},
			accepted: true,
		},
		"recovered before, paused now": {
			journal: func(j *cometv1alpha1.ActivationJournal) {
				j.Spec.HighWater = 3
				j.Spec.Epochs = append(j.Spec.Epochs, cometv1alpha1.JournalEpoch{Epoch: 3, Revision: revB, Stage: cometv1alpha1.ActivationStageRecovered})
			},
			deployment: func(d *cometv1alpha1.ConfigDeployment) { d.Spec.Paused = true },
			accepted:   true,
		},
		"refused before": {
			journal: func(j *cometv1alpha1.ActivationJournal) {
				j.Spec.HighWater = 3
				j.Spec.Refused = &cometv1alpha1.JournalRefusal{Epoch: 3, Reason: cometv1alpha1.DeploymentReasonDigestMismatch, Detail: "the digest differs"}
			},
			reason: cometv1alpha1.DeploymentReasonDigestMismatch, final: true,
		},
		"spent with no record": {
			journal: func(j *cometv1alpha1.ActivationJournal) {
				j.Spec.HighWater = 3
				j.Spec.Refused = &cometv1alpha1.JournalRefusal{Epoch: 2, Reason: cometv1alpha1.DeploymentReasonPromotionRefused}
			},
			reason: cometv1alpha1.DeploymentReasonEpochSpent,
		},
		"an earlier epoch pending": {
			journal: func(j *cometv1alpha1.ActivationJournal) {
				j.Spec.Epochs[0].Stage = cometv1alpha1.ActivationStageApplied
			},
			reason: cometv1alpha1.DeploymentReasonEpochPending,
		},
		"not managed": {
			deployment: func(d *cometv1alpha1.ConfigDeployment) { d.Spec.Source = cometv1alpha1.ConfigSourceShadow },
			reason:     cometv1alpha1.DeploymentReasonNotManaged,
		},
		"paused": {
			deployment: func(d *cometv1alpha1.ConfigDeployment) { d.Spec.Paused = true },
			reason:     cometv1alpha1.DeploymentReasonPaused,
		},
		"promoted before managed": {
			deployment: func(d *cometv1alpha1.ConfigDeployment) { d.Spec.ManagedFromEpoch = 3 },
			reason:     cometv1alpha1.DeploymentReasonPromotionRefused, final: true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			j, d := unitJournal(), unitDeployment()
			if tc.journal != nil {
				tc.journal(j)
			}
			if tc.deployment != nil {
				tc.deployment(d)
			}
			entry, v := journalVerdict(j, d)
			if (entry != nil) != tc.accepted {
				t.Errorf("entry = %+v, want one: %t", entry, tc.accepted)
			}
			switch {
			case tc.reason == "" && v != nil:
				t.Errorf("verdict = %+v, want none", v)
			case tc.reason != "" && (v == nil || v.reason != tc.reason || v.final != tc.final):
				t.Errorf("verdict = %+v, want reason %s, final %t", v, tc.reason, tc.final)
			}
		})
	}
}

func TestCheckAuthorization(t *testing.T) {
	// returnA is epoch 3 that returns leaf1 to revision A under r2, which
	// replaced A with B at epoch 2.
	returnA := func(j *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment) {
		j.Spec.Committed.Revision, j.Spec.Committed.ActivationDependencyDigest = revB, unitDigestB
		j.Spec.Epochs[1] = cometv1alpha1.JournalEpoch{
			Epoch: 2, Revision: revB, ActivationDependencyDigest: unitDigestB, Stage: cometv1alpha1.ActivationStageCommitted,
			AuthorizationRef: &cometv1alpha1.ObjectIdentity{Name: "r2", UID: "auth-2"}, RecoveryTarget: revA,
		}
		d.Spec.ActiveRevisionRef.Name, d.Spec.ActivationDependencyDigest = revA, unitDigestA
		d.Spec.Recovery = nil
	}
	// restoreA is epoch 3 that promotes the committed revision A again under
	// r2 as a standing DriftRestore with the selector given.
	restoreA := func(d *cometv1alpha1.ConfigDeployment, r *cometv1alpha1.ReleaseAuthorization, selector *cometv1alpha1.DeploymentSelector) {
		r.Spec.Type, r.Spec.Deployments, r.Spec.DeploymentSelector = cometv1alpha1.ReleaseTypeDriftRestore, nil, selector
		d.Spec.ActiveRevisionRef.Name, d.Spec.ActivationDependencyDigest = revA, unitDigestA
		d.Spec.Recovery = nil
	}
	for name, tc := range map[string]struct {
		change  func(*cometv1alpha1.ActivationJournal, *cometv1alpha1.ConfigDeployment, **cometv1alpha1.ReleaseAuthorization)
		refused string
		// waiting is the reason of a verdict that is not final, if it is
		// not a final PromotionRefused.
		waiting string
	}{
		"named": {},
		"emergency withdrawal": {change: func(_ *cometv1alpha1.ActivationJournal, _ *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			(*r).Spec.Type = cometv1alpha1.ReleaseTypeEmergencyWithdrawal
		}},
		"missing": {change: func(_ *cometv1alpha1.ActivationJournal, _ *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			*r = nil
		}, refused: "ReleaseAuthorization r2 does not exist"},
		"recreated": {change: func(_ *cometv1alpha1.ActivationJournal, _ *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			(*r).UID = "auth-3"
		}, refused: "has UID auth-3"},
		"unknown type": {change: func(_ *cometv1alpha1.ActivationJournal, _ *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			(*r).Spec.Type = "Later"
		}, refused: "a Later, which this agent cannot check", waiting: cometv1alpha1.DeploymentReasonAuthorizationKindUnsupported},
		"drift restore by name": {change: func(_ *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			restoreA(d, *r, &cometv1alpha1.DeploymentSelector{Names: []string{"other", "leaf1"}})
		}},
		"drift restore by label": {change: func(_ *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			restoreA(d, *r, &cometv1alpha1.DeploymentSelector{LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "leaf"}}})
			d.Labels = map[string]string{"role": "leaf"}
		}},
		"drift restore of another name": {change: func(_ *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			restoreA(d, *r, &cometv1alpha1.DeploymentSelector{Names: []string{"other"}})
		}, refused: "does not select the deployment"},
		"drift restore of another label": {change: func(_ *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			restoreA(d, *r, &cometv1alpha1.DeploymentSelector{LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "leaf"}}})
			d.Labels = map[string]string{"role": "spine"}
		}, refused: "does not select the deployment"},
		"drift restore without a selector": {change: func(_ *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			restoreA(d, *r, nil)
		}, refused: "does not select the deployment"},
		"drift restore of another revision": {change: func(_ *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			restoreA(d, *r, &cometv1alpha1.DeploymentSelector{Names: []string{"leaf1"}})
			d.Spec.ActiveRevisionRef.Name = revB
		}, refused: "permits only the committed revision " + revA},
		"drift restore with another digest": {change: func(_ *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			restoreA(d, *r, &cometv1alpha1.DeploymentSelector{Names: []string{"leaf1"}})
			d.Spec.ActivationDependencyDigest = unitDigestB
		}, refused: "with digest " + unitDigestB},
		"drift restore of a commit before managed": {change: func(_ *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			restoreA(d, *r, &cometv1alpha1.DeploymentSelector{Names: []string{"leaf1"}})
			d.Spec.ManagedFromEpoch = 2
		}, refused: "holds no commit of this deployment"},
		"drift restore of a carried commit": {change: func(j *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			restoreA(d, *r, &cometv1alpha1.DeploymentSelector{Names: []string{"leaf1"}})
			j.Spec.Committed.DeploymentUID = "dep-0"
		}, refused: "holds no commit of this deployment"},
		"drift restore without a commit": {change: func(j *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			restoreA(d, *r, &cometv1alpha1.DeploymentSelector{Names: []string{"leaf1"}})
			j.Spec.Committed = nil
		}, refused: "holds no commit of this deployment"},
		"another deployment": {change: func(_ *cometv1alpha1.ActivationJournal, _ *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			(*r).Spec.Deployments = (*r).Spec.Deployments[:1]
		}, refused: "does not name the deployment"},
		"another deployment UID": {change: func(_ *cometv1alpha1.ActivationJournal, _ *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			(*r).Spec.Deployments[1].DeploymentUID = "dep-0"
		}, refused: "names deployment UID dep-0"},
		"another revision": {change: func(_ *cometv1alpha1.ActivationJournal, _ *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			(*r).Spec.Deployments[1].Revision = revA
		}, refused: "names revision " + revA},
		"another digest": {change: func(_ *cometv1alpha1.ActivationJournal, _ *cometv1alpha1.ConfigDeployment, r **cometv1alpha1.ReleaseAuthorization) {
			(*r).Spec.Deployments[1].ActivationDependencyDigest = unitDigestA
		}, refused: "with digest " + unitDigestA},
		"return under the replacing release": {change: func(j *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, _ **cometv1alpha1.ReleaseAuthorization) {
			returnA(j, d)
		}},
		"return under an unrelated release": {change: func(j *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, _ **cometv1alpha1.ReleaseAuthorization) {
			returnA(j, d)
			j.Spec.Epochs[1].AuthorizationRef = &cometv1alpha1.ObjectIdentity{Name: "r1", UID: "auth-1"}
		}, refused: "names revision " + revB},
		"return to another revision": {change: func(j *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, _ **cometv1alpha1.ReleaseAuthorization) {
			returnA(j, d)
			j.Spec.Epochs[1].RecoveryTarget = "leaf1-" + unitDigestC[:10]
		}, refused: "names revision " + revB},
		// Only the committed entry counts, not an older epoch with the same
		// recovery target.
		"return from an older epoch": {change: func(j *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, _ **cometv1alpha1.ReleaseAuthorization) {
			returnA(j, d)
			j.Spec.Epochs[0] = j.Spec.Epochs[1]
			j.Spec.Epochs[0].Epoch = 1
			j.Spec.Epochs[1].AuthorizationRef = &cometv1alpha1.ObjectIdentity{Name: "r1", UID: "auth-1"}
		}, refused: "names revision " + revB},
		"return from a commit before managed": {change: func(j *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, _ **cometv1alpha1.ReleaseAuthorization) {
			returnA(j, d)
			d.Spec.ManagedFromEpoch = 2
		}, refused: "names revision " + revB},
		"return from a carried commit": {change: func(j *cometv1alpha1.ActivationJournal, d *cometv1alpha1.ConfigDeployment, _ **cometv1alpha1.ReleaseAuthorization) {
			returnA(j, d)
			j.Spec.Committed.DeploymentUID = "dep-0"
		}, refused: "names revision " + revB},
	} {
		t.Run(name, func(t *testing.T) {
			j, d, r := unitJournal(), unitDeployment(), unitRelease()
			if tc.change != nil {
				tc.change(j, d, &r)
			}
			v := checkAuthorization(d, r, j)
			if tc.refused == "" {
				if v != nil {
					t.Errorf("verdict = %+v, want none", v)
				}

				return
			}
			if tc.waiting != "" {
				if v == nil || v.final || v.reason != tc.waiting || !strings.Contains(v.message, tc.refused) {
					t.Errorf("verdict = %+v, want %s, not final, that says %q", v, tc.waiting, tc.refused)
				}

				return
			}
			if v == nil || !v.final || v.reason != cometv1alpha1.DeploymentReasonPromotionRefused || !strings.Contains(v.message, tc.refused) {
				t.Errorf("verdict = %+v, want a final PromotionRefused that says %q", v, tc.refused)
			}
		})
	}
}

func TestCheckRevision(t *testing.T) {
	element := &cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "el-1"}, Spec: cometv1alpha1.NetworkElementSpec{Serial: testSerial},
	}
	platform := &cometv1alpha1.Platform{ObjectMeta: metav1.ObjectMeta{Name: "reference", UID: "plat-1"}, Spec: cometv1alpha1.PlatformSpec{SemanticsVersion: "1.0.0"}}
	for name, tc := range map[string]struct {
		change func(*cometv1alpha1.ConfigRevisionSpec)
		reason string
		final  bool
	}{
		"matches":        {},
		"another digest": {func(s *cometv1alpha1.ConfigRevisionSpec) { s.ActivationDependencyDigest = unitDigestA }, cometv1alpha1.DeploymentReasonDigestMismatch, true},
		"another element UID": {
			func(s *cometv1alpha1.ConfigRevisionSpec) { s.Target.UID = "el-0" }, cometv1alpha1.DeploymentReasonPromotionRefused, true,
		},
		"another serial": {func(s *cometv1alpha1.ConfigRevisionSpec) { s.Target.Serial = "SN0002" }, cometv1alpha1.DeploymentReasonPromotionRefused, true},
		"another platform": {
			func(s *cometv1alpha1.ConfigRevisionSpec) { s.Platform.UID = "plat-0" }, cometv1alpha1.DeploymentReasonRevisionMismatch, false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			revision := &cometv1alpha1.ConfigRevision{
				ObjectMeta: metav1.ObjectMeta{Name: revB},
				Spec: cometv1alpha1.ConfigRevisionSpec{
					Target:                     cometv1alpha1.RevisionTarget{Name: "leaf1", UID: "el-1", Serial: testSerial},
					Platform:                   cometv1alpha1.RevisionPlatform{Name: "reference", UID: "plat-1", SemanticsVersion: "1.0.0"},
					ActivationDependencyDigest: unitDigestB,
				},
			}
			if tc.change != nil {
				tc.change(&revision.Spec)
			}
			v := checkRevision(unitDeployment(), revision, element, platform)
			switch {
			case tc.reason == "" && v != nil:
				t.Errorf("verdict = %+v, want none", v)
			case tc.reason != "" && (v == nil || v.reason != tc.reason || v.final != tc.final):
				t.Errorf("verdict = %+v, want reason %s, final %t", v, tc.reason, tc.final)
			}
		})
	}
}

// The Accepted entry records the promotion's own revoked prefixes, and the
// journal keeps the newest epochs and every pending one.
func TestAccepted(t *testing.T) {
	j, d := unitJournal(), unitDeployment()
	j.Spec.Epochs = nil
	for e := int64(1); e <= maxJournalEpochs; e++ {
		stage := cometv1alpha1.ActivationStageRecovered
		if e == 1 {
			stage = cometv1alpha1.ActivationStageApplyFailed
		}
		j.Spec.Epochs = append(j.Spec.Epochs, cometv1alpha1.JournalEpoch{Epoch: e, Revision: revA, Stage: stage})
	}
	j.Spec.HighWater = maxJournalEpochs
	d.Spec.ActivationEpoch = maxJournalEpochs + 1
	out := accepted(j, d, unitDigestC, metav1.Now())

	if n := len(out.Spec.Epochs); n != maxJournalEpochs {
		t.Fatalf("the journal holds %d epochs, want %d", n, maxJournalEpochs)
	}
	if out.Spec.Epochs[0].Epoch != 1 || out.Spec.Epochs[1].Epoch != 3 {
		t.Errorf("the journal starts with epochs %d and %d, want the pending 1 kept and 2 dropped", out.Spec.Epochs[0].Epoch, out.Spec.Epochs[1].Epoch)
	}
	last := out.Spec.Epochs[len(out.Spec.Epochs)-1]
	if last.Epoch != d.Spec.ActivationEpoch || last.Stage != cometv1alpha1.ActivationStageAccepted || last.RenderedDigest != unitDigestC ||
		last.RecoveryTarget != revA || *last.AuthorizationRef != *d.Spec.AuthorizationRef ||
		len(last.RevokedPrefixes) != 1 || last.RevokedPrefixes[0] != "192.0.2.0/24" {
		t.Errorf("entry = %+v, want the promotion as Accepted", last)
	}
	if out.Spec.HighWater != d.Spec.ActivationEpoch {
		t.Errorf("highWater = %d, want %d", out.Spec.HighWater, d.Spec.ActivationEpoch)
	}
	// The list is the promotion's: a later one can name fewer.
	d.Spec.ActivationEpoch++
	d.Spec.Recovery.RevokedPrefixes = nil
	if next := accepted(out, d, unitDigestC, metav1.Now()); len(next.Spec.Epochs[len(next.Spec.Epochs)-1].RevokedPrefixes) != 0 {
		t.Error("an epoch whose promotion revokes nothing records revoked prefixes")
	}
}

// A refusal raises the high-water mark in the write that records it.
func TestRefused(t *testing.T) {
	j, d := unitJournal(), unitDeployment()
	v := refusedFor(cometv1alpha1.DeploymentReasonDigestMismatch, "%s", strings.Repeat("x", 2*maxDetail))
	out := refused(j, d, v, metav1.Now())
	if out.Spec.HighWater != 3 || out.Spec.Refused == nil || out.Spec.Refused.Epoch != 3 ||
		out.Spec.Refused.Reason != v.reason || len(out.Spec.Refused.Detail) != maxDetail {
		t.Errorf("journal = %+v, refused %+v; want highWater 3 and the refusal of epoch 3", out.Spec, out.Spec.Refused)
	}
	if entry, again := journalVerdict(out, d); entry != nil || again == nil || !again.final || !again.recorded || again.message != out.Spec.Refused.Detail {
		t.Errorf("after the write the verdict is %+v, want the recorded refusal", again)
	}
}

func TestRebound(t *testing.T) {
	j, d := unitJournal(), unitDeployment()
	j.Spec.Refused = &cometv1alpha1.JournalRefusal{Epoch: 2, Reason: cometv1alpha1.DeploymentReasonPromotionRefused}
	d.UID, d.Spec.NetworkElementRef.UID = "dep-2", "el-2"
	out := rebound(j, d)
	if out.Spec.DeploymentUID != "dep-2" || out.Spec.NetworkElementRef.UID != "el-2" || out.Spec.HighWater != 0 ||
		out.Spec.Epochs != nil || out.Spec.Refused != nil || *out.Spec.Committed != *j.Spec.Committed {
		t.Errorf("journal = %+v, want it bound to dep-2 with only the commit carried over", out.Spec)
	}
}

// The applied fields come only from a commit under the deployment's own UID,
// also when a carried commit has the epoch number the deployment is at.
func TestReportJournal(t *testing.T) {
	d := unitDeployment()
	d.Spec.ActivationEpoch = 2
	j := unitJournal()
	var status cometv1alpha1.ConfigDeploymentStatus
	reportJournal(&status, d, j)
	if status.AppliedEpoch != 2 || status.AppliedRevision != revA || status.AppliedDigest != unitDigestA || status.AppliedRenderedDigest != unitDigestC ||
		status.JournalHighWater != 2 || len(status.Epochs) != 2 || status.Epochs[0].Epoch != 2 || status.BoundDeploymentUID != "dep-1" {
		t.Errorf("status = %+v, want the commit and the epochs, newest first", status)
	}

	d.UID = types.UID("dep-2")
	j = rebound(j, d)
	reportJournal(&status, d, j)
	if status.AppliedEpoch != 0 || status.AppliedRevision != "" || status.AppliedDigest != "" || status.AppliedRenderedDigest != "" ||
		status.JournalHighWater != 0 || status.Epochs != nil || status.BoundDeploymentUID != "dep-2" {
		t.Errorf("after a rebind status = %+v, want no applied revision", status)
	}

	// Bound elsewhere: only the binding is reported.
	j.Spec.DeploymentUID = "dep-0"
	reportJournal(&status, d, j)
	if status.BoundDeploymentUID != "dep-0" || status.JournalHighWater != 0 || status.AppliedEpoch != 0 {
		t.Errorf("status of a journal bound elsewhere = %+v", status)
	}
}
