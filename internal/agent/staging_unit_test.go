// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/internal/providers/reference"
	"go.datum.net/comet/pkg/gnmitest"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// queueLog records what the reconciler and its subscriptions queue.
type queueLog struct {
	mu    sync.Mutex
	items []queued
}

type queued struct {
	name  string
	after time.Duration
}

func (q *queueLog) add(key types.NamespacedName, after time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = append(q.items, queued{key.Name, after})
}

// recordingQueue is a controller's queue that only records.
type recordingQueue struct {
	workqueue.TypedRateLimitingInterface[reconcile.Request]
	log *queueLog
}

func (q recordingQueue) AddAfter(req reconcile.Request, after time.Duration) {
	q.log.add(req.NamespacedName, after)
}

// take returns what was queued since the last call.
func (q *queueLog) take() []queued {
	q.mu.Lock()
	defer q.mu.Unlock()
	items := q.items
	q.items = nil

	return items
}

// stagingRig is a staging reconciler that a test calls itself, for elements
// that share one target and session.
type stagingRig struct {
	client.Client
	*stagingReconciler
	t        *testing.T
	target   *gnmitest.Target
	provider *hookedProvider
	// secrets holds what the elements' sessions were opened with.
	secrets secretReader
	// queue records what the reconciler's own queue would get.
	queue *queueLog
}

// newStagingRig has elements that all have eth1 with an MTU of 1500 and a
// candidate that sets 9000. An element named other-<n> has a provider of its
// own. wrap can put another server in front of the target.
func newStagingRig(t *testing.T, wrap func(*settings), names ...string) *stagingRig {
	t.Helper()
	f, want := offlineWith(t, elementConfig([]string{eth1Config}, nil))
	if wrap != nil {
		wrap(&want)
	}
	scheme := runtime.NewScheme()
	if err := cometv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	net := newProviderNet(t)
	rig := &stagingRig{t: t, target: f.target, provider: newHookedProvider(), queue: &queueLog{}}
	rig.secrets = secretReader{f.key.Name: {
		"ca.crt": want.caBundle, corev1.TLSCertKey: want.certificate, corev1.TLSPrivateKeyKey: want.key,
		corev1.BasicAuthUsernameKey: []byte(want.config.Username), corev1.BasicAuthPasswordKey: []byte(want.config.Password),
	}}
	net.serveProvider(t, "provider-reference", "", rig.provider)
	net.serveProvider(t, "provider-other", "", newHookedProvider())
	providers := net.providers(clock.RealClock{})
	ctx, cancel := context.WithCancel(context.Background())
	providersDone := make(chan struct{})
	go func() {
		defer close(providersDone)
		_ = providers.Start(ctx)
	}()
	t.Cleanup(func() { cancel(); <-providersDone })

	var objects []client.Object
	platforms := map[string]*cometv1alpha1.Platform{}
	for _, provider := range []string{"provider-reference", "provider-other"} {
		p := referencePlatform(t, provider, provider)
		p.UID = types.UID("uid-" + provider)
		if _, _, err := providers.ensure(provider); err != nil {
			t.Fatal(err)
		}
		until(t, "the provider answers", func() bool { _, ok := providers.live(p); return ok })
		declarations, _, err := providers.ensure(provider)
		if err != nil {
			t.Fatal(err)
		}
		if p.Status.Declaration, err = publishable(p, declarations); err != nil {
			t.Fatal(err)
		}
		platforms[provider] = p
		objects = append(objects, p)
	}
	for _, name := range names {
		platform := platforms["provider-reference"]
		if strings.HasPrefix(name, "other") {
			platform = platforms["provider-other"]
		}
		element := &cometv1alpha1.NetworkElement{
			ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: name, UID: types.UID("uid-" + name), Generation: 1},
			Spec:       cometv1alpha1.NetworkElementSpec{Site: testSite, Serial: testSerial},
		}
		element.Status.ObservedGeneration = 1
		element.Status.Resolved = f.resolved(t)
		element.Status.Resolved.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: platform.Name}
		element.Status.Resolved.GNMI.Port = want.config.Port
		setCondition(element, cometv1alpha1.NetworkElementReady, metav1.ConditionTrue, cometv1alpha1.ReasonResolved, "")
		setCondition(element, cometv1alpha1.NetworkElementPlatformSupported, metav1.ConditionTrue, cometv1alpha1.ReasonOSTrainDeclared, "")
		revision := newRevision(t, element, platform, eth1Intent(9000))
		deployment := &cometv1alpha1.ConfigDeployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: name, UID: types.UID("deployment-" + name), Generation: 1},
			Spec: cometv1alpha1.ConfigDeploymentSpec{
				NetworkElementRef:    cometv1alpha1.ObjectIdentity{Name: name, UID: string(element.UID)},
				Source:               cometv1alpha1.ConfigSourceShadow,
				CandidateRevisionRef: &cometv1alpha1.RolloutObjectReference{Name: revision.Name},
			},
		}
		objects = append(objects, element, revision, deployment)
		opened := want
		opened.uid = element.UID
		f.sessions.ensure(client.ObjectKeyFromObject(element), opened)
		until(t, "the session is open", func() bool { _, ok := f.sessions.Get(client.ObjectKeyFromObject(element)); return ok })
	}
	rig.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&cometv1alpha1.ConfigDeployment{}).Build()
	rig.stagingReconciler = newStagingReconciler(
		networkElementReconciler{client: rig.Client, secrets: rig.secrets, sessions: f.sessions, site: testSite, namespace: installNamespace},
		rig.Client, providers, clock.RealClock{})
	rig.stagingReconciler.queue = recordingQueue{log: rig.queue}
	watchesDone := make(chan struct{})
	go func() {
		defer close(watchesDone)
		_ = rig.watches.Start(ctx)
	}()
	t.Cleanup(func() { cancel(); <-watchesDone })

	return rig
}

