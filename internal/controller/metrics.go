// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// The controller's gauges, as the design's Operations section lists them.
// Each is counted from the cache when Prometheus scrapes, so it cannot drift
// from the objects. Every label has a fixed set of values, each always
// reported, so a gauge reads zero once the last object it counted is deleted.
var (
	pendingPromotionDesc = prometheus.NewDesc("comet_revisions_pending_promotion",
		"Managed ConfigDeployments whose candidate revision is not their active revision.", nil, nil)
	releasesDesc = prometheus.NewDesc("comet_release_authorizations",
		"ReleaseAuthorizations by type and phase. Phase None is one the controller has not seen yet.", []string{"type", "phase"}, nil)
	failedReleasesDesc = prometheus.NewDesc("comet_release_authorizations_failed",
		"Failed ReleaseAuthorizations by type and whether recovery is verified. One without holds back later releases.",
		[]string{"type", "recovery_verified"}, nil)
	elementsDesc = prometheus.NewDesc("comet_network_elements",
		"NetworkElements by their Enrollment's source, None without one, and whether the element is Ready.", []string{"source", "ready"}, nil)
	deploymentConditionsDesc = prometheus.NewDesc("comet_config_deployments_with_condition",
		"ConfigDeployments with the condition True.", []string{"condition"}, nil)
	stuckTargetsDesc = prometheus.NewDesc("comet_release_stuck_targets",
		"Release targets whose epoch the agent has not accepted within --stuck-target-after, by the agent's reason.", []string{"reason"}, nil)

	controllerDescs = []*prometheus.Desc{pendingPromotionDesc, releasesDesc, failedReleasesDesc, elementsDesc, deploymentConditionsDesc, stuckTargetsDesc}
)

// The label values.
var (
	releaseTypes = []cometv1alpha1.ReleaseType{
		cometv1alpha1.ReleaseTypeRelease, cometv1alpha1.ReleaseTypeEmergencyWithdrawal, cometv1alpha1.ReleaseTypeDriftRestore,
	}
	releasePhases = []cometv1alpha1.ReleasePhase{
		phaseNone, cometv1alpha1.ReleasePhasePending, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleasePhaseUnknown,
		cometv1alpha1.ReleasePhaseCompleted, cometv1alpha1.ReleasePhaseFailed, cometv1alpha1.ReleasePhaseCancelled,
	}
	elementSources = []cometv1alpha1.ConfigSource{
		cometv1alpha1.ConfigSourceBaseline, cometv1alpha1.ConfigSourceShadow, cometv1alpha1.ConfigSourceManaged, sourceNone,
	}
	countedConditions = []string{
		cometv1alpha1.DeploymentConditionDegraded, cometv1alpha1.DeploymentConditionDrifted, cometv1alpha1.DeploymentConditionRecoveryConflict,
	}
)

const (
	phaseNone  cometv1alpha1.ReleasePhase = "None"
	sourceNone cometv1alpha1.ConfigSource = "None"
)

type releaseKey struct {
	kind  cometv1alpha1.ReleaseType
	phase cometv1alpha1.ReleasePhase
}

type failedKey struct {
	kind     cometv1alpha1.ReleaseType
	verified bool
}

type elementGauge struct {
	source cometv1alpha1.ConfigSource
	ready  bool
}

// controllerCounts are the gauges' values.
type controllerCounts struct {
	pendingPromotion int
	releases         map[releaseKey]int
	failed           map[failedKey]int
	elements         map[elementGauge]int
	conditions       map[string]int
	stuck            map[string]int
}

