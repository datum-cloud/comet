// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"bytes"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// Text from the cluster cannot move the cursor, start a line or break a
// column: show replaces every character that does not print.
func TestShowReplacesControlCharacters(t *testing.T) {
	const hostile = "a\x1b[2Jb\nc\td\re"
	element := &cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Namespace: "network", Name: "leaf1"},
		Status: cometv1alpha1.NetworkElementStatus{
			CurrentRevisionRef: &cometv1alpha1.RevisionReference{Name: hostile},
			Conditions:         []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: hostile, Message: hostile}},
		},
	}
	deployment := &cometv1alpha1.ConfigDeployment{
		Spec: cometv1alpha1.ConfigDeploymentSpec{
			Source:               cometv1alpha1.ConfigSource(hostile),
			CandidateRevisionRef: &cometv1alpha1.RolloutObjectReference{Name: hostile},
		},
		Status: cometv1alpha1.ConfigDeploymentStatus{
			AppliedRevision: hostile,
			Staged:          &cometv1alpha1.StagedRevision{Revision: hostile, Class: cometv1alpha1.ChangeClass(hostile)},
			Drift:           &cometv1alpha1.DriftReport{Paths: []string{hostile}},
			Conditions:      []metav1.Condition{{Type: hostile, Status: metav1.ConditionTrue, Reason: hostile, Message: hostile}},
		},
	}

	var out bytes.Buffer
	showElement(&out, element)
	elementLines := strings.Count(out.String(), "\n")
	showDeployment(&out, deployment)

	if strings.ContainsAny(out.String(), "\x1b\t\r") {
		t.Errorf("show printed a control character:\n%q", out.String())
	}
	// A line break in a value would add a line: the element section has its
	// title, one field, the conditions' title, their header and one row.
	if elementLines != 5 {
		t.Errorf("the element section has %d lines, want 5:\n%s", elementLines, out.String())
	}
	if !strings.Contains(out.String(), "a\uFFFD[2Jb\uFFFDc\uFFFDd\uFFFDe") {
		t.Errorf("show does not print the text with its control characters replaced:\n%s", out.String())
	}
}