// offlineWith is offline for a target with a config tree that runs the
// reference OS.
func offlineWith(t *testing.T, configTree string) (*fixture, settings) {
	t.Helper()
	clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))
	f, want := offline(t, clk, testSerial)
	f.target.Close()
	f.config, f.osVersion = configTree, reference.OSTrain
	f.startTarget(t, testSerial)
	want.config.Port = f.resolved(t).GNMI.Port

	return f, want
}

func rigKey(name string) types.NamespacedName {
	return types.NamespacedName{Namespace: installNamespace, Name: name}
}

func (r *stagingRig) reconcile(name string) (reconcile.Result, error) {
	return r.Reconcile(r.t.Context(), reconcile.Request{NamespacedName: rigKey(name)})
}

func (r *stagingRig) mustReconcile(name string) reconcile.Result {
	r.t.Helper()
	result, err := r.reconcile(name)
	if err != nil {
		r.t.Fatal(err)
	}

	return result
}

func (r *stagingRig) deployment(name string) *cometv1alpha1.ConfigDeployment {
	r.t.Helper()
	var d cometv1alpha1.ConfigDeployment
	if err := r.Get(r.t.Context(), rigKey(name), &d); err != nil {
		r.t.Fatal(err)
	}

	return &d
}

// subscribe makes the reconciler subscribe to an element, and waits until
// the subscription is in place.
func (r *stagingRig) subscribe(name string) *configWatch {
	r.t.Helper()
	r.mustReconcile(name)
	r.watches.mu.Lock()
	w := r.watches.watches[rigKey(name)]
	r.watches.mu.Unlock()
	until(r.t, "the subscription is in place", func() bool { synced, _ := w.state(); return synced })
	r.queue.take()
	// A subscription that is in place at once lets the reconciler stage.
	d := r.deployment(name)
	d.Status = cometv1alpha1.ConfigDeploymentStatus{}
	if err := r.Status().Update(r.t.Context(), d); err != nil {
		r.t.Fatal(err)
	}

	return w
}

// changeMTU changes the element, and waits until a subscription reported it.
func (r *stagingRig) changeMTU(w *configWatch, mtu int) {
	before := w.begin()
	if err := r.target.ChangeOutOfBand(outOfBand(mtuPath, fmt.Sprint(mtu))); err != nil {
		r.t.Error(err)
	}
	until(r.t, "the change is reported", func() bool { return w.begin() > before })
}

// A change of the config after it was read drops the result. An element that
// goes on changing is compared less and less often, and holds no worker
// meanwhile.
func TestStagingConfigChanging(t *testing.T) {
	rig := newStagingRig(t, nil, "leaf1")
	w := rig.subscribe("leaf1")
	mtu := 2000
	rig.provider.onNormalize(func(context.Context, *providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error) {
		mtu++
		rig.changeMTU(w, mtu)

		return nil, nil
	})
	var last time.Duration
	for i := range 10 {
		wait := rig.mustReconcile("leaf1").RequeueAfter
		if minimum := min(backoffMin<<i, backoffMax); wait < minimum || wait > 2*time.Minute {
			t.Fatalf("attempt %d waits %s, want %s to 2m", i, wait, minimum)
		}
		last = wait
		d := rig.deployment("leaf1")
		if c := stagedCondition(d); d.Status.Staged != nil || d.Status.ObservedGeneration != 0 || c.Status != metav1.ConditionUnknown || c.Reason != cometv1alpha1.DeploymentReasonConfigChanging {
			t.Fatalf("status = %+v, want nothing staged and reason ConfigChanging", d.Status)
		}
	}
	if last < backoffMax {
		t.Errorf("the last attempt waits %s, want at least %s", last, backoffMax)
	}
	if items := rig.queue.take(); len(items) != 0 {
		t.Errorf("the changes queued %v past the delay", items)
	}

	// Once it stops, the next attempt has the latest config.
	rig.provider.onNormalize(nil)
	rig.mustReconcile("leaf1")
	d := rig.deployment("leaf1")
	if d.Status.Staged == nil || d.Status.ObservedGeneration != 1 || d.Status.Staged.Diff != fmt.Sprintf("~ %s: %d -> 9000\n", mtuPath, mtu) {
		t.Errorf("status = %+v, want the candidate compared with an MTU of %d", d.Status, mtu)
	}
}

