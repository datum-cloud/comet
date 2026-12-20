// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package providerv1alpha1

// FailSafe returns the change class the core acts on. A defined class other
// than CHANGE_CLASS_UNSPECIFIED is returned as is. CHANGE_CLASS_UNSPECIFIED,
// and any value this version of the contract does not define, such as a class
// a later version adds, is CHANGE_CLASS_DISRUPTIVE: a class the core cannot
// place counts as the most disruptive, never the least.
func (c ChangeClass) FailSafe() ChangeClass {
	switch c {
	case ChangeClass_CHANGE_CLASS_NO_CHANGE,
		ChangeClass_CHANGE_CLASS_NON_DISRUPTIVE,
		ChangeClass_CHANGE_CLASS_SESSION_RESET,
		ChangeClass_CHANGE_CLASS_INTERFACE_FLAP,
		ChangeClass_CHANGE_CLASS_DISRUPTIVE:
		return c
	default:
		return ChangeClass_CHANGE_CLASS_DISRUPTIVE
	}
}

// Known reports whether s is a health subject this version of the contract
// defines, other than HEALTH_SUBJECT_UNSPECIFIED. The core cannot judge a
// health rule whose subject is not known, so it treats the element the rule
// belongs to as not healthy: a stabilization or health check that meets such
// a rule fails, and never passes by skipping it.
func (s HealthSubject) Known() bool {
	switch s {
	case HealthSubject_HEALTH_SUBJECT_PEER, HealthSubject_HEALTH_SUBJECT_INTERFACE:
		return true
	default:
		return false
	}
}
