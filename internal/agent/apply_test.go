// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/pkg/gnmitest"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// applyEnv is one API server, a provider and the agents a test starts and
// stops, which apply epochs on one fake clock. The targets run on it too.
type applyEnv struct {
	*stagingEnv
	clock *clocktesting.FakeClock

	mu      sync.Mutex
	windows map[types.NamespacedName]chan int64
	// judged holds the health leaves each element's judge has taken, by
	// path and value.
	judged map[types.NamespacedName][]string
	// held holds each element's worker after its last journal write until the
	// channel closes.
	held map[types.NamespacedName]chan struct{}
	// finished receives each epoch whose worker has stopped, by element.
	finished map[types.NamespacedName]chan int64
	// unjudged counts each element's comparisons that could not judge the
	// owned config.
	unjudged map[types.NamespacedName]int
	// cleanlyJudged counts each element's comparisons that judged the owned
	// config.
	cleanlyJudged map[types.NamespacedName]int
	// onLost runs once, when the element's window next ends lost, and
	// onOpened when one next opens.
	onLost, onOpened map[types.NamespacedName]func()
	// holdDowns counts the hold-downs started for each element's committed
	// epoch, and seenHoldDowns those a test has waited for.
	holdDowns, seenHoldDowns map[types.NamespacedName]int
	// recovers lets recovery run. Without it every recovery worker waits
	// until its agent stops, so a test sees the stage an epoch failed at.
	recovers bool
	// gates hold each element's recovery until they close, while recovers is
	// set. An element without one recovers at once.
	gates map[types.NamespacedName]chan struct{}
	// recovered receives each epoch whose recovery wrote its outcome, by
	// element.
	recovered map[types.NamespacedName]chan int64
	// onBackingOff runs each time the element's recovery worker has armed its
	// backoff timer.
	onBackingOff map[types.NamespacedName]func()
}

// holdRecovery keeps the element's recovery from starting until the returned
// function runs.
func (e *applyEnv) holdRecovery(f *stagingFixture) (release func()) {
	gate := make(chan struct{})
	e.mu.Lock()
	e.gates[f.key] = gate
	e.mu.Unlock()
	var once sync.Once

	return func() { once.Do(func() { close(gate) }) }
}

// newRecoverEnv is newApplyEnvWith with recovery let run.
func newRecoverEnv(t *testing.T, commitConfirmed bool) *applyEnv {
	t.Helper()
	e := newApplyEnvWith(t, commitConfirmed)
	e.recovers = true

	return e
}

// openGate is a closed channel: an element without a gate of its own
// recovers at once.
var openGate = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)

	return ch
}()

func (e *applyEnv) recoveredOf(key types.NamespacedName) chan int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.recovered[key] == nil {
		e.recovered[key] = make(chan int64, 16)
	}

	return e.recovered[key]
}

// once sets a hook that runs once, on the element's next event.
func (e *applyEnv) once(hooks map[types.NamespacedName]func(), f *stagingFixture, hook func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	hooks[f.key] = hook
}

// fire runs and clears the element's hook, if one is set.
func (e *applyEnv) fire(hooks map[types.NamespacedName]func(), key types.NamespacedName) {
	e.mu.Lock()
	hook := hooks[key]
	delete(hooks, key)
	e.mu.Unlock()
	if hook != nil {
		hook()
	}
}

// waitCompared waits until a window has judged the owned config n times in
// all.
func (e *applyEnv) waitCompared(t *testing.T, f *stagingFixture, n int) {
	t.Helper()
	until(t, fmt.Sprintf("%d comparisons judged the owned config", n), func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()

		return e.cleanlyJudged[f.key] >= n
	})
}

// waitUnjudged waits until a window has failed to judge the owned config n
// times in all.
func (e *applyEnv) waitUnjudged(t *testing.T, f *stagingFixture, n int) {
	t.Helper()
	until(t, fmt.Sprintf("%d comparisons could not judge the owned config", n), func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()

		return e.unjudged[f.key] >= n
	})
}

func (e *applyEnv) finishedOf(key types.NamespacedName) chan int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.finished[key] == nil {
		e.finished[key] = make(chan int64, 16)
	}

	return e.finished[key]
}

// waitFinished waits until the worker of the epoch has stopped, so it sends
// the element nothing more.
func (e *applyEnv) waitFinished(t *testing.T, f *stagingFixture, epoch int64) {
	t.Helper()
	timeout := time.After(waitTimeout)
	for {
		select {
		case got := <-e.finishedOf(f.key):
			if got == epoch {
				return
			}
		case <-timeout:
			t.Fatalf("the worker of epoch %d never stopped", epoch)
		}
	}
}

// hold keeps the element's next worker from stopping after its last journal
// write, and returns what lets it go.
func (e *applyEnv) hold(f *stagingFixture) (release func()) {
	ch := make(chan struct{})
	e.mu.Lock()
	e.held[f.key] = ch
	e.mu.Unlock()
	var once sync.Once

	return func() { once.Do(func() { close(ch) }) }
}

func judgedLeaf(path, value string) string { return path + "=" + value }

// waitJudged waits until the judge has taken the leaf with the value. A test
// steps the fake clock after it, so the timer never wins a race with it.
func (e *applyEnv) waitJudged(t *testing.T, f *stagingFixture, path, value string) {
	t.Helper()
	want := judgedLeaf(watchKey(gnmitest.MustParsePath(path)), fmt.Sprintf("%q", value))
	until(t, "the judge takes "+want, func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()

		return slices.Contains(e.judged[f.key], want)
	})
}

func newApplyEnv(t *testing.T) *applyEnv {
	t.Helper()

	return newApplyEnvWith(t, false)
}