// Changes that arrive between comparisons back off too, until the element
// has been quiet for a while.
func TestConfigWatchBackoff(t *testing.T) {
	clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))
	q := &queueLog{}
	c := newConfigWatches(clk)
	c.enqueue = q.add
	w := &configWatch{owner: c, key: rigKey("leaf1"), synced: true, staging: follower{backoff: newBackoff()}}
	next := func() time.Duration {
		t.Helper()
		if ok, _ := w.settle(w.begin()); !ok {
			t.Fatal("changed with no change")
		}
		w.changed()
		w.changed() // One comparison covers both.
		items := q.take()
		if len(items) != 1 {
			t.Fatalf("queued %v, want one item", items)
		}

		return items[0].after
	}
	for i := range 10 {
		if got, want := next(), min(backoffMin<<i, backoffMax); got < want {
			t.Errorf("change %d waits %s, want at least %s", i, got, want)
		}
	}
	if ok, _ := w.settle(w.begin()); !ok {
		t.Fatal("changed with no change")
	}
	clk.Step(backoffMax)
	w.changed()
	if items := q.take(); len(items) != 1 || items[0].after > 2*backoffMin {
		t.Errorf("queued %v after a quiet time, want a wait of about %s", items, backoffMin)
	}
}

// The drift comparison follows the same changes as staging, each with its own
// queue: a change queues a comparison only once it has covered the changes
// before, and one that is not made, as while an epoch is pending, is queued no
// more.
func TestConfigWatchFollowers(t *testing.T) {
	clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))
	staged, drifted := &queueLog{}, &queueLog{}
	c := newConfigWatches(clk)
	c.enqueue, c.drift = staged.add, drifted.add
	w := &configWatch{owner: c, key: rigKey("leaf1"), staging: follower{backoff: newBackoff()}, drift: follower{backoff: newBackoff()}}
	c.watches[w.key] = w

	w.started()
	if s, d := staged.take(), drifted.take(); len(s) != 1 || len(d) != 1 || s[0].after != 0 || d[0].after != 0 {
		t.Fatalf("a subscription in place queued %v and %v, want each comparison at once", s, d)
	}
	// Only staging compares.
	if ok, _ := w.settle(w.begin()); !ok {
		t.Fatal("changed with no change")
	}
	w.changed()
	w.changed()
	if s, d := staged.take(), drifted.take(); len(s) != 1 || len(d) != 0 {
		t.Errorf("changes queued %v and %v, want staging once and the drift comparison, which has not compared, not again", s, d)
	}
	// The drift comparison covers the changes so far, so the next queues it.
	seen := w.begin()
	if ok, _ := w.settleDrift(seen); !ok {
		t.Fatal("changed with no change")
	}
	w.changed()
	if s, d := staged.take(), drifted.take(); len(s) != 0 || len(d) != 1 {
		t.Errorf("a change queued %v and %v, want the drift comparison alone: staging has not compared since the last", s, d)
	}
	if ok, wait := w.settleDrift(seen); ok || wait <= 0 {
		t.Errorf("a comparison from before the change settled (%t, wait %s), want it to wait", ok, wait)
	}
	// The end of the subscription queues both, and counts as a change.
	w.ended(nil)
	if s, d := staged.take(), drifted.take(); len(s) != 1 || len(d) != 1 || w.begin() != seen+2 {
		t.Errorf("the end of a subscription queued %v and %v at count %d, want both and count %d", s, d, w.begin(), seen+2)
	}
	if c.on(w.key, w.session) != w || c.on(rigKey("leaf2"), w.session) != nil {
		t.Error("on does not return the element's subscription alone")
	}
}

// An equal result writes nothing, so its time stays.
func TestStagingEqualResult(t *testing.T) {
	rig := newStagingRig(t, nil, "leaf1")
	rig.subscribe("leaf1")
	rig.mustReconcile("leaf1")
	first := rig.deployment("leaf1")
	if first.Status.Staged == nil {
		t.Fatalf("status = %+v, want a staged result", first.Status)
	}
	rig.mustReconcile("leaf1")
	if got := rig.deployment("leaf1"); got.ResourceVersion != first.ResourceVersion {
		t.Errorf("status = %+v was written again, want %+v to stay", got.Status, first.Status)
	}
}

// The deployment changes after the reconciler read it, as it does when its
// cache is behind.
func TestStagingSpecChanged(t *testing.T) {
	rig := newStagingRig(t, nil, "leaf1")
	rig.subscribe("leaf1")
	rig.provider.onCompile(func(context.Context, *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
		d := rig.deployment("leaf1")
		d.Generation, d.Spec.CandidateRevisionRef = 2, &cometv1alpha1.RolloutObjectReference{Name: "leaf1-0123456789"}

		return nil, rig.Update(context.Background(), d)
	})
	rig.mustReconcile("leaf1")
	if d := rig.deployment("leaf1"); d.Generation != 2 || d.Status.Staged != nil || d.Status.ObservedGeneration != 0 {
		t.Errorf("generation %d has status %+v, want nothing staged for it", d.Generation, d.Status)
	}
}

// A deployment that changes after the last read makes the patch fail.
func TestStagingPatchIsLocked(t *testing.T) {
	rig := newStagingRig(t, nil, "leaf1")
	stale := rig.deployment("leaf1")
	changed := stale.DeepCopy()
	changed.Generation, changed.Spec.Paused = 2, true
	if err := rig.Update(t.Context(), changed); err != nil {
		t.Fatal(err)
	}
	err := rig.report(t.Context(), stale, nothingStaged(cometv1alpha1.DeploymentReasonNoCandidate, "nothing"))
	if !apierrors.IsConflict(err) {
		t.Errorf("error = %v, want a conflict", err)
	}
	if got := rig.deployment("leaf1").Status; got.ObservedGeneration != 0 || len(got.Conditions) != 0 {
		t.Errorf("status = %+v, want none", got)
	}
}

