// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/rest"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/testenv"
	"go.datum.net/comet/pkg/gnmitest"
)

const (
	testSite   = "site-a"
	testSerial = "SN0001"

	waitTimeout = 30 * time.Second
)

// The fake target reports a chassis serial but no component type.
const chassisConfig = `{"components": {"component": [{"name": "chassis", "state": {"type": "openconfig-platform-types:CHASSIS"}}]}}`

// TestAgent runs the agent's reconciler against one API server. Each case
// uses its own element, Secret and fake target.
func TestAgent(t *testing.T) {
	env := testenv.Start(t)
	createNamespace(t, env)
	sessions := newSessions(clock.RealClock{})
	startAgent(t, env, sessions, nil)

	for name, test := range map[string]func(*testing.T, *fixture){
		"verified":                testVerified,
		"serial-differs":          testSerialDiffers,
		"serial-not-reported":     testSerialNotReported,
		"serial-not-in-spec":      testSerialNotInSpec,
		"serial-nowhere":          testSerialNowhere,
		"other-namespace":         testOtherNamespace,
		"other-site":              testOtherSite,
		"not-ready":               testNotReady,
		"reconnects":              testReconnects,
		"secret-rotated":          testSecretRotated,
		"secret-missing":          testSecretMissing,
		"tls-refused":             testTLSRefused,
		"foreign-condition":       testForeignCondition,
		"settings-changed":        testSettingsChanged,
		"element-deleted":         testElementDeleted,
		"settings-not-resolved":   testSettingsNotResolved,
		"stale-status-of-old-run": testStaleStatus,
	} {
		t.Run(name, func(t *testing.T) { test(t, newFixture(t, env, sessions, name)) })
	}
}

// createNamespace creates the namespace the agent reads Secrets in.
func createNamespace(t *testing.T, env *testenv.Env) {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: installNamespace}}
	if err := env.Client.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
}

// startAgent runs an agent for testSite until the test ends. It reaches no
// provider.
func startAgent(t *testing.T, env *testenv.Env, sessions *Sessions, mutate func(*ctrl.Options)) {
	t.Helper()
	startAgentWith(t, env, sessions, nil, mutate)
}

