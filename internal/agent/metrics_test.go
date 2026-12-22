// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
)

// epochRig writes a journal through the agent's own write paths, on a fake
// API server, and records what they report.
type epochRig struct {
	key      types.NamespacedName
	client   client.Client
	clock    *testingclock.FakeClock
	metrics  *agentMetrics
	recorder *events.FakeRecorder
	applier  *applier
}

func newEpochRig(t *testing.T) *epochRig {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := cometv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	d := &cometv1alpha1.ConfigDeployment{ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: "leaf1", UID: "deployment-uid"}}
	j := newJournal(d, "cluster-uid")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(d, j).WithStatusSubresource(d).Build()
	r := &epochRig{
		key: client.ObjectKeyFromObject(d), client: c, clock: testingclock.NewFakeClock(time.Unix(1700000000, 0)),
		metrics: newAgentMetrics(), recorder: events.NewFakeRecorder(16),
	}
	r.applier = &applier{client: c, live: c, config: applyConfig{clock: r.clock}, reporter: &epochReporter{events: r.recorder, metrics: r.metrics}}

	return r
}

// deployment returns the deployment at epoch, promoted under authorization.
func (r *epochRig) deployment(t *testing.T, epoch int64, authorization string) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	var d cometv1alpha1.ConfigDeployment
	if err := r.client.Get(t.Context(), r.key, &d); err != nil {
		t.Fatal(err)
	}
	d.Spec.ActivationEpoch = epoch
	d.Spec.ActiveRevisionRef = &cometv1alpha1.RolloutObjectReference{Name: "leaf1-b"}
	d.Spec.AuthorizationRef = &cometv1alpha1.ObjectIdentity{Name: authorization, UID: "uid-" + authorization}
	d.Spec.Recovery = &cometv1alpha1.Recovery{TargetRevisionRef: &cometv1alpha1.RolloutObjectReference{Name: "leaf1-a"}}

	return &d
}

// write writes the journal as change makes it, as the applier does.
func (r *epochRig) write(t *testing.T, change func(*cometv1alpha1.ActivationJournal, metav1.Time) (*cometv1alpha1.ActivationJournal, error)) {
	t.Helper()
	if !r.applier.write(t.Context(), r.key, "deployment-uid", change) {
		t.Fatal("the journal write did not land")
	}
}

// accept records the deployment's epoch as Accepted.
func (r *epochRig) accept(t *testing.T, d *cometv1alpha1.ConfigDeployment) {
	t.Helper()
	r.write(t, func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
		return accepted(j, d, "sha256:rendered", now), nil
	})
}

// events returns the events recorded so far.
func (r *epochRig) events() []string {
	var out []string
	for {
		select {
		case e := <-r.recorder.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func (r *epochRig) count(step, outcome string) float64 {
	return testutil.ToFloat64(r.metrics.activations.WithLabelValues(step, outcome))
}

// wantEvents checks the events by type, reason and the start of the note.
func wantEvents(t *testing.T, got []string, want ...string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("events = %q, want %d starting %q", got, len(want), want)
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Errorf("event %d = %q, want it to start %q", i, got[i], want[i])
		}
	}
}

// A successful activation and a recovered one each count every step, and
// report it in an event that names the authorization and the epoch.
func TestActivationReports(t *testing.T) {
	r := newEpochRig(t)

	first := r.deployment(t, 1, "release-1")
	r.accept(t, first)
	r.write(t, func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
		return advanced(j, 1, cometv1alpha1.ActivationStageAccepted, cometv1alpha1.ActivationStageApplied, "", now)
	})
	r.write(t, func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
		return committedJournal(j, 1, nil, now)
	})
	wantEvents(t, r.events(),
		"Normal EpochAccepted authorization release-1, epoch 1: the agent accepted ConfigRevision leaf1-b",
		"Normal EpochApplied authorization release-1, epoch 1: ",
		"Normal EpochCommitted authorization release-1, epoch 1: the agent committed ConfigRevision leaf1-b",
	)

	second := r.deployment(t, 2, "release-2")
	r.accept(t, second)
	r.write(t, func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
		return advanced(j, 2, cometv1alpha1.ActivationStageAccepted, cometv1alpha1.ActivationStageApplied, "", now)
	})
	r.write(t, func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
		return unhealthyJournal(j, 2, "peer 192.0.2.1 left Established", nil, now)
	})
	// Recovery settles the epoch through its own path.
	r.applier.settle(t.Context(), &recovery{key: r.key, uid: "deployment-uid", epoch: 2}, cometv1alpha1.ActivationStageRecovered, "")
	wantEvents(t, r.events(),
		"Normal EpochAccepted authorization release-2, epoch 2: ",
		"Normal EpochApplied authorization release-2, epoch 2: ",
		"Warning HealthCheckFailed authorization release-2, epoch 2: peer 192.0.2.1 left Established",
		"Normal EpochRecovered authorization release-2, epoch 2: a read confirmed that the element is back on ConfigRevision leaf1-a",
	)

	for _, c := range []struct {
		step, outcome string
		want          float64
	}{
		{stepAccept, outcomeAccepted, 2},
		{stepApply, outcomeApplied, 2},
		{stepCommit, outcomeCommitted, 1},
		{stepCommit, outcomeHealthCheckFailed, 1},
		{stepRecover, outcomeRecovered, 1},
		{stepAccept, outcomeRefused, 0},
		{stepApply, outcomeApplyFailed, 0},
		{stepRecover, outcomeDegraded, 0},
	} {
		if got := r.count(c.step, c.outcome); got != c.want {
			t.Errorf("activations{%s, %s} = %v, want %v", c.step, c.outcome, got, c.want)
		}
	}

	// A write that finds the journal moved on reports nothing.
	if r.applier.write(t.Context(), r.key, "deployment-uid", func(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
		return committedJournal(j, 2, nil, now)
	}) {
		t.Fatal("a commit of a recovered epoch landed")
	}
	if got := r.events(); len(got) != 0 || r.count(stepCommit, outcomeCommitted) != 1 {
		t.Errorf("a write that did not land reported %q", got)
	}
}

