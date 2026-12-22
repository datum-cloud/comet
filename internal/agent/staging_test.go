// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/providers/reference"
	"go.datum.net/comet/internal/testenv"
	"go.datum.net/comet/pkg/declaration"
	"go.datum.net/comet/pkg/gnmitest"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

const (
	eth1Path = "/interfaces/interface[name=eth1]"
	mtuPath  = eth1Path + "/config/mtu"
)

// hookedProvider is the reference provider with a hook in front of each call.
// A hook that returns neither an answer nor an error leaves the call to the
// reference provider.
type hookedProvider struct {
	*reference.Provider

	mu        sync.Mutex
	compile   func(context.Context, *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error)
	normalize func(context.Context, *providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error)
}

func newHookedProvider() *hookedProvider { return &hookedProvider{Provider: reference.New()} }

func (p *hookedProvider) onCompile(hook func(context.Context, *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.compile = hook
}

func (p *hookedProvider) onNormalize(hook func(context.Context, *providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.normalize = hook
}

func (p *hookedProvider) Compile(ctx context.Context, req *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
	p.mu.Lock()
	hook := p.compile
	p.mu.Unlock()
	if hook != nil {
		if resp, err := hook(ctx, req); resp != nil || err != nil {
			return resp, err
		}
	}

	return p.Provider.Compile(ctx, req)
}

func (p *hookedProvider) Normalize(ctx context.Context, req *providerv1alpha1.NormalizeRequest) (*providerv1alpha1.NormalizeResponse, error) {
	p.mu.Lock()
	hook := p.normalize
	p.mu.Unlock()
	if hook != nil {
		if resp, err := hook(ctx, req); resp != nil || err != nil {
			return resp, err
		}
	}

	return p.Provider.Normalize(ctx, req)
}

// referencePlatform owns everything that the reference provider can.
func referencePlatform(t *testing.T, name, provider string) *cometv1alpha1.Platform {
	t.Helper()
	resp, err := reference.New().Describe(t.Context(), &providerv1alpha1.DescribeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	p := testPlatform(name, provider, reference.Platform)
	p.Spec.OwnedPaths = nil
	for _, path := range resp.GetDeclarations()[0].GetOwnablePaths() {
		p.Spec.OwnedPaths = append(p.Spec.OwnedPaths, declaration.FormatPath(path))
	}

	return p
}

// eth1Config is an entry of /interfaces for a port with an MTU of 1500.
const eth1Config = `{"name": "eth1", "config": {"name": "eth1", "type": "iana-if-type:ethernetCsmacd", "mtu": 1500}}`

func eth1Intent(mtu int) cometv1alpha1.RevisionResource {
	return cometv1alpha1.RevisionResource{
		APIVersion: cometv1alpha1.GroupVersion.String(), Kind: "Interface", Name: "eth1",
		Spec: runtime.RawExtension{Raw: fmt.Appendf(nil, `{"networkElementRef":{"name":"leaf1"},"name":"eth1","type":"Ethernet","mtu":%d}`, mtu)},
	}
}

// newRevision is a revision for the element and platform. Its digest is made
// up, and depends on the intent only.
func newRevision(t *testing.T, element *cometv1alpha1.NetworkElement, platform *cometv1alpha1.Platform, resources ...cometv1alpha1.RevisionResource) *cometv1alpha1.ConfigRevision {
	t.Helper()
	if resources == nil {
		resources = []cometv1alpha1.RevisionResource{}
	}
	raw, err := json.Marshal(cometv1alpha1.RevisionConfiguration{Resources: resources})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])

	return &cometv1alpha1.ConfigRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: element.Namespace, Name: element.Name + "-" + digest[:10]},
		Spec: cometv1alpha1.ConfigRevisionSpec{
			Target: cometv1alpha1.RevisionTarget{Name: element.Name, UID: string(element.UID), Serial: element.Spec.Serial},
			Platform: cometv1alpha1.RevisionPlatform{
				Name: platform.Name, UID: string(platform.UID), SemanticsVersion: platform.Spec.SemanticsVersion,
			},
			Configuration:              runtime.RawExtension{Raw: raw},
			SemanticsDigest:            digest,
			ActivationDependencyDigest: digest,
		},
	}
}