// startAgentWith is startAgent with an agent that reaches providers.
func startAgentWith(t *testing.T, env *testenv.Env, sessions *Sessions, providers *providers, mutate func(*ctrl.Options)) {
	t.Helper()
	opts := ctrl.Options{
		Scheme:  env.Scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		// Controller names are unique per process, and tests run several
		// managers in one.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	}
	if mutate != nil {
		mutate(&opts)
	}
	mgr, err := ctrl.NewManager(env.Config, opts)
	if err != nil {
		t.Fatal(err)
	}
	runAgent(t, mgr, sessions, providers, opts.LeaderElection)
}

// runAgent sets the agent up on mgr and runs that until the test ends.
func runAgent(t *testing.T, mgr ctrl.Manager, sessions *Sessions, providers *providers, canLoseLease bool) {
	t.Helper()
	runAgentWith(t, mgr, sessions, providers, activationConfig{}, canLoseLease)
}

// runAgentWith is runAgent with an agent that can accept epochs.
func runAgentWith(t *testing.T, mgr ctrl.Manager, sessions *Sessions, providers *providers, activation activationConfig, canLoseLease bool) {
	t.Helper()
	if providers == nil {
		providers = newProviders(providerFiles{}, 9443, clock.RealClock{})
	}
	if err := setup(mgr, testSite, installNamespace, sessions, providers, activation); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	// Runs before the cleanup that stops the API server.
	t.Cleanup(func() {
		cancel()
		// An agent that lost its lease has stopped with an error already.
		if err := <-done; err != nil && !canLoseLease {
			t.Errorf("manager: %v", err)
		}
	})
}

type fixture struct {
	client.Client
	sessions *Sessions
	key      types.NamespacedName
	ca       *gnmitest.CA
	target   *gnmitest.Target
	// config is the target's config tree. Default: chassisConfig.
	config string
	// osVersion is what the target reports. Default: 1.2.3.
	osVersion string
	// targetConfig, when set, changes the target's config before it starts.
	targetConfig func(*gnmitest.Config)
}

func newFixture(t *testing.T, env *testenv.Env, sessions *Sessions, name string) *fixture {
	t.Helper()
	ca, err := gnmitest.NewCA()
	if err != nil {
		t.Fatal(err)
	}

	return &fixture{
		Client:   env.Client,
		sessions: sessions,
		key:      types.NamespacedName{Namespace: installNamespace, Name: name},
		ca:       ca,
	}
}

func (f *fixture) issue(t *testing.T, ca *gnmitest.CA, name string) tls.Certificate {
	t.Helper()
	cert, err := ca.Issue(name)
	if err != nil {
		t.Fatal(err)
	}

	return cert
}

// startTarget starts a target that requires a client certificate and reports
// serial.
func (f *fixture) startTarget(t *testing.T, serial string) {
	t.Helper()
	cfg := gnmitest.Config{
		Certificate:     f.issue(t, f.ca, "127.0.0.1"),
		ClientCAs:       f.ca.Pool(),
		Model:           "model-1",
		Serial:          serial,
		SoftwareVersion: cmp.Or(f.osVersion, "1.2.3"),
		InitialConfig:   []byte(cmp.Or(f.config, chassisConfig)),
	}
	if f.targetConfig != nil {
		f.targetConfig(&cfg)
	}
	target, err := gnmitest.Start(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(target.Close)
	f.target = target
}

// secretData is a credentials Secret for a new client certificate from ca.
// The CA bundle is the fixture's own.
func (f *fixture) secretData(t *testing.T, ca *gnmitest.CA) map[string][]byte {
	t.Helper()
	cert := f.issue(t, ca, "agent")
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}

	return map[string][]byte{
		"ca.crt":                f.ca.PEM(),
		corev1.TLSCertKey:       pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}),
		corev1.TLSPrivateKeyKey: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}),
	}
}

func (f *fixture) createSecret(t *testing.T, data map[string][]byte) {
	t.Helper()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: f.key.Namespace, Name: f.key.Name}, Data: data}
	if err := f.Create(t.Context(), secret); err != nil {
		t.Fatal(err)
	}
}

// resolved is what the controller would resolve for the target.
func (f *fixture) resolved(t *testing.T) *cometv1alpha1.ResolvedReach {
	t.Helper()
	_, text, err := net.SplitHostPort(f.target.Addr())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.ParseInt(text, 10, 32)
	if err != nil {
		t.Fatal(err)
	}

	return &cometv1alpha1.ResolvedReach{ElementReach: cometv1alpha1.ElementReach{
		GNMI: &cometv1alpha1.GNMIReach{
			Addresses:   []string{"127.0.0.1"},
			Port:        int32(port),
			CABundleRef: &cometv1alpha1.InventorySecretKeyReference{Name: f.key.Name, Key: "ca.crt"},
		},
		CredentialsRef: &cometv1alpha1.InventoryObjectReference{Name: f.key.Name},
	}}
}

// createElement creates the element and then writes its status, as the
// controller does.
func (f *fixture) createElement(t *testing.T, site, serial string, resolved *cometv1alpha1.ResolvedReach, conditions ...metav1.Condition) {
	t.Helper()
	e := &cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.key.Namespace, Name: f.key.Name},
		Spec:       cometv1alpha1.NetworkElementSpec{Site: site, Serial: serial},
	}
	if err := f.Create(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	f.updateStatus(t, func(s *cometv1alpha1.NetworkElementStatus) {
		s.Resolved = resolved
		for _, c := range conditions {
			meta.SetStatusCondition(&s.Conditions, c)
		}
	})
}