// The end of the session during a comparison leaves the status to the
// reconcile that Sessions queues.
func TestStagingSessionEnds(t *testing.T) {
	rig := newStagingRig(t, nil, "leaf1")
	rig.subscribe("leaf1")
	before := rig.deployment("leaf1").ResourceVersion
	st, _, _ := rig.elements.sessions.verified(rigKey("leaf1"))
	rig.provider.onNormalize(func(context.Context, *providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error) {
		st.session.Close()

		return nil, nil
	})
	rig.mustReconcile("leaf1")
	if d := rig.deployment("leaf1"); d.ResourceVersion != before {
		t.Errorf("status = %+v was written for a session that ended", d.Status)
	}
}

// A provider call has a deadline, so a hung provider gives its slot back.
func TestStagingCallsHaveDeadlines(t *testing.T) {
	rig := newStagingRig(t, nil, "leaf1")
	rig.subscribe("leaf1")
	check := func(ctx context.Context, call string) {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > providerTimeout {
			t.Errorf("%s has deadline %v (%t), want at most %s", call, deadline, ok, providerTimeout)
		}
	}
	rig.provider.onCompile(func(ctx context.Context, _ *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
		check(ctx, "Compile")

		return nil, nil
	})
	rig.provider.onNormalize(func(ctx context.Context, _ *providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error) {
		check(ctx, "Normalize")

		return nil, nil
	})
	rig.mustReconcile("leaf1")
	if rig.deployment("leaf1").Status.Staged == nil {
		t.Error("nothing was staged")
	}
}

// A revision made for anything but the element and platform as they are is
// not staged.
func TestStagingRevisionMismatch(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*cometv1alpha1.ConfigRevisionSpec)
		want   string
	}{
		"element":           {func(s *cometv1alpha1.ConfigRevisionSpec) { s.Target.Name = "leaf2" }, `made for element "leaf2", and element leaf1 now has "leaf1"`},
		"element UID":       {func(s *cometv1alpha1.ConfigRevisionSpec) { s.Target.UID = "old" }, `made for element UID "old", and element leaf1 now has "uid-leaf1"`},
		"serial":            {func(s *cometv1alpha1.ConfigRevisionSpec) { s.Target.Serial = "old" }, `made for serial "old", and element leaf1 now has "` + testSerial + `"`},
		"platform":          {func(s *cometv1alpha1.ConfigRevisionSpec) { s.Platform.Name = "old" }, `made for Platform "old", and element leaf1 now has "provider-reference"`},
		"platform UID":      {func(s *cometv1alpha1.ConfigRevisionSpec) { s.Platform.UID = "old" }, `made for Platform UID "old", and element leaf1 now has "uid-provider-reference"`},
		"semantics version": {func(s *cometv1alpha1.ConfigRevisionSpec) { s.Platform.SemanticsVersion = "old" }, `made for semantics version "old", and element leaf1 now has "`},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newStagingRig(t, nil, "leaf1")
			rig.subscribe("leaf1")
			d := rig.deployment("leaf1")
			// A result for an earlier generation, which must not stay.
			d.Status.Staged = &cometv1alpha1.StagedRevision{Revision: "leaf1-0123456789"}
			if err := rig.Status().Update(t.Context(), d); err != nil {
				t.Fatal(err)
			}
			var revision cometv1alpha1.ConfigRevision
			if err := rig.Get(t.Context(), types.NamespacedName{Namespace: installNamespace, Name: d.Spec.CandidateRevisionRef.Name}, &revision); err != nil {
				t.Fatal(err)
			}
			tc.change(&revision.Spec)
			if err := rig.Update(t.Context(), &revision); err != nil {
				t.Fatal(err)
			}
			rig.mustReconcile("leaf1")
			d = rig.deployment("leaf1")
			c := stagedCondition(d)
			if c.Reason != cometv1alpha1.DeploymentReasonRevisionMismatch || !strings.Contains(c.Message, tc.want) || d.Status.Staged != nil || d.Status.ObservedGeneration != d.Generation {
				t.Errorf("status = %+v, want nothing staged and a message with %q", d.Status, tc.want)
			}
		})
	}
}