// newApplyEnvWith is newApplyEnv, with commit-confirmed on the platform and
// on every target if commitConfirmed is set.
func newApplyEnvWith(t *testing.T, commitConfirmed bool) *applyEnv {
	t.Helper()
	e := &applyEnv{
		stagingEnv: newAgentsEnvWith(t, func(p *cometv1alpha1.Platform) { p.Spec.CommitConfirmed = commitConfirmed }),
		clock:      clocktesting.NewFakeClock(time.Now()),
		windows:    map[types.NamespacedName]chan int64{},
		judged:     map[types.NamespacedName][]string{},
		held:       map[types.NamespacedName]chan struct{}{},
		finished:   map[types.NamespacedName]chan int64{},
		unjudged:   map[types.NamespacedName]int{},

		cleanlyJudged: map[types.NamespacedName]int{},
		onLost:        map[types.NamespacedName]func(){},
		onOpened:      map[types.NamespacedName]func(){},
		recovered:     map[types.NamespacedName]chan int64{},
		gates:         map[types.NamespacedName]chan struct{}{},
		onBackingOff:  map[types.NamespacedName]func(){},
		holdDowns:     map[types.NamespacedName]int{},
		seenHoldDowns: map[types.NamespacedName]int{},
	}
	e.targetConfig = func(c *gnmitest.Config) {
		// Neighbors are keyed by address, so their state is reported per leaf.
		c.ListKeys = map[string][]string{"neighbor": {"neighbor-address"}}
		c.Clock = e.clock
		c.CommitConfirmed = commitConfirmed
	}
	return e
}

func (e *applyEnv) window(key types.NamespacedName) chan int64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.windows[key] == nil {
		e.windows[key] = make(chan int64, 16)
	}

	return e.windows[key]
}

// start runs an agent that applies, until stop or the end of the test.
func (e *applyEnv) start(t *testing.T) (stop func()) {
	t.Helper()
	mgr, err := ctrl.NewManager(e.agent.Config, ctrl.Options{
		Scheme:     e.Scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	apply := &applyConfig{
		clock:       e.clock,
		stabilizing: func(key types.NamespacedName, epoch int64) { e.window(key) <- epoch },
		observed: func(key types.NamespacedName, l gnmi.Leaf) {
			value, _ := scalarJSON(l.Value)
			e.mu.Lock()
			defer e.mu.Unlock()
			e.judged[key] = append(e.judged[key], judgedLeaf(watchKey(l.Path), value))
		},
		compared: func(key types.NamespacedName, judged bool) {
			e.mu.Lock()
			defer e.mu.Unlock()
			if judged {
				e.cleanlyJudged[key]++
			} else {
				e.unjudged[key]++
			}
		},
		lost:   func(key types.NamespacedName, _ int64) { e.fire(e.onLost, key) },
		opened: func(key types.NamespacedName, _ int64) { e.fire(e.onOpened, key) },
		holding: func(key types.NamespacedName) {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.holdDowns[key]++
		},
		finished: func(key types.NamespacedName, epoch int64) {
			e.mu.Lock()
			ch := e.held[key]
			delete(e.held, key)
			e.mu.Unlock()
			if ch != nil {
				<-ch
			}
			select {
			case e.finishedOf(key) <- epoch:
			default:
			}
		},
		recovering: func(ctx context.Context, key types.NamespacedName, _ int64) bool {
			e.mu.Lock()
			gate := e.gates[key]
			e.mu.Unlock()
			if gate == nil {
				gate = openGate
			}
			if !e.recovers {
				// A nil channel never receives: recovery waits for the end.
				gate = nil
			}
			select {
			case <-gate:
				return true
			case <-ctx.Done():
				return false
			}
		},
		backingOff: func(key types.NamespacedName) {
			e.mu.Lock()
			hook := e.onBackingOff[key]
			e.mu.Unlock()
			if hook != nil {
				hook()
			}
		},
		recovered: func(key types.NamespacedName, epoch int64) {
			select {
			case e.recoveredOf(key) <- epoch:
			default:
			}
		},
	}
	if err := setup(mgr, testSite, installNamespace, newSessions(clock.RealClock{}), e.net.providers(clock.RealClock{}), activationConfig{apply: apply}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("manager: %v", err)
			}
		})
	}
	t.Cleanup(stop)

	return stop
}

// waitWindow waits until the epoch's stabilization window has started.
func (e *applyEnv) waitWindow(t *testing.T, f *stagingFixture, epoch int64) {
	t.Helper()
	select {
	case got := <-e.window(f.key):
		if got != epoch {
			t.Fatalf("a window started for epoch %d, want %d", got, epoch)
		}
	case <-time.After(waitTimeout):
		t.Fatalf("no stabilization window started for epoch %d; journal %+v", epoch, f.journal(t).Spec)
	}
}

// bgpIntent is a BGP instance of element leaf1 in the default network
// instance, and a neighbor per address. eth1Intent names leaf1 too, and a
// revision's objects all name one element.
func bgpIntent(addresses ...string) []cometv1alpha1.RevisionResource {
	const element = "leaf1"
	families := []map[string]string{{"afi": "ipv4", "safi": "unicast"}}
	resource := func(kind, name string, spec map[string]any) cometv1alpha1.RevisionResource {
		spec["networkElementRef"] = map[string]string{"name": element}
		raw, _ := json.Marshal(spec)

		return cometv1alpha1.RevisionResource{APIVersion: cometv1alpha1.GroupVersion.String(), Kind: kind, Name: name, Spec: runtime.RawExtension{Raw: raw}}
	}
	out := []cometv1alpha1.RevisionResource{resource("BGPInstance", element+"-default", map[string]any{
		"networkInstance": "default", "localASN": 64500, "routerID": "203.0.113.1", "addressFamilies": families,
	})}
	for i, a := range addresses {
		out = append(out, resource("BGPNeighbor", fmt.Sprintf("%s-peer%d", element, i), map[string]any{
			"address": a, "peerASN": 64501, "addressFamilies": families,
		}))
	}

	return out
}

