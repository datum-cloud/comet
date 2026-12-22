// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"encoding/pem"
	"errors"
	"flag"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/pkg/gnmitest"
)

func TestBackoff(t *testing.T) {
	b := newBackoff()
	want := backoffMin
	for i := range 20 {
		got := b.Step()
		if limit := time.Duration(float64(want) * (1 + backoffJitter)); got < want || got > limit {
			t.Errorf("delay %d = %s, want %s to %s", i, got, want, limit)
		}
		if got > 2*time.Minute {
			t.Errorf("delay %d = %s, want at most 2m", i, got)
		}
		want = min(2*want, backoffMax)
	}
}

// secretReader serves Secrets from a map, by name.
type secretReader map[string]map[string][]byte

func (r secretReader) Get(_ context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	data, ok := r[key.Name]
	if !ok {
		return apierrors.NewNotFound(schema.GroupResource{Resource: "secrets"}, key.Name)
	}
	secret := obj.(*corev1.Secret)
	secret.Name, secret.Namespace, secret.Data = key.Name, key.Namespace, data

	return nil
}

func (r secretReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return errors.New("not supported")
}

// offline is a fixture with a target but no API server, and the settings
// that reach the target.
func offline(t *testing.T, clk *testingclock.FakeClock, reportedSerial string) (*fixture, settings) {
	t.Helper()
	ca, err := gnmitest.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{sessions: newSessions(clk), ca: ca}
	f.key.Namespace, f.key.Name = installNamespace, "element-1"
	f.startTarget(t, reportedSerial)

	element := &cometv1alpha1.NetworkElement{Spec: cometv1alpha1.NetworkElementSpec{Serial: testSerial}}
	element.Status.Resolved = f.resolved(t)
	want, err := loadSettings(t.Context(), secretReader{f.key.Name: f.secretData(t, ca)}, element)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = f.sessions.Start(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })

	return f, want
}

func until(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(waitTimeout); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

// Attempts wait for the backoff, which only the clock moves.
func TestRetryWaitsForBackoff(t *testing.T) {
	clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))
	f, want := offline(t, clk, "SN9999")
	f.sessions.ensure(f.key, want)
	attempts := func() int { return len(f.target.GetRequests()) / 2 }

	delay := backoffMin
	for i := 1; i <= 4; i++ {
		until(t, "the worker waits", clk.HasWaiters)
		if got := attempts(); got != i {
			t.Fatalf("%d attempts, want %d", got, i)
		}
		// The jitter only ever lengthens a delay.
		clk.Step(delay - time.Millisecond)
		if !clk.HasWaiters() {
			t.Fatalf("attempt %d started before %s", i+1, delay)
		}
		clk.Step(time.Duration(float64(delay)*backoffJitter) + time.Millisecond)
		until(t, "there is another attempt", func() bool { return attempts() == i+1 })
		delay *= 2
	}
}

// The backoff starts over after a session that lasted, and only then.
func TestBackoffReset(t *testing.T) {
	clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))
	f, want := offline(t, clk, testSerial)
	f.sessions.ensure(f.key, want)
	live := func() bool { _, ok := f.sessions.Get(f.key); return ok }
	drop := func() {
		t.Helper()
		f.target.DropConnections()
		until(t, "the worker waits", clk.HasWaiters)
	}
	longest := func(d time.Duration) time.Duration { return time.Duration(float64(d) * (1 + backoffJitter)) }

	until(t, "the session is open", live)
	drop()
	clk.Step(longest(backoffMin))
	until(t, "the session is open again", live)

	drop()
	clk.Step(2*backoffMin - time.Millisecond)
	if !clk.HasWaiters() {
		t.Error("the backoff started over after a short session")
	}
	clk.Step(longest(2 * backoffMin))
	until(t, "the session is open again", live)

	clk.Step(backoffMax)
	drop()
	clk.Step(longest(backoffMin))
	until(t, "the session is open after the shortest delay", live)
}

func TestSessionsStop(t *testing.T) {
	clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))
	f, want := offline(t, clk, testSerial)
	ctx, cancel := context.WithCancel(t.Context())
	sessions := newSessions(clk)
	done := make(chan error, 1)
	go func() { done <- sessions.Start(ctx) }()
	sessions.ensure(f.key, want)
	until(t, "the session is open", func() bool { _, ok := sessions.Get(f.key); return ok })

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, ok := sessions.Get(f.key); ok {
		t.Error("Get returns a session after Start returned")
	}
	sessions.ensure(f.key, want)
	sessions.stop(f.key)
	until(t, "the target has no connection", func() bool { return f.target.Connections() == 0 })
}