// What blocks staging, one thing at a time, for a deployment that could be
// staged otherwise.
func TestNotStageable(t *testing.T) {
	type input struct {
		deployment *cometv1alpha1.ConfigDeployment
		element    *cometv1alpha1.NetworkElement
		platform   *cometv1alpha1.Platform
		watch      *configWatch
	}
	for name, tc := range map[string]struct {
		change       func(*input)
		reason, want string
	}{
		"nothing": {change: func(*input) {}},
		"a recreated element": {
			func(in *input) { in.element.UID = "new" },
			cometv1alpha1.DeploymentReasonElementNotReady, "names an earlier NetworkElement leaf1, which was deleted: delete this ConfigDeployment",
		},
		"no platform": {
			func(in *input) { in.platform = nil },
			cometv1alpha1.DeploymentReasonPlatformNotSupported, "element leaf1 has no Platform that exists: set platformRef",
		},
		"readiness of an earlier spec": {
			func(in *input) {
				in.element.Generation = 2
				setCondition(in.element, cometv1alpha1.NetworkElementPlatformSupported, metav1.ConditionTrue, cometv1alpha1.ReasonOSTrainDeclared, "")
			},
			cometv1alpha1.DeploymentReasonElementNotReady, "the Ready condition of NetworkElement leaf1 does not cover its current spec yet",
		},
		"support of an earlier spec": {
			func(in *input) {
				in.element.Generation = 2
				setCondition(in.element, cometv1alpha1.NetworkElementReady, metav1.ConditionTrue, cometv1alpha1.ReasonResolved, "")
			},
			cometv1alpha1.DeploymentReasonPlatformNotSupported, "the PlatformSupported condition of NetworkElement leaf1 does not cover its current spec yet",
		},
		"no declaration": {
			func(in *input) { in.platform.Status.Declaration = nil },
			cometv1alpha1.DeploymentReasonPlatformNotSupported, "Platform platform-1 has no published declaration of semantics version",
		},
		"a declaration of another version": {
			func(in *input) { in.platform.Status.Declaration.SemanticsVersion = "other" },
			cometv1alpha1.DeploymentReasonPlatformNotSupported, "Platform platform-1 has no published declaration of semantics version",
		},
		"no subscription yet": {
			func(in *input) { in.watch.synced = false },
			cometv1alpha1.DeploymentReasonSubscriptionPending, "waiting for element leaf1 to confirm the subscription",
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := input{
				deployment: &cometv1alpha1.ConfigDeployment{Spec: cometv1alpha1.ConfigDeploymentSpec{
					NetworkElementRef: cometv1alpha1.ObjectIdentity{Name: "leaf1", UID: "uid"}, Source: cometv1alpha1.ConfigSourceShadow,
					CandidateRevisionRef: &cometv1alpha1.RolloutObjectReference{Name: "leaf1-0123456789"},
				}},
				element:  &cometv1alpha1.NetworkElement{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "uid", Generation: 1}},
				platform: referencePlatform(t, "platform-1", "provider-1"),
				watch:    &configWatch{owner: newConfigWatches(clock.RealClock{}), synced: true},
			}
			setCondition(in.element, cometv1alpha1.NetworkElementReady, metav1.ConditionTrue, cometv1alpha1.ReasonResolved, "")
			setCondition(in.element, cometv1alpha1.NetworkElementPlatformSupported, metav1.ConditionTrue, cometv1alpha1.ReasonOSTrainDeclared, "")
			in.platform.Status.Declaration = &cometv1alpha1.PlatformDeclaration{SemanticsVersion: in.platform.Spec.SemanticsVersion}
			tc.change(&in)
			got := notStageable(in.deployment, in.element, in.platform, true, in.watch)
			if tc.reason == "" {
				if got != nil {
					t.Errorf("blocked by %+v, want nothing", got)
				}

				return
			}
			if got == nil || got.decided || got.reason != tc.reason || !strings.Contains(got.message, tc.want) {
				t.Errorf("outcome = %+v, want undecided with reason %s and a message with %q", got, tc.reason, tc.want)
			}
		})
	}
}

// Without its provider a candidate waits, and keeps the last result.
func TestStagingProviderDown(t *testing.T) {
	rig := newStagingRig(t, nil, "leaf1")
	rig.subscribe("leaf1")
	rig.providers.mu.Lock()
	rig.providers.workers["provider-reference"].conn = nil
	rig.providers.mu.Unlock()
	rig.mustReconcile("leaf1")
	c := stagedCondition(rig.deployment("leaf1"))
	if c.Status != metav1.ConditionUnknown || c.Reason != cometv1alpha1.DeploymentReasonProviderUnavailable ||
		!strings.Contains(c.Message, "no connection to provider provider-reference of Platform provider-reference") {
		t.Errorf("Staged = %+v, want Unknown and the provider named", c)
	}
}

// Changes that staging does not depend on, such as an element's heartbeat,
// do not queue it. The ones it depends on do.
func TestStagingPredicates(t *testing.T) {
	element := &cometv1alpha1.NetworkElement{ObjectMeta: metav1.ObjectMeta{Name: "leaf1", UID: "uid", Generation: 1}}
	for name, tc := range map[string]struct {
		change func(*cometv1alpha1.NetworkElement)
		want   bool
	}{
		"another condition": {func(e *cometv1alpha1.NetworkElement) {
			setCondition(e, cometv1alpha1.NetworkElementReachable, metav1.ConditionTrue, "Connected", "")
		}, false},
		"ready": {func(e *cometv1alpha1.NetworkElement) {
			setCondition(e, cometv1alpha1.NetworkElementReady, metav1.ConditionTrue, cometv1alpha1.ReasonResolved, "")
		}, true},
		"supported": {func(e *cometv1alpha1.NetworkElement) {
			setCondition(e, cometv1alpha1.NetworkElementPlatformSupported, metav1.ConditionTrue, cometv1alpha1.ReasonOSTrainDeclared, "")
		}, true},
		"platform": {func(e *cometv1alpha1.NetworkElement) {
			e.Status.Resolved = &cometv1alpha1.ResolvedReach{ElementReach: cometv1alpha1.ElementReach{PlatformRef: &cometv1alpha1.InventoryObjectReference{Name: "p"}}}
		}, true},
		"address": {func(e *cometv1alpha1.NetworkElement) {
			e.Status.Resolved = &cometv1alpha1.ResolvedReach{ElementReach: cometv1alpha1.ElementReach{GNMI: &cometv1alpha1.GNMIReach{Port: 9339}}}
		}, true},
		"resolved":  {func(e *cometv1alpha1.NetworkElement) { e.Status.ObservedGeneration = 1 }, true},
		"spec":      {func(e *cometv1alpha1.NetworkElement) { e.Generation = 2 }, true},
		"recreated": {func(e *cometv1alpha1.NetworkElement) { e.UID = "new" }, true},
	} {
		changed := element.DeepCopy()
		tc.change(changed)
		if got := elementChanged().Update(event.UpdateEvent{ObjectOld: element, ObjectNew: changed}); got != tc.want {
			t.Errorf("%s: queued = %t, want %t", name, got, tc.want)
		}
	}

	platform := &cometv1alpha1.Platform{}
	published := platform.DeepCopy()
	published.Status.Declaration = &cometv1alpha1.PlatformDeclaration{SemanticsVersion: "1"}
	if !declarationChanged().Update(event.UpdateEvent{ObjectOld: platform, ObjectNew: published}) {
		t.Error("a new declaration does not queue the platform's elements")
	}
	if declarationChanged().Update(event.UpdateEvent{ObjectOld: published, ObjectNew: published.DeepCopy()}) {
		t.Error("an equal declaration queues the platform's elements")
	}
}