// updateStatus applies change to the element's status, retrying when the
// agent writes at the same time.
func (f *fixture) updateStatus(t *testing.T, change func(*cometv1alpha1.NetworkElementStatus)) {
	t.Helper()
	f.eventually(t, "the status is written", func() bool {
		e := f.element(t)
		change(&e.Status)

		return f.Status().Update(t.Context(), e) == nil
	})
}

// start creates the Secret and an element at the agent's site that expects
// testSerial.
func (f *fixture) start(t *testing.T, reportedSerial string) {
	t.Helper()
	f.startTarget(t, reportedSerial)
	f.createSecret(t, f.secretData(t, f.ca))
	f.createElement(t, testSite, testSerial, f.resolved(t))
}

func (f *fixture) element(t *testing.T) *cometv1alpha1.NetworkElement {
	t.Helper()
	var e cometv1alpha1.NetworkElement
	if err := f.Get(t.Context(), f.key, &e); err != nil {
		t.Fatal(err)
	}

	return &e
}

func (f *fixture) eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(waitTimeout); !done(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			var e cometv1alpha1.NetworkElement
			_ = f.Get(context.Background(), f.key, &e)
			t.Fatalf("timed out waiting until %s; status is %+v", what, e.Status)
		}
	}
}

// waitConditions waits until the element's two conditions have these reasons,
// and returns the element.
func (f *fixture) waitConditions(t *testing.T, reachable, identity string) *cometv1alpha1.NetworkElement {
	t.Helper()
	var e *cometv1alpha1.NetworkElement
	f.eventually(t, "the reasons are "+reachable+" and "+identity, func() bool {
		e = f.element(t)
		r := meta.FindStatusCondition(e.Status.Conditions, cometv1alpha1.NetworkElementReachable)
		i := meta.FindStatusCondition(e.Status.Conditions, cometv1alpha1.NetworkElementIdentityVerified)

		return r != nil && i != nil && r.Reason == reachable && i.Reason == identity
	})

	return e
}

func (f *fixture) waitVerified(t *testing.T) *cometv1alpha1.NetworkElement {
	t.Helper()
	e := f.waitConditions(t, cometv1alpha1.ReasonConnected, cometv1alpha1.ReasonSerialMatches)
	f.wantStatus(t, e, metav1.ConditionTrue, metav1.ConditionTrue)
	if _, ok := f.sessions.Get(f.key); !ok {
		t.Error("Get returns no session to a verified element")
	}

	return e
}

func (f *fixture) wantStatus(t *testing.T, e *cometv1alpha1.NetworkElement, reachable, identity metav1.ConditionStatus) {
	t.Helper()
	for conditionType, want := range map[string]metav1.ConditionStatus{
		cometv1alpha1.NetworkElementReachable:        reachable,
		cometv1alpha1.NetworkElementIdentityVerified: identity,
	} {
		if c := meta.FindStatusCondition(e.Status.Conditions, conditionType); c == nil || c.Status != want {
			t.Errorf("%s = %+v, want status %s", conditionType, c, want)
		}
	}
}

// wantNoSession checks that Get returns no session and that the target's
// connections close.
func (f *fixture) wantNoSession(t *testing.T) {
	t.Helper()
	if _, ok := f.sessions.Get(f.key); ok {
		t.Error("Get returns a session, want none")
	}
	f.eventually(t, "the target has no connection", func() bool { return f.target.Connections() == 0 })
}

func testVerified(t *testing.T, f *fixture) {
	f.start(t, testSerial)
	e := f.waitVerified(t)
	got := e.Status.Observed
	if got == nil || got.Serial != testSerial || got.Model != "model-1" || got.OSVersion != "1.2.3" ||
		got.GNMIVersion != "0.10.0" || !slices.Equal(got.Encodings, []string{"JSON_IETF", "JSON"}) {
		t.Errorf("observed = %+v, want the target's identity and capabilities", got)
	}
	if got := f.target.Connections(); got != 1 {
		t.Errorf("the target has %d connections, want 1", got)
	}
}