// applyRevision is a revision with eth1 at the MTU and the BGP intent.
func (f *stagingFixture) applyRevision(t *testing.T, mtu int, extra ...cometv1alpha1.RevisionResource) string {
	t.Helper()
	r := newRevision(t, f.element(t), f.env.platform, append([]cometv1alpha1.RevisionResource{eth1Intent(mtu)}, extra...)...)
	if err := f.Create(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	revisionDigests.Store(r.Name, r.Spec.ActivationDependencyDigest)

	return r.Name
}

// promoteWith writes the next epoch as comet-controller does, with the
// activation settings and recovery.
func (f *stagingFixture) promoteWith(t *testing.T, revision, rendered string, authorization cometv1alpha1.ObjectIdentity,
	settings cometv1alpha1.ActivationSettings, recovery *cometv1alpha1.Recovery) {
	t.Helper()
	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) {
		s.ActivationEpoch++
		s.ActiveRevisionRef = &cometv1alpha1.RolloutObjectReference{Name: revision}
		s.ActivationDependencyDigest, s.RenderedDigest = digestOf(revision), rendered
		s.AuthorizationRef = &authorization
		s.Activation = &settings
		s.Recovery = recovery
		for i := range ptr.Deref(recovery, cometv1alpha1.Recovery{}).Revocations {
			recovery.Revocations[i].Epoch = s.ActivationEpoch
		}
	})
}

// release promotes a revision to the next epoch with the settings, under a
// new Release, and returns the epoch.
func (f *stagingFixture) releaseWith(t *testing.T, name, revision, rendered string, settings cometv1alpha1.ActivationSettings) int64 {
	t.Helper()
	release := f.release(t, name, f.releaseTarget(t, revision))
	f.promoteWith(t, revision, rendered, identity(release), settings, nil)

	return f.deployment(t).Spec.ActivationEpoch
}

// waitStage waits until the journal holds the epoch at the stage, and returns
// its entry.
func (f *stagingFixture) waitStage(t *testing.T, epoch int64, stage cometv1alpha1.ActivationStage) *cometv1alpha1.JournalEpoch {
	t.Helper()
	var entry *cometv1alpha1.JournalEpoch
	defer func() {
		if t.Failed() {
			t.Logf("journal: %+v", f.journal(t).Spec)
		}
	}()
	until(t, fmt.Sprintf("epoch %d is %s", epoch, stage), func() bool {
		var j cometv1alpha1.ActivationJournal
		if f.Get(t.Context(), f.key, &j) != nil {
			return false
		}
		entry = journalEpoch(&j, epoch)

		return entry != nil && entry.Stage == stage
	})

	return entry
}

// waitHealthCheckFailed waits until the epoch is Applied with a detail that
// holds text, and the deployment reports that its health check failed.
func (f *stagingFixture) waitHealthCheckFailed(t *testing.T, epoch int64, text string) {
	t.Helper()
	var entry *cometv1alpha1.JournalEpoch
	until(t, fmt.Sprintf("epoch %d fails its health check", epoch), func() bool {
		var j cometv1alpha1.ActivationJournal
		if f.Get(t.Context(), f.key, &j) != nil {
			return false
		}
		entry = journalEpoch(&j, epoch)

		return entry != nil && entry.Stage == cometv1alpha1.ActivationStageApplied && entry.Detail != ""
	})
	if !strings.Contains(entry.Detail, text) {
		t.Errorf("detail = %q, want %q", entry.Detail, text)
	}
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonHealthCheckFailed)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonHealthCheckFailed)
}

// waitDeployment waits until the deployment's condition has the status and
// reason for its generation. The element's are fixture.waitCondition's.
func (f *stagingFixture) waitDeployment(t *testing.T, conditionType string, status metav1.ConditionStatus, reason string) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	var d *cometv1alpha1.ConfigDeployment
	defer func() {
		if t.Failed() && d != nil {
			t.Logf("conditions: %+v", d.Status.Conditions)
		}
	}()
	until(t, fmt.Sprintf("%s is %s with reason %s", conditionType, status, reason), func() bool {
		d = f.deployment(t)
		c := meta.FindStatusCondition(d.Status.Conditions, conditionType)

		return c != nil && c.Status == status && c.Reason == reason && c.ObservedGeneration == d.Generation
	})

	return d
}

// wantStage checks, for a while, that the epoch stays at the stage, and an
// Applied epoch also healthy.
func (f *stagingFixture) wantStage(t *testing.T, epoch int64, stage cometv1alpha1.ActivationStage) {
	t.Helper()
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		entry := journalEpoch(f.journal(t), epoch)
		if entry == nil || entry.Stage != stage || stage == cometv1alpha1.ActivationStageApplied && entry.Detail != "" {
			t.Fatalf("epoch %d = %+v, want it %s", epoch, entry, stage)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func wantSets(t *testing.T, f *stagingFixture, n int) {
	t.Helper()
	if got := len(f.target.SetRequests()); got != n {
		t.Errorf("the target received %d Sets, want %d", got, n)
	}
}

// setLeaf changes a leaf on the element as something other than the agent
// would.
func (f *stagingFixture) setLeaf(t *testing.T, path, value string) {
	t.Helper()
	f.changeOutOfBand(t, path, fmt.Sprintf("%q", value))
}

const stabilization = 60

var healthSettings = cometv1alpha1.ActivationSettings{StabilizationSeconds: stabilization, ApplyTimeoutSeconds: 30, RequiredPeers: []string{"192.0.2.1"}}

// TestApply runs agents that apply epochs against one API server and fake
// targets on one fake clock.
func TestApply(t *testing.T) {
	env := newApplyEnv(t)
	env.start(t)
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *applyEnv, *stagingFixture)
	}{
		{"healthy", testApplyHealthy},
		{"peer-drops", testApplyPeerDrops},
		{"peer-state-deleted", testApplyPeerStateDeleted},
		{"owned-config-changes", testApplyOwnedChange},
		{"owned-config-uncovered", testApplyOwnedUncovered},
		{"operational-state-changes", testApplyOperationalChange},
		{"set-refused", testApplyRefused},
		{"set-times-out", testApplyTimesOut},
		{"connection-dropped-after-set", testApplyDropped},
		{"next-epoch-while-finishing", testApplyNextWhileFinishing},
		{"drift-not-judged", testApplyDriftNotJudged},
		{"drift-judged-late", testApplyDriftJudgedLate},
		{"window-after-bound", testApplyWindowAfterBound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(t, env, activationElement(t, env.stagingEnv, tc.name))
		})
	}
}