// stagingEnv is one API server with an agent that has only its generated
// role, and a platform that the reference provider serves. The tests write
// what comet-controller would.
type stagingEnv struct {
	*testenv.Env
	sessions *Sessions
	platform *cometv1alpha1.Platform
	provider *hookedProvider
	secrets  *changingSecrets
	watcher  client.WithWatch
	// net serves the provider, and agent is what an agent connects to the
	// API server with, for tests that start and stop agents of their own.
	net   *providerNet
	agent *testenv.Env
	// targetConfig changes the config of each element's target.
	targetConfig func(*gnmitest.Config)
}

func newStagingEnv(t *testing.T) *stagingEnv {
	t.Helper()

	return newAgentsEnv(t, activationConfig{})
}

// newAgentsEnv is newStagingEnv with one agent for each activation config.
// Each agent holds its own sessions, so all of them reach each element. The
// env's sessions and secrets are the first agent's.
func newAgentsEnv(t *testing.T, agents ...activationConfig) *stagingEnv {
	t.Helper()

	return newAgentsEnvWith(t, nil, agents...)
}

// newAgentsEnvWith is newAgentsEnv whose platform platform changes before it
// is created, since a Platform's spec is immutable.
func newAgentsEnvWith(t *testing.T, platform func(*cometv1alpha1.Platform), agents ...activationConfig) *stagingEnv {
	t.Helper()
	env := testenv.Start(t)
	createNamespace(t, env)
	watcher, err := client.NewWithWatch(env.Config, client.Options{Scheme: env.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	e := &stagingEnv{
		Env: env, sessions: newSessions(clock.RealClock{}), provider: newHookedProvider(), watcher: watcher,
		platform: referencePlatform(t, "reference", "provider-reference"),
	}
	if platform != nil {
		platform(e.platform)
	}
	if err := env.Client.Create(t.Context(), e.platform); err != nil {
		t.Fatal(err)
	}
	net := newProviderNet(t)
	net.serveProvider(t, "provider-reference", "", e.provider)
	agent := asAgent(t, env)
	e.net, e.agent = net, agent
	for i, activation := range agents {
		mgr, err := ctrl.NewManager(agent.Config, ctrl.Options{
			Scheme:     env.Scheme,
			Metrics:    metricsserver.Options{BindAddress: "0"},
			Controller: config.Controller{SkipNameValidation: ptr.To(true)},
		})
		if err != nil {
			t.Fatal(err)
		}
		run := mgr
		sessions := e.sessions
		if i == 0 {
			e.secrets = &changingSecrets{Manager: mgr, Reader: mgr.GetAPIReader()}
			run = e.secrets
		} else {
			sessions = newSessions(clock.RealClock{})
		}
		runAgentWith(t, run, sessions, net.providers(clock.RealClock{}), activation, false)
	}

	return e
}

// stagingFixture is an element with a deployment.
type stagingFixture struct {
	*fixture
	env *stagingEnv
}

// element creates an element that is ready, and whose target holds the
// interfaces.
func (e *stagingEnv) element(t *testing.T, name, osVersion string, interfaces ...string) *stagingFixture {
	t.Helper()

	return e.elementWith(t, name, osVersion, interfaces, nil)
}

// elementWith is element with network instances too.
func (e *stagingEnv) elementWith(t *testing.T, name, osVersion string, interfaces, instances []string) *stagingFixture {
	t.Helper()
	f := &stagingFixture{fixture: newFixture(t, e.Env, e.sessions, name), env: e}
	f.config, f.osVersion = elementConfig(interfaces, instances), osVersion
	f.targetConfig = e.targetConfig
	f.startTarget(t, testSerial)
	f.createSecret(t, f.secretData(t, f.ca))
	resolved := f.resolved(t)
	resolved.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: e.platform.Name}
	f.createElement(t, testSite, testSerial, resolved, metav1.Condition{
		Type: cometv1alpha1.NetworkElementReady, Status: metav1.ConditionTrue, Reason: cometv1alpha1.ReasonResolved, ObservedGeneration: 1,
	})
	f.updateStatus(t, func(s *cometv1alpha1.NetworkElementStatus) { s.ObservedGeneration = 1 })

	return f
}

func (f *stagingFixture) revision(t *testing.T, resources ...cometv1alpha1.RevisionResource) string {
	t.Helper()
	r := newRevision(t, f.element(t), f.env.platform, resources...)
	if err := f.Create(t.Context(), r); err != nil {
		t.Fatal(err)
	}

	return r.Name
}

func (f *stagingFixture) deploy(t *testing.T, source cometv1alpha1.ConfigSource, candidate string) {
	t.Helper()
	d := &cometv1alpha1.ConfigDeployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.key.Namespace, Name: f.key.Name},
		Spec: cometv1alpha1.ConfigDeploymentSpec{
			NetworkElementRef: cometv1alpha1.ObjectIdentity{Name: f.key.Name, UID: string(f.element(t).UID)},
			Source:            source,
		},
	}
	if candidate != "" {
		d.Spec.CandidateRevisionRef = &cometv1alpha1.RolloutObjectReference{Name: candidate}
	}
	if err := f.Create(t.Context(), d); err != nil {
		t.Fatal(err)
	}
}

