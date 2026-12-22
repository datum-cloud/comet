// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"maps"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

func TestDeploymentLabels(t *testing.T) {
	stored := map[string]string{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByCometController, "role": "spine", "gone": "x"}
	enrollment := map[string]string{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByDeploymentRepo, "comet.datumapis.com/other": "x", "role": "leaf", "tier": "edge"}
	want := map[string]string{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByCometController, "role": "leaf", "tier": "edge"}
	if got := deploymentLabels(stored, enrollment); !maps.Equal(got, want) {
		t.Errorf("labels = %v, want %v", got, want)
	}
	if got := deploymentLabels(nil, nil); len(got) != 0 {
		t.Errorf("labels = %v, want none", got)
	}
}

// standingRestore is a started DriftRestore with the selector.
func standingRestore(name string, selector *cometv1alpha1.DeploymentSelector) *cometv1alpha1.ReleaseAuthorization {
	a := testRelease(name, 1)
	a.Spec.Type, a.Spec.DeploymentSelector = cometv1alpha1.ReleaseTypeDriftRestore, selector
	a.Status.Phase = cometv1alpha1.ReleasePhaseStarted

	return a
}

func restorePolicy(authorization string) *cometv1alpha1.RolloutPolicy {
	p := testPolicy()
	p.Spec.DriftAction = cometv1alpha1.DriftActionRestore
	p.Spec.DriftRestoreAuthorizationRef = &cometv1alpha1.RolloutObjectReference{Name: authorization}

	return p
}

func TestRestoreAuthorization(t *testing.T) {
	m := member("element-1")
	m.deployment.Labels["role"] = "leaf"
	byLabel := func(value string) *cometv1alpha1.DeploymentSelector {
		return &cometv1alpha1.DeploymentSelector{LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": value}}}
	}
	deleted := standingRestore("restore", byNames("element-1"))
	deleted.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	for name, tc := range map[string]struct {
		policy        *cometv1alpha1.RolloutPolicy
		authorization *cometv1alpha1.ReleaseAuthorization
		found         bool
		warning       string
	}{
		"by name":             {policy: restorePolicy("restore"), authorization: standingRestore("restore", byNames("element-2", "element-1")), found: true},
		"by label":            {policy: restorePolicy("restore"), authorization: standingRestore("restore", byLabel("leaf")), found: true},
		"no policy":           {authorization: standingRestore("restore", byNames("element-1"))},
		"policy reports":      {policy: testPolicy(), authorization: standingRestore("restore", byNames("element-1"))},
		"missing":             {policy: restorePolicy("other"), authorization: standingRestore("restore", byNames("element-1")), warning: "ReleaseAuthorization other, which does not exist"},
		"being deleted":       {policy: restorePolicy("restore"), authorization: deleted, warning: "which does not exist"},
		"a Release":           {policy: restorePolicy("restore"), authorization: testRelease("restore", 1, m), warning: "which is a Release and not a DriftRestore"},
		"another name":        {policy: restorePolicy("restore"), authorization: standingRestore("restore", byNames("element-2")), warning: "does not select deployment element-1"},
		"another label":       {policy: restorePolicy("restore"), authorization: standingRestore("restore", byLabel("spine")), warning: "does not select deployment element-1"},
		"no selector":         {policy: restorePolicy("restore"), authorization: standingRestore("restore", nil), warning: "does not select deployment element-1"},
		"an unreadable label": {policy: restorePolicy("restore"), authorization: standingRestore("restore", byLabel("not a value!")), warning: "does not select deployment element-1"},
		"an empty selector": {
			policy:        restorePolicy("restore"),
			authorization: standingRestore("restore", &cometv1alpha1.DeploymentSelector{LabelSelector: &metav1.LabelSelector{}}), warning: "does not select deployment element-1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, warning := restoreAuthorization(m.deployment, tc.policy, []cometv1alpha1.ReleaseAuthorization{*testRelease("release-0", 1, m), *tc.authorization})
			if (got != nil) != tc.found || got != nil && got.Name != "restore" {
				t.Errorf("authorization = %+v, want one: %t", got, tc.found)
			}
			if (warning == "") != (tc.warning == "") || !strings.Contains(warning, tc.warning) {
				t.Errorf("warning = %q, want %q", warning, tc.warning)
			}
		})
	}
}