// A provider that hangs holds only its own share of the workers.
func TestStagingProviderLimit(t *testing.T) {
	if 2*maxPerProvider > maxStagings {
		t.Errorf("one provider can hold %d of %d workers, want at most half", maxPerProvider, maxStagings)
	}
	rig := newStagingRig(t, nil, "leaf1", "leaf2", "other")
	rig.slots = newSlots(1)
	for _, name := range []string{"leaf1", "leaf2", "other"} {
		rig.subscribe(name)
	}
	hung, release := make(chan struct{}), make(chan struct{})
	rig.provider.onCompile(func(context.Context, *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
		close(hung)
		<-release

		return nil, nil
	})
	done := make(chan error, 1)
	go func() {
		_, err := rig.reconcile("leaf1")
		done <- err
	}()
	<-hung

	// Neither waits for the provider that hangs.
	reads := len(rig.target.GetRequests())
	rig.mustReconcile("leaf2")
	if got := len(rig.target.GetRequests()); got != reads {
		t.Errorf("the element was read %d times while its provider had no slot", got-reads)
	}
	rig.mustReconcile("other")
	if rig.deployment("leaf2").Status.Staged != nil || rig.deployment("other").Status.Staged == nil {
		t.Error("want the element of the other provider staged, and the second of the hung one waiting")
	}
	if items := rig.queue.take(); len(items) != 0 {
		t.Errorf("queued %v while the provider hangs", items)
	}
	rig.provider.onCompile(nil)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if items := rig.queue.take(); !slices.Equal(items, []queued{{"leaf2", 0}}) {
		t.Errorf("queued %v once the provider answered, want leaf2", items)
	}
	rig.mustReconcile("leaf2")
	if rig.deployment("leaf2").Status.Staged == nil {
		t.Error("the element that waited is not staged")
	}
}

// An element that is slow to answer does not keep its provider from the
// others, and still waits for a slot before it calls the provider.
func TestStagingSlowElement(t *testing.T) {
	front := &frontServer{}
	rig := newStagingRig(t, before(t, front), "leaf1", "leaf2")
	rig.slots = newSlots(1)
	rig.subscribe("leaf1")
	rig.subscribe("leaf2")
	const provider = "provider-reference"
	// slowly reconciles leaf1, and calls meanwhile while its read hangs.
	slowly := func(meanwhile func()) {
		t.Helper()
		hung, release := make(chan struct{}), make(chan struct{})
		front.holdNextGet(func() { close(hung); <-release })
		done := make(chan error, 1)
		go func() {
			_, err := rig.reconcile("leaf1")
			done <- err
		}()
		<-hung
		meanwhile()
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}

	slowly(func() {
		if !rig.slots.acquire(provider, rigKey("busy")) {
			t.Error("an element that is being read holds a slot of its provider")
		}
	})
	if rig.deployment("leaf1").Status.Staged != nil {
		t.Error("the element was staged without a slot")
	}
	if waiting := rig.slots.release(provider); !slices.Equal(waiting, []types.NamespacedName{rigKey("leaf1")}) {
		t.Errorf("%v wait for a slot, want leaf1", waiting)
	}

	slowly(func() {
		rig.mustReconcile("leaf2")
		if rig.deployment("leaf2").Status.Staged == nil {
			t.Error("an element waits for another one of its provider that is slow to answer")
		}
	})
	if rig.deployment("leaf1").Status.Staged == nil {
		t.Error("the slow element is not staged")
	}
}