// A refused promotion reports its reason, its authorization and its epoch,
// once: the refusal is recorded once.
func TestRefusalReport(t *testing.T) {
	rig := newEpochRig(t)
	r := &activationReconciler{
		elements: networkElementReconciler{client: rig.client}, live: rig.client, clock: rig.clock,
		reporter: &epochReporter{events: rig.recorder, metrics: rig.metrics},
	}
	d := rig.deployment(t, 4, "release-4")
	var j cometv1alpha1.ActivationJournal
	if err := rig.client.Get(t.Context(), rig.key, &j); err != nil {
		t.Fatal(err)
	}
	v := refusedFor(cometv1alpha1.DeploymentReasonDigestMismatch, "epoch %d promotes a digest the revision does not render as", 4)
	if err := r.decline(t.Context(), d, &j, v); err != nil {
		t.Fatal(err)
	}
	wantEvents(t, rig.events(),
		"Warning PromotionRefused authorization release-4, epoch 4: refused for good (DigestMismatch): epoch 4 promotes a digest",
	)
	if got := rig.count(stepAccept, outcomeRefused); got != 1 {
		t.Errorf("activations{accept, Refused} = %v, want 1", got)
	}

	// The next reconcile finds the refusal recorded and reports nothing. The
	// fake API server holds no promotion, so the test promotes again.
	if err := rig.client.Get(t.Context(), rig.key, &j); err != nil {
		t.Fatal(err)
	}
	d = rig.deployment(t, 4, "release-4")
	_, again := journalVerdict(&j, d)
	if again == nil || !again.recorded {
		t.Fatalf("verdict = %+v, want the recorded refusal", again)
	}
	if err := r.decline(t.Context(), d, &j, again); err != nil {
		t.Fatal(err)
	}
	if got := rig.events(); len(got) != 0 || rig.count(stepAccept, outcomeRefused) != 1 {
		t.Errorf("a recorded refusal reported %q again", got)
	}
}

// An epoch another agent accepted after this agent's first read of the
// journal reports nothing until acceptedDeadline, and then one ApplyFailed.
func TestForeignEpochReport(t *testing.T) {
	rig := newEpochRig(t)
	r := &activationReconciler{
		elements: networkElementReconciler{client: rig.client}, live: rig.client, clock: rig.clock,
		reporter: &epochReporter{events: rig.recorder, metrics: rig.metrics},
		config:   activationConfig{applier: idleApplier{}},
	}
	d := rig.deployment(t, 1, "release-1")
	d.Spec.Activation = &cometv1alpha1.ActivationSettings{StabilizationSeconds: 60, ApplyTimeoutSeconds: 30}
	settle := func() *cometv1alpha1.ActivationJournal {
		t.Helper()
		var j cometv1alpha1.ActivationJournal
		if err := rig.client.Get(t.Context(), rig.key, &j); err != nil {
			t.Fatal(err)
		}
		next, _, err := r.settlePending(t.Context(), rig.key, d, &j, "leaf1")
		if err != nil {
			t.Fatal(err)
		}

		return next
	}

	// The first read finds nothing Accepted. Then another agent accepts the
	// epoch, and reports that itself.
	settle()
	rig.accept(t, d)
	rig.events()
	entry := journalEpoch(settle(), 1)
	if entry == nil || entry.Stage != cometv1alpha1.ActivationStageAccepted {
		t.Fatalf("epoch 1 = %+v, want Accepted", entry)
	}
	// The other agent may still be reading the peers before its Set, and
	// then sending it, each within the apply timeout of 30s. At 1.5 apply
	// timeouts, past one apply timeout and the lease, the epoch is still its.
	rig.clock.SetTime(entry.UpdatedAt.Add(45*time.Second + 15*time.Second + time.Second))
	if e := journalEpoch(settle(), 1); e == nil || e.Stage != cometv1alpha1.ActivationStageAccepted {
		t.Fatalf("epoch 1 = %+v at 1.5 apply timeouts, want Accepted", e)
	}
	if got := rig.events(); len(got) != 0 || rig.count(stepApply, outcomeApplyFailed) != 0 {
		t.Fatalf("at 1.5 apply timeouts, the epoch reported %q", got)
	}
	deadline := acceptedDeadline(entry, d, string(d.UID))
	if want := entry.UpdatedAt.Add(2*30*time.Second + 15*time.Second + time.Second); !deadline.Equal(want) {
		t.Fatalf("deadline = %s, want two apply timeouts, the lease and a second after %s", deadline, entry.UpdatedAt)
	}
	rig.clock.SetTime(deadline.Add(-time.Millisecond))
	settle()
	if got := rig.events(); len(got) != 0 || rig.count(stepApply, outcomeApplyFailed) != 0 {
		t.Fatalf("before its deadline, the epoch reported %q", got)
	}

	rig.clock.SetTime(deadline)
	if e := journalEpoch(settle(), 1); e == nil || e.Stage != cometv1alpha1.ActivationStageApplyFailed {
		t.Fatalf("epoch 1 = %+v at its deadline, want ApplyFailed", e)
	}
	settle()
	wantEvents(t, rig.events(), "Warning ApplyFailed authorization release-1, epoch 1: the agent stopped after it accepted epoch 1")
	if got := rig.count(stepApply, outcomeApplyFailed); got != 1 {
		t.Errorf("activations{apply, ApplyFailed} = %v, want 1", got)
	}
}