func (f *stagingFixture) deployment(t *testing.T) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	var d cometv1alpha1.ConfigDeployment
	if err := f.Get(t.Context(), f.key, &d); err != nil {
		t.Fatal(err)
	}

	return &d
}

// change updates the deployment's spec, and returns its new generation.
func (f *stagingFixture) change(t *testing.T, mutate func(*cometv1alpha1.ConfigDeploymentSpec)) int64 {
	t.Helper()
	d := f.deployment(t)
	before := d.DeepCopy()
	mutate(&d.Spec)
	if err := f.Patch(t.Context(), d, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}

	return d.Generation
}

func candidate(name string) func(*cometv1alpha1.ConfigDeploymentSpec) {
	return func(s *cometv1alpha1.ConfigDeploymentSpec) {
		s.CandidateRevisionRef = &cometv1alpha1.RolloutObjectReference{Name: name}
	}
}

func stagedCondition(d *cometv1alpha1.ConfigDeployment) metav1.Condition {
	return ptr.Deref(meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionStaged), metav1.Condition{})
}

// waitReason waits until the Staged condition of the current generation has
// the reason, and returns the deployment.
func (f *stagingFixture) waitReason(t *testing.T, reason string) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	var d *cometv1alpha1.ConfigDeployment
	defer func() {
		if t.Failed() {
			t.Logf("deployment status: %+v", d.Status)
		}
	}()
	until(t, "the Staged condition has reason "+reason, func() bool {
		d = f.deployment(t)
		c := stagedCondition(d)

		return c.Reason == reason && c.ObservedGeneration == d.Generation
	})

	return d
}

// waitStaged waits until the current candidate is staged with a diff that
// contains text, and returns the deployment.
func (f *stagingFixture) waitStaged(t *testing.T, class cometv1alpha1.ChangeClass, text string) *cometv1alpha1.ConfigDeployment {
	t.Helper()
	var d *cometv1alpha1.ConfigDeployment
	defer func() {
		if t.Failed() {
			t.Logf("deployment status: %+v, staged %+v", d.Status, d.Status.Staged)
		}
	}()
	until(t, "the candidate is staged as "+string(class), func() bool {
		d = f.deployment(t)
		s := d.Status.Staged

		return s != nil && d.Status.ObservedGeneration == d.Generation && s.Revision == d.Spec.CandidateRevisionRef.Name &&
			s.Class == class && strings.Contains(s.Diff, text) && stagedCondition(d).Status == metav1.ConditionTrue
	})

	return d
}

// wantNotStaged checks a deployment for which nothing was ever staged.
func wantNotStaged(t *testing.T, d *cometv1alpha1.ConfigDeployment, status metav1.ConditionStatus, message string) {
	t.Helper()
	if d.Status.Staged != nil {
		t.Errorf("staged = %+v, want none", d.Status.Staged)
	}
	if c := stagedCondition(d); c.Status != status || c.Message != message {
		t.Errorf("Staged is %s with message\n%s\nwant %s with\n%s", c.Status, c.Message, status, message)
	}
}

func (f *stagingFixture) changeOutOfBand(t *testing.T, path, value string) {
	t.Helper()
	if err := f.target.ChangeOutOfBand(outOfBand(path, value)); err != nil {
		t.Fatal(err)
	}
}

