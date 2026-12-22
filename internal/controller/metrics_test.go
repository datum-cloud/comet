// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// gaugeSeries is the number of series the collector reports: one for revisions
// pending promotion, 3 types by 7 phases, 3 types by 2 recovery states, 4
// sources by 2 readiness states, 3 conditions and 20 stuck reasons.
const gaugeSeries = 1 + 3*7 + 3*2 + 4*2 + 3 + 20

// gauges scrapes the collector once and returns every series by name and
// labels, such as comet_network_elements{ready="true",source="Managed"}.
func gauges(t *testing.T, c prometheus.Collector) map[string]float64 {
	t.Helper()
	registry := prometheus.NewPedanticRegistry()
	if err := registry.Register(c); err != nil {
		t.Fatal(err)
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, family := range families {
		for _, m := range family.GetMetric() {
			var labels []string
			for _, l := range m.GetLabel() {
				labels = append(labels, l.GetName()+`="`+l.GetValue()+`"`)
			}
			name := family.GetName()
			if len(labels) > 0 {
				name += "{" + strings.Join(labels, ",") + "}"
			}
			got[name] = m.GetGauge().GetValue()
		}
	}

	return got
}

// wantGauges fails unless the series in want have those values and every
// other series is zero.
func wantGauges(t *testing.T, got, want map[string]float64) {
	t.Helper()
	if len(got) != gaugeSeries {
		t.Errorf("%d series, want %d", len(got), gaugeSeries)
	}
	for _, name := range slices.Sorted(maps.Keys(got)) {
		if got[name] != want[name] {
			t.Errorf("%s = %v, want %v", name, got[name], want[name])
		}
	}
	for name := range want {
		if _, ok := got[name]; !ok {
			t.Errorf("%s is not reported", name)
		}
	}
}

func withCondition(conditions *[]metav1.Condition, kind string, status metav1.ConditionStatus, reason string) {
	meta.SetStatusCondition(conditions, metav1.Condition{Type: kind, Status: status, Reason: reason})
}

// gaugeFixture is a set of elements, enrollments, deployments and releases.
func gaugeFixture() []client.Object {
	// element-1 is Managed with a candidate it has not been promoted to.
	one := member("element-1")
	// element-2 has committed its candidate, is Degraded and has drifted.
	two := member("element-2")
	two.commit(two.revision)
	withCondition(&two.deployment.Status.Conditions, cometv1alpha1.DeploymentConditionDegraded, metav1.ConditionTrue, "FailedEpoch")
	withCondition(&two.deployment.Status.Conditions, cometv1alpha1.DeploymentConditionDrifted, metav1.ConditionTrue, "Drifted")
	// element-3 is on Shadow, not Ready, and in RecoveryConflict.
	three := member("element-3")
	three.enrollment.Spec.Source, three.deployment.Spec.Source = shadow, shadow
	withCondition(&three.element.Status.Conditions, cometv1alpha1.NetworkElementReady, metav1.ConditionFalse, "NotReady")
	withCondition(&three.deployment.Status.Conditions, cometv1alpha1.DeploymentConditionRecoveryConflict, metav1.ConditionTrue, "RecoveryConflict")
	// element-4 is not enrolled.
	four := readyElement()
	four.Name, four.UID = "element-4", "element-4-uid"

	objects := slices.Concat(members(one, two, three), []client.Object{four})
	release := func(name string, kind cometv1alpha1.ReleaseType, phase cometv1alpha1.ReleasePhase, change func(*cometv1alpha1.ReleaseAuthorizationStatus)) {
		r := testRelease(name, 1)
		r.UID = types.UID(name + "-uid")
		r.Spec.Type = kind
		r.Status.Phase = phase
		if change != nil {
			change(&r.Status)
		}
		objects = append(objects, r)
	}
	verified := func(s *cometv1alpha1.ReleaseAuthorizationStatus) { s.RecoveryVerified = true }
	stuck := func(reason string) func(*cometv1alpha1.ReleaseAuthorizationStatus) {
		return func(s *cometv1alpha1.ReleaseAuthorizationStatus) {
			withCondition(&s.Conditions, cometv1alpha1.ReleaseConditionTargetStuck, metav1.ConditionTrue, reason)
		}
	}
	release("new", cometv1alpha1.ReleaseTypeRelease, "", nil)
	release("completed", cometv1alpha1.ReleaseTypeRelease, cometv1alpha1.ReleasePhaseCompleted, nil)
	release("failed-verified", cometv1alpha1.ReleaseTypeRelease, cometv1alpha1.ReleasePhaseFailed, verified)
	release("failed", cometv1alpha1.ReleaseTypeRelease, cometv1alpha1.ReleasePhaseFailed, nil)
	release("withdrawal", cometv1alpha1.ReleaseTypeEmergencyWithdrawal, cometv1alpha1.ReleasePhaseStarted, stuck(cometv1alpha1.DeploymentReasonEpochSpent))
	release("release", cometv1alpha1.ReleaseTypeRelease, cometv1alpha1.ReleasePhaseStarted, stuck("SomeNewReason"))
	release("drift", cometv1alpha1.ReleaseTypeDriftRestore, "", nil)

	return objects
}

func TestControllerGauges(t *testing.T) {
	c := &controllerCollector{reader: fakeClient(gaugeFixture()...), namespace: elementKey.Namespace}
	wantGauges(t, gauges(t, c), map[string]float64{
		`comet_revisions_pending_promotion`:                                             1,
		`comet_release_authorizations{phase="None",type="Release"}`:                     1,
		`comet_release_authorizations{phase="Completed",type="Release"}`:                1,
		`comet_release_authorizations{phase="Failed",type="Release"}`:                   2,
		`comet_release_authorizations{phase="Started",type="Release"}`:                  1,
		`comet_release_authorizations{phase="Started",type="EmergencyWithdrawal"}`:      1,
		`comet_release_authorizations{phase="None",type="DriftRestore"}`:                1,
		`comet_release_authorizations_failed{recovery_verified="true",type="Release"}`:  1,
		`comet_release_authorizations_failed{recovery_verified="false",type="Release"}`: 1,
		`comet_network_elements{ready="true",source="Managed"}`:                         2,
		`comet_network_elements{ready="false",source="Shadow"}`:                         1,
		`comet_network_elements{ready="true",source="None"}`:                            1,
		`comet_config_deployments_with_condition{condition="Degraded"}`:                 1,
		`comet_config_deployments_with_condition{condition="Drifted"}`:                  1,
		`comet_config_deployments_with_condition{condition="RecoveryConflict"}`:         1,
		`comet_release_stuck_targets{reason="EpochSpent"}`:                              1,
		`comet_release_stuck_targets{reason="Other"}`:                                   1,
	})
}

func TestGaugesReturnToZero(t *testing.T) {
	objects := gaugeFixture()
	reader := fakeClient(objects...)
	c := &controllerCollector{reader: reader, namespace: elementKey.Namespace}
	if got := gauges(t, c); got[`comet_revisions_pending_promotion`] != 1 {
		t.Fatalf("pending promotion = %v, want 1 before the deletion", got[`comet_revisions_pending_promotion`])
	}
	for _, o := range objects {
		if err := reader.Delete(t.Context(), o); err != nil {
			t.Fatal(err)
		}
	}
	wantGauges(t, gauges(t, c), nil)
}

// A failed read reports an error for every gauge rather than zeros.
func TestGaugesReadFailure(t *testing.T) {
	c := &controllerCollector{reader: failingReader{}, namespace: elementKey.Namespace}
	registry := prometheus.NewRegistry()
	if err := registry.Register(c); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Gather(); err == nil || !strings.Contains(err.Error(), "list") {
		t.Errorf("gather error = %v, want the failed list", err)
	}
}

type failingReader struct{ client.Reader }

func (failingReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("cache not started")
}