// managedWith moves the deployment to Managed with a revision of the BGP
// intent staged, and returns the revision and its rendered digest.
func managedWith(t *testing.T, f *stagingFixture, mtu int, peers ...string) (string, string) {
	t.Helper()
	revision := f.applyRevision(t, mtu, bgpIntent(peers...)...)
	defer func() {
		if t.Failed() {
			t.Logf("deployment status: %+v", f.deployment(t).Status)
		}
	}()
	rendered := f.managed(t, revision)
	f.waitJournal(t)

	return revision, rendered
}

func testApplyHealthy(t *testing.T, env *applyEnv, f *stagingFixture) {
	revision, rendered := managedWith(t, f, 1500, "192.0.2.1")
	epoch := f.releaseWith(t, "healthy", revision, rendered, healthSettings)

	// The neighbor's remote end does not exist: it never comes up, and is not
	// required, because it was never Established.
	env.waitWindow(t, f, epoch)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonApplying)
	env.clock.Step((stabilization - 1) * time.Second)
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageApplied)
	env.clock.Step(time.Second)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)

	d := f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionRequiresAgentRecovery, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitConfirmedUnsupported)
	until(t, "status reports the commit", func() bool {
		d = f.deployment(t)

		return d.Status.AppliedEpoch == epoch
	})
	if s := d.Status; s.AppliedRevision != revision || s.AppliedRenderedDigest != rendered || s.AppliedDigest != digestOf(revision) {
		t.Errorf("status = %+v, want the commit of %s", s, revision)
	}
	j := f.journal(t)
	if c := j.Spec.Committed; c == nil || c.DeploymentUID != string(d.UID) || c.Epoch != epoch || c.RenderedDigest != rendered {
		t.Errorf("committed = %+v, want epoch %d under the deployment", c, epoch)
	}
	if len(j.Spec.EstablishedPeers) != 0 {
		t.Errorf("established peers = %v, want none: the peer never came up", j.Spec.EstablishedPeers)
	}
	wantSets(t, f, 1)
	if req := f.target.SetRequests()[0]; len(req.GetExtension()) != 0 {
		t.Errorf("the Set carries %d extensions, want none: the platform has no commit-confirmed", len(req.GetExtension()))
	}
}

// testApplyPeerStateDeleted removes a node above the peer's watched leaf in
// the window, reported as one delete of that node. It removes the neighbor's
// state, not its entry, whose config the epoch owns.
func testApplyPeerStateDeleted(t *testing.T, env *applyEnv, f *stagingFixture) {
	revision, rendered := managedWith(t, f, 1500, "192.0.2.1")
	epoch := f.releaseWith(t, f.key.Name, revision, rendered, healthSettings)
	env.waitWindow(t, f, epoch)

	f.setLeaf(t, peerState("192.0.2.1"), "ESTABLISHED")
	env.waitJudged(t, f, peerState("192.0.2.1"), "ESTABLISHED")
	if err := f.target.DeleteSubtreeOutOfBand(gnmitest.MustParsePath(strings.TrimSuffix(peerState("192.0.2.1"), "/session-state"))); err != nil {
		t.Fatal(err)
	}
	f.waitHealthCheckFailed(t, epoch, "required peer 192.0.2.1 is not Established")
	wantSets(t, f, 1)
}

func testApplyPeerDrops(t *testing.T, env *applyEnv, f *stagingFixture) {
	revision, rendered := managedWith(t, f, 1500, "192.0.2.1")
	epoch := f.releaseWith(t, "peer-drops", revision, rendered, healthSettings)
	env.waitWindow(t, f, epoch)

	f.setLeaf(t, peerState("192.0.2.1"), "ESTABLISHED")
	env.waitJudged(t, f, peerState("192.0.2.1"), "ESTABLISHED")
	env.clock.Step(time.Second)
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageApplied)
	f.setLeaf(t, peerState("192.0.2.1"), "ACTIVE")
	f.waitHealthCheckFailed(t, epoch, "required peer 192.0.2.1 is not Established")

	if peers := f.journal(t).Spec.EstablishedPeers; len(peers) != 1 || peers[0] != (cometv1alpha1.EstablishedPeer{Address: "192.0.2.1"}) {
		t.Errorf("established peers = %v, want the peer that came up", peers)
	}
	// The window is over: the end of the timer commits nothing.
	env.clock.Step(stabilization * time.Second)
	time.Sleep(500 * time.Millisecond)
	f.wantStageWithDetail(t, epoch, cometv1alpha1.ActivationStageApplied)
	if c := f.journal(t).Spec.Committed; c != nil {
		t.Errorf("committed = %+v, want nothing committed", c)
	}
	wantSets(t, f, 1)
}

func testApplyOwnedChange(t *testing.T, env *applyEnv, f *stagingFixture) {
	revision, rendered := managedWith(t, f, 1500)
	epoch := f.releaseWith(t, "owned-config-changes", revision, rendered, healthSettings)
	env.waitWindow(t, f, epoch)
	f.setLeaf(t, "/interfaces/interface[name=eth1]/config/description", "changed by hand")
	f.waitHealthCheckFailed(t, epoch, "the owned config of element owned-config-changes changed")
	wantSets(t, f, 1)
}

