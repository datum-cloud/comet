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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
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
	// queue records what the reconciler's own queue would get.
	queue *queueLog
}

// newStagingRig has elements that all have eth1 with an MTU of 1500 and a
// candidate that sets 9000. An element named other-<n> has a provider of its
// own. wrap can put another server in front of the target.
func newStagingRig(t *testing.T, wrap func(*settings), names ...string) *stagingRig {
	t.Helper()
	f, want := offlineWith(t, elementConfig([]string{eth1Config(1500)}, nil))
	if wrap != nil {
		wrap(&want)
	}
	scheme := runtime.NewScheme()
	if err := cometv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	net := newProviderNet(t)
	rig := &stagingRig{t: t, target: f.target, provider: newHookedProvider(), queue: &queueLog{}}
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
		element.Status.Resolved = &cometv1alpha1.ResolvedReach{ElementReach: cometv1alpha1.ElementReach{PlatformRef: &cometv1alpha1.InventoryObjectReference{Name: platform.Name}}}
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
		f.sessions.ensure(client.ObjectKeyFromObject(element), want)
		until(t, "the session is open", func() bool { _, ok := f.sessions.Get(client.ObjectKeyFromObject(element)); return ok })
	}
	rig.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&cometv1alpha1.ConfigDeployment{}).Build()
	rig.stagingReconciler = newStagingReconciler(
		networkElementReconciler{client: rig.Client, sessions: f.sessions, site: testSite, namespace: installNamespace},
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
	w := &configWatch{owner: c, key: rigKey("leaf1"), synced: true, backoff: newBackoff()}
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
	rig.mustReconcile("leaf2")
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

// noSubscribe forwards to a target, and refuses every subscription.
type noSubscribe struct {
	gpb.UnimplementedGNMIServer
	target gpb.GNMIClient
}

func (s *noSubscribe) Capabilities(ctx context.Context, req *gpb.CapabilityRequest) (*gpb.CapabilityResponse, error) {
	return s.target.Capabilities(ctx, req)
}

func (s *noSubscribe) Get(ctx context.Context, req *gpb.GetRequest) (*gpb.GetResponse, error) {
	return s.target.Get(ctx, req)
}

func (*noSubscribe) Subscribe(gpb.GNMI_SubscribeServer) error {
	return status.Error(codes.InvalidArgument, "ON_CHANGE is not supported for counters")
}

// An element that refuses the subscription is never read, and the condition
// says why.
func TestStagingSubscriptionRefused(t *testing.T) {
	rig := newStagingRig(t, func(want *settings) {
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
		gpb.RegisterGNMIServer(srv, &noSubscribe{target: direct.Client()})
		go func() { _ = srv.Serve(listener) }()
		t.Cleanup(srv.Stop)
		want.config.RootCAs = ca.Pool()
		want.config.Port = int32(netip.MustParseAddrPort(listener.Addr().String()).Port())
	}, "leaf1")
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
