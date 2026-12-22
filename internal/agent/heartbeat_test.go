// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	testingclock "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/testenv"
)

// A status change carries a heartbeat, and so does a status with nothing
// new once the last heartbeat is heartbeatInterval old.
func TestHeartbeatStamp(t *testing.T) {
	clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))
	h := newHeartbeats(clk, "v1.2.3", nil)
	at := func(d time.Duration) *metav1.Time { return ptr.To(metav1.NewTime(time.Unix(1700000000, 0).Add(d))) }
	before := cometv1alpha1.ConfigDeploymentStatus{HeartbeatTime: at(-29 * time.Second), AgentVersion: "v1.2.3"}

	after := *before.DeepCopy()
	if h.stamp(&before, &after) {
		t.Error("stamped a status with nothing new and a heartbeat 29s old")
	}
	after.ObservedGeneration = 2
	if !h.stamp(&before, &after) || !after.HeartbeatTime.Equal(at(0)) {
		t.Errorf("heartbeat = %v after a status change, want %v", after.HeartbeatTime, at(0))
	}

	clk.Step(time.Second + 500*time.Millisecond)
	after = *before.DeepCopy()
	// The API keeps whole seconds.
	if !h.stamp(&before, &after) || !after.HeartbeatTime.Equal(at(time.Second)) || after.AgentVersion != "v1.2.3" {
		t.Errorf("status = %v, %q once the heartbeat is due, want %v, v1.2.3", after.HeartbeatTime, after.AgentVersion, at(time.Second))
	}

	before.AgentVersion = "v1.2.2"
	clk.SetTime(time.Unix(1700000000, 0))
	after = *before.DeepCopy()
	if !h.stamp(&before, &after) || after.AgentVersion != "v1.2.3" {
		t.Errorf("agentVersion = %q after an upgrade, want v1.2.3", after.AgentVersion)
	}

	// A previous leader's clock can be ahead of this one's.
	before = cometv1alpha1.ConfigDeploymentStatus{HeartbeatTime: at(10 * time.Second), AgentVersion: "v1.2.3"}
	after = *before.DeepCopy()
	if !h.stamp(&before, &after) || !after.HeartbeatTime.Equal(at(0)) {
		t.Errorf("heartbeat = %v over one ahead of the clock, want %v", after.HeartbeatTime, at(0))
	}
}

// The applier's RequiresAgentRecovery patch carries a heartbeat too.
func TestRecoveryReportHeartbeat(t *testing.T) {
	r := newEpochRig(t)
	d := r.deployment(t, 3, "release-3")
	if err := r.client.Update(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	r.applier.heartbeats = newHeartbeats(r.clock, "v1.2.3", nil)
	r.applier.reportRecovery(t.Context(), r.key, 3, nil, cometv1alpha1.DeploymentReasonNoEligibleRecovery, "the target is gone")
	if err := r.client.Get(t.Context(), r.key, d); err != nil {
		t.Fatal(err)
	}
	if c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionRequiresAgentRecovery); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("RequiresAgentRecovery = %+v, want True", c)
	}
	if hb := d.Status.HeartbeatTime; hb == nil || !hb.Time.Equal(r.clock.Now()) || d.Status.AgentVersion != "v1.2.3" {
		t.Errorf("heartbeat = %v, %q, want %v, v1.2.3", hb, d.Status.AgentVersion, r.clock.Now())
	}
}

// A deployment is queued every heartbeatInterval, also when no report
// follows, as when its reconcile fails, and no more once it is forgotten.
func TestHeartbeatQueue(t *testing.T) {
	clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))
	h := newHeartbeats(clk, "", nil)
	queue := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[reconcile.Request]())
	t.Cleanup(queue.ShutDown)
	if err := h.source().Start(t.Context(), queue); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = h.Start(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })

	key := types.NamespacedName{Namespace: installNamespace, Name: "leaf1"}
	h.reported(key, &cometv1alpha1.ConfigDeploymentStatus{HeartbeatTime: ptr.To(metav1.NewTime(clk.Now()))})
	for i := range 2 {
		until(t, "the next heartbeat is timed", clk.HasWaiters)
		clk.Step(heartbeatInterval - time.Second)
		if queue.Len() != 0 {
			t.Fatalf("round %d: queued before the heartbeat is due", i)
		}
		clk.Step(time.Second)
		until(t, "the deployment is queued", func() bool { return queue.Len() == 1 })
		item, _ := queue.Get()
		queue.Done(item)
		if item.NamespacedName != key {
			t.Fatalf("queued %v, want %v", item.NamespacedName, key)
		}
	}

	h.forget(key)
	until(t, "the timer stops", func() bool { return !clk.HasWaiters() })
	clk.Step(2 * heartbeatInterval)
	stays(t, "the queue of a forgotten deployment", func() bool { return queue.Len() == 0 })
}

