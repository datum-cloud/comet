// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/controller"
	"go.datum.net/comet/internal/providers/reference"
	"go.datum.net/comet/internal/testenv"
	"go.datum.net/comet/pkg/gnmitest"
)

// enrollment is one API server with comet-controller, its webhooks and an
// agent that has only its generated role.
type enrollment struct {
	*testenv.Env
	// repo writes as the deployment repo.
	repo     client.Client
	sessions *Sessions
	net      *providerNet
	logs     *logs
}

func TestEnrollment(t *testing.T) {
	env := testenv.Start(t, testenv.WithWebhooks())
	createNamespace(t, env)
	e := &enrollment{
		Env: env, sessions: newSessions(clock.RealClock{}), net: newProviderNet(t), logs: &logs{},
		repo: newClientAs(t, env, cometv1alpha1.ManagedByDeploymentRepo),
	}
	startController(t, env)
	startAgentWith(t, asAgent(t, env), e.sessions, e.net.providers(clock.RealClock{}), func(o *ctrl.Options) { o.Logger = zap.New(zap.WriteTo(e.logs)) })

	t.Run("in-band-management", e.testInBand)
	t.Run("address-changed", e.testAddressChanged)
	t.Run("declarations", e.testDeclarations)
	t.Run("semantics-version", e.testSemanticsVersion)
	t.Run("os-train", e.testOSTrain)
	t.Run("shadow-to-managed", e.testShadowToManaged)
}

// The agent's result is what moves an element from Shadow to Managed, and it
// stages the candidate again under Managed.
func (e *enrollment) testShadowToManaged(t *testing.T) {
	const name = "managed"
	e.create(t, referencePlatform(t, name, "provider-managed"))
	e.net.serveProvider(t, "provider-managed", "", newHookedProvider())
	f := e.elementRunning(t, name, name, elementConfig(
		[]string{iface("mgmt0", 0, "ipv4", "127.0.0.1"), eth1Config},
		[]string{instance("default", "DEFAULT_INSTANCE"), instance("mgmt", "L3VRF", "mgmt0.0")},
	), reference.OSTrain)
	e.create(t, &cometv1alpha1.NetworkElementBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: name},
		Spec: cometv1alpha1.NetworkElementBindingSpec{
			Selector:     cometv1alpha1.NetworkElementSelector{Name: name},
			ElementReach: cometv1alpha1.ElementReach{Role: "tor"},
		},
	})
	e.create(t, &cometv1alpha1.Interface{
		ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: "managed-eth1"},
		Spec: cometv1alpha1.InterfaceSpec{
			NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: name}, Name: "eth1", Type: cometv1alpha1.InterfaceTypeEthernet, MTU: ptr.To[int32](1500),
		},
	})
	enrolled := &cometv1alpha1.Enrollment{
		ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: name},
		Spec:       cometv1alpha1.EnrollmentSpec{Source: cometv1alpha1.ConfigSourceShadow, RolloutPolicyRef: cometv1alpha1.RolloutObjectReference{Name: "default"}},
	}
	e.create(t, enrolled)

	stagedAs := func(source cometv1alpha1.ConfigSource) {
		t.Helper()
		defer func() {
			if t.Failed() {
				var d cometv1alpha1.ConfigDeployment
				err := e.Client.Get(context.Background(), f.key, &d)
				t.Logf("deployment %+v, status %+v (%v)", d.Spec, d.Status, err)
				t.Logf("element status %+v", f.element(t).Status)
			}
		}()
		until(t, "the candidate is staged as NoChange under "+string(source), func() bool {
			var d cometv1alpha1.ConfigDeployment
			if err := e.Client.Get(t.Context(), f.key, &d); err != nil {
				return false
			}

			return d.Spec.Source == source && d.Status.ObservedGeneration == d.Generation &&
				d.Status.Staged != nil && d.Status.Staged.Class == cometv1alpha1.ChangeClassNoChange
		})
	}
	stagedAs(cometv1alpha1.ConfigSourceShadow)
	before := enrolled.DeepCopy()
	enrolled.Spec.Source = cometv1alpha1.ConfigSourceManaged
	if err := e.repo.Patch(t.Context(), enrolled, client.MergeFrom(before)); err != nil {
		t.Fatal(err)
	}
	stagedAs(cometv1alpha1.ConfigSourceManaged)
	if n := len(f.target.SetRequests()); n != 0 {
		t.Errorf("the target received %d Sets, want none", n)
	}
}