func outOfBand(path, value string) *gpb.SetRequest {
	return &gpb.SetRequest{Update: []*gpb.Update{{
		Path: gnmitest.MustParsePath(path), Val: &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: []byte(value)}},
	}}}
}

// TestStaging runs the agent against one API server. Each case has its own
// element and target. No target ever gets a Set.
func TestStaging(t *testing.T) {
	env := newStagingEnv(t)
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *stagingFixture)
	}{
		{"no-change", testStageNoChange},
		{"mtu", testStageMTU},
		{"baseline", testStageBaseline},
		{"paused", testStagePaused},
		{"not-ready", testStageNotReady},
		{"out-of-band-change", testStageOutOfBand},
		{"a-b-a", testStageABA},
		{"a-b-a-paused", testStageABAPaused},
		{"session-lost", testStageSessionLost},
		{"revision-missing", testStageRevisionMissing},
		{"refused", testStageRefused},
		{"never-owned", testStageNeverOwned},
		{"secret-changes-back", testStageSecretChangesBack},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := env.element(t, tc.name, reference.OSTrain, eth1Config, `{"name": "mgmt0", "config": {"name": "mgmt0", "mtu": 1400}}`)
			t.Cleanup(func() {
				env.provider.onCompile(nil)
				if n := len(f.target.SetRequests()); n != 0 {
					t.Errorf("the target received %d Sets, want none", n)
				}
			})
			tc.run(t, f)
		})
	}
	t.Run("not-supported", func(t *testing.T) {
		f := env.element(t, "not-supported", "9.9", eth1Config)
		f.waitCondition(t, cometv1alpha1.NetworkElementPlatformSupported, metav1.ConditionFalse, cometv1alpha1.ReasonOSTrainNotDeclared)
		f.deploy(t, cometv1alpha1.ConfigSourceShadow, f.revision(t, eth1Intent(1500)))
		wantNotStaged(t, f.waitReason(t, cometv1alpha1.DeploymentReasonPlatformNotSupported), metav1.ConditionFalse,
			`the PlatformSupported condition of NetworkElement not-supported is False (OSTrainNotDeclared: the element runs OS version "9.9", which the provider of platform "reference" does not declare): staging starts once it is True`)
	})
}

func testStageNoChange(t *testing.T, f *stagingFixture) {
	name := f.revision(t, eth1Intent(1500))
	f.deploy(t, cometv1alpha1.ConfigSourceShadow, name)
	d := f.waitStaged(t, cometv1alpha1.ChangeClassNoChange, "")
	s := d.Status.Staged
	if len(s.Paths) != 0 || s.Diff != "" || s.DiffTruncated {
		t.Errorf("staged = %+v, want no paths and no diff", s)
	}
	if !strings.HasPrefix(s.Digest, strings.TrimPrefix(name, "no-change-")) || len(s.RenderedDigest) != 64 || s.ValidatedAt.IsZero() {
		t.Errorf("staged = %+v, want the revision's digest, a rendered digest and a time", s)
	}
	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) { s.Source = cometv1alpha1.ConfigSourceManaged })
	f.waitStaged(t, cometv1alpha1.ChangeClassNoChange, "")
}

func testStageMTU(t *testing.T, f *stagingFixture) {
	f.deploy(t, cometv1alpha1.ConfigSourceShadow, f.revision(t, eth1Intent(9000)))
	s := f.waitStaged(t, cometv1alpha1.ChangeClassInterfaceFlap, "").Status.Staged
	if want := (cometv1alpha1.StagedPath{Path: mtuPath, Class: cometv1alpha1.ChangeClassInterfaceFlap}); len(s.Paths) != 1 || s.Paths[0] != want {
		t.Errorf("paths = %+v, want only %+v", s.Paths, want)
	}
	if want := "~ " + mtuPath + ": 1500 -> 9000\n"; s.Diff != want {
		t.Errorf("diff = %q, want %q", s.Diff, want)
	}
}