// countObjects counts the gauges from the installation's objects.
func countObjects(elements []cometv1alpha1.NetworkElement, enrollments []cometv1alpha1.Enrollment,
	deployments []cometv1alpha1.ConfigDeployment, releases []cometv1alpha1.ReleaseAuthorization) *controllerCounts {
	c := &controllerCounts{
		releases: map[releaseKey]int{}, failed: map[failedKey]int{}, elements: map[elementGauge]int{}, conditions: map[string]int{}, stuck: map[string]int{},
	}
	for i := range deployments {
		d := &deployments[i]
		if d.Spec.Source == cometv1alpha1.ConfigSourceManaged && d.Spec.CandidateRevisionRef != nil && d.Spec.CandidateRevisionRef.Name != activeRevision(d) {
			c.pendingPromotion++
		}
		for _, condition := range countedConditions {
			if meta.IsStatusConditionTrue(d.Status.Conditions, condition) {
				c.conditions[condition]++
			}
		}
	}
	for i := range releases {
		r := &releases[i]
		phase := r.Status.Phase
		if phase == "" {
			phase = phaseNone
		}
		c.releases[releaseKey{r.Spec.Type, phase}]++
		if phase == cometv1alpha1.ReleasePhaseFailed {
			c.failed[failedKey{r.Spec.Type, r.Status.RecoveryVerified}]++
		}
		if meta.IsStatusConditionTrue(r.Status.Conditions, cometv1alpha1.ReleaseConditionTargetStuck) {
			stuck := meta.FindStatusCondition(r.Status.Conditions, cometv1alpha1.ReleaseConditionTargetStuck)
			reason := stuck.Reason
			if !slices.Contains(stuckReasons, reason) {
				reason = stuckReasonOther
			}
			c.stuck[reason]++
		}
	}
	sources := make(map[string]cometv1alpha1.ConfigSource, len(enrollments))
	for i := range enrollments {
		sources[enrollments[i].Name] = enrollments[i].Spec.Source
	}
	for i := range elements {
		source, ok := sources[elements[i].Name]
		if !ok || !slices.Contains(elementSources, source) {
			source = sourceNone
		}
		c.elements[elementGauge{source, meta.IsStatusConditionTrue(elements[i].Status.Conditions, cometv1alpha1.NetworkElementReady)}]++
	}

	return c
}

// emit sends every gauge, with each value of each label.
func (c *controllerCounts) emit(ch chan<- prometheus.Metric) {
	gauge := func(desc *prometheus.Desc, value int, labels ...string) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, float64(value), labels...)
	}
	gauge(pendingPromotionDesc, c.pendingPromotion)
	for _, kind := range releaseTypes {
		for _, phase := range releasePhases {
			gauge(releasesDesc, c.releases[releaseKey{kind, phase}], string(kind), string(phase))
		}
		for _, verified := range []bool{false, true} {
			gauge(failedReleasesDesc, c.failed[failedKey{kind, verified}], string(kind), strconv.FormatBool(verified))
		}
	}
	for _, source := range elementSources {
		for _, ready := range []bool{false, true} {
			gauge(elementsDesc, c.elements[elementGauge{source, ready}], string(source), strconv.FormatBool(ready))
		}
	}
	for _, condition := range countedConditions {
		gauge(deploymentConditionsDesc, c.conditions[condition], condition)
	}
	for _, reason := range append(slices.Clone(stuckReasons), stuckReasonOther) {
		gauge(stuckTargetsDesc, c.stuck[reason], reason)
	}
}

// controllerCollector counts the gauges from the cache at each scrape.
type controllerCollector struct {
	reader    client.Reader
	namespace string
}

// collectTimeout bounds a scrape's reads, which come from the cache.
const collectTimeout = 10 * time.Second

func (c *controllerCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range controllerDescs {
		ch <- desc
	}
}

func (c *controllerCollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), collectTimeout)
	defer cancel()
	counts, err := c.count(ctx)
	if err != nil {
		log.FromContext(ctx).Error(err, "count objects for metrics")
		for _, desc := range controllerDescs {
			ch <- prometheus.NewInvalidMetric(desc, err)
		}

		return
	}
	counts.emit(ch)
}

func (c *controllerCollector) count(ctx context.Context) (*controllerCounts, error) {
	in := client.InNamespace(c.namespace)
	var elements cometv1alpha1.NetworkElementList
	var enrollments cometv1alpha1.EnrollmentList
	var deployments cometv1alpha1.ConfigDeploymentList
	var releases cometv1alpha1.ReleaseAuthorizationList
	for _, list := range []client.ObjectList{&elements, &enrollments, &deployments, &releases} {
		if err := c.reader.List(ctx, list, in); err != nil {
			return nil, fmt.Errorf("list %T: %w", list, err)
		}
	}

	return countObjects(elements.Items, enrollments.Items, deployments.Items, releases.Items), nil
}

// metricsExporter registers the collector while the manager is the leader,
// so only the replica that runs releases reports them, and unregisters it
// when the manager stops.
type metricsExporter struct {
	collector prometheus.Collector
	registry  prometheus.Registerer
}

func (m *metricsExporter) Start(ctx context.Context) error {
	if err := m.registry.Register(m.collector); err != nil {
		return fmt.Errorf("register the controller metrics: %w", err)
	}
	<-ctx.Done()
	m.registry.Unregister(m.collector)

	return nil
}

func (m *metricsExporter) NeedLeaderElection() bool { return true }
