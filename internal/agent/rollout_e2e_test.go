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
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	clocktesting "k8s.io/utils/clock/testing"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/internal/providers/reference"
	"go.datum.net/comet/internal/testenv"
	"go.datum.net/comet/pkg/gnmitest"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

const (
	// e2eStabilization is every policy's stabilization window. Only the fake
	// clock moves it, once a window has started.
	e2eStabilization = 60 * time.Second
	// e2eHoldDown is the agent's hold-down after a commit, short so a test
	// steps the fake clock through it in one go.
	e2eHoldDown = time.Second

	eth1OperStatus = "/interfaces/interface[name=eth1]/state/oper-status"
)

// rollout is one API server with comet-controller, its webhooks, and an
// agent that applies epochs with the real applier. Each component writes as
// its own identity. The agent's applier and every target share one fake
// clock.
type rollout struct {
	*testenv.Env
	// repo writes as the deployment repo.
	repo     client.Client
	sessions *Sessions
	net      *providerNet
	clock    *clocktesting.FakeClock
	platform *cometv1alpha1.Platform
	sequence int64

	mu sync.Mutex
	// windows receive each epoch whose stabilization window has started, by
	// element.
	windows map[types.NamespacedName]chan int64
	// holdDowns receive one value each time a hold-down of the element's
	// committed epoch starts.
	holdDowns map[types.NamespacedName]chan struct{}
	// gates hold each element's recovery until they close. An element
	// without one recovers at once.
	gates map[types.NamespacedName]chan struct{}
}

// TestRolloutEndToEnd runs releases from enrollment to commit, and through a
// failure domain's return, with comet-controller and comet-agent together.
// The scenarios share the API server and run in order, each on elements and
// a failure domain of its own.
func TestRolloutEndToEnd(t *testing.T) {
	env := testenv.Start(t, testenv.WithWebhooks())
	createNamespace(t, env)
	r := &rollout{
		Env:       env,
		repo:      newClientAs(t, env, cometv1alpha1.ManagedByDeploymentRepo),
		sessions:  newSessions(clock.RealClock{}),
		net:       newProviderNet(t),
		clock:     clocktesting.NewFakeClock(time.Now()),
		windows:   map[types.NamespacedName]chan int64{},
		holdDowns: map[types.NamespacedName]chan struct{}{},
		gates:     map[types.NamespacedName]chan struct{}{},
	}
	startController(t, env)
	r.startAgent(t)

	r.platform = referencePlatform(t, "e2e", "provider-e2e")
	r.platform.Spec.CommitConfirmed = true
	r.create(t, r.platform)
	r.net.serveProvider(t, "provider-e2e", "", newHookedProvider())
	until(t, "the platform is ready", func() bool {
		c := meta.FindStatusCondition(getPlatform(t, env.Client, r.platform.Name).Status.Conditions, cometv1alpha1.PlatformReady)

		return c != nil && c.Status == metav1.ConditionTrue
	})

	t.Run("enrolls-no-change", r.testEnrollsNoChange)
	t.Run("pair-in-name-order", r.testPairInNameOrder)
	t.Run("rolled-back-in-window", r.testRolledBackInWindow)
	t.Run("rolled-back-unhealthy", r.testRolledBackUnhealthy)
}

// startAgent runs an agent with only its generated role and the real
// applier.
func (r *rollout) startAgent(t *testing.T) {
	t.Helper()
	agent := asAgent(t, r.Env)
	mgr, err := ctrl.NewManager(agent.Config, ctrl.Options{
		Scheme:     r.Scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	apply := &applyConfig{
		clock:    r.clock,
		holdDown: e2eHoldDown,
		stabilizing: func(key types.NamespacedName, epoch int64) {
			r.windowOf(key) <- epoch
		},
		holding: func(key types.NamespacedName) {
			select {
			case r.holdDownOf(key) <- struct{}{}:
			default:
			}
		},
		recovering: func(ctx context.Context, key types.NamespacedName, _ int64) bool {
			r.mu.Lock()
			gate := r.gates[key]
			r.mu.Unlock()
			if gate == nil {
				return true
			}
			select {
			case <-gate:
				return true
			case <-ctx.Done():
				return false
			}
		},
	}
	runAgentWith(t, mgr, r.sessions, r.net.providers(clock.RealClock{}), activationConfig{apply: apply}, false)
}

func (r *rollout) windowOf(key types.NamespacedName) chan int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.windows[key] == nil {
		r.windows[key] = make(chan int64, 16)
	}

	return r.windows[key]
}

// holdRecovery keeps the element's recovery from starting until the returned
// function runs, so a test sees why its epoch failed.
func (r *rollout) holdRecovery(f *fixture) (release func()) {
	gate := make(chan struct{})
	r.mu.Lock()
	r.gates[f.key] = gate
	r.mu.Unlock()
	var once sync.Once

	return func() { once.Do(func() { close(gate) }) }
}

func (r *rollout) holdDownOf(key types.NamespacedName) chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.holdDowns[key] == nil {
		r.holdDowns[key] = make(chan struct{}, 16)
	}

	return r.holdDowns[key]
}

