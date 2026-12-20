// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package providerv1alpha1

import "testing"

func TestChangeClassFailSafe(t *testing.T) {
	for in, want := range map[ChangeClass]ChangeClass{
		ChangeClass_CHANGE_CLASS_UNSPECIFIED:    ChangeClass_CHANGE_CLASS_DISRUPTIVE,
		ChangeClass(6):                          ChangeClass_CHANGE_CLASS_DISRUPTIVE,
		ChangeClass(-1):                         ChangeClass_CHANGE_CLASS_DISRUPTIVE,
		ChangeClass_CHANGE_CLASS_NO_CHANGE:      ChangeClass_CHANGE_CLASS_NO_CHANGE,
		ChangeClass_CHANGE_CLASS_NON_DISRUPTIVE: ChangeClass_CHANGE_CLASS_NON_DISRUPTIVE,
		ChangeClass_CHANGE_CLASS_SESSION_RESET:  ChangeClass_CHANGE_CLASS_SESSION_RESET,
		ChangeClass_CHANGE_CLASS_INTERFACE_FLAP: ChangeClass_CHANGE_CLASS_INTERFACE_FLAP,
		ChangeClass_CHANGE_CLASS_DISRUPTIVE:     ChangeClass_CHANGE_CLASS_DISRUPTIVE,
	} {
		if got := in.FailSafe(); got != want {
			t.Errorf("ChangeClass(%d).FailSafe() = %v, want %v", in, got, want)
		}
	}
}

func TestHealthSubjectKnown(t *testing.T) {
	for in, want := range map[HealthSubject]bool{
		HealthSubject_HEALTH_SUBJECT_UNSPECIFIED: false,
		HealthSubject(3):                         false,
		HealthSubject_HEALTH_SUBJECT_PEER:        true,
		HealthSubject_HEALTH_SUBJECT_INTERFACE:   true,
	} {
		if got := in.Known(); got != want {
			t.Errorf("HealthSubject(%d).Known() = %v, want %v", in, got, want)
		}
	}
}