func testSerialDiffers(t *testing.T, f *fixture) {
	f.start(t, "SN9999")
	e := f.waitConditions(t, cometv1alpha1.ReasonIdentityRefused, cometv1alpha1.ReasonSerialMismatch)
	f.wantStatus(t, e, metav1.ConditionFalse, metav1.ConditionFalse)
	if e.Status.Observed == nil || e.Status.Observed.Serial != "SN9999" {
		t.Errorf("observed = %+v, want the serial the element reports", e.Status.Observed)
	}
	f.wantNoSession(t)
}

func testSerialNotReported(t *testing.T, f *fixture) {
	f.start(t, "")
	e := f.waitConditions(t, cometv1alpha1.ReasonIdentityRefused, cometv1alpha1.ReasonSerialMissing)
	f.wantStatus(t, e, metav1.ConditionFalse, metav1.ConditionFalse)
	f.wantNoSession(t)
}

func testSerialNotInSpec(t *testing.T, f *fixture) {
	f.startTarget(t, testSerial)
	f.createSecret(t, f.secretData(t, f.ca))
	f.createElement(t, testSite, "", f.resolved(t))
	e := f.waitConditions(t, cometv1alpha1.ReasonIdentityRefused, cometv1alpha1.ReasonSerialMissing)
	f.wantStatus(t, e, metav1.ConditionFalse, metav1.ConditionFalse)
	f.wantNoSession(t)
}

// Two empty serials are equal, but they identify nothing.
func testSerialNowhere(t *testing.T, f *fixture) {
	f.startTarget(t, "")
	f.createSecret(t, f.secretData(t, f.ca))
	f.createElement(t, testSite, "", f.resolved(t))
	e := f.waitConditions(t, cometv1alpha1.ReasonIdentityRefused, cometv1alpha1.ReasonSerialMissing)
	f.wantStatus(t, e, metav1.ConditionFalse, metav1.ConditionFalse)
	f.wantNoSession(t)
}

// testOtherNamespace creates an element that only its namespace keeps the
// agent from connecting to.
func testOtherNamespace(t *testing.T, f *fixture) {
	f.key.Namespace = "not-comet-system"
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: f.key.Namespace}}
	if err := f.Create(t.Context(), ns); err != nil {
		t.Fatal(err)
	}
	f.start(t, testSerial)

	// The agent reconciles one element at a time, in the order they changed.
	// Once it has a session to a later one, it has seen this one.
	later := *f
	later.key = types.NamespacedName{Namespace: installNamespace, Name: "other-namespace-later"}
	later.start(t, testSerial)
	later.waitVerified(t)

	if f.sessions.has(f.key) {
		t.Error("the agent connects to an element in another namespace")
	}
	if got := f.target.Connections(); got != 0 {
		t.Errorf("the target has %d connections, want none", got)
	}
	if s := f.element(t).Status; len(s.Conditions) != 0 || s.Observed != nil {
		t.Errorf("status = %+v, want nothing from this agent", s)
	}
}