// A stopped element's session is closed when stop returns, so that a new one
// cannot overlap it.
func TestStopWaitsForSession(t *testing.T) {
	f, want := offline(t, testingclock.NewFakeClock(time.Unix(1700000000, 0)), testSerial)
	for range 20 {
		f.sessions.ensure(f.key, want)
		var session *gnmi.Session
		until(t, "the session is open", func() (ok bool) { session, ok = f.sessions.Get(f.key); return ok })
		f.sessions.stop(f.key)
		if session.Err() == nil {
			t.Fatal("the session is open after stop returned")
		}
	}
}

// What a Secret holds never reaches the error, which goes to a condition.
func TestLoadSettingsErrors(t *testing.T) {
	ca, err := gnmitest.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{ca: ca}
	f.key.Name = "element-1"
	f.startTarget(t, testSerial)

	const secret = "correct-horse"
	for name, change := range map[string]func(map[string][]byte){
		"no CA bundle":   func(d map[string][]byte) { delete(d, "ca.crt") },
		"no certificate": func(d map[string][]byte) { delete(d, corev1.TLSCertKey) },
		"key is not PEM": func(d map[string][]byte) { d[corev1.TLSPrivateKeyKey] = []byte(secret) },
		"key has an odd PEM type": func(d map[string][]byte) {
			d[corev1.TLSPrivateKeyKey] = pem.EncodeToMemory(&pem.Block{Type: secret, Bytes: []byte(secret)})
		},
		"another key": func(d map[string][]byte) {
			d[corev1.TLSPrivateKeyKey] = f.secretData(t, ca)[corev1.TLSPrivateKeyKey]
		},
		"password without username": func(d map[string][]byte) { d[corev1.BasicAuthPasswordKey] = []byte(secret) },
	} {
		t.Run(name, func(t *testing.T) {
			data := f.secretData(t, ca)
			change(data)
			element := &cometv1alpha1.NetworkElement{}
			element.Status.Resolved = f.resolved(t)
			_, err := loadSettings(t.Context(), secretReader{f.key.Name: data}, element)
			invalid, ok := errors.AsType[*settingsError](err)
			if !ok || invalid.reason != cometv1alpha1.ReasonCredentialsInvalid {
				t.Fatalf("error = %v, want reason CredentialsInvalid", err)
			}
			if !strings.Contains(err.Error(), "Secret element-1") {
				t.Errorf("error = %v, want the Secret named", err)
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "PRIVATE KEY") {
				t.Errorf("the error holds a value of the Secret: %v", err)
			}
		})
	}
}

func TestLoadSettingsUnresolved(t *testing.T) {
	_, err := loadSettings(t.Context(), secretReader{}, &cometv1alpha1.NetworkElement{})
	invalid, ok := errors.AsType[*settingsError](err)
	if !ok || invalid.reason != cometv1alpha1.ReasonFieldUnresolved {
		t.Fatalf("error = %v, want reason FieldUnresolved", err)
	}
	if want := "status.resolved has no gnmi.addresses, gnmi.port, gnmi.caBundleRef, credentialsRef"; err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}
}

func TestOptions(t *testing.T) {
	var opts Options
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	opts.AddFlags(fs)
	for _, flag := range []string{"--site", "--provider-tls-cert", "--provider-tls-key", "--provider-ca"} {
		if err := opts.Check(); err == nil || !strings.Contains(err.Error(), flag+" is required") {
			t.Errorf("without %s: error = %v, want one naming it", flag, err)
		}
		if err := fs.Parse([]string{flag + "=value"}); err != nil {
			t.Fatal(err)
		}
	}
	if want := (Options{Site: "value", ProviderCert: "value", ProviderKey: "value", ProviderCA: "value", ProviderPort: 9443,
		HoldDown: 30 * time.Second, FlapCount: 3, FlapWindow: 10 * time.Minute}); opts != want {
		t.Errorf("options = %+v, want %+v", opts, want)
	}
	if err := opts.Check(); err != nil {
		t.Errorf("with every required flag: %v", err)
	}
	if err := fs.Parse([]string{"--provider-port=70000"}); err != nil {
		t.Fatal(err)
	}
	if err := opts.Check(); err == nil || !strings.Contains(err.Error(), "--provider-port") {
		t.Errorf("with port 70000: error = %v, want one naming the flag", err)
	}
}