// configAs is an administrator's config under the username of a writer.
func configAs(env *testenv.Env, user string) *rest.Config {
	cfg := rest.CopyConfig(env.Config)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:masters"}}

	return cfg
}

func newClientAs(t *testing.T, env *testenv.Env, user string) client.Client {
	t.Helper()
	c, err := client.New(configAs(env, user), client.Options{Scheme: env.Scheme})
	if err != nil {
		t.Fatal(err)
	}

	return c
}

func startController(t *testing.T, env *testenv.Env) {
	t.Helper()
	mgr, err := ctrl.NewManager(configAs(env, cometv1alpha1.ManagedByCometController), ctrl.Options{
		Scheme:        env.Scheme,
		Metrics:       metricsserver.Options{BindAddress: "0"},
		WebhookServer: env.WebhookServer(),
		Controller:    config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	identities := map[string]string{}
	for _, writer := range []string{cometv1alpha1.ManagedByDeploymentRepo, cometv1alpha1.ManagedByCometController, cometv1alpha1.ManagedByCometAgent} {
		identities[writer] = writer
	}
	if err := controller.Setup(mgr, &controller.Config{
		InstallationNamespace: installNamespace,
		WriterIdentities:      identities,
		NamespaceController:   "namespace-controller",
		GarbageCollector:      "garbage-collector",
		StuckTargetAfter:      10 * time.Minute,
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("controller: %v", err)
		}
	})
	started := mgr.GetWebhookServer().StartedChecker()
	until(t, "the webhooks are served", func() bool { return started(nil) == nil })
}

func (e *enrollment) create(t *testing.T, obj client.Object) {
	t.Helper()
	obj.SetLabels(map[string]string{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByDeploymentRepo})
	if err := e.repo.Create(t.Context(), obj); err != nil {
		t.Fatal(err)
	}
}

// element starts a fake target with the config tree and creates an element
// that reaches it.
func (e *enrollment) element(t *testing.T, name, platform, configTree string) *fixture {
	t.Helper()

	return e.elementRunning(t, name, platform, configTree, "")
}

// elementRunning is element with a target that reports an OS version.
func (e *enrollment) elementRunning(t *testing.T, name, platform, configTree, osVersion string) *fixture {
	t.Helper()
	f := newFixture(t, e.Env, e.sessions, name)
	f.config, f.osVersion = configTree, osVersion
	f.startTarget(t, testSerial)
	f.createSecret(t, f.secretData(t, f.ca))
	reach := f.resolved(t).ElementReach
	reach.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: platform}
	e.create(t, &cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: name},
		Spec:       cometv1alpha1.NetworkElementSpec{Site: testSite, Serial: testSerial, FailureDomain: "rack-1", Reach: &reach},
	})

	return f
}

// waitCondition waits until a condition of the element has reason, and
// returns it.
func (f *fixture) waitCondition(t *testing.T, conditionType string, status metav1.ConditionStatus, reason string) *metav1.Condition {
	t.Helper()
	var c *metav1.Condition
	f.eventually(t, conditionType+" is "+string(status)+" with reason "+reason, func() bool {
		c = meta.FindStatusCondition(f.element(t).Status.Conditions, conditionType)

		return c != nil && c.Status == status && c.Reason == reason
	})

	return c
}

func (e *enrollment) waitPlatform(t *testing.T, name string, status metav1.ConditionStatus, reason string) *cometv1alpha1.Platform {
	t.Helper()
	var p *cometv1alpha1.Platform
	until(t, "platform "+name+" has reason "+reason, func() bool {
		p = getPlatform(t, e.Client, name)
		c := meta.FindStatusCondition(p.Status.Conditions, cometv1alpha1.PlatformReady)

		return c != nil && c.Status == status && c.Reason == reason
	})

	return p
}

var (
	outOfBandConfig = elementConfig([]string{iface("mgmt0", 0, "ipv4", "127.0.0.1")}, []string{instance("default", "DEFAULT_INSTANCE"), instance("mgmt", "L3VRF", "mgmt0.0")})
	inBandConfig    = elementConfig([]string{iface("eth1", 0, "ipv4", "127.0.0.1")}, []string{instance("default", "DEFAULT_INSTANCE", "eth1.0")})
)