func testStageBaseline(t *testing.T, f *stagingFixture) {
	f.deploy(t, cometv1alpha1.ConfigSourceBaseline, f.revision(t, eth1Intent(9000)))
	d := f.waitReason(t, cometv1alpha1.DeploymentReasonBaselineSource)
	wantNotStaged(t, d, metav1.ConditionFalse, "spec.source is Baseline, under which nothing is staged: move the element's Enrollment to Shadow to stage its candidate")
	if d.Status.ObservedGeneration != d.Generation {
		t.Errorf("observedGeneration = %d, want %d: there is nothing to stage for it", d.Status.ObservedGeneration, d.Generation)
	}
	until(t, "the agent subscribes under Baseline too", func() bool { return f.target.Subscriptions() == 1 })

	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) { s.Source = cometv1alpha1.ConfigSourceShadow })
	f.waitStaged(t, cometv1alpha1.ChangeClassInterfaceFlap, "")
	generation := f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) { s.CandidateRevisionRef = nil })
	if d := f.waitReason(t, cometv1alpha1.DeploymentReasonNoCandidate); d.Status.Staged != nil || d.Status.ObservedGeneration != generation {
		t.Errorf("status = %+v, want no staged result for generation %d", d.Status, generation)
	}
}

func testStagePaused(t *testing.T, f *stagingFixture) {
	f.deploy(t, cometv1alpha1.ConfigSourceShadow, "")
	f.waitReason(t, cometv1alpha1.DeploymentReasonNoCandidate)
	name := f.revision(t, eth1Intent(9000))
	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) { candidate(name)(s); s.Paused = true })
	d := f.waitReason(t, cometv1alpha1.DeploymentReasonPaused)
	wantNotStaged(t, d, metav1.ConditionFalse, "spec.paused is true, so nothing is staged: unpause the element's Enrollment to stage its candidate")
	if d.Status.ObservedGeneration == d.Generation {
		t.Error("observedGeneration moved on although nothing was staged for it")
	}
	f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) { s.Paused = false })
	f.waitStaged(t, cometv1alpha1.ChangeClassInterfaceFlap, "")
}

func testStageNotReady(t *testing.T, f *stagingFixture) {
	ready := func(status metav1.ConditionStatus) {
		f.updateStatus(t, func(s *cometv1alpha1.NetworkElementStatus) {
			meta.SetStatusCondition(&s.Conditions, metav1.Condition{
				Type: cometv1alpha1.NetworkElementReady, Status: status, Reason: cometv1alpha1.ReasonInBandManagement,
				Message: "the element is not managed out of band", ObservedGeneration: 1,
			})
		})
	}
	f.waitCondition(t, cometv1alpha1.NetworkElementPlatformSupported, metav1.ConditionTrue, cometv1alpha1.ReasonOSTrainDeclared)
	ready(metav1.ConditionFalse)
	f.deploy(t, cometv1alpha1.ConfigSourceShadow, f.revision(t, eth1Intent(9000)))
	wantNotStaged(t, f.waitReason(t, cometv1alpha1.DeploymentReasonElementNotReady), metav1.ConditionFalse,
		"the Ready condition of NetworkElement not-ready is False (InBandManagement: the element is not managed out of band): staging starts once it is True")
	ready(metav1.ConditionTrue)
	f.waitStaged(t, cometv1alpha1.ChangeClassInterfaceFlap, "")
}

func testStageOutOfBand(t *testing.T, f *stagingFixture) {
	f.deploy(t, cometv1alpha1.ConfigSourceShadow, f.revision(t, eth1Intent(1500)))
	first := f.waitStaged(t, cometv1alpha1.ChangeClassNoChange, "")
	f.changeOutOfBand(t, mtuPath, "4000")
	second := f.waitStaged(t, cometv1alpha1.ChangeClassInterfaceFlap, "~ "+mtuPath+": 4000 -> 1500\n")
	if second.Status.Staged.RenderedDigest != first.Status.Staged.RenderedDigest {
		t.Error("a change on the element changed the rendered digest")
	}
	f.changeOutOfBand(t, mtuPath, "1500")
	f.waitStaged(t, cometv1alpha1.ChangeClassNoChange, "")
}

