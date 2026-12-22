// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package inventoryfleet

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"k8s.io/utils/clock"
)

// Metrics are the three the design's Operations section lists for the sync:
// time since the last successful sync, objects written and mapping failures.
type Metrics struct {
	clock clock.PassiveClock

	// since is when the sync last succeeded, or started, until it first does.
	mu    sync.Mutex
	since time.Time

	secondsSince prometheus.GaugeFunc
	written      *prometheus.CounterVec
	failures     *prometheus.CounterVec
}

// NewMetrics returns the metrics, counting from the clock's now.
func NewMetrics(clk clock.PassiveClock) *Metrics {
	m := &Metrics{clock: clk, since: clk.Now()}
	m.secondsSince = prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "comet_inventory_fleet_seconds_since_last_sync",
		Help: "Seconds since the sync last read Fleet and brought every site cluster up to date, or since it started if it has not yet.",
	}, m.age)
	m.written = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "comet_inventory_fleet_objects_written_total",
		Help: "NetworkElements created or updated, and statuses written, by site.",
	}, []string{"site"})
	m.failures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "comet_inventory_fleet_mapping_failures_total",
		Help: "Fleet records the sync could not map or could not write, by reason.",
	}, []string{"reason"})

	return m
}

// Collectors returns the collectors to register.
func (m *Metrics) Collectors() []prometheus.Collector {
	return []prometheus.Collector{m.secondsSince, m.written, m.failures}
}

// Register registers the collectors with r.
func (m *Metrics) Register(r prometheus.Registerer) error {
	for _, c := range m.Collectors() {
		if err := r.Register(c); err != nil {
			return err
		}
	}

	return nil
}

// Synced records that every site cluster is now up to date with Fleet.
func (m *Metrics) Synced() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.since = m.clock.Now()
}

// Written counts one object written to the site's cluster.
func (m *Metrics) Written(site string) {
	m.written.WithLabelValues(site).Inc()
}

// Failed counts one failure with a reason.
func (m *Metrics) Failed(reason string) {
	m.failures.WithLabelValues(reason).Inc()
}

func (m *Metrics) age() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.clock.Since(m.since).Seconds()
}