func (e *enrollment) testInBand(t *testing.T) {
	e.create(t, testPlatform("in-band", "provider-in-band", "router-os"))
	f := e.element(t, "in-band", "in-band", inBandConfig)
	binding := &cometv1alpha1.NetworkElementBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: "in-band"},
		Spec: cometv1alpha1.NetworkElementBindingSpec{
			Selector:     cometv1alpha1.NetworkElementSelector{Name: "in-band"},
			ElementReach: cometv1alpha1.ElementReach{Role: "tor"},
		},
	}
	e.create(t, binding)
	inBand := func() {
		t.Helper()
		f.waitCondition(t, cometv1alpha1.NetworkElementOutOfBandManagement, metav1.ConditionFalse, cometv1alpha1.ReasonInBandManagement)
		f.eventually(t, "Ready tells that the check failed", func() bool {
			c := f.waitCondition(t, cometv1alpha1.NetworkElementReady, metav1.ConditionFalse, cometv1alpha1.ReasonInBandManagement)

			return strings.Contains(c.Message, `is not managed out of band: the session's address 127.0.0.1 is on interface "eth1"`)
		})
	}
	inBand()

	// A binding change makes the controller write Ready again.
	if err := e.repo.Get(t.Context(), client.ObjectKeyFromObject(binding), binding); err != nil {
		t.Fatal(err)
	}
	binding.Spec.Role = "spine"
	if err := e.repo.Update(t.Context(), binding); err != nil {
		t.Fatal(err)
	}
	f.eventually(t, "the binding's change is resolved", func() bool {
		element := f.element(t)
		if meta.IsStatusConditionTrue(element.Status.Conditions, cometv1alpha1.NetworkElementReady) {
			t.Fatalf("the element is ready while managed in band: %+v", element.Status.Conditions)
		}

		return element.Status.Resolved.Role == "spine"
	})
	inBand()

	// An operator moves the management address, which ends the session.
	var tree map[string]any
	if err := json.Unmarshal([]byte(outOfBandConfig), &tree); err != nil {
		t.Fatal(err)
	}
	change := &gpb.SetRequest{}
	for _, name := range []string{"interfaces", "network-instances"} {
		raw, err := json.Marshal(tree[name])
		if err != nil {
			t.Fatal(err)
		}
		change.Replace = append(change.Replace, &gpb.Update{
			Path: gnmitest.MustParsePath("/" + name), Val: &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: raw}},
		})
	}
	if err := f.target.ChangeOutOfBand(change); err != nil {
		t.Fatal(err)
	}
	f.target.DropConnections()
	f.waitCondition(t, cometv1alpha1.NetworkElementOutOfBandManagement, metav1.ConditionTrue, cometv1alpha1.ReasonManagementOutOfBand)
	f.waitCondition(t, cometv1alpha1.NetworkElementReady, metav1.ConditionTrue, cometv1alpha1.ReasonResolved)
	if n := len(f.target.SetRequests()); n != 0 {
		t.Errorf("the target received %d Sets, want none", n)
	}
}

// testAddressChanged moves a ready element to an address that does not answer,
// and then to one that does. It shows that the status settles in between.
// TestOldSession covers the moment before the old session closes, which this
// test cannot hold still.
func (e *enrollment) testAddressChanged(t *testing.T) {
	e.create(t, testPlatform("moved", "provider-moved", "router-os"))
	f := e.element(t, "moved", "moved", outOfBandConfig)
	move := func(port int32) {
		t.Helper()
		f.eventually(t, "the port is changed", func() bool {
			element := f.element(t)
			element.Spec.Reach.GNMI.Port, element.Spec.Reach.Role = port, "tor"

			return e.repo.Update(t.Context(), element) == nil
		})
	}
	move(f.resolved(t).GNMI.Port)
	f.waitCondition(t, cometv1alpha1.NetworkElementReady, metav1.ConditionTrue, cometv1alpha1.ReasonResolved)

	move(1)
	f.eventually(t, "the element is not ready for its new spec", func() bool {
		element := f.element(t)
		c := meta.FindStatusCondition(element.Status.Conditions, cometv1alpha1.NetworkElementReady)

		return c.Status == metav1.ConditionFalse && c.ObservedGeneration == element.Generation
	})
	f.waitCondition(t, cometv1alpha1.NetworkElementReachable, metav1.ConditionFalse, cometv1alpha1.ReasonConnectionFailed)
	f.waitCondition(t, cometv1alpha1.NetworkElementOutOfBandManagement, metav1.ConditionUnknown, cometv1alpha1.ReasonNoSession)
	// The agent's reconcilers and the controller settle: none of them answers
	// another one's write forever. The agent tries to connect again meanwhile.
	f.eventually(t, "nothing writes the element for 2 seconds", func() bool {
		before := f.element(t).ResourceVersion
		time.Sleep(2 * time.Second)

		return f.element(t).ResourceVersion == before
	})
	if meta.IsStatusConditionTrue(f.element(t).Status.Conditions, cometv1alpha1.NetworkElementReady) {
		t.Error("the element is ready at an address that does not answer")
	}

	f.startTarget(t, testSerial)
	move(f.resolved(t).GNMI.Port)
	f.waitCondition(t, cometv1alpha1.NetworkElementReady, metav1.ConditionTrue, cometv1alpha1.ReasonResolved)
	if n := f.target.Connections(); n != 1 {
		t.Errorf("the element is ready with %d connections to its new address, want 1", n)
	}
}

