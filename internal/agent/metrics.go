// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/apimachinery/pkg/types"
)

// The activation steps and their outcomes, the labels of
// comet_agent_activations_total. Each pair is reported from the start, at 0.
const (
	stepAccept  = "accept"
	stepApply   = "apply"
	stepCommit  = "commit"
	stepRecover = "recover"

	outcomeAccepted          = "Accepted"
	outcomeRefused           = "Refused"
	outcomeApplied           = "Applied"
	outcomeApplyFailed       = "ApplyFailed"
	outcomeCommitted         = "Committed"
	outcomeHealthCheckFailed = "HealthCheckFailed"
	outcomeRecovered         = "Recovered"
	outcomeDegraded          = "Degraded"
)

var activationOutcomes = map[string][]string{
	stepAccept:  {outcomeAccepted, outcomeRefused},
	stepApply:   {outcomeApplied, outcomeApplyFailed},
	stepCommit:  {outcomeCommitted, outcomeHealthCheckFailed},
	stepRecover: {outcomeRecovered, outcomeDegraded},
}

// The subscriptions that count resyncs, the labels of
// comet_agent_subscription_resyncs_total.
const (
	subscriptionConfig        = "config"
	subscriptionStabilization = "stabilization"
	subscriptionCommitted     = "committed"
)

var subscriptionNames = []string{subscriptionConfig, subscriptionStabilization, subscriptionCommitted}

// sessionStates name each phase of an element's session, the state label of
// comet_agent_gnmi_session_state.
var sessionStates = map[phase]string{
	phaseConnecting: "Connecting",
	phaseVerified:   "Verified",
	phaseRefused:    "Refused",
	phaseFailed:     "Failed",
	phaseLost:       "Lost",
}

// agentMetrics are the agent's metrics, as the design's Operations section
// lists them. Every method is a no-op on nil, so a part built without them in
// a test reports nothing.
type agentMetrics struct {
	activations   *prometheus.CounterVec
	apply         prometheus.Histogram
	stabilization prometheus.Histogram
	sessions      *prometheus.GaugeVec
	resyncs       *prometheus.CounterVec
	heartbeats    *prometheus.GaugeVec
}

func newAgentMetrics() *agentMetrics {
	m := &agentMetrics{
		activations: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "comet_agent_activations_total",
			Help: "Activation journal writes by stage (accept, apply, commit, recover) and outcome.",
		}, []string{"stage", "outcome"}),
		apply: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "comet_agent_apply_duration_seconds",
			Help:    "How long an epoch's Set took to be answered, or to fail.",
			Buckets: prometheus.ExponentialBuckets(0.25, 2, 10),
		}),
		stabilization: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "comet_agent_stabilization_duration_seconds",
			Help:    "How long an applied epoch took from the element's answer to its Set to its commit or failed health check, confirmation included.",
			Buckets: prometheus.ExponentialBuckets(15, 2, 8),
		}),
		sessions: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "comet_agent_gnmi_session_state",
			Help: "1 for the state of the agent's gNMI session to each element, 0 for the other states.",
		}, []string{"namespace", "element", "state"}),
		resyncs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "comet_agent_subscription_resyncs_total",
			Help: "Subscriptions the agent opened again after one ended on a live session, by subscription.",
		}, []string{"subscription"}),
		heartbeats: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "comet_agent_heartbeat_timestamp_seconds",
			Help: "The status.heartbeatTime the agent last wrote to each ConfigDeployment, in Unix seconds.",
		}, []string{"namespace", "deployment"}),
	}
	for step, outcomes := range activationOutcomes {
		for _, o := range outcomes {
			m.activations.WithLabelValues(step, o)
		}
	}
	for _, s := range subscriptionNames {
		m.resyncs.WithLabelValues(s)
	}

	return m
}

func (m *agentMetrics) collectors() []prometheus.Collector {
	return []prometheus.Collector{m.activations, m.apply, m.stabilization, m.sessions, m.resyncs, m.heartbeats}
}

func (m *agentMetrics) activation(step, outcome string) {
	if m != nil {
		m.activations.WithLabelValues(step, outcome).Inc()
	}
}

func (m *agentMetrics) applied(d time.Duration) {
	if m != nil {
		m.apply.Observe(d.Seconds())
	}
}

func (m *agentMetrics) stabilized(d time.Duration) {
	if m != nil {
		m.stabilization.Observe(d.Seconds())
	}
}

// session sets the element's session state.
func (m *agentMetrics) session(key types.NamespacedName, p phase) {
	if m == nil {
		return
	}
	for each, name := range sessionStates {
		value := 0.0
		if each == p {
			value = 1
		}
		m.sessions.WithLabelValues(key.Namespace, key.Name, name).Set(value)
	}
}

// sessionGone removes the element's session series.
func (m *agentMetrics) sessionGone(key types.NamespacedName) {
	if m != nil {
		m.sessions.DeletePartialMatch(prometheus.Labels{"namespace": key.Namespace, "element": key.Name})
	}
}

func (m *agentMetrics) resync(subscription string) {
	if m != nil {
		m.resyncs.WithLabelValues(subscription).Inc()
	}
}

func (m *agentMetrics) heartbeat(key types.NamespacedName, at time.Time) {
	if m != nil {
		m.heartbeats.WithLabelValues(key.Namespace, key.Name).Set(float64(at.Unix()))
	}
}

func (m *agentMetrics) heartbeatGone(key types.NamespacedName) {
	if m != nil {
		m.heartbeats.DeleteLabelValues(key.Namespace, key.Name)
	}
}

// metricsExporter registers the agent's metrics while the manager is the
// leader, so a standby reports none of them, and unregisters them when the
// manager stops.
type metricsExporter struct {
	metrics  *agentMetrics
	registry prometheus.Registerer
}

func (e *metricsExporter) Start(ctx context.Context) error {
	collectors := e.metrics.collectors()
	for i, c := range collectors {
		if err := e.registry.Register(c); err != nil {
			for _, registered := range collectors[:i] {
				e.registry.Unregister(registered)
			}

			return fmt.Errorf("register the agent metrics: %w", err)
		}
	}
	<-ctx.Done()
	for _, c := range collectors {
		e.registry.Unregister(c)
	}

	return nil
}

func (*metricsExporter) NeedLeaderElection() bool { return true }
