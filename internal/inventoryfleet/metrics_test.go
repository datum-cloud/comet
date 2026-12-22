// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package inventoryfleet

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	clocktesting "k8s.io/utils/clock/testing"
)

// gather returns every sample of the registry by metric name and labels, as
// "name{label=value,...}".
func gather(t *testing.T, r *prometheus.Registry) map[string]float64 {
	t.Helper()
	families, err := r.Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, family := range families {
		for _, m := range family.GetMetric() {
			key := family.GetName()
			for i, l := range m.GetLabel() {
				if i == 0 {
					key += "{"
				} else {
					key += ","
				}
				key += l.GetName() + "=" + l.GetValue()
			}
			if len(m.GetLabel()) > 0 {
				key += "}"
			}
			switch {
			case m.GetGauge() != nil:
				got[key] = m.GetGauge().GetValue()
			case m.GetCounter() != nil:
				got[key] = m.GetCounter().GetValue()
			}
		}
	}

	return got
}

// A scripted run: the sync starts, succeeds, then writes and fails.
func TestMetricsReportAScriptedRun(t *testing.T) {
	clock := clocktesting.NewFakeClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	m := NewMetrics(clock)
	registry := prometheus.NewRegistry()
	if err := m.Register(registry); err != nil {
		t.Fatal(err)
	}
	const (
		age     = "comet_inventory_fleet_seconds_since_last_sync"
		written = "comet_inventory_fleet_objects_written_total"
		failed  = "comet_inventory_fleet_mapping_failures_total"
	)

	// Before the first sync the time counts from the start.
	clock.Step(90 * time.Second)
	if got := gather(t, registry)[age]; got != 90 {
		t.Errorf("age before the first sync = %v, want 90", got)
	}

	m.Synced()
	clock.Step(20 * time.Second)
	if got := gather(t, registry)[age]; got != 20 {
		t.Errorf("age after a sync = %v, want 20", got)
	}

	m.Written("site-a")
	m.Written("site-a")
	m.Written("site-b")
	m.Failed(ReasonPlatformUnmapped)
	m.Failed(ReasonElementConflict)
	m.Failed(ReasonElementConflict)
	m.Failed(ReasonFailureDomainTooLong)
	clock.Step(5 * time.Second)
	got := gather(t, registry)
	for key, want := range map[string]float64{
		age:                                      25,
		written + "{site=site-a}":                2,
		written + "{site=site-b}":                1,
		failed + "{reason=PlatformUnmapped}":     1,
		failed + "{reason=ElementConflict}":      2,
		failed + "{reason=FailureDomainTooLong}": 1,
	} {
		if got[key] != want {
			t.Errorf("%s = %v, want %v", key, got[key], want)
		}
	}

	m.Synced()
	if got := gather(t, registry)[age]; got != 0 {
		t.Errorf("age right after a sync = %v, want 0", got)
	}
}

// The prober reports Fleet coming back once, not on every answer, and a probe
// that fails reports not up.
func TestProberReportsTransitions(t *testing.T) {
	var (
		answers = []error{errors.New("down"), nil, nil, errors.New("down"), nil}
		ups     int
		results []bool
	)
	p := &prober{
		onUp:     func() { ups++ },
		onResult: func(up bool) { results = append(results, up) },
	}
	p.check = func(context.Context) error {
		next := answers[0]
		answers = answers[1:]

		return next
	}
	for range 5 {
		p.probe(t.Context())
	}
	if ups != 2 {
		t.Errorf("up transitions = %d, want 2", ups)
	}
	want := []bool{false, true, true, false, true}
	for i := range want {
		if results[i] != want[i] {
			t.Fatalf("results = %v, want %v", results, want)
		}
	}
	if !p.up.Load() {
		t.Error("the prober is down after the last answer")
	}
}