// record watches the deployment. The function it returns checks every version
// that was stored since: staged is always the result for the candidate of
// observedGeneration.
func (f *stagingFixture) record(t *testing.T) (check func(candidates map[int64]string)) {
	t.Helper()
	w, err := f.env.watcher.Watch(t.Context(), &cometv1alpha1.ConfigDeploymentList{},
		client.InNamespace(f.key.Namespace), client.MatchingFields{"metadata.name": f.key.Name})
	if err != nil {
		t.Fatal(err)
	}

	return func(candidates map[int64]string) {
		t.Helper()
		defer w.Stop()
		last := f.deployment(t).ResourceVersion
		for event := range w.ResultChan() {
			d, ok := event.Object.(*cometv1alpha1.ConfigDeployment)
			if !ok || event.Type == watch.Deleted {
				t.Fatalf("event = %+v, want a deployment", event)
			}
			if s := d.Status.Staged; s != nil && s.Revision != candidates[d.Status.ObservedGeneration] {
				t.Errorf("version %s has %s staged at observedGeneration %d, whose candidate is %s",
					d.ResourceVersion, s.Revision, d.Status.ObservedGeneration, candidates[d.Status.ObservedGeneration])
			}
			if d.ResourceVersion == last {
				return
			}
		}
	}
}

// The candidate returns to A while the agent stages B.
func testStageABA(t *testing.T, f *stagingFixture) {
	a, b := f.revision(t, eth1Intent(1500)), f.revision(t, eth1Intent(9000))
	f.deploy(t, cometv1alpha1.ConfigSourceShadow, a)
	first := f.waitStaged(t, cometv1alpha1.ChangeClassNoChange, "")
	check := f.record(t)

	compiling, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f.env.provider.onCompile(func(_ context.Context, req *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
		if strings.Contains(string(req.GetResources()[0].GetJson()), "9000") {
			once.Do(func() { close(compiling); <-release })
		}

		return nil, nil
	})
	atB := f.change(t, candidate(b))
	<-compiling
	atA := f.change(t, candidate(a))
	close(release)
	d := f.waitStaged(t, cometv1alpha1.ChangeClassNoChange, "")
	if d.Status.ObservedGeneration != atA || d.Status.Staged.RenderedDigest != first.Status.Staged.RenderedDigest {
		t.Errorf("status = %+v, want the first result for generation %d", d.Status, atA)
	}
	check(map[int64]string{first.Generation: a, atB: b, atA: a})
}

// While paused, the generation stays with the result it was computed for.
func testStageABAPaused(t *testing.T, f *stagingFixture) {
	a, b := f.revision(t, eth1Intent(1500)), f.revision(t, eth1Intent(9000))
	f.deploy(t, cometv1alpha1.ConfigSourceShadow, a)
	first := f.waitStaged(t, cometv1alpha1.ChangeClassNoChange, "")
	check := f.record(t)

	atB := f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) { candidate(b)(s); s.Paused = true })
	d := f.waitReason(t, cometv1alpha1.DeploymentReasonPaused)
	if d.Status.ObservedGeneration != first.Generation || d.Status.Staged == nil || d.Status.Staged.Revision != a {
		t.Errorf("status = %+v while paused, want the result for generation %d", d.Status, first.Generation)
	}
	atA := f.change(t, func(s *cometv1alpha1.ConfigDeploymentSpec) { candidate(a)(s); s.Paused = false })
	if d := f.waitStaged(t, cometv1alpha1.ChangeClassNoChange, ""); d.Status.ObservedGeneration != atA {
		t.Errorf("observedGeneration = %d, want %d", d.Status.ObservedGeneration, atA)
	}
	check(map[int64]string{first.Generation: a, atB: b, atA: a})
}

func testStageSessionLost(t *testing.T, f *stagingFixture) {
	f.deploy(t, cometv1alpha1.ConfigSourceShadow, f.revision(t, eth1Intent(9000)))
	before := f.waitStaged(t, cometv1alpha1.ChangeClassInterfaceFlap, "")
	f.target.Close()
	d := f.waitReason(t, cometv1alpha1.DeploymentReasonNoSession)
	if c := stagedCondition(d); c.Status != metav1.ConditionUnknown ||
		c.Message != "the agent holds no verified session to element session-lost: see the Reachable and IdentityVerified conditions of the NetworkElement" {
		t.Errorf("Staged = %+v, want Unknown and where to look", c)
	}
	if d.Status.ObservedGeneration != before.Generation || !sameStaged(d.Status.Staged, before.Status.Staged) {
		t.Errorf("status = %+v, want the last result to stay", d.Status)
	}
}