// Nothing is staged on a session that was opened with other settings than
// the element has now, whether they changed before or during the comparison.
func TestStagingOldSession(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*stagingRig, *cometv1alpha1.NetworkElement)
		reason string
	}{
		"spec that is not resolved yet": {func(_ *stagingRig, e *cometv1alpha1.NetworkElement) {
			e.Generation = 2
			setCondition(e, cometv1alpha1.NetworkElementReady, metav1.ConditionTrue, cometv1alpha1.ReasonResolved, "")
			setCondition(e, cometv1alpha1.NetworkElementPlatformSupported, metav1.ConditionTrue, cometv1alpha1.ReasonOSTrainDeclared, "")
		}, cometv1alpha1.DeploymentReasonNoSession},
		"binding": {func(_ *stagingRig, e *cometv1alpha1.NetworkElement) {
			e.Status.Resolved.GNMI.Addresses = []string{"192.0.2.1"}
		}, cometv1alpha1.DeploymentReasonNoSession},
		"Secret": {func(r *stagingRig, _ *cometv1alpha1.NetworkElement) {
			for _, data := range r.secrets {
				data[corev1.BasicAuthUsernameKey] = []byte("another")
			}
		}, cometv1alpha1.DeploymentReasonNoSession},
		"readiness": {func(_ *stagingRig, e *cometv1alpha1.NetworkElement) {
			setCondition(e, cometv1alpha1.NetworkElementReady, metav1.ConditionFalse, cometv1alpha1.ReasonManagementAddressNotFound, "")
		}, cometv1alpha1.DeploymentReasonElementNotReady},
	} {
		for _, during := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, during=%t", name, during), func(t *testing.T) {
				rig := newStagingRig(t, nil, "leaf1")
				rig.subscribe("leaf1")
				change := func() error {
					var e cometv1alpha1.NetworkElement
					if err := rig.Get(context.Background(), rigKey("leaf1"), &e); err != nil {
						return err
					}
					tc.change(rig, &e)

					return rig.Update(context.Background(), &e)
				}
				if during {
					rig.provider.onCompile(func(context.Context, *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
						return nil, change()
					})
				} else if err := change(); err != nil {
					t.Fatal(err)
				}
				reads := len(rig.target.GetRequests())
				rig.mustReconcile("leaf1")
				if read := len(rig.target.GetRequests()) > reads; read != during {
					t.Errorf("the element was read: %t, want %t", read, during)
				}
				d := rig.deployment("leaf1")
				if c := stagedCondition(d); d.Status.Staged != nil || d.Status.ObservedGeneration != 0 || c.Reason != tc.reason || c.Status == metav1.ConditionTrue {
					t.Errorf("Staged = %+v with result %+v, want reason %s and no result", c, d.Status.Staged, tc.reason)
				} else if tc.reason == cometv1alpha1.DeploymentReasonNoSession && !strings.Contains(c.Message, "opened with the current settings of element leaf1: staging starts once it does") {
					t.Errorf("message = %q, want it to say what the agent waits for", c.Message)
				}
			})
		}
	}
}

// What the element holds stays out of status and of errors, which are logged.
func TestStagingErrorsHoldNoValues(t *testing.T) {
	const secret = "s3cr3t-value"
	rig := newStagingRig(t, nil, "leaf1")
	w := rig.subscribe("leaf1")
	before := w.begin()
	if err := rig.target.ChangeOutOfBand(outOfBand(eth1Path+"/config/description", `"`+secret+`"`)); err != nil {
		t.Fatal(err)
	}
	until(t, "the change is reported", func() bool { return w.begin() > before })
	rig.provider.onNormalize(func(_ context.Context, req *providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error) {
		return nil, status.Errorf(codes.InvalidArgument, "cannot read %v and %s", req, secret)
	})
	_, err := rig.reconcile("leaf1")
	if err == nil {
		t.Fatal("no error, want one so that the element is staged again")
	}
	c := stagedCondition(rig.deployment("leaf1"))
	want := "a call to provider provider-reference of Platform provider-reference failed: provider: Normalize: code InvalidArgument: the agent retries"
	if c.Status != metav1.ConditionUnknown || c.Reason != cometv1alpha1.DeploymentReasonProviderUnavailable || c.Message != want {
		t.Errorf("Staged = %+v, want message %q", c, want)
	}
	if strings.Contains(err.Error(), secret) {
		t.Errorf("error = %v, want none of the element's values", err)
	}

	rig.provider.onNormalize(nil)
	rig.mustReconcile("leaf1")
	d := rig.deployment("leaf1")
	if d.Status.Staged == nil || !strings.Contains(d.Status.Staged.Diff, "- "+eth1Path+"/config/description: (value withheld)\n") {
		t.Errorf("staged = %+v, want the description without its value", d.Status.Staged)
	}
}

// A refusal names an interface in the element's own words, which could repeat
// the credentials that the element was sent.
func TestStagingRefusalHoldsNoCredentials(t *testing.T) {
	const password = "made-up-password"
	rig := newStagingRig(t, func(want *settings) { want.config.Username, want.config.Password = "agent", password }, "leaf1")
	w := rig.subscribe("leaf1")
	before := w.begin()
	if err := rig.target.ChangeOutOfBand(outOfBand("/interfaces/interface[name="+password+"]/config/mtu", "1500")); err != nil {
		t.Fatal(err)
	}
	until(t, "the change is reported", func() bool { return w.begin() > before })
	rig.mustReconcile("leaf1")
	c := stagedCondition(rig.deployment("leaf1"))
	if want := `interface "[redacted]": no Interface names it and the element reports no type for it: name it in intent, or remove it from the element`; c.Reason != cometv1alpha1.DeploymentReasonRequestRefused || !strings.Contains(c.Message, want) {
		t.Errorf("Staged = %+v, want a message with %q", c, want)
	}
}