// driftedMember is a member that committed its revision at epoch 1 and
// drifted after it, with the journal that records the commit.
func driftedMember(name string) (*targetObjects, *cometv1alpha1.ActivationJournal) {
	m := member(name)
	m.commit(m.revision)
	committedAt := time.Now().Add(-time.Hour).Truncate(time.Second)
	d := m.deployment
	meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{Type: cometv1alpha1.DeploymentConditionDrifted, Status: metav1.ConditionTrue, Reason: "OutOfBandChange"})
	d.Status.Drift = &cometv1alpha1.DriftReport{DetectedAt: metav1.NewTime(committedAt.Add(time.Minute))}
	journal := &cometv1alpha1.ActivationJournal{
		ObjectMeta: metav1.ObjectMeta{Namespace: d.Namespace, Name: d.Name},
		Spec: cometv1alpha1.ActivationJournalSpec{
			DeploymentUID: string(d.UID), HighWater: 1,
			Committed: &cometv1alpha1.JournalCommit{
				DeploymentUID: string(d.UID), Epoch: 1, Revision: m.revision.Name, ActivationDependencyDigest: m.revision.Spec.ActivationDependencyDigest,
				CommittedAt: metav1.NewTime(committedAt),
			},
		},
	}

	return m, journal
}

func TestRestoreCommit(t *testing.T) {
	type objects struct {
		*targetObjects
		journal *cometv1alpha1.ActivationJournal
	}
	other := revisionOf(readyElement(), "b")
	for name, tc := range map[string]struct {
		change func(*objects)
		why    string
	}{
		"drifted": {},
		"recovered": {change: func(o *objects) {
			// Epoch 2 failed, and the element is back on the commit.
			activate(o.deployment, other, 2, "later-uid")
			o.deployment.Spec.Recovery = &cometv1alpha1.Recovery{TargetRevisionRef: revisionRef(o.revision)}
			reportRecovered(o.deployment)
		}},
		"not drifted": {change: func(o *objects) {
			meta.RemoveStatusCondition(&o.deployment.Status.Conditions, cometv1alpha1.DeploymentConditionDrifted)
		}, why: "not Drifted"},
		"no drift report":      {change: func(o *objects) { o.deployment.Status.Drift = nil }, why: "not Drifted"},
		"on Shadow":            {change: func(o *objects) { o.deployment.Spec.Source = shadow }, why: "on Shadow"},
		"no enrollment":        {change: func(o *objects) { o.enrollment = nil }, why: "enrollment is gone"},
		"leaving Managed":      {change: func(o *objects) { o.enrollment.Spec.Source = baseline }, why: "moves it to Baseline"},
		"paused":               {change: func(o *objects) { o.deployment.Spec.Paused = true }, why: "paused"},
		"pause not copied yet": {change: func(o *objects) { o.enrollment.Spec.Paused = true }, why: "paused"},
		"retired": {change: func(o *objects) {
			o.deployment.Spec.Recovery = &cometv1alpha1.Recovery{Retired: true}
		}, why: "retired"},
		"Degraded": {change: func(o *objects) {
			meta.SetStatusCondition(&o.deployment.Status.Conditions, metav1.Condition{Type: cometv1alpha1.DeploymentConditionDegraded, Status: metav1.ConditionTrue, Reason: "CommittedMismatch"})
		}, why: "Degraded"},
		"activating": {change: func(o *objects) { activate(o.deployment, other, 2, "later-uid") }, why: "epoch 2 did not end Committed or Recovered"},
		"refused": {change: func(o *objects) {
			activate(o.deployment, o.revision, 2, "restore-uid")
			reportRefusal(o.deployment, cometv1alpha1.DeploymentReasonDigestMismatch)
		}, why: "epoch 2 did not end Committed or Recovered"},
		"not sent": {change: func(o *objects) {
			activate(o.deployment, o.revision, 2, "restore-uid")
			reportNotSent(o.deployment)
		}, why: "epoch 2 did not end Committed or Recovered"},
		"ended Degraded": {change: func(o *objects) {
			activate(o.deployment, o.revision, 2, "restore-uid")
			reportStage(o.deployment, cometv1alpha1.ActivationStageDegraded)
		}, why: "epoch 2 did not end Committed or Recovered"},
		"committed before it was managed": {change: func(o *objects) { o.deployment.Spec.ManagedFromEpoch = 1 }, why: "committed nothing since it last moved to Managed"},
		"no journal":                      {change: func(o *objects) { o.journal = nil }, why: "no ActivationJournal bound to it"},
		"journal of another deployment":   {change: func(o *objects) { o.journal.Spec.DeploymentUID = "earlier-uid" }, why: "no ActivationJournal bound to it"},
		"no commit in the journal":        {change: func(o *objects) { o.journal.Spec.Committed = nil }, why: "from before it was last managed, or from another deployment"},
		"rebound": {change: func(o *objects) {
			o.journal.Spec.Committed.DeploymentUID = "earlier-uid"
		}, why: "from before it was last managed, or from another deployment"},
		"journal ahead of status": {change: func(o *objects) { o.journal.Spec.Committed.Epoch = 2 }, why: "the journal's committed entry is epoch 2, and status reports epoch 1"},
		"another revision in the journal": {change: func(o *objects) {
			o.journal.Spec.Committed.Revision = other.Name
		}, why: "the journal's committed entry is epoch 1"},
		"drift from before the commit": {change: func(o *objects) {
			o.deployment.Status.Drift.DetectedAt = metav1.NewTime(o.journal.Spec.Committed.CommittedAt.Add(-time.Second))
		}, why: "detected before epoch 1 was committed"},
		"drift in the second of the commit": {change: func(o *objects) {
			o.deployment.Status.Drift.DetectedAt = o.journal.Spec.Committed.CommittedAt
		}, why: "detected before epoch 1 was committed"},
	} {
		t.Run(name, func(t *testing.T) {
			m, journal := driftedMember("element-1")
			o := &objects{targetObjects: m, journal: journal}
			if tc.change != nil {
				tc.change(o)
			}
			c, why := restoreCommit(o.deployment, o.enrollment, o.journal)
			if tc.why != "" {
				if c != nil || !strings.Contains(why, tc.why) {
					t.Errorf("commit = %+v, why = %q, want none: %s", c, why, tc.why)
				}

				return
			}
			want := commit{epoch: 1, revision: m.revision.Name, digest: m.revision.Spec.ActivationDependencyDigest}
			if c == nil || *c != want {
				t.Errorf("commit = %+v, why = %q, want %+v", c, why, want)
			}
		})
	}
}