func testStageRevisionMissing(t *testing.T, f *stagingFixture) {
	missing := newRevision(t, f.element(t), f.env.platform, eth1Intent(9000))
	f.deploy(t, cometv1alpha1.ConfigSourceShadow, missing.Name)
	wantNotStaged(t, f.waitReason(t, cometv1alpha1.DeploymentReasonRevisionNotFound), metav1.ConditionUnknown,
		"the candidate ConfigRevision "+missing.Name+" does not exist: the controller creates it again from the element's intent, and the agent retries")
	// No event says that a revision is there.
	if err := f.Create(t.Context(), missing); err != nil {
		t.Fatal(err)
	}
	f.waitStaged(t, cometv1alpha1.ChangeClassInterfaceFlap, "")

	other := f.element(t)
	other.UID = "another-element"
	mismatched := newRevision(t, other, f.env.platform, eth1Intent(8000))
	if err := f.Create(t.Context(), mismatched); err != nil {
		t.Fatal(err)
	}
	f.change(t, candidate(mismatched.Name))
	if d := f.waitReason(t, cometv1alpha1.DeploymentReasonRevisionMismatch); d.Status.Staged != nil || !strings.Contains(stagedCondition(d).Message, `made for element UID "another-element"`) {
		t.Errorf("status = %+v, want nothing staged and what differs", d.Status)
	}
}

func testStageRefused(t *testing.T, f *stagingFixture) {
	f.deploy(t, cometv1alpha1.ConfigSourceShadow, f.revision(t, eth1Intent(1500)))
	f.waitStaged(t, cometv1alpha1.ChangeClassNoChange, "")
	// Not covered by the platform, for more fields than are shown.
	resources := []cometv1alpha1.RevisionResource{}
	for i := range maxShownRefusals + 5 {
		resources = append(resources, cometv1alpha1.RevisionResource{
			APIVersion: cometv1alpha1.GroupVersion.String(), Kind: "VLAN", Name: fmt.Sprintf("vlan-%02d", i),
			Spec: runtime.RawExtension{Raw: fmt.Appendf(nil, `{"networkElementRef":{"name":"leaf1"},"vlanID":%d,"sviInterfaceRef":{"name":"irb"}}`, 100+i)},
		})
	}
	name := f.revision(t, resources...)
	generation := f.change(t, candidate(name))
	d := f.waitReason(t, cometv1alpha1.DeploymentReasonCompileRefused)
	message := "ConfigRevision " + name + " cannot be staged, because provider provider-reference of Platform reference refuses it:\n"
	for i := range maxShownRefusals {
		message += fmt.Sprintf("- VLAN/vlan-%02d.spec.sviInterfaceRef.name: not covered by reference-os\n", i)
	}
	message += "- and 5 more\nChange the named fields in the element's intent, and the controller makes a new candidate."
	wantNotStaged(t, d, metav1.ConditionFalse, message)
	if d.Status.ObservedGeneration != generation {
		t.Errorf("observedGeneration = %d, want %d: the candidate was refused for it", d.Status.ObservedGeneration, generation)
	}
}

// A Secret that changes and changes back can leave the session as it is. Its
// own event then ends the wait for another session.
func testStageSecretChangesBack(t *testing.T, f *stagingFixture) {
	f.deploy(t, cometv1alpha1.ConfigSourceShadow, f.revision(t, eth1Intent(1500)))
	before := f.waitStaged(t, cometv1alpha1.ChangeClassNoChange, "")
	first, _ := f.sessions.Get(f.key)

	// Only staging looks at a deployment.
	f.env.secrets.change(f.key.Name)
	f.change(t, candidate(f.revision(t, eth1Intent(9000))))
	d := f.waitReason(t, cometv1alpha1.DeploymentReasonNoSession)
	if d.Status.ObservedGeneration != before.Generation || !equality.Semantic.DeepEqual(d.Status.Staged, before.Status.Staged) {
		t.Errorf("status = %+v, want the result of generation %d", d.Status, before.Generation)
	}

	f.env.secrets.change("")
	var secret corev1.Secret
	if err := f.Get(t.Context(), f.key, &secret); err != nil {
		t.Fatal(err)
	}
	secret.Annotations = map[string]string{"example.com/note": "changed back"}
	if err := f.Update(t.Context(), &secret); err != nil {
		t.Fatal(err)
	}
	f.waitStaged(t, cometv1alpha1.ChangeClassInterfaceFlap, "")
	if s, ok := f.sessions.Get(f.key); !ok || s != first {
		t.Error("the session was replaced, so the Secret's event was not what ended the wait")
	}
}