// waitWindow waits until a stabilization window of the element starts, and
// returns its epoch.
func (r *rollout) waitWindow(t *testing.T, f *fixture) int64 {
	t.Helper()
	select {
	case epoch := <-r.windowOf(f.key):
		return epoch
	case <-time.After(waitTimeout):
		t.Fatalf("no stabilization window started on %s; deployment status %+v", f.key.Name, r.deployment(t, f).Status)

		return 0
	}
}

// commitNext waits for the element's next window, steps the fake clock
// through it and waits until the epoch is committed.
func (r *rollout) commitNext(t *testing.T, f *fixture) {
	t.Helper()
	epoch := r.waitWindow(t, f)
	r.clock.Step(e2eStabilization)
	r.waitStage(t, f, epoch, cometv1alpha1.ActivationStageCommitted)
}

func (r *rollout) create(t *testing.T, obj client.Object) {
	t.Helper()
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[cometv1alpha1.ManagedByLabel] = cometv1alpha1.ManagedByDeploymentRepo
	obj.SetLabels(labels)
	if err := r.repo.Create(t.Context(), obj); err != nil {
		t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
	}
}

// eth1 is an interface the reference provider covers, up, with a
// description the releases change.
const eth1 = `{"name": "eth1", "config": {"name": "eth1", "type": "iana-if-type:ethernetCsmacd", "mtu": 1500, "description": "before"}, "state": {"oper-status": "UP"}}`

// element starts a target that is managed out of band and holds eth1, and
// creates the element in the failure domain with its Secret and binding. The
// target has commit-confirmed and the shared fake clock.
func (r *rollout) element(t *testing.T, name, domain string) *fixture {
	t.Helper()
	f := newFixture(t, r.Env, r.sessions, name)
	f.config = elementConfig(
		[]string{iface("mgmt0", 0, "ipv4", "127.0.0.1"), eth1},
		[]string{instance("default", "DEFAULT_INSTANCE"), instance("mgmt", "L3VRF", "mgmt0.0")},
	)
	f.osVersion = reference.OSTrain
	f.targetConfig = func(c *gnmitest.Config) {
		c.CommitConfirmed = true
		c.Clock = r.clock
	}
	f.startTarget(t, testSerial)
	f.createSecret(t, f.secretData(t, f.ca))
	reach := f.resolved(t).ElementReach
	reach.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: r.platform.Name}
	r.create(t, &cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: name},
		Spec:       cometv1alpha1.NetworkElementSpec{Site: testSite, Serial: testSerial, FailureDomain: domain, Reach: &reach},
	})
	r.create(t, &cometv1alpha1.NetworkElementBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: name},
		Spec: cometv1alpha1.NetworkElementBindingSpec{
			Selector:     cometv1alpha1.NetworkElementSelector{Name: name},
			ElementReach: cometv1alpha1.ElementReach{Role: "tor"},
		},
	})

	return f
}