// testOtherSite moves an element from another site to the agent's. The
// session that opens then shows that the agent saw the element before.
func testOtherSite(t *testing.T, f *fixture) {
	f.startTarget(t, testSerial)
	f.createSecret(t, f.secretData(t, f.ca))
	f.createElement(t, "site-b", testSerial, f.resolved(t))
	// The agent's caches are synced and it has no timer to wait for, so a
	// session would open well within this time.
	time.Sleep(2 * time.Second)
	if got := f.target.Connections(); got != 0 {
		t.Errorf("the target has %d connections, want none", got)
	}
	if e := f.element(t); len(e.Status.Conditions) != 0 {
		t.Errorf("conditions = %+v, want none from this agent", e.Status.Conditions)
	}

	f.eventually(t, "the site is changed", func() bool {
		e := f.element(t)
		e.Spec.Site = testSite

		return f.Update(t.Context(), e) == nil
	})
	f.waitVerified(t)

	f.eventually(t, "the site is changed back", func() bool {
		e := f.element(t)
		e.Spec.Site = "site-b"

		return f.Update(t.Context(), e) == nil
	})
	f.eventually(t, "the session is closed", func() bool { return f.target.Connections() == 0 })
	// No agent runs at site-b, so only this one can withdraw its claim.
	e := f.waitConditions(t, cometv1alpha1.ReasonNoSession, cometv1alpha1.ReasonNoSession)
	f.wantStatus(t, e, metav1.ConditionUnknown, metav1.ConditionUnknown)
	for _, conditionType := range []string{cometv1alpha1.NetworkElementOutOfBandManagement, cometv1alpha1.NetworkElementPlatformSupported} {
		if c := meta.FindStatusCondition(e.Status.Conditions, conditionType); c == nil || c.Reason != cometv1alpha1.ReasonNoSession {
			t.Errorf("%s = %+v, want reason NoSession", conditionType, c)
		}
	}
}

func testNotReady(t *testing.T, f *fixture) {
	f.startTarget(t, testSerial)
	f.createSecret(t, f.secretData(t, f.ca))
	f.createElement(t, testSite, testSerial, f.resolved(t), metav1.Condition{
		Type: cometv1alpha1.NetworkElementReady, Status: metav1.ConditionFalse,
		Reason: cometv1alpha1.ReasonFieldUnresolved, Message: "no value for platformRef",
	})
	e := f.waitVerified(t)
	if !meta.IsStatusConditionFalse(e.Status.Conditions, cometv1alpha1.NetworkElementReady) {
		t.Error("the agent changed the Ready condition")
	}
}

func testReconnects(t *testing.T, f *fixture) {
	f.start(t, testSerial)
	f.waitVerified(t)
	first, _ := f.sessions.Get(f.key)
	f.target.DropConnections()
	<-first.Done()
	f.eventually(t, "there is a new session", func() bool {
		s, ok := f.sessions.Get(f.key)

		return ok && s != first
	})
	f.waitVerified(t)
}

func testSecretRotated(t *testing.T, f *fixture) {
	f.start(t, testSerial)
	f.waitVerified(t)
	first, _ := f.sessions.Get(f.key)

	var secret corev1.Secret
	if err := f.Get(t.Context(), f.key, &secret); err != nil {
		t.Fatal(err)
	}
	// A change that leaves the contents alone keeps the session. The next
	// change, which does not, shows that the agent saw both.
	secret.Labels = map[string]string{"touched": "true"}
	if err := f.Update(t.Context(), &secret); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if s, ok := f.sessions.Get(f.key); !ok || s != first {
		t.Error("a change to the Secret's metadata replaced the session")
	}

	secret.Data = f.secretData(t, f.ca)
	if err := f.Update(t.Context(), &secret); err != nil {
		t.Fatal(err)
	}
	f.eventually(t, "there is a new session", func() bool {
		s, ok := f.sessions.Get(f.key)

		return ok && s != first
	})
	if first.Err() == nil {
		t.Error("the session with the old certificate is still open")
	}
	f.eventually(t, "the target has one connection", func() bool { return f.target.Connections() == 1 })
}

func testSecretMissing(t *testing.T, f *fixture) {
	f.startTarget(t, testSerial)
	f.createElement(t, testSite, testSerial, f.resolved(t))
	e := f.waitConditions(t, cometv1alpha1.ReasonCredentialsInvalid, cometv1alpha1.ReasonNoSession)
	f.wantStatus(t, e, metav1.ConditionFalse, metav1.ConditionUnknown)

	f.createSecret(t, f.secretData(t, f.ca))
	f.waitVerified(t)
}