func TestRestoreBlocked(t *testing.T) {
	const site = "site-a"
	rack1, rack2 := domainKey{site: site, name: "rack-1"}, domainKey{site: site, name: "rack-2"}
	for name, tc := range map[string]struct {
		change func(partner *targetObjects, objects map[string]*targetObjects, busy map[domainKey]bool, policy *cometv1alpha1.RolloutPolicy)
		why    string
	}{
		"free": {},
		"partner only Drifted": {change: func(p *targetObjects, _ map[string]*targetObjects, _ map[domainKey]bool, _ *cometv1alpha1.RolloutPolicy) {
			*p = *driftedPartner()
		}},
		"domain in progress": {change: func(_ *targetObjects, _ map[string]*targetObjects, busy map[domainKey]bool, _ *cometv1alpha1.RolloutPolicy) {
			busy[rack1] = true
		}, why: "failure domain rack-1 at site site-a is in progress"},
		"another domain at the site": {change: func(_ *targetObjects, _ map[string]*targetObjects, busy map[domainKey]bool, _ *cometv1alpha1.RolloutPolicy) {
			busy[rack2] = true
		}, why: "site site-a has 1 failure domains in progress, and rollout policy default allows 1"},
		"room for two": {change: func(_ *targetObjects, _ map[string]*targetObjects, busy map[domainKey]bool, policy *cometv1alpha1.RolloutPolicy) {
			busy[rack2], policy.Spec.MaxUnavailable = true, 2
		}},
		"a domain at another site": {change: func(_ *targetObjects, _ map[string]*targetObjects, busy map[domainKey]bool, _ *cometv1alpha1.RolloutPolicy) {
			busy[domainKey{site: "site-b", name: "rack-1"}] = true
		}},
		"partner without a deployment": {change: func(p *targetObjects, _ map[string]*targetObjects, _ map[domainKey]bool, _ *cometv1alpha1.RolloutPolicy) {
			p.deployment = nil
		}, why: "member element-2 of failure domain rack-1 at site site-a has no deployment"},
		"partner paused": {change: func(p *targetObjects, _ map[string]*targetObjects, _ map[domainKey]bool, _ *cometv1alpha1.RolloutPolicy) {
			p.deployment.Spec.Paused = true
		}, why: "member element-2 of failure domain rack-1 at site site-a is paused"},
		"partner's pause not copied yet": {change: func(p *targetObjects, _ map[string]*targetObjects, _ map[domainKey]bool, _ *cometv1alpha1.RolloutPolicy) {
			p.enrollment.Spec.Paused = true
		}, why: "is paused"},
		"partner Degraded": {change: func(p *targetObjects, _ map[string]*targetObjects, _ map[domainKey]bool, _ *cometv1alpha1.RolloutPolicy) {
			meta.SetStatusCondition(&p.deployment.Status.Conditions, metav1.Condition{
				Type: cometv1alpha1.DeploymentConditionDegraded, Status: metav1.ConditionTrue, Reason: "CommittedMismatch", ObservedGeneration: p.deployment.Generation,
			})
		}, why: "member element-2 of failure domain rack-1 at site site-a is not healthy"},
		"partner Unhealthy": {change: func(p *targetObjects, _ map[string]*targetObjects, _ map[domainKey]bool, _ *cometv1alpha1.RolloutPolicy) {
			meta.SetStatusCondition(&p.deployment.Status.Conditions, metav1.Condition{
				Type: cometv1alpha1.DeploymentConditionReady, Status: metav1.ConditionFalse, Reason: cometv1alpha1.DeploymentReasonUnhealthy, ObservedGeneration: p.deployment.Generation,
			})
		}, why: "is not healthy"},
		"partner's epoch ended Degraded": {change: func(p *targetObjects, _ map[string]*targetObjects, _ map[domainKey]bool, _ *cometv1alpha1.RolloutPolicy) {
			activate(p.deployment, p.revision, 2, "restore-uid")
			reportStage(p.deployment, cometv1alpha1.ActivationStageDegraded)
		}, why: "is not healthy"},
		"partner activating": {change: func(p *targetObjects, _ map[string]*targetObjects, _ map[domainKey]bool, _ *cometv1alpha1.RolloutPolicy) {
			activate(p.deployment, p.revision, 2, "restore-uid")
		}, why: "member element-2 of failure domain rack-1 at site site-a is activating"},
		"partner decommissioning": {change: func(p *targetObjects, _ map[string]*targetObjects, _ map[domainKey]bool, _ *cometv1alpha1.RolloutPolicy) {
			p.element.Spec.Lifecycle = cometv1alpha1.LifecycleDecommissioning
			p.deployment = nil
		}},
		"an unhealthy element elsewhere": {change: func(_ *targetObjects, objects map[string]*targetObjects, _ map[domainKey]bool, _ *cometv1alpha1.RolloutPolicy) {
			objects["element-3"].deployment.Spec.Paused = true
		}},
	} {
		t.Run(name, func(t *testing.T) {
			objects := map[string]*targetObjects{}
			for element, domain := range map[string]domainKey{"element-1": rack1, "element-2": rack1, "element-3": rack2} {
				m := member(element)
				m.commit(m.revision)
				m.element.Spec.Site, m.element.Status.Resolved.FailureDomain = domain.site, domain.name
				objects[element] = m
			}
			busy, policy := map[domainKey]bool{}, testPolicy()
			if tc.change != nil {
				partner := objects["element-2"]
				tc.change(partner, objects, busy, policy)
			}
			var elements []cometv1alpha1.NetworkElement
			deployments, enrollments := map[string]*cometv1alpha1.ConfigDeployment{}, map[string]*cometv1alpha1.Enrollment{}
			for element, m := range objects {
				elements = append(elements, *m.element)
				enrollments[element] = m.enrollment
				if m.deployment != nil {
					deployments[element] = m.deployment
				}
			}
			why := restoreBlocked("element-1", rack1, policy, busy, elements, deployments, enrollments)
			if (why == "") != (tc.why == "") || !strings.Contains(why, tc.why) {
				t.Errorf("blocked = %q, want %q", why, tc.why)
			}
		})
	}
}