// frontServer forwards to a target.
type frontServer struct {
	gpb.UnimplementedGNMIServer
	target gpb.GNMIClient
	// refuse answers every subscription, if set.
	refuse error

	mu sync.Mutex
	// hold runs before the next Get, and only before that one.
	hold func()
}

func (s *frontServer) holdNextGet(hold func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hold = hold
}

func (s *frontServer) Capabilities(ctx context.Context, req *gpb.CapabilityRequest) (*gpb.CapabilityResponse, error) {
	return s.target.Capabilities(ctx, req)
}

func (s *frontServer) Get(ctx context.Context, req *gpb.GetRequest) (*gpb.GetResponse, error) {
	s.mu.Lock()
	hold := s.hold
	s.hold = nil
	s.mu.Unlock()
	if hold != nil {
		hold()
	}

	return s.target.Get(ctx, req)
}

func (s *frontServer) Subscribe(stream gpb.GNMI_SubscribeServer) error {
	if s.refuse != nil {
		return s.refuse
	}
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	target, err := s.target.Subscribe(stream.Context())
	if err != nil {
		return err
	}
	if err := target.Send(req); err != nil {
		return err
	}
	for {
		resp, err := target.Recv()
		if err != nil {
			return err
		}
		if err := stream.Send(resp); err != nil {
			return err
		}
	}
}

// before puts front before the target that the settings reach.
func before(t *testing.T, front *frontServer) func(*settings) {
	t.Helper()

	return func(want *settings) {
		direct, err := gnmi.Dial(t.Context(), want.config)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(direct.Close)
		ca, err := gnmitest.NewCA()
		if err != nil {
			t.Fatal(err)
		}
		cert, err := ca.Issue("127.0.0.1")
		if err != nil {
			t.Fatal(err)
		}
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		srv := grpc.NewServer(grpc.Creds(credentials.NewServerTLSFromCert(&cert)))
		front.target = direct.Client()
		gpb.RegisterGNMIServer(srv, front)
		go func() { _ = srv.Serve(listener) }()
		t.Cleanup(srv.Stop)
		want.config.RootCAs = ca.Pool()
		want.config.Port = int32(netip.MustParseAddrPort(listener.Addr().String()).Port())
	}
}

// An element that refuses the subscription is never read, and the condition
// says why.
func TestStagingSubscriptionRefused(t *testing.T) {
	front := &frontServer{refuse: status.Error(codes.InvalidArgument, "ON_CHANGE is not supported for counters")}
	rig := newStagingRig(t, before(t, front), "leaf1")
	pending := "the agent is waiting for element leaf1 to confirm the subscription to its owned config: staging starts once it does"
	rig.mustReconcile("leaf1")
	first := stagedCondition(rig.deployment("leaf1"))
	until(t, "the element refuses", func() bool { return len(rig.queue.take()) > 0 })
	reads := len(rig.target.GetRequests())
	rig.mustReconcile("leaf1")
	d := rig.deployment("leaf1")
	want := "the agent cannot follow config changes on element leaf1: gNMI call failed: Subscribe: the element refused the ON_CHANGE subscription: code InvalidArgument: " +
		"nothing is staged without the subscription, because a change would go unseen. The agent retries. " +
		"If this persists, check that the element's software supports ON_CHANGE for the owned paths of Platform provider-reference"
	wantNotStaged(t, d, metav1.ConditionUnknown, want)
	if c := stagedCondition(d); c.Reason != cometv1alpha1.DeploymentReasonSubscriptionFailed {
		t.Errorf("reason = %s, want %s", c.Reason, cometv1alpha1.DeploymentReasonSubscriptionFailed)
	}
	if first.Message != pending && first.Message != want {
		t.Errorf("message before the refusal = %q, want %q", first.Message, pending)
	}
	if len(rig.target.GetRequests()) != reads {
		t.Error("the element was read without a subscription")
	}
}

// An element that never confirms a subscription does not hold up staging
// without a word.
func TestConfigWatchStalled(t *testing.T) {
	f, want := offlineWith(t, chassisConfig)
	f.target.StallSubscriptions()
	session, err := gnmi.Dial(t.Context(), want.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))
	q := &queueLog{}
	c := newConfigWatches(clk)
	c.enqueue = q.add
	w := c.ensure(f.key, session, "platform", nil, nil)
	t.Cleanup(func() { c.stop(f.key) })
	until(t, "the element has the subscription", func() bool { return f.target.Subscriptions() == 1 && clk.HasWaiters() })
	if synced, err := w.state(); synced || err != nil {
		t.Errorf("state = %t, %v, want neither synced nor failed", synced, err)
	}
	clk.Step(syncTimeout)
	until(t, "the element is queued", func() bool { return len(q.take()) > 0 })
	if synced, err := w.state(); synced || !errors.Is(err, errSyncTimeout) {
		t.Errorf("state = %t, %v, want %v", synced, err, errSyncTimeout)
	}
	f.target.ReleaseSubscriptions()
	until(t, "the agent waits to try again", clk.HasWaiters)
	clk.Step(2 * backoffMin)
	until(t, "the subscription is in place", func() bool { synced, err := w.state(); return synced && err == nil })
}