func testTLSRefused(t *testing.T, f *fixture) {
	other, err := gnmitest.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	f.startTarget(t, testSerial)
	f.createSecret(t, f.secretData(t, other))
	f.createElement(t, testSite, testSerial, f.resolved(t))
	e := f.waitConditions(t, cometv1alpha1.ReasonTLSRefused, cometv1alpha1.ReasonNoSession)
	f.wantStatus(t, e, metav1.ConditionFalse, metav1.ConditionUnknown)
	if got := len(f.target.GetRequests()); got != 0 {
		t.Errorf("the target received %d Gets, want none", got)
	}
}

func testForeignCondition(t *testing.T, f *fixture) {
	f.start(t, testSerial)
	f.waitVerified(t)
	f.updateStatus(t, func(s *cometv1alpha1.NetworkElementStatus) {
		meta.SetStatusCondition(&s.Conditions, metav1.Condition{
			Type: cometv1alpha1.NetworkElementInventorySynced, Status: metav1.ConditionTrue, Reason: "Synced",
		})
	})
	f.target.Close()
	e := f.waitConditions(t, cometv1alpha1.ReasonConnectionFailed, cometv1alpha1.ReasonNoSession)
	f.wantStatus(t, e, metav1.ConditionFalse, metav1.ConditionUnknown)
	if !meta.IsStatusConditionTrue(e.Status.Conditions, cometv1alpha1.NetworkElementInventorySynced) {
		t.Errorf("conditions = %+v, want the other writer's kept", e.Status.Conditions)
	}
	if e.Status.Resolved == nil {
		t.Error("the agent removed status.resolved")
	}
	if e.Status.Observed == nil || e.Status.Observed.Serial != testSerial {
		t.Errorf("observed = %+v, want the last read kept", e.Status.Observed)
	}
}

func testSettingsChanged(t *testing.T, f *fixture) {
	f.start(t, testSerial)
	f.waitVerified(t)
	first, _ := f.sessions.Get(f.key)
	old := f.target
	f.startTarget(t, testSerial)
	resolved := f.resolved(t)
	f.updateStatus(t, func(s *cometv1alpha1.NetworkElementStatus) { s.Resolved = resolved })
	f.eventually(t, "the session moves to the new target", func() bool {
		return old.Connections() == 0 && f.target.Connections() == 1
	})
	// The conditions can still be those of the first session.
	f.eventually(t, "there is a new session", func() bool {
		s, ok := f.sessions.Get(f.key)

		return ok && s != first
	})
	f.waitVerified(t)
}

func testElementDeleted(t *testing.T, f *fixture) {
	f.start(t, testSerial)
	f.waitVerified(t)
	if err := f.Delete(t.Context(), f.element(t)); err != nil {
		t.Fatal(err)
	}
	f.eventually(t, "the session is closed", func() bool { return f.target.Connections() == 0 })
}

func testSettingsNotResolved(t *testing.T, f *fixture) {
	f.start(t, testSerial)
	f.waitVerified(t)
	f.updateStatus(t, func(s *cometv1alpha1.NetworkElementStatus) { s.Resolved.CredentialsRef = nil })
	e := f.waitConditions(t, cometv1alpha1.ReasonFieldUnresolved, cometv1alpha1.ReasonNoSession)
	f.wantStatus(t, e, metav1.ConditionFalse, metav1.ConditionUnknown)
	f.wantNoSession(t)
}

// testStaleStatus covers a new leader that finds the last one's status and
// cannot connect.
func testStaleStatus(t *testing.T, f *fixture) {
	f.startTarget(t, testSerial)
	f.createSecret(t, f.secretData(t, f.ca))
	resolved := f.resolved(t)
	f.target.Close()
	f.createElement(t, testSite, testSerial, resolved,
		metav1.Condition{Type: cometv1alpha1.NetworkElementReachable, Status: metav1.ConditionTrue, Reason: cometv1alpha1.ReasonConnected},
		metav1.Condition{Type: cometv1alpha1.NetworkElementIdentityVerified, Status: metav1.ConditionTrue, Reason: cometv1alpha1.ReasonSerialMatches})
	e := f.waitConditions(t, cometv1alpha1.ReasonConnectionFailed, cometv1alpha1.ReasonNoSession)
	f.wantStatus(t, e, metav1.ConditionFalse, metav1.ConditionUnknown)
}