// TestHeartbeat runs an agent, with the access the generated role gives it
// and a fake clock for its heartbeats. With nothing else to report, the
// heartbeat advances once 30s pass, and stops once the agent is not the
// leader any more.
func TestHeartbeat(t *testing.T) {
	env := testenv.Start(t)
	createNamespace(t, env)
	env = asAgent(t, env)
	clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))
	registry := prometheus.NewRegistry()
	mgr, err := ctrl.NewManager(env.Config, ctrl.Options{
		Scheme:                  env.Scheme,
		Metrics:                 metricsserver.Options{BindAddress: "0"},
		Controller:              config.Controller{SkipNameValidation: ptr.To(true)},
		LeaderElection:          true,
		LeaderElectionID:        "comet-agent-heartbeat",
		LeaderElectionNamespace: installNamespace,
		LeaseDuration:           ptr.To(3 * time.Second),
		RenewDeadline:           ptr.To(2 * time.Second),
		RetryPeriod:             ptr.To(200 * time.Millisecond),
	})
	if err != nil {
		t.Fatal(err)
	}
	runAgentWith(t, mgr, newSessions(clock.RealClock{}), nil,
		activationConfig{heartbeatClock: clk, version: "v1.2.3-test", registry: registry}, true)

	f := newFixture(t, env, nil, "element-1")
	f.createElement(t, testSite, testSerial, nil)
	var element cometv1alpha1.NetworkElement
	if err := f.Get(t.Context(), f.key, &element); err != nil {
		t.Fatal(err)
	}
	d := &cometv1alpha1.ConfigDeployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.key.Namespace, Name: f.key.Name},
		Spec: cometv1alpha1.ConfigDeploymentSpec{
			NetworkElementRef: cometv1alpha1.ObjectIdentity{Name: element.Name, UID: string(element.UID)},
			Source:            cometv1alpha1.ConfigSourceShadow,
		},
	}
	if err := f.Create(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	status := func() cometv1alpha1.ConfigDeploymentStatus {
		var d cometv1alpha1.ConfigDeployment
		if err := f.Get(t.Context(), f.key, &d); err != nil {
			t.Fatal(err)
		}

		return d.Status
	}
	heartbeatAt := func(at time.Time) func() bool {
		return func() bool {
			s := status()

			return s.HeartbeatTime != nil && s.HeartbeatTime.Time.Equal(at) && s.AgentVersion == "v1.2.3-test"
		}
	}
	start := clk.Now()
	until(t, "the agent reports, with a heartbeat", func() bool {
		s := status()
		accepted := acceptedCondition(&cometv1alpha1.ConfigDeployment{Status: s})

		// Staging has reported too, so no report is still on its way when
		// the clock steps.
		return heartbeatAt(start)() && s.BoundDeploymentUID != "" && accepted.Reason == cometv1alpha1.DeploymentReasonActivationNotSupported &&
			meta.FindStatusCondition(s.Conditions, cometv1alpha1.DeploymentConditionStaged) != nil
	})
	wantGauge := func(at time.Time) func() bool {
		return func() bool {
			families, err := registry.Gather()
			if err != nil {
				t.Fatal(err)
			}
			for _, family := range families {
				if family.GetName() != "comet_agent_heartbeat_timestamp_seconds" {
					continue
				}
				for _, m := range family.GetMetric() {
					labels := map[string]string{}
					for _, l := range m.GetLabel() {
						labels[l.GetName()] = l.GetValue()
					}
					if len(labels) == 2 && labels["namespace"] == f.key.Namespace && labels["deployment"] == f.key.Name && m.GetGauge().GetValue() == float64(at.Unix()) {
						return true
					}
				}
			}

			return false
		}
	}
	until(t, "the heartbeat is exported", wantGauge(start))

	// Nothing else changes, so only the timer writes the next one.
	until(t, "the next heartbeat is timed", clk.HasWaiters)
	clk.Step(heartbeatInterval - time.Second)
	stays(t, "the heartbeat before it is due", heartbeatAt(start))
	clk.Step(time.Second)
	next := clk.Now()
	until(t, "the heartbeat advances after 30s", heartbeatAt(next))
	until(t, "the new heartbeat is exported", wantGauge(next))

	// Another holder takes the lease and never renews it. The agent cannot
	// renew it any more, stops leading and stops exporting its metrics.
	until(t, "the lease is taken", func() bool {
		var lease coordinationv1.Lease
		if err := env.Client.Get(t.Context(), types.NamespacedName{Namespace: installNamespace, Name: "comet-agent-heartbeat"}, &lease); err != nil {
			t.Fatal(err)
		}
		lease.Spec.HolderIdentity = ptr.To("other")
		lease.Spec.RenewTime = ptr.To(metav1.NowMicro())
		lease.Spec.LeaseDurationSeconds = ptr.To(int32(3600))

		return env.Client.Update(t.Context(), &lease) == nil
	})
	until(t, "the agent is no longer the leader", func() bool {
		families, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}

		return len(families) == 0
	})
	clk.Step(2 * heartbeatInterval)
	stays(t, "the heartbeat of an agent that is not the leader", heartbeatAt(next))
}
