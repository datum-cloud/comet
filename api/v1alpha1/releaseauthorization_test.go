// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestReleaseAuthorizationSelects(t *testing.T) {
	byNames := func(names ...string) *DeploymentSelector { return &DeploymentSelector{Names: names} }
	byLabel := func(value string) *DeploymentSelector {
		return &DeploymentSelector{LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": value}}}
	}
	deployment := &ConfigDeployment{ObjectMeta: metav1.ObjectMeta{Name: "element-1", Labels: map[string]string{"role": "leaf"}}}
	tests := []struct {
		name     string
		selector *DeploymentSelector
		want     bool
	}{
		{name: "by name", selector: byNames("element-2", "element-1"), want: true},
		{name: "by label", selector: byLabel("leaf"), want: true},
		{
			name: "by label expression",
			selector: &DeploymentSelector{LabelSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "role", Operator: metav1.LabelSelectorOpIn, Values: []string{"leaf", "spine"}}},
			}},
			want: true,
		},
		{name: "no match by name", selector: byNames("element-2")},
		{name: "no match by label", selector: byLabel("spine")},
		{name: "a name that is only a label value", selector: byNames("leaf")},
		{name: "no selector"},
		{name: "an empty selector", selector: &DeploymentSelector{}},
		{name: "an empty label selector", selector: &DeploymentSelector{LabelSelector: &metav1.LabelSelector{}}},
		{name: "an unreadable label selector", selector: byLabel("not a value!")},
		{
			// The API refuses a selector with both. If one is stored anyway,
			// the label selector decides.
			name:     "names beside a label selector that does not match",
			selector: &DeploymentSelector{Names: []string{"element-1"}, LabelSelector: byLabel("spine").LabelSelector},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &ReleaseAuthorization{Spec: ReleaseAuthorizationSpec{Type: ReleaseTypeDriftRestore, DeploymentSelector: tt.selector}}
			if got := r.Selects(deployment); got != tt.want {
				t.Errorf("Selects() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestReleaseAuthorizationOutstanding(t *testing.T) {
	tests := []struct {
		name     string
		typ      ReleaseType
		phase    ReleasePhase
		verified bool
		want     bool
	}{
		{name: "pending release", typ: ReleaseTypeRelease, phase: ReleasePhasePending, want: true},
		{name: "started withdrawal", typ: ReleaseTypeEmergencyWithdrawal, phase: ReleasePhaseStarted, want: true},
		{name: "unknown release", typ: ReleaseTypeRelease, phase: ReleasePhaseUnknown, want: true},
		{name: "completed release", typ: ReleaseTypeRelease, phase: ReleasePhaseCompleted, want: false},
		{name: "cancelled release", typ: ReleaseTypeRelease, phase: ReleasePhaseCancelled, want: false},
		{name: "failed release, recovery unverified", typ: ReleaseTypeRelease, phase: ReleasePhaseFailed, want: true},
		{name: "failed release, recovery verified", typ: ReleaseTypeRelease, phase: ReleasePhaseFailed, verified: true, want: false},
		{name: "started drift restore", typ: ReleaseTypeDriftRestore, phase: ReleasePhaseStarted, want: false},
		{name: "pending drift restore", typ: ReleaseTypeDriftRestore, phase: ReleasePhasePending, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &ReleaseAuthorization{
				Spec:   ReleaseAuthorizationSpec{Type: tt.typ},
				Status: ReleaseAuthorizationStatus{Phase: tt.phase, RecoveryVerified: tt.verified},
			}
			if got := r.Outstanding(); got != tt.want {
				t.Errorf("Outstanding() = %t, want %t", got, tt.want)
			}
		})
	}
}
