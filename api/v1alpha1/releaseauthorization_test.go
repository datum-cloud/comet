// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import "testing"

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