func (e *enrollment) testDeclarations(t *testing.T) {
	for _, name := range []string{"router-os", "switch-os", "undeclared-os"} {
		e.create(t, testPlatform("declares-"+name, "provider-two", name))
	}
	e.net.serve(t, "provider-two", "", testDeclaration("router-os", "BGPNeighbor.spec.peerASN"), testDeclaration("switch-os", "VLAN.spec.vlanID"))
	for name, coverage := range map[string]string{"router-os": "BGPNeighbor.spec.peerASN", "switch-os": "VLAN.spec.vlanID"} {
		p := e.waitPlatform(t, "declares-"+name, metav1.ConditionTrue, cometv1alpha1.ReasonDeclarationMatches)
		if got := p.Status.Declaration.Coverage; !slices.Equal(got, []string{coverage}) {
			t.Errorf("platform %s has coverage %v, want %s", name, got, coverage)
		}
	}
	e.wantNoDeclaration(t, "declares-undeclared-os", "provider-two", "does not declare platform")
}

func (e *enrollment) testSemanticsVersion(t *testing.T) {
	e.create(t, testPlatform("semantics", "provider-semantics", "router-os"))
	d := testDeclaration("router-os")
	d.SemanticsVersion = "2.0.0"
	e.net.serve(t, "provider-semantics", "", d)
	e.wantNoDeclaration(t, "semantics", "provider-semantics", "semantics version")
}

// wantNoDeclaration waits until the agent has the provider's answer, which it
// logs, and checks that the platform got nothing of it.
func (e *enrollment) wantNoDeclaration(t *testing.T, platform, provider, reason string) {
	t.Helper()
	until(t, "the agent logs that "+platform+" has no declaration", func() bool {
		if p := getPlatform(t, e.Client, platform); p.Status.Declaration != nil {
			t.Fatalf("platform %s has declaration %+v, want none", platform, p.Status.Declaration)
		}

		return e.logs.notPublished(platform, provider, reason)
	})
	if p := e.waitPlatform(t, platform, metav1.ConditionFalse, cometv1alpha1.ReasonDeclarationMissing); p.Status.Declaration != nil {
		t.Errorf("platform %s has declaration %+v, want none", platform, p.Status.Declaration)
	}
}

func (e *enrollment) testOSTrain(t *testing.T) {
	listed, unlisted := testDeclaration("listed"), testDeclaration("unlisted")
	// A train is compared whole.
	unlisted.OsTrains = []string{"1.2", "1.2.30"}
	e.create(t, testPlatform("listed", "provider-trains", "listed"))
	e.create(t, testPlatform("unlisted", "provider-trains", "unlisted"))
	supported := e.element(t, "listed", "listed", outOfBandConfig)
	unsupported := e.element(t, "unlisted", "unlisted", outOfBandConfig)
	for _, f := range []*fixture{supported, unsupported} {
		f.waitCondition(t, cometv1alpha1.NetworkElementPlatformSupported, metav1.ConditionUnknown, cometv1alpha1.ReasonDeclarationMissing)
	}

	e.net.serve(t, "provider-trains", "", listed, unlisted)
	supported.waitCondition(t, cometv1alpha1.NetworkElementPlatformSupported, metav1.ConditionTrue, cometv1alpha1.ReasonOSTrainDeclared)
	c := unsupported.waitCondition(t, cometv1alpha1.NetworkElementPlatformSupported, metav1.ConditionFalse, cometv1alpha1.ReasonOSTrainNotDeclared)
	if !strings.Contains(c.Message, `"1.2.3"`) {
		t.Errorf("message = %q, want it to name the OS version", c.Message)
	}
	for _, f := range []*fixture{supported, unsupported} {
		if n := len(f.target.SetRequests()); n != 0 {
			t.Errorf("the target of %s received %d Sets, want none", f.key.Name, n)
		}
	}
}