// asAgent returns env with a config for a user that has only the access
// `task generate` gives comet-agent.
func asAgent(t *testing.T, env *testenv.Env) *testenv.Env {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "agent_role.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	const user = "comet-agent"
	subjects := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: user}}
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		var role unstructured.Unstructured
		if err := decoder.Decode(&role); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if len(role.Object) == 0 {
			continue
		}
		ref := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: role.GetKind(), Name: role.GetName()}
		var binding client.Object = &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: user}, RoleRef: ref, Subjects: subjects}
		if role.GetKind() == "Role" {
			binding = &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: role.GetNamespace(), Name: user}, RoleRef: ref, Subjects: subjects}
		}
		for _, obj := range []client.Object{&role, binding} {
			if err := env.Client.Create(t.Context(), obj); err != nil {
				t.Fatal(err)
			}
		}
	}

	agent := *env
	agent.Config = rest.CopyConfig(env.Config)
	agent.Config.Impersonate = rest.ImpersonationConfig{UserName: user}

	return &agent
}

// TestLeadershipMoves runs two agents, with the access the generated role
// gives them, takes the lease from the first and checks that only the second
// then holds a session.
func TestLeadershipMoves(t *testing.T) {
	env := testenv.Start(t)
	createNamespace(t, env)
	env = asAgent(t, env)
	elect := func(o *ctrl.Options) {
		o.LeaderElection = true
		o.LeaderElectionID = "comet-agent-test"
		o.LeaderElectionNamespace = installNamespace
		o.LeaseDuration = ptr.To(3 * time.Second)
		o.RenewDeadline = ptr.To(2 * time.Second)
		o.RetryPeriod = ptr.To(200 * time.Millisecond)
	}

	first := newSessions(clock.RealClock{})
	f := newFixture(t, env, first, "element-1")
	startAgent(t, env, first, elect)
	f.start(t, testSerial)
	f.waitVerified(t)

	// The second waits for the lease, so the target sees one connection.
	second := newSessions(clock.RealClock{})
	startAgent(t, env, second, elect)
	time.Sleep(time.Second)
	if _, ok := second.Get(f.key); ok || f.target.Connections() != 1 {
		t.Errorf("the target has %d connections and the standby holds a session: %t; want only the leader's", f.target.Connections(), ok)
	}

	// Another holder takes the lease and never renews it. The first agent
	// cannot renew it any more, and the second gets it once it expires.
	f.eventually(t, "the lease is taken", func() bool {
		var lease coordinationv1.Lease
		if err := env.Client.Get(t.Context(), types.NamespacedName{Namespace: installNamespace, Name: "comet-agent-test"}, &lease); err != nil {
			t.Fatal(err)
		}
		lease.Spec.HolderIdentity = ptr.To("other")
		lease.Spec.RenewTime = ptr.To(metav1.NowMicro())

		return env.Client.Update(t.Context(), &lease) == nil
	})
	closed := false
	f.eventually(t, "the second agent holds a session", func() bool {
		n := f.target.Connections()
		if n > 1 {
			t.Fatalf("the target has %d connections, want both agents never connected at once", n)
		}
		closed = closed || n == 0
		_, ok := second.Get(f.key)

		return ok
	})
	if !closed {
		t.Error("the first agent's connection did not close before the second agent connected")
	}
	if _, ok := first.Get(f.key); ok {
		t.Error("the first agent still holds a session")
	}
	f.sessions = second
	f.waitVerified(t)
	if got := f.target.Connections(); got != 1 {
		t.Errorf("the target has %d connections, want 1", got)
	}
}