func sessionGauge(m *agentMetrics, element string, p phase) float64 {
	return testutil.ToFloat64(m.sessions.WithLabelValues(installNamespace, element, sessionStates[p]))
}

// A dropped session moves its element's gauge from Verified to Lost, and a
// stopped one takes the element's series away.
func TestSessionStateGauge(t *testing.T) {
	clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))
	f, want := offline(t, clk, testSerial)
	m := newAgentMetrics()
	f.sessions.metrics = m
	f.sessions.ensure(f.key, want)
	until(t, "the session is verified", func() bool { return sessionGauge(m, f.key.Name, phaseVerified) == 1 })
	for p := range sessionStates {
		if want := map[bool]float64{true: 1}[p == phaseVerified]; sessionGauge(m, f.key.Name, p) != want {
			t.Errorf("state %s = %v, want %v", sessionStates[p], sessionGauge(m, f.key.Name, p), want)
		}
	}

	f.target.DropConnections()
	until(t, "the session is lost", func() bool {
		return sessionGauge(m, f.key.Name, phaseLost) == 1 && sessionGauge(m, f.key.Name, phaseVerified) == 0
	})

	f.sessions.stop(f.key)
	if n := testutil.CollectAndCount(m.sessions); n != 0 {
		t.Errorf("%d session series after the session stopped, want none", n)
	}
}

// A subscription that ends on a live session is opened again, and counted.
func TestResyncCounted(t *testing.T) {
	f, want := offlineWith(t, chassisConfig)
	session, err := gnmi.Dial(t.Context(), want.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))
	m := newAgentMetrics()
	c := newConfigWatches(clk)
	c.enqueue, c.metrics = (&queueLog{}).add, m
	w := c.ensure(f.key, session, "platform", nil, nil)
	t.Cleanup(func() { c.stop(f.key) })
	synced := func() bool { ok, err := w.state(); return ok && err == nil }
	until(t, "the subscription is in place", synced)
	resyncs := func() float64 { return testutil.ToFloat64(m.resyncs.WithLabelValues(subscriptionConfig)) }
	if got := resyncs(); got != 0 {
		t.Fatalf("resyncs = %v before any subscription ended, want 0", got)
	}

	f.target.EndSubscriptions()
	until(t, "the agent waits to subscribe again", func() bool { ok, _ := w.state(); return !ok && clk.HasWaiters() })
	clk.Step(2 * backoffMin)
	until(t, "the subscription is in place again", synced)
	if got := resyncs(); got != 1 {
		t.Errorf("resyncs = %v, want 1", got)
	}
}

// Every series the agent exports is named for the agent, so none collides
// with the controller's, and every label value a counter takes is reported
// from the start.
func TestAgentMetricsRegister(t *testing.T) {
	m := newAgentMetrics()
	registry := prometheus.NewPedanticRegistry()
	for _, c := range m.collectors() {
		if err := registry.Register(c); err != nil {
			t.Fatal(err)
		}
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	series := map[string]int{}
	for _, f := range families {
		if !strings.HasPrefix(f.GetName(), "comet_agent_") {
			t.Errorf("metric %s is not named comet_agent_*", f.GetName())
		}
		series[f.GetName()] = len(f.GetMetric())
	}
	if got := series["comet_agent_activations_total"]; got != 8 {
		t.Errorf("activations has %d series, want 8: every step and outcome", got)
	}
	if got := series["comet_agent_subscription_resyncs_total"]; got != len(subscriptionNames) {
		t.Errorf("resyncs has %d series, want %d", got, len(subscriptionNames))
	}
}