// testApplyOwnedUncovered adds owned config that the applied request neither
// replaces nor deletes. The comparison refuses it, which is a change: the
// window fails at once, without waiting out the bound, and names the reason.
func testApplyOwnedUncovered(t *testing.T, env *applyEnv, f *stagingFixture) {
	// A request that touches only eth1, so the LACP subtree is left alone.
	env.provider.onCompile(func(context.Context, *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
		return &providerv1alpha1.CompileResponse{Payload: &providerv1alpha1.Payload{
			Transport: providerv1alpha1.TransportGNMI,
			Body: &providerv1alpha1.Payload_Gnmi{Gnmi: &providerv1alpha1.GNMIPayload{SetRequest: &gpb.SetRequest{
				Replace: outOfBand("/interfaces/interface[name=eth1]", eth1Config).GetUpdate(),
			}}},
		}}, nil
	})
	t.Cleanup(func() { env.provider.onCompile(nil) })
	revision, rendered := managedWith(t, f, 1500)
	epoch := f.releaseWith(t, "owned-config-uncovered", revision, rendered, healthSettings)
	env.waitWindow(t, f, epoch)
	f.setLeaf(t, "/lacp/interfaces/interface[name=lag1]/config/name", "lag1")
	// The clock does not move: only an immediate verdict passes.
	f.waitHealthCheckFailed(t, epoch, "the owned config of element owned-config-uncovered changed after the agent applied epoch")
	f.waitHealthCheckFailed(t, epoch, "the applied request no longer covers it: /lacp/interfaces")
	wantSets(t, f, 1)
}

// providerDown makes the provider refuse every Compile and Normalize until
// the returned function or the end of the test.
func (e *applyEnv) providerDown(t *testing.T) (up func()) {
	t.Helper()
	unavailable := status.Error(codes.Unavailable, "the provider is down")
	e.provider.onCompile(func(context.Context, *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
		return nil, unavailable
	})
	e.provider.onNormalize(func(context.Context, *providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error) {
		return nil, unavailable
	})
	up = func() {
		e.provider.onCompile(nil)
		e.provider.onNormalize(nil)
	}
	t.Cleanup(up)

	return up
}

// testApplyDriftJudgedLate changes the owned config and back while the
// provider does not answer. The provider answers again inside the bound, the
// comparison finds no change, and the epoch commits.
func testApplyDriftJudgedLate(t *testing.T, env *applyEnv, f *stagingFixture) {
	revision, rendered := managedWith(t, f, 1500)
	epoch := f.releaseWith(t, "drift-judged-late", revision, rendered, healthSettings)
	env.waitWindow(t, f, epoch)
	up := env.providerDown(t)
	mtu := "/interfaces/interface[name=eth1]/config/mtu"
	f.changeOutOfBand(t, mtu, "9000")
	env.waitUnjudged(t, f, 1)
	f.changeOutOfBand(t, mtu, "1500")
	env.waitUnjudged(t, f, 2)

	up()
	judged := 0
	env.mu.Lock()
	judged = env.cleanlyJudged[f.key]
	env.mu.Unlock()
	// The retry, at most a few seconds on, now judges the config.
	env.clock.Step(30 * time.Second)
	env.waitCompared(t, f, judged+1)
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageApplied)
	env.clock.Step(30 * time.Second)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	wantSets(t, f, 1)
}

// testApplyWindowAfterBound ends the window on a dropped connection, and
// moves the clock past the bound before the next window starts. The new
// window has not synced when the clock moves again, and gets its own time to
// sync and compare: it finds no change, and the epoch commits.
func testApplyWindowAfterBound(t *testing.T, env *applyEnv, f *stagingFixture) {
	revision, rendered := managedWith(t, f, 1500)
	epoch := f.releaseWith(t, "window-after-bound", revision, rendered, healthSettings)
	env.waitWindow(t, f, epoch)
	opened := make(chan struct{})
	env.once(env.onLost, f, func() {
		// The lost window's timers have stopped, so the step ends none. The
		// next window does not sync until the test lets it.
		f.target.StallSubscriptions()
		env.clock.Step(95 * time.Second)
		env.once(env.onOpened, f, func() { close(opened) })
	})

	f.target.DropConnections()
	select {
	case <-opened:
	case <-time.After(waitTimeout):
		t.Fatal("no window opened after the dropped connection")
	}
	// The window has not synced: its time to do so has not passed.
	env.clock.Step(time.Second)
	f.target.ReleaseSubscriptions()
	env.waitWindow(t, f, epoch)
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageApplied)
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	wantSets(t, f, 1)
}

// testApplyDriftNotJudged changes the owned config while the provider does
// not answer. The window cannot end healthy, and once the stabilization
// window and one apply timeout have passed since the Set it fails.
func testApplyDriftNotJudged(t *testing.T, env *applyEnv, f *stagingFixture) {
	revision, rendered := managedWith(t, f, 1500)
	epoch := f.releaseWith(t, "drift-not-judged", revision, rendered, healthSettings)
	env.waitWindow(t, f, epoch)
	env.providerDown(t)
	f.setLeaf(t, "/interfaces/interface[name=eth1]/config/description", "changed by hand")
	env.waitUnjudged(t, f, 1)

	// The window's timer ends, with the change still not judged.
	env.clock.Step(stabilization * time.Second)
	env.waitUnjudged(t, f, 2)
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageApplied)

	env.clock.Step(30 * time.Second)
	f.waitHealthCheckFailed(t, epoch, "the agent could not judge whether the owned config of element drift-not-judged changed within 1m30s of applying epoch")
	if c := f.journal(t).Spec.Committed; c != nil {
		t.Errorf("committed = %+v, want nothing committed", c)
	}
	wantSets(t, f, 1)
}

func testApplyOperationalChange(t *testing.T, env *applyEnv, f *stagingFixture) {
	revision, rendered := managedWith(t, f, 1500)
	epoch := f.releaseWith(t, "operational-state-changes", revision, rendered, healthSettings)
	env.waitWindow(t, f, epoch)
	f.setLeaf(t, "/interfaces/interface[name=eth1]/state/counters/in-octets", "1000")
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageApplied)
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	wantSets(t, f, 1)
}

// wantApplyFailed waits until the epoch is ApplyFailed with the detail, and
// checks that the agent never sends it again, also when the element comes
// back.
func wantApplyFailed(t *testing.T, f *stagingFixture, epoch int64, text string) {
	t.Helper()
	entry := f.waitStage(t, epoch, cometv1alpha1.ActivationStageApplyFailed)
	if !strings.Contains(entry.Detail, text) || !strings.Contains(entry.Detail, "may or may not hold it") {
		t.Errorf("detail = %q, want %q", entry.Detail, text)
	}
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonFailedEpoch)
	f.target.DropConnections()
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageApplyFailed)
	wantSets(t, f, 1)
}