// importIntent reads the element's owned config over gNMI, as the agent
// does, has the reference provider import it, and creates every object the
// import returns as the deployment repo. It returns the name of the
// Interface that holds eth1.
func (r *rollout) importIntent(t *testing.T, f *fixture) string {
	t.Helper()
	reach := f.resolved(t).GNMI
	session, err := gnmi.Dial(t.Context(), gnmi.Config{
		Addresses: reach.Addresses, Port: reach.Port, RootCAs: f.ca.Pool(), Certificate: f.issue(t, f.ca, "importer"),
		Username: "test-user", Password: testPassword,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	paths := func(in []string) []*gpb.Path {
		var out []*gpb.Path
		for _, p := range in {
			out = append(out, gnmitest.MustParsePath(p))
		}

		return out
	}
	owned, err := session.ReadOwned(t.Context(), paths(r.platform.Spec.OwnedPaths), paths(r.platform.Spec.NeverOwnedPaths))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := reference.New().Import(t.Context(), &providerv1alpha1.ImportRequest{
		Target: &providerv1alpha1.Target{Platform: reference.Platform, OsTrain: reference.OSTrain},
		Payload: &providerv1alpha1.Payload{
			Transport: providerv1alpha1.TransportGNMI,
			Body: &providerv1alpha1.Payload_Gnmi{Gnmi: &providerv1alpha1.GNMIPayload{
				Notifications: []*gpb.Notification{{Prefix: &gpb.Path{Target: f.key.Name}, Update: owned.Updates}},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(resp.GetRefusals()); n != 0 {
		t.Fatalf("the import refused %d leaves: %v", n, resp.GetRefusals())
	}
	eth1 := ""
	for _, res := range resp.GetResources() {
		obj := &unstructured.Unstructured{}
		if err := json.Unmarshal(res.GetJson(), &obj.Object); err != nil {
			t.Fatal(err)
		}
		obj.SetAPIVersion(res.GetApiVersion())
		obj.SetKind(res.GetKind())
		obj.SetName(res.GetName())
		obj.SetNamespace(installNamespace)
		if name, _, _ := unstructured.NestedString(obj.Object, "spec", "name"); res.GetKind() == "Interface" && name == "eth1" {
			eth1 = res.GetName()
		}
		r.create(t, obj)
	}
	if eth1 == "" {
		t.Fatalf("the import of %s holds no Interface for eth1: %v", f.key.Name, resp.GetResources())
	}

	return eth1
}

// policy creates a rollout policy that requires the interfaces.
func (r *rollout) policy(t *testing.T, name string, interfaces ...string) {
	t.Helper()
	r.create(t, &cometv1alpha1.RolloutPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: name},
		Spec: cometv1alpha1.RolloutPolicySpec{
			StabilizationSeconds: ptr.To(int32(e2eStabilization / time.Second)),
			ApplyTimeoutSeconds:  30,
			RequiredInterfaces:   interfaces,
		},
	})
}

// members starts the elements in one failure domain, imports their intent
// and creates a policy that requires each one's eth1. It returns the
// elements in name order, and the names of their eth1 Interfaces.
func (r *rollout) members(t *testing.T, domain string, names ...string) ([]*fixture, []string) {
	t.Helper()
	slices.Sort(names)
	var elements []*fixture
	var interfaces []string
	for _, name := range names {
		f := r.element(t, name, domain)
		elements = append(elements, f)
		interfaces = append(interfaces, r.importIntent(t, f))
	}
	r.policy(t, domain, interfaces...)

	return elements, interfaces
}

func (r *rollout) deployment(t *testing.T, f *fixture) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	var d cometv1alpha1.ConfigDeployment
	if err := r.Client.Get(t.Context(), f.key, &d); err != nil {
		t.Fatal(err)
	}

	return &d
}

func (r *rollout) journal(t *testing.T, f *fixture) *cometv1alpha1.ActivationJournal {
	t.Helper()
	var j cometv1alpha1.ActivationJournal
	if err := r.Client.Get(t.Context(), f.key, &j); err != nil {
		t.Fatal(err)
	}

	return &j
}

// waitDeployment waits until done holds for the element's deployment, and
// returns it.
func (r *rollout) waitDeployment(t *testing.T, f *fixture, what string, done func(*cometv1alpha1.ConfigDeployment) bool) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	var d cometv1alpha1.ConfigDeployment
	deadline := time.Now().Add(waitTimeout)
	for {
		err := r.Client.Get(t.Context(), f.key, &d)
		if err == nil && done(&d) {
			return &d
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s on %s; spec %+v, status %+v (%v)", what, f.key.Name, d.Spec, d.Status, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitStaged waits until the agent has staged the deployment's candidate for
// its current generation with the change class, and returns the deployment.
func (r *rollout) waitStaged(t *testing.T, f *fixture, class cometv1alpha1.ChangeClass) *cometv1alpha1.ConfigDeployment {
	t.Helper()

	return r.waitDeployment(t, f, "the candidate is staged as "+string(class), func(d *cometv1alpha1.ConfigDeployment) bool {
		staged := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionStaged)

		return d.Spec.CandidateRevisionRef != nil && d.Status.ObservedGeneration == d.Generation &&
			d.Status.Staged != nil && d.Status.Staged.Revision == d.Spec.CandidateRevisionRef.Name && d.Status.Staged.Class == class &&
			staged != nil && staged.Status == metav1.ConditionTrue && staged.ObservedGeneration == d.Generation
	})
}

// waitStage waits until the journal records the epoch at the stage.
func (r *rollout) waitStage(t *testing.T, f *fixture, epoch int64, stage cometv1alpha1.ActivationStage) {
	t.Helper()
	var entry cometv1alpha1.JournalEpoch
	deadline := time.Now().Add(waitTimeout)
	for {
		var j cometv1alpha1.ActivationJournal
		if err := r.Client.Get(t.Context(), f.key, &j); err == nil {
			if i := slices.IndexFunc(j.Spec.Epochs, func(e cometv1alpha1.JournalEpoch) bool { return e.Epoch == epoch }); i >= 0 {
				entry = j.Spec.Epochs[i]
				if entry.Stage == stage {
					return
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("epoch %d of %s is %+v, want stage %s; deployment status %+v", epoch, f.key.Name, entry, stage, r.deployment(t, f).Status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// setSource sets the enrollment's source as the deployment repo.
func (r *rollout) setSource(t *testing.T, f *fixture, source cometv1alpha1.ConfigSource) {
	t.Helper()
	until(t, "the enrollment of "+f.key.Name+" is on "+string(source), func() bool {
		var e cometv1alpha1.Enrollment
		if err := r.repo.Get(t.Context(), f.key, &e); err != nil {
			t.Fatal(err)
		}
		e.Spec.Source = source

		return r.repo.Update(t.Context(), &e) == nil
	})
}

// enroll takes the elements through Baseline, Shadow and Managed under the
// policy, and promotes each one's NoChange revision in a first release. It
// returns that release.
func (r *rollout) enroll(t *testing.T, policy string, elements ...*fixture) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	for _, f := range elements {
		r.create(t, &cometv1alpha1.Enrollment{
			ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: f.key.Name},
			Spec:       cometv1alpha1.EnrollmentSpec{Source: cometv1alpha1.ConfigSourceBaseline, RolloutPolicyRef: cometv1alpha1.RolloutObjectReference{Name: policy}},
		})
		r.waitDeployment(t, f, "the deployment is on Baseline", func(d *cometv1alpha1.ConfigDeployment) bool {
			return d.Spec.Source == cometv1alpha1.ConfigSourceBaseline
		})
		r.setSource(t, f, cometv1alpha1.ConfigSourceShadow)
		r.waitStaged(t, f, cometv1alpha1.ChangeClassNoChange)
		r.setSource(t, f, cometv1alpha1.ConfigSourceManaged)
		r.waitDeployment(t, f, "the deployment is on Managed", func(d *cometv1alpha1.ConfigDeployment) bool {
			return d.Spec.Source == cometv1alpha1.ConfigSourceManaged
		})
		// Baseline and Shadow send nothing.
		if n := len(f.target.SetRequests()); n != 0 {
			t.Fatalf("the target of %s received %d Sets before its first release, want none", f.key.Name, n)
		}
	}
	release := r.release(t, "enroll-"+elements[0].key.Name, cometv1alpha1.ChangeClassNoChange, elements...)
	for _, f := range elements {
		r.commitNext(t, f)
	}
	r.waitRelease(t, release.Name, cometv1alpha1.ReleasePhaseCompleted)

	return release
}

// release cuts a release to each element's candidate, once it is staged with
// the class, with the next sequence.
func (r *rollout) release(t *testing.T, name string, class cometv1alpha1.ChangeClass, elements ...*fixture) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	var targets []cometv1alpha1.ReleaseTarget
	for _, f := range elements {
		d := r.waitStaged(t, f, class)
		var rev cometv1alpha1.ConfigRevision
		if err := r.Client.Get(t.Context(), types.NamespacedName{Namespace: installNamespace, Name: d.Spec.CandidateRevisionRef.Name}, &rev); err != nil {
			t.Fatal(err)
		}
		targets = append(targets, cometv1alpha1.ReleaseTarget{
			Deployment: d.Name, DeploymentUID: string(d.UID), Revision: rev.Name, ActivationDependencyDigest: rev.Spec.ActivationDependencyDigest,
		})
	}
	r.sequence++
	release := &cometv1alpha1.ReleaseAuthorization{
		ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: name},
		Spec: cometv1alpha1.ReleaseAuthorizationSpec{
			Type: cometv1alpha1.ReleaseTypeRelease, ReleaseID: name, Sequence: r.sequence, Deployments: targets,
		},
	}
	r.create(t, release)

	return release
}

// waitRelease waits until the release reaches the phase, and returns it.
func (r *rollout) waitRelease(t *testing.T, name string, phase cometv1alpha1.ReleasePhase) *cometv1alpha1.ReleaseAuthorization {
	t.Helper()
	var release cometv1alpha1.ReleaseAuthorization
	deadline := time.Now().Add(waitTimeout)
	for {
		err := r.Client.Get(t.Context(), types.NamespacedName{Namespace: installNamespace, Name: name}, &release)
		if err == nil && release.Status.Phase == phase {
			return &release
		}
		if time.Now().After(deadline) {
			t.Fatalf("release %s is %+v, want phase %s (%v)", name, release.Status, phase, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// describe changes the description of each element's eth1 Interface, as the
// deployment repo, and waits until the change is staged.
func (r *rollout) describe(t *testing.T, description string, elements []*fixture, interfaces []string) {
	t.Helper()
	for i, f := range elements {
		until(t, "the description of "+interfaces[i]+" is changed", func() bool {
			var obj cometv1alpha1.Interface
			if err := r.repo.Get(t.Context(), types.NamespacedName{Namespace: installNamespace, Name: interfaces[i]}, &obj); err != nil {
				t.Fatal(err)
			}
			obj.Spec.Description = description

			return r.repo.Update(t.Context(), &obj) == nil
		})
		r.waitStaged(t, f, cometv1alpha1.ChangeClassNonDisruptive)
	}
}

// setOperStatus sets eth1's oper-status on the element, as its link would.
func setOperStatus(t *testing.T, f *fixture, status string) {
	t.Helper()
	if err := f.target.ChangeOutOfBand(outOfBand(eth1OperStatus, fmt.Sprintf("%q", status))); err != nil {
		t.Fatal(err)
	}
}

// description reads eth1's description from the target's tree.
func description(f *fixture) string {
	tree := f.target.Tree()
	interfaces, _ := tree["interfaces"].(map[string]any)
	list, _ := interfaces["interface"].([]any)
	for _, entry := range list {
		e, _ := entry.(map[string]any)
		if e["name"] == "eth1" {
			cfg, _ := e["config"].(map[string]any)
			d, _ := cfg["description"].(string)

			return d
		}
	}

	return ""
}

// commitAction is the action of a Set's commit extension: "commit",
// "confirm", "cancel", or "" without one.
func commitAction(req *gpb.SetRequest) string {
	for _, ext := range req.GetExtension() {
		switch c := ext.GetCommit(); {
		case c == nil:
		case c.GetCommit() != nil:
			return "commit"
		case c.GetConfirm() != nil:
			return "confirm"
		case c.GetCancel() != nil:
			return "cancel"
		}
	}

	return ""
}

// domainOf returns the release's record of the failure domain.
func domainOf(t *testing.T, release *cometv1alpha1.ReleaseAuthorization, name string) cometv1alpha1.DomainStatus {
	t.Helper()
	i := slices.IndexFunc(release.Status.Domains, func(d cometv1alpha1.DomainStatus) bool { return d.Name == name })
	if i < 0 {
		t.Fatalf("release %s records no domain %s: %+v", release.Name, name, release.Status.Domains)
	}

	return release.Status.Domains[i]
}

// testEnrollsNoChange enrolls an element that matches its imported intent.
// Its first release promotes the NoChange revision, records the first
// committed epoch and leaves the element's config as it was.
func (r *rollout) testEnrollsNoChange(t *testing.T) {
	elements, _ := r.members(t, "rack-solo", "e2e-solo")
	f := elements[0]
	before := f.target.TreeJSON()

	release := r.enroll(t, "rack-solo", f)

	d := r.waitDeployment(t, f, "Ready is Committed", func(d *cometv1alpha1.ConfigDeployment) bool {
		c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionReady)

		return d.Status.AppliedEpoch == 1 && c != nil && c.Status == metav1.ConditionTrue && c.Reason == cometv1alpha1.DeploymentReasonCommitted
	})
	revision := release.Spec.Deployments[0].Revision
	if d.Status.AppliedRevision != revision {
		t.Errorf("applied revision = %s, want the NoChange revision %s", d.Status.AppliedRevision, revision)
	}
	if c := r.journal(t, f).Spec.Committed; c == nil || c.Epoch != 1 || c.DeploymentUID != string(d.UID) || c.Revision != revision {
		t.Errorf("committed = %+v, want epoch 1 of %s under deployment %s", c, revision, d.UID)
	}
	if got := domainOf(t, r.waitRelease(t, release.Name, cometv1alpha1.ReleasePhaseCompleted), "rack-solo"); got.Phase != cometv1alpha1.DomainPhaseComplete {
		t.Errorf("domain = %+v, want Complete", got)
	}
	// The agent replaces each owned subtree with what it already holds.
	if after := f.target.TreeJSON(); string(after) != string(before) {
		t.Errorf("the element's config changed:\nbefore %s\nafter  %s", before, after)
	}
	sets := f.target.SetRequests()
	if len(sets) != 1 || commitAction(sets[0]) != "" {
		t.Errorf("the target received %d Sets (%v), want the one replace without commit-confirmed: a first promotion has no recovery target", len(sets), sets)
	}
}

// testPairInNameOrder releases a change to both members of a pair. The first
// member gets its Set and confirms its commit before the second gets one.
func (r *rollout) testPairInNameOrder(t *testing.T) {
	elements, interfaces := r.members(t, "rack-2", "e2e-2-b", "e2e-2-a")
	a, b := elements[0], elements[1]
	r.enroll(t, "rack-2", a, b)
	setsA, setsB := len(a.target.SetRequests()), len(b.target.SetRequests())
	epochB := r.deployment(t, b).Spec.ActivationEpoch

	r.describe(t, "after", elements, interfaces)
	release := r.release(t, "change-2", cometv1alpha1.ChangeClassNonDisruptive, a, b)

	epochA := r.waitWindow(t, a)
	// The fake clock holds the first member's window open: the second must
	// not be promoted meanwhile.
	stays(t, "the second member waits for the first", func() bool {
		return len(b.target.SetRequests()) == setsB && r.deployment(t, b).Spec.ActivationEpoch == epochB
	})
	releaseB := b.target.HoldNextSet()
	defer releaseB()
	r.clock.Step(e2eStabilization)
	until(t, "the second member's Set arrives", func() bool { return len(b.target.SetRequests()) > setsB })
	// The second Set is held at its target, so nothing of it has happened yet.
	var actions []string
	for _, req := range a.target.SetRequests()[setsA:] {
		actions = append(actions, commitAction(req))
	}
	if !slices.Equal(actions, []string{"commit", "confirm"}) {
		t.Errorf("before the second member's Set, the first member's target received %v, want its commit and its confirm", actions)
	}
	if a.target.CommitPending() {
		t.Error("the first member's commit is still pending when the second member's Set arrives")
	}
	if c := r.journal(t, a).Spec.Committed; c == nil || c.Epoch != epochA {
		t.Errorf("the first member's committed = %+v, want epoch %d", c, epochA)
	}
	releaseB()
	r.commitNext(t, b)

	release = r.waitRelease(t, release.Name, cometv1alpha1.ReleasePhaseCompleted)
	if got := domainOf(t, release, "rack-2"); got.Phase != cometv1alpha1.DomainPhaseComplete || !slices.Equal(got.Members, []string{a.key.Name, b.key.Name}) {
		t.Errorf("domain = %+v, want Complete with members in name order", got)
	}
	for _, f := range elements {
		if got := description(f); got != "after" {
			t.Errorf("eth1 of %s has description %q, want after", f.key.Name, got)
		}
	}
}

// wantReturned checks that the element is back on the revision it had
// committed before the release, from a return the release authorized, and
// that its config is as before.
func (r *rollout) wantReturned(t *testing.T, f *fixture, release *cometv1alpha1.ReleaseAuthorization, previous string, before []byte) {
	t.Helper()
	d := r.deployment(t, f)
	if d.Spec.AuthorizationRef == nil || d.Spec.AuthorizationRef.Name != release.Name {
		t.Errorf("%s was last promoted under %+v, want its return under %s", f.key.Name, d.Spec.AuthorizationRef, release.Name)
	}
	j := r.journal(t, f)
	i := slices.IndexFunc(j.Spec.Epochs, func(e cometv1alpha1.JournalEpoch) bool { return e.Epoch == d.Spec.ActivationEpoch })
	if i < 0 {
		t.Fatalf("the journal of %s has no epoch %d: %+v", f.key.Name, d.Spec.ActivationEpoch, j.Spec.Epochs)
	}
	if e := j.Spec.Epochs[i]; e.Stage != cometv1alpha1.ActivationStageCommitted || e.Revision != previous ||
		e.AuthorizationRef == nil || e.AuthorizationRef.Name != release.Name {
		t.Errorf("the return of %s is %+v, want %s committed under %s", f.key.Name, e, previous, release.Name)
	}
	if after := f.target.TreeJSON(); string(after) != string(before) {
		t.Errorf("the config of %s is not as before the release:\nbefore %s\nafter  %s", f.key.Name, before, after)
	}
}

// testRolledBackInWindow fails the second member's health inside its window.
// It recovers, the first member returns under the same release, and the
// domain is RolledBack.
func (r *rollout) testRolledBackInWindow(t *testing.T) {
	elements, interfaces := r.members(t, "rack-3", "e2e-3-a", "e2e-3-b")
	a, b := elements[0], elements[1]
	enrolled := r.enroll(t, "rack-3", a, b)
	previous := enrolled.Spec.Deployments[0].Revision
	beforeA, beforeB := a.target.TreeJSON(), b.target.TreeJSON()

	r.describe(t, "after", elements, interfaces)
	release := r.release(t, "change-3", cometv1alpha1.ChangeClassNonDisruptive, a, b)
	r.commitNext(t, a)

	// The second member's link goes down after its Set, inside its window.
	resume := r.holdRecovery(b)
	defer resume()
	epochB := r.waitWindow(t, b)
	setOperStatus(t, b, "DOWN")
	// The window fails on the link, not on anything else.
	f := &stagingFixture{fixture: b}
	d := f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionFalse, cometv1alpha1.DeploymentReasonHealthCheckFailed)
	if c := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionProgrammed); !strings.Contains(c.Message, "required interface eth1 is not up") {
		t.Errorf("Programmed message = %q, want the failed health check of eth1", c.Message)
	}
	r.waitStage(t, b, epochB, cometv1alpha1.ActivationStageApplied)
	resume()
	r.waitStage(t, b, epochB, cometv1alpha1.ActivationStageRecovered)
	if b.target.CommitPending() {
		t.Error("the second member's commit is still pending after its recovery")
	}
	setOperStatus(t, b, "UP")

	// The first member returns under the same release.
	r.commitNext(t, a)
	release = r.waitRelease(t, release.Name, cometv1alpha1.ReleasePhaseFailed)
	if got := domainOf(t, release, "rack-3"); got.Phase != cometv1alpha1.DomainPhaseRolledBack || got.FailedMember != b.key.Name {
		t.Errorf("domain = %+v, want RolledBack after %s failed", got, b.key.Name)
	}
	if !release.Status.RecoveryVerified {
		t.Error("the release has no recoveryVerified, but every member is back")
	}
	r.wantReturned(t, a, release, previous, beforeA)
	if after := b.target.TreeJSON(); string(after) != string(beforeB) {
		t.Errorf("the second member's config is not as before the release:\nbefore %s\nafter  %s", beforeB, after)
	}
}

// testRolledBackUnhealthy fails the first member's health after its commit,
// while the second is in its window. The agent reports Unhealthy after the
// hold-down, the controller records the first member as failed, and both
// members return under the same release once the second has committed.
func (r *rollout) testRolledBackUnhealthy(t *testing.T) {
	elements, interfaces := r.members(t, "rack-4", "e2e-4-a", "e2e-4-b")
	a, b := elements[0], elements[1]
	enrolled := r.enroll(t, "rack-4", a, b)
	previousA, previousB := enrolled.Spec.Deployments[0].Revision, enrolled.Spec.Deployments[1].Revision
	beforeA, beforeB := a.target.TreeJSON(), b.target.TreeJSON()

	r.describe(t, "after", elements, interfaces)
	release := r.release(t, "change-4", cometv1alpha1.ChangeClassNonDisruptive, a, b)
	r.commitNext(t, a)
	r.waitWindow(t, b)

	// The first member's link goes down after its commit. The agent reports
	// it only once the failure has held for the hold-down.
	for len(r.holdDownOf(a.key)) > 0 {
		<-r.holdDownOf(a.key)
	}
	setOperStatus(t, a, "DOWN")
	select {
	case <-r.holdDownOf(a.key):
	case <-time.After(waitTimeout):
		t.Fatal("no hold-down started on the first member")
	}
	r.clock.Step(e2eHoldDown)
	waitUnhealthy(t, &stagingFixture{fixture: a}, "required interface eth1 is not up")
	until(t, "the controller records the first member as failed", func() bool {
		var got cometv1alpha1.ReleaseAuthorization
		if err := r.Client.Get(t.Context(), client.ObjectKeyFromObject(release), &got); err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(got.Status.Domains, func(d cometv1alpha1.DomainStatus) bool { return d.Name == "rack-4" })

		return i >= 0 && got.Status.Domains[i].FailedMember == a.key.Name
	})
	// The link comes back. The domain still returns, and the first member's
	// return has to pass its health checks.
	setOperStatus(t, a, "UP")

	// The second member's window was open all along: it commits, and then
	// both return in reverse order.
	r.clock.Step(e2eStabilization)
	r.commitNext(t, b)
	r.commitNext(t, a)

	release = r.waitRelease(t, release.Name, cometv1alpha1.ReleasePhaseFailed)
	if got := domainOf(t, release, "rack-4"); got.Phase != cometv1alpha1.DomainPhaseRolledBack || got.FailedMember != a.key.Name {
		t.Errorf("domain = %+v, want RolledBack after %s failed", got, a.key.Name)
	}
	if !release.Status.RecoveryVerified {
		t.Error("the release has no recoveryVerified, but every member is back")
	}
	progressing := meta.FindStatusCondition(release.Status.Conditions, cometv1alpha1.ReleaseConditionProgressing)
	if progressing == nil || progressing.Reason != cometv1alpha1.ReleaseReasonDomainRolledBack || !strings.Contains(progressing.Message, "after "+a.key.Name+" failed") {
		t.Errorf("Progressing = %+v, want DomainRolledBack naming %s", progressing, a.key.Name)
	}
	r.wantDomainEvents(t, release, a.key.Name)
	r.wantReturned(t, a, release, previousA, beforeA)
	r.wantReturned(t, b, release, previousB, beforeB)
}

// wantDomainEvents waits until the release has one DomainReturning and one
// DomainRolledBack event, each naming the failed member.
func (r *rollout) wantDomainEvents(t *testing.T, release *cometv1alpha1.ReleaseAuthorization, failed string) {
	t.Helper()
	var notes map[string][]string
	deadline := time.Now().Add(waitTimeout)
	for {
		var list eventsv1.EventList
		if err := r.Client.List(t.Context(), &list, client.InNamespace(installNamespace)); err != nil {
			t.Fatal(err)
		}
		notes = map[string][]string{}
		for _, e := range list.Items {
			if e.Regarding.UID == release.UID {
				notes[e.Reason] = append(notes[e.Reason], e.Note)
			}
		}
		if len(notes["DomainReturning"]) == 1 && len(notes["DomainRolledBack"]) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("events about %s = %v, want one DomainReturning and one DomainRolledBack", release.Name, notes)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if note := notes["DomainReturning"][0]; !strings.Contains(note, "because "+failed+" failed") {
		t.Errorf("DomainReturning = %q, want it to name %s", note, failed)
	}
	if note := notes["DomainRolledBack"][0]; !strings.Contains(note, "after "+failed+" failed") {
		t.Errorf("DomainRolledBack = %q, want it to name %s", note, failed)
	}
}
