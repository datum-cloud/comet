// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package bundle

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
)

// monitoringKinds are the kinds the Prometheus operator serves. Only
// config/monitoring may render them.
var monitoringKinds = []string{"PodMonitor", "PrometheusRule", "ServiceMonitor", "Probe"}

// TestCoreHasNoMonitoringKind keeps the core installable on a cluster that
// does not run the Prometheus operator.
func TestCoreHasNoMonitoringKind(t *testing.T) {
	for _, dir := range []string{"base", "crd", "provider", "webhook-install", "examples/overlay"} {
		b := render(t, dir)
		for _, kind := range monitoringKinds {
			if got := b.of(kind); len(got) != 0 {
				t.Errorf("config/%s renders %d %s objects; the core must render with no monitoring kind", dir, len(got), kind)
			}
		}
		for _, u := range b {
			if g := u.GroupVersionKind().Group; g == "monitoring.coreos.com" {
				t.Errorf("config/%s renders %s %s from %s", dir, u.GetKind(), u.GetName(), g)
			}
		}
	}
}

// TestMonitorsSelectTheirPods checks each PodMonitor against the Deployment it
// is for: its selector matches the pod template's labels, and the port it
// scrapes is a container port of that name.
func TestMonitorsSelectTheirPods(t *testing.T) {
	core := render(t, "base")
	monitors := render(t, "monitoring").of("PodMonitor")
	if len(monitors) != 2 {
		t.Fatalf("config/monitoring renders %d PodMonitors, want 2 (controller and agent)", len(monitors))
	}
	for _, component := range []string{"controller", "agent"} {
		d := deployment(t, core, "comet-"+component)
		m := monitorOf(t, monitors, "comet-"+component)
		if m.GetNamespace() != namespace {
			t.Errorf("%s: monitor is in namespace %q, want %q", m.GetName(), m.GetNamespace(), namespace)
		}
		ns, _, _ := unstructured.NestedStringSlice(m.Object, "spec", "namespaceSelector", "matchNames")
		if len(ns) != 1 || ns[0] != d.Namespace {
			t.Errorf("%s: namespaceSelector.matchNames = %v, want [%s]", m.GetName(), ns, d.Namespace)
		}
		match, found, err := unstructured.NestedStringMap(m.Object, "spec", "selector", "matchLabels")
		if err != nil || !found || len(match) == 0 {
			t.Fatalf("%s: no selector.matchLabels (%v)", m.GetName(), err)
		}
		selector := labels.SelectorFromSet(match)
		if !selector.Matches(labels.Set(d.Spec.Template.Labels)) {
			t.Errorf("%s: selector %v does not match the pods of %s, labeled %v", m.GetName(), match, d.Name, d.Spec.Template.Labels)
		}
		// The other Deployment's pods are not selected.
		other := "agent"
		if component == "agent" {
			other = "controller"
		}
		if selector.Matches(labels.Set(deployment(t, core, "comet-"+other).Spec.Template.Labels)) {
			t.Errorf("%s: selector %v also matches the %s's pods", m.GetName(), match, other)
		}
		endpoint := endpointOf(t, m)
		port, _ := endpoint["port"].(string)
		var containerPort int32
		for _, c := range d.Spec.Template.Spec.Containers {
			for _, p := range c.Ports {
				if p.Name == port {
					containerPort = p.ContainerPort
				}
			}
		}
		if port != "metrics" || containerPort != 8080 {
			t.Errorf("%s: scrapes port %q (container port %d), want the one named metrics on 8080", m.GetName(), port, containerPort)
		}
	}
	// The agent's series carry a namespace label of their own, which the scrape
	// must keep for the rules to read it.
	if honor, _ := endpointOf(t, monitorOf(t, monitors, "comet-agent"))["honorLabels"].(bool); !honor {
		t.Error("comet-agent: honorLabels is not set, so the scrape renames the series' namespace label")
	}
}

func endpointOf(t *testing.T, m *unstructured.Unstructured) map[string]any {
	t.Helper()
	eps, _, _ := unstructured.NestedSlice(m.Object, "spec", "podMetricsEndpoints")
	if len(eps) != 1 {
		t.Fatalf("%s: %d endpoints, want 1", m.GetName(), len(eps))
	}
	ep, _ := eps[0].(map[string]any)
	return ep
}

func monitorOf(t *testing.T, monitors []*unstructured.Unstructured, name string) *unstructured.Unstructured {
	t.Helper()
	for _, m := range monitors {
		if m.GetName() == name {
			return m
		}
	}
	t.Fatalf("no PodMonitor named %s", name)
	return nil
}

// TestMonitoringRulesRender checks that the component ships the one
// PrometheusRule the rule tests in hack/rules run against, with every alert.
func TestMonitoringRulesRender(t *testing.T) {
	rules := render(t, "monitoring").of("PrometheusRule")
	if len(rules) != 1 {
		t.Fatalf("config/monitoring renders %d PrometheusRules, want 1", len(rules))
	}
	groups, _, _ := unstructured.NestedSlice(rules[0].Object, "spec", "groups")
	alerts := map[string]bool{}
	for _, g := range groups {
		group, _ := g.(map[string]any)
		rs, _ := group["rules"].([]any)
		for _, r := range rs {
			rule, _ := r.(map[string]any)
			if name, ok := rule["alert"].(string); ok {
				alerts[name] = true
			}
		}
	}
	for _, want := range []string{
		"CometDeploymentDegraded", "CometDeploymentRecoveryConflict", "CometDeploymentDrifted",
		"CometElementNoVerifiedSession", "CometAgentHeartbeatStale", "CometReleaseFailedUnverified", "CometReleaseTargetStuck",
	} {
		if !alerts[want] {
			t.Errorf("config/monitoring has no alert %s", want)
		}
	}
}