func (f *stagingFixture) wantStageWithDetail(t *testing.T, epoch int64, stage cometv1alpha1.ActivationStage) {
	t.Helper()
	if entry := journalEpoch(f.journal(t), epoch); entry == nil || entry.Stage != stage {
		t.Fatalf("epoch %d = %+v, want it %s", epoch, entry, stage)
	}
}

func testApplyRefused(t *testing.T, _ *applyEnv, f *stagingFixture) {
	revision, rendered := managedWith(t, f, 9000)
	f.target.RefuseLastOperation()
	epoch := f.releaseWith(t, "set-refused", revision, rendered, healthSettings)
	wantApplyFailed(t, f, epoch, "was refused by the element")
}

func testApplyTimesOut(t *testing.T, env *applyEnv, f *stagingFixture) {
	revision, rendered := managedWith(t, f, 9000)
	f.target.HoldNextSet()
	epoch := f.releaseWith(t, "set-times-out", revision, rendered, healthSettings)
	until(t, "the Set arrives", func() bool { return len(f.target.SetRequests()) == 1 })
	env.clock.Step(29 * time.Second)
	f.wantStage(t, epoch, cometv1alpha1.ActivationStageAccepted)
	env.clock.Step(time.Second)
	wantApplyFailed(t, f, epoch, "got no answer within the apply timeout of 30s")
}

func testApplyDropped(t *testing.T, _ *applyEnv, f *stagingFixture) {
	revision, rendered := managedWith(t, f, 9000)
	f.target.DropAfterSet()
	epoch := f.releaseWith(t, "connection-dropped-after-set", revision, rendered, healthSettings)
	wantApplyFailed(t, f, epoch, "lost its connection")
}

// testApplyNextWhileFinishing accepts the next epoch while the worker of the
// last one has written its commit but not stopped yet. The new epoch waits for
// it, and is applied rather than lost.
func testApplyNextWhileFinishing(t *testing.T, env *applyEnv, f *stagingFixture) {
	revision, rendered := managedWith(t, f, 1500)
	release := env.hold(f)
	defer release()
	first := f.releaseWith(t, "finishing-1", revision, rendered, healthSettings)
	env.waitWindow(t, f, first)
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, first, cometv1alpha1.ActivationStageCommitted)

	// The first worker is still running, held after its commit.
	next := f.releaseWith(t, "finishing-2", revision, rendered, healthSettings)
	f.waitStage(t, next, cometv1alpha1.ActivationStageAccepted)
	f.wantStage(t, next, cometv1alpha1.ActivationStageAccepted)
	wantSets(t, f, 1)

	release()
	env.waitWindow(t, f, next)
	env.clock.Step(stabilization * time.Second)
	f.waitStage(t, next, cometv1alpha1.ActivationStageCommitted)
	wantSets(t, f, 2)
}