// driftedPartner is element-2 in rack-1, drifted and otherwise healthy.
func driftedPartner() *targetObjects {
	m, _ := driftedMember("element-2")
	m.element.Spec.Site, m.element.Status.Resolved.FailureDomain = "site-a", "rack-1"

	return m
}

func TestRestoreHeld(t *testing.T) {
	restore := standingRestore("restore", byNames("element-1"))
	release := testRelease("release-1", 2)
	release.Status.Phase = cometv1alpha1.ReleasePhaseStarted
	authorizations := []cometv1alpha1.ReleaseAuthorization{*release, *restore}
	for name, tc := range map[string]struct {
		change           func(*cometv1alpha1.ConfigDeployment)
		inFlight, isHeld bool
	}{
		"nothing promoted under it": {change: func(*cometv1alpha1.ConfigDeployment) {}},
		"activating":                {change: func(d *cometv1alpha1.ConfigDeployment) { d.Spec.AuthorizationRef.UID = string(restore.UID) }, inFlight: true, isHeld: true},
		"recovering": {change: func(d *cometv1alpha1.ConfigDeployment) {
			d.Spec.AuthorizationRef.UID = string(restore.UID)
			reportStage(d, cometv1alpha1.ActivationStageApplyFailed)
		}, inFlight: true, isHeld: true},
		"committed": {change: func(d *cometv1alpha1.ConfigDeployment) {
			d.Spec.AuthorizationRef.UID = string(restore.UID)
			applied(d)
		}},
		"ended Degraded": {change: func(d *cometv1alpha1.ConfigDeployment) {
			d.Spec.AuthorizationRef.UID = string(restore.UID)
			reportStage(d, cometv1alpha1.ActivationStageDegraded)
		}},
		"refused by the agent": {change: func(d *cometv1alpha1.ConfigDeployment) {
			d.Spec.AuthorizationRef.UID = string(restore.UID)
			reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
		}, isHeld: true},
		"not sent": {change: func(d *cometv1alpha1.ConfigDeployment) {
			d.Spec.AuthorizationRef.UID = string(restore.UID)
			reportNotSent(d)
		}},
		"activating under a release": {change: func(d *cometv1alpha1.ConfigDeployment) { d.Spec.AuthorizationRef.UID = string(release.UID) }},
		"refused under a release": {change: func(d *cometv1alpha1.ConfigDeployment) {
			d.Spec.AuthorizationRef.UID = string(release.UID)
			reportRefusal(d, cometv1alpha1.DeploymentReasonPromotionRefused)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			m := member("element-1")
			m.commit(m.revision)
			if name != "nothing promoted under it" {
				activate(m.deployment, m.revision, 2, "")
			}
			tc.change(m.deployment)
			if got := restoreInFlight(m.deployment, authorizations); got != tc.inFlight {
				t.Errorf("in flight = %t, want %t", got, tc.inFlight)
			}
			if got := restoreHeld(m.deployment, authorizations); got != tc.isHeld {
				t.Errorf("held = %t, want %t", got, tc.isHeld)
			}
			deployments := map[string]*cometv1alpha1.ConfigDeployment{"element-1": m.deployment}
			want := ""
			if tc.inFlight {
				want = "element-1"
			}
			if got := restoringMember([]string{"element-0", "element-1"}, deployments, authorizations); got != want {
				t.Errorf("restoring member = %q, want %q", got, want)
			}
		})
	}
}