// A provider that emits a never-owned path is refused, whatever else it
// renders.
// rendersNeverOwned is a compile that replaces the management port mgmt0, a
// never-owned path of the platform.
func rendersNeverOwned(context.Context, *providerv1alpha1.CompileRequest) (*providerv1alpha1.CompileResponse, error) {
	return &providerv1alpha1.CompileResponse{Payload: &providerv1alpha1.Payload{
		Transport: providerv1alpha1.TransportGNMI,
		Body: &providerv1alpha1.Payload_Gnmi{Gnmi: &providerv1alpha1.GNMIPayload{SetRequest: &gpb.SetRequest{
			Replace: outOfBand("/interfaces/interface[name=mgmt0]", `{"config":{"enabled":false}}`).GetUpdate(),
		}}},
	}}, nil
}

func testStageNeverOwned(t *testing.T, f *stagingFixture) {
	f.env.provider.onCompile(rendersNeverOwned)
	name := f.revision(t, eth1Intent(1500))
	f.deploy(t, cometv1alpha1.ConfigSourceShadow, name)
	wantNotStaged(t, f.waitReason(t, cometv1alpha1.DeploymentReasonRequestRefused), metav1.ConditionFalse,
		"ConfigRevision "+name+" cannot be staged, because the agent refuses to stage it:\n"+
			"- /interfaces/interface[name=mgmt0]: the rendered request touches a never-owned path of the platform\n"+
			"Change the intent, the element or the Platform as each line says; a path that the provider should not have rendered is a fault of provider provider-reference.")
}

// The API server and etcd take the largest result next to the largest drift
// report.
func TestStagedStatusFits(t *testing.T) {
	env := testenv.Start(t)
	createNamespace(t, env)
	d := &cometv1alpha1.ConfigDeployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: "leaf1"},
		Spec:       cometv1alpha1.ConfigDeploymentSpec{NetworkElementRef: cometv1alpha1.ObjectIdentity{Name: "leaf1", UID: "uid"}, Source: cometv1alpha1.ConfigSourceShadow},
	}
	if err := env.Client.Create(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	// Characters that JSON escapes cost the most: `<` takes six bytes.
	diff := strings.Repeat("<", cometv1alpha1.StagedDiffMaxLength)
	const pathBytes = 128<<10/512 - 64
	largest := &cometv1alpha1.StagedRevision{
		Revision: "leaf1-0123456789", Digest: strings.Repeat("a", 64), RenderedDigest: strings.Repeat("b", 64),
		Class: cometv1alpha1.ChangeClassDisruptive, Diff: diff, DiffTruncated: true,
	}
	drift := &cometv1alpha1.DriftReport{DetectedAt: metav1.Now(), Diff: diff, DiffTruncated: true}
	for i := range 512 {
		path := fmt.Sprintf("/%0*d", pathBytes, i)
		largest.Paths = append(largest.Paths, cometv1alpha1.StagedPath{Path: path, Class: cometv1alpha1.ChangeClassNonDisruptive})
		drift.Paths = append(drift.Paths, path)
	}
	before := d.DeepCopy()
	d.Status.Drift = drift
	if err := env.Client.Status().Patch(t.Context(), d, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}
	r := &stagingReconciler{elements: networkElementReconciler{client: env.Client}, clock: clock.RealClock{}}
	if err := r.report(t.Context(), d, &staging{
		outcome: outcome{metav1.ConditionTrue, cometv1alpha1.DeploymentReasonStaged, strings.Repeat("x", 2*maxConditionMessage)},
		decided: true, staged: largest,
	}); err != nil {
		t.Fatal(err)
	}
	var stored cometv1alpha1.ConfigDeployment
	if err := env.Client.Get(t.Context(), client.ObjectKeyFromObject(d), &stored); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(&stored)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("the largest object has %d bytes of JSON", len(raw))
	if len(raw) > 5<<20/4 {
		t.Errorf("the object has %d bytes, too close to etcd's limit of 1.5 MiB", len(raw))
	}
}