// TestApplyCommitConfirmed applies epochs with the commit-confirmed extension,
// on a platform and targets that support it.
func TestApplyCommitConfirmed(t *testing.T) {
	env := newApplyEnvWith(t, true)
	env.start(t)
	// committedThenSent commits epoch 1, which has no recovery target and so
	// no extension, then promotes epoch 2 with epoch 1's revision as its
	// recovery target, and waits for epoch 2's window.
	committedThenSent := func(t *testing.T, name string) (*stagingFixture, string, []byte) {
		t.Helper()
		f := activationElement(t, env.stagingEnv, name)
		revA, renderedA := managedWith(t, f, 1500, "192.0.2.1")
		epoch := f.releaseWith(t, name+"-1", revA, renderedA, healthSettings)
		env.waitWindow(t, f, epoch)
		env.clock.Step(stabilization * time.Second)
		f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
		if ext := f.target.SetRequests()[0].GetExtension(); len(ext) != 0 {
			t.Errorf("epoch 1 carries %d extensions, want none: it has no recovery target", len(ext))
		}
		before := f.target.TreeJSON()

		revB := f.applyRevision(t, 9000, bgpIntent("192.0.2.1")...)
		renderedB := f.stage(t, revB)
		release := f.release(t, name+"-2", f.releaseTarget(t, revB))
		f.promoteWith(t, revB, renderedB, identity(release), healthSettings, &cometv1alpha1.Recovery{
			TargetRevisionRef: &cometv1alpha1.RolloutObjectReference{Name: revA}, TargetDependencyDigest: digestOf(revA),
		})
		env.waitWindow(t, f, 2)
		d := f.waitDeployment(t, cometv1alpha1.DeploymentConditionRequiresAgentRecovery, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonCommitConfirmed)
		sets := f.target.SetRequests()
		if len(sets) != 2 {
			t.Fatalf("the target received %d Sets, want 2", len(sets))
		}
		commit := sets[1].GetExtension()
		if len(commit) != 1 || commit[0].GetCommit() == nil {
			t.Fatalf("epoch 2 carries extensions %v, want one commit", commit)
		}
		c := commit[0].GetCommit()
		if want := fmt.Sprintf("comet-%s-2", d.UID); c.GetId() != want {
			t.Errorf("commit ID = %q, want %q", c.GetId(), want)
		}
		if got := c.GetCommit().GetRollbackDuration().AsDuration(); got != 90*time.Second {
			t.Errorf("rollback duration = %s, want 90s: the window of 60s and the apply timeout of 30s", got)
		}
		if !f.target.CommitPending() {
			t.Error("the target holds no pending commit")
		}

		return f, c.GetId(), before
	}
	confirms := func(f *stagingFixture) int {
		n := 0
		for _, req := range f.target.SetRequests() {
			for _, ext := range req.GetExtension() {
				if ext.GetCommit().GetConfirm() != nil {
					n++
				}
			}
		}

		return n
	}

	t.Run("confirmed-after-a-healthy-window", func(t *testing.T) {
		f, _, _ := committedThenSent(t, "confirmed")
		env.clock.Step(stabilization * time.Second)
		f.waitStage(t, 2, cometv1alpha1.ActivationStageCommitted)
		if n := confirms(f); n != 1 {
			t.Errorf("the target received %d confirmations, want 1", n)
		}
		if f.target.CommitPending() {
			t.Error("the commit is still pending after the confirmation")
		}
		f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
		// The element keeps the change once its rollback duration has passed.
		after := f.target.TreeJSON()
		env.clock.Step(time.Minute)
		if got := f.target.TreeJSON(); string(got) != string(after) {
			t.Error("the element changed after the confirmed commit's rollback duration")
		}
	})
	t.Run("withheld-confirmation-rolls-back", func(t *testing.T) {
		f, _, before := committedThenSent(t, "withheld")
		f.setLeaf(t, "/interfaces/interface[name=eth1]/config/description", "changed by hand")
		f.waitHealthCheckFailed(t, 2, "the owned config of element withheld changed")
		env.clock.Step(90 * time.Second)
		until(t, "the element rolls epoch 2 back", func() bool { return !f.target.CommitPending() })
		if got := f.target.TreeJSON(); string(got) != string(before) {
			t.Errorf("the element did not roll back to epoch 1:\n%s\nwant\n%s", got, before)
		}
		if n := confirms(f); n != 0 {
			t.Errorf("the target received %d confirmations, want none", n)
		}
	})
	t.Run("deadline-in-a-restarted-window", func(t *testing.T) {
		f, id, before := committedThenSent(t, "deadline")
		env.clock.Step(50 * time.Second)
		// The session ends; the agent waits for the next one and starts the
		// window again, whose timer would end after the element's rollback.
		f.target.DropConnections()
		env.waitWindow(t, f, 2)
		env.clock.Step(41 * time.Second)
		f.waitHealthCheckFailed(t, 2, "the rollback duration of commit "+id+" ended before the agent confirmed it")
		until(t, "the element rolls epoch 2 back", func() bool { return !f.target.CommitPending() })
		if got := f.target.TreeJSON(); string(got) != string(before) {
			t.Errorf("the element did not roll back to epoch 1:\n%s\nwant\n%s", got, before)
		}
		// Once the worker has stopped it sends the element nothing more.
		env.waitFinished(t, f, 2)
		if n := confirms(f); n != 0 {
			t.Errorf("the target received %d confirmations, want none after the deadline", n)
		}
	})
	t.Run("confirmation-retried-on-the-next-session", func(t *testing.T) {
		f, _, _ := committedThenSent(t, "retried")
		f.target.HoldNextSet()
		env.clock.Step(stabilization * time.Second)
		until(t, "the confirmation arrives", func() bool { return confirms(f) == 1 })
		// The connection ends with the confirmation unanswered, and with 30s
		// left before the element rolls back.
		f.target.DropConnections()
		f.waitStage(t, 2, cometv1alpha1.ActivationStageCommitted)
		if n := confirms(f); n != 2 {
			t.Errorf("the target received %d confirmations, want 2: the lost one and its retry", n)
		}
		if f.target.CommitPending() {
			t.Error("the commit is still pending after the retried confirmation")
		}
		d := f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
		if d.Status.AppliedEpoch != 2 || d.Status.AppliedRevision == "" || d.Status.AppliedRenderedDigest == "" {
			t.Errorf("applied epoch %d, revision %q, rendered digest %q; want epoch 2's",
				d.Status.AppliedEpoch, d.Status.AppliedRevision, d.Status.AppliedRenderedDigest)
		}
	})
	t.Run("lost-answer-to-a-taken-confirmation-is-confirmed", func(t *testing.T) {
		f, _, _ := committedThenSent(t, "lostack")
		after := f.target.TreeJSON()
		// The element takes the confirmation and the connection ends before
		// it answers. The retry finds no pending commit, and the element
		// holds epoch 2's config, so the epoch stays committed.
		f.target.DropAfterSet()
		env.clock.Step(stabilization * time.Second)
		f.waitStage(t, 2, cometv1alpha1.ActivationStageCommitted)
		if n := confirms(f); n != 2 {
			t.Errorf("the target received %d confirmations, want 2: the one whose answer was lost and its retry", n)
		}
		if f.target.CommitPending() {
			t.Error("the commit is still pending after the confirmation")
		}
		if got := f.target.TreeJSON(); string(got) != string(after) {
			t.Errorf("the element's config changed after the lost answer:\n%s\nwant\n%s", got, after)
		}
		f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	})
}

// TestReturnRevoked checks a return to the previous revision under the
// release that replaced it, after a promotion revoked a prefix (#133).
func TestReturnRevoked(t *testing.T) {
	applier := newRecordingApplier()
	env := newAgentsEnv(t, activationConfig{applier: applier})
	settings := cometv1alpha1.ActivationSettings{ApplyTimeoutSeconds: 30}
	// returnAfter commits revision B under its release with revision A as
	// recovery target, then returns to A under B's release with the prefix
	// revoked. A originates 198.51.100.0/24 if originates is set. The
	// reference provider renders no BGPNetwork, so such an A is never staged:
	// the return is refused from the API server, before any render.
	returnAfter := func(t *testing.T, name string, originates bool, revoked string) *stagingFixture {
		t.Helper()
		f := activationElement(t, env, name)
		defer func() {
			if t.Failed() {
				t.Logf("deployment status: %+v", f.deployment(t).Status)
			}
		}()
		intentA := bgpIntent()
		if originates {
			intentA = append(intentA, bgpNetwork("198.51.100.0/24"))
		}
		revA := f.applyRevision(t, 1500, intentA...)
		revB := f.applyRevision(t, 9000, bgpIntent()...)
		renderedB := f.managed(t, revB)
		// The agent creates the journal only at epoch 0.
		f.waitJournal(t)
		releaseB := f.release(t, name+"-b", f.releaseTarget(t, revB))
		f.promoteWith(t, revB, renderedB, identity(releaseB), settings, &cometv1alpha1.Recovery{
			TargetRevisionRef: &cometv1alpha1.RolloutObjectReference{Name: revA}, TargetDependencyDigest: digestOf(revA),
		})
		f.waitAccepted(t, cometv1alpha1.DeploymentReasonAccepted)
		f.commit(t)
		// An A that cannot render is refused before its digest counts.
		renderedA := renderedB
		if !originates {
			renderedA = f.stage(t, revA)
		}
		f.promoteWith(t, revA, renderedA, identity(releaseB), settings, &cometv1alpha1.Recovery{
			TargetRevisionRef: &cometv1alpha1.RolloutObjectReference{Name: revB}, TargetDependencyDigest: digestOf(revB),
			RevokedPrefixes: []string{revoked}, Revocations: []cometv1alpha1.Revocation{{Prefix: revoked}},
		})

		return f
	}

	t.Run("originates-a-revoked-prefix", func(t *testing.T) {
		f := returnAfter(t, "return-revoked", true, "198.51.100.0/24")
		d := f.waitAccepted(t, cometv1alpha1.DeploymentReasonPromotionRefused)
		wantRefusedFor(t, f, d, cometv1alpha1.DeploymentReasonPromotionRefused)
		if c := acceptedCondition(d); !strings.Contains(c.Message, "originates 198.51.100.0/24") {
			t.Errorf("Accepted message = %q, want the revoked prefix", c.Message)
		}
		if calls := applier.epochs(f.key); len(calls) != 1 {
			t.Errorf("the Applier applied epochs %v, want [1]", calls)
		}
	})
	t.Run("originates-no-revoked-prefix", func(t *testing.T) {
		f := returnAfter(t, "return-unrevoked", false, "198.51.100.0/24")
		f.waitAccepted(t, cometv1alpha1.DeploymentReasonAccepted)
		if calls := applier.epochs(f.key); len(calls) != 2 || calls[1] != 2 {
			t.Errorf("the Applier applied epochs %v, want [1 2]", calls)
		}
	})
}

// TestApplyRestart restarts the agent between epochs and in the middle of
// one.
func TestApplyRestart(t *testing.T) {
	env := newApplyEnv(t)
	t.Run("established-in-an-earlier-epoch", func(t *testing.T) {
		stop := env.start(t)
		f := activationElement(t, env.stagingEnv, "earlier-epoch")
		revision, rendered := managedWith(t, f, 1500, "192.0.2.1")
		epoch := f.releaseWith(t, "earlier-epoch-1", revision, rendered, healthSettings)
		env.waitWindow(t, f, epoch)
		f.setLeaf(t, peerState("192.0.2.1"), "ESTABLISHED")
		env.waitJudged(t, f, peerState("192.0.2.1"), "ESTABLISHED")
		env.clock.Step(stabilization * time.Second)
		f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
		if peers := f.journal(t).Spec.EstablishedPeers; len(peers) != 1 || peers[0].Address != "192.0.2.1" {
			t.Fatalf("established peers = %v, want 192.0.2.1", peers)
		}
		stop()

		// The next epoch replaces the BGP config, and the session goes down
		// after the replace. A peer established in an earlier epoch gets no
		// grace in this one.
		env.start(t)
		next := f.applyRevision(t, 9000, bgpIntent("192.0.2.1")...)
		rendered = f.stage(t, next)
		epoch = f.releaseWith(t, "earlier-epoch-2", next, rendered, healthSettings)
		env.waitWindow(t, f, epoch)
		f.setLeaf(t, peerState("192.0.2.1"), "ACTIVE")
		f.waitHealthCheckFailed(t, epoch, "required peer 192.0.2.1 is not Established")
		wantSets(t, f, 2)
	})
	t.Run("moved-past-an-accepted-epoch", func(t *testing.T) {
		stop := env.start(t)
		f := activationElement(t, env.stagingEnv, "moved-past")
		revision, rendered := managedWith(t, f, 9000)
		f.target.HoldNextSet()
		first := f.releaseWith(t, "moved-past-1", revision, rendered, healthSettings)
		until(t, "the Set arrives", func() bool { return len(f.target.SetRequests()) == 1 })
		stop()
		// While no agent runs, the deployment moves on, as an emergency
		// withdrawal would move it.
		next := f.releaseWith(t, "moved-past-2", revision, rendered, healthSettings)
		f.wantStageWithDetail(t, first, cometv1alpha1.ActivationStageAccepted)

		env.start(t)
		entry := f.waitStage(t, first, cometv1alpha1.ActivationStageApplyFailed)
		if !strings.Contains(entry.Detail, "the agent stopped after it accepted epoch") {
			t.Errorf("detail = %q, want the agent that stopped", entry.Detail)
		}
		// The next epoch now waits on an outcome rather than an epoch that
		// never ends: recovery of the failed one comes first.
		d := f.waitAccepted(t, cometv1alpha1.DeploymentReasonEpochPending)
		if d.Spec.ActivationEpoch != next || journalEpoch(f.journal(t), next) != nil {
			t.Errorf("epoch %d was accepted, want it pending behind epoch %d", next, first)
		}
		wantSets(t, f, 1)
	})
	t.Run("accepted-never-applied", func(t *testing.T) {
		stop := env.start(t)
		f := activationElement(t, env.stagingEnv, "never-applied")
		revision, rendered := managedWith(t, f, 9000)
		before := f.target.TreeJSON()
		f.target.HoldNextSet()
		epoch := f.releaseWith(t, "never-applied", revision, rendered, healthSettings)
		until(t, "the Set arrives", func() bool { return len(f.target.SetRequests()) == 1 })
		f.wantStage(t, epoch, cometv1alpha1.ActivationStageAccepted)
		// The agent stops in the middle of the Set, which the element never
		// applies.
		stop()
		f.wantStageWithDetail(t, epoch, cometv1alpha1.ActivationStageAccepted)

		env.start(t)
		wantApplyFailed(t, f, epoch, "the agent stopped after it accepted epoch")
		if got := f.target.TreeJSON(); string(got) != string(before) {
			t.Errorf("the element's config changed:\n%s\nwant\n%s", got, before)
		}
	})
}
