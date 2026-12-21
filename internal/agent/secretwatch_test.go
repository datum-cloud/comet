// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/testenv"
)

// changingSecrets is a manager whose API reader can report other contents for
// one Secret, and hangs on the Secret named hangs.
type changingSecrets struct {
	ctrl.Manager
	client.Reader
	hangs string
	// hanging is closed when a read hangs.
	hanging chan struct{}
	once    sync.Once

	mu sync.Mutex
	// changed names the Secret with other contents, and reads counts how
	// often they were read.
	changed string
	reads   int
}

func (c *changingSecrets) GetAPIReader() client.Reader { return c }

func (c *changingSecrets) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	secret, ok := obj.(*corev1.Secret)
	if ok && key.Name == c.hangs {
		c.once.Do(func() { close(c.hanging) })
		<-ctx.Done()

		return ctx.Err()
	}
	if err := c.Reader.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if ok && key.Name == c.changed {
		c.reads++
		secret.Data[corev1.BasicAuthUsernameKey] = []byte("another")
	}

	return nil
}

func (c *changingSecrets) change(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.changed = name
}

func (c *changingSecrets) changedReads() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.reads
}

// A Secret changes and changes back before the session's reconciler reads it,
// so the session stays. The Secret's own event is then the only one that ends
// the wait for another session.
func TestSecretChangesBack(t *testing.T) {
	env := testenv.Start(t)
	createNamespace(t, env)
	mgr, err := ctrl.NewManager(env.Config, ctrl.Options{
		Scheme:     env.Scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	secrets := &changingSecrets{Manager: mgr, Reader: mgr.GetAPIReader(), hangs: "hangs", hanging: make(chan struct{})}
	sessions := newSessions(clock.RealClock{})
	runAgent(t, secrets, sessions, nil, false)

	platform := testPlatform("platform-1", "provider-1", "router-os")
	if err := env.Client.Create(t.Context(), platform); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t, env, sessions, "changes-back")
	f.config = outOfBandConfig
	f.startTarget(t, testSerial)
	f.createSecret(t, f.secretData(t, f.ca))
	f.createElement(t, testSite, testSerial, f.resolved(t))
	f.updateStatus(t, func(s *cometv1alpha1.NetworkElementStatus) {
		s.Resolved.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: platform.Name}
		s.ObservedGeneration = 1
	})
	pass := func() {
		t.Helper()
		f.waitCondition(t, cometv1alpha1.NetworkElementOutOfBandManagement, metav1.ConditionTrue, cometv1alpha1.ReasonManagementOutOfBand)
	}
	pass()
	first, _ := sessions.Get(f.key)

	// The session's reconciler takes one element at a time, so a second
	// element whose Secret does not load keeps it from the first one.
	other := newFixture(t, env, sessions, "hangs")
	other.target = f.target
	other.createElement(t, testSite, testSerial, other.resolved(t))
	select {
	case <-secrets.hanging:
	case <-time.After(waitTimeout):
		t.Fatal("the session's reconciler did not read the second element's Secret")
	}

	// Only the checks look at a Platform.
	secrets.change(f.key.Name)
	platform.Annotations = map[string]string{"example.com/note": "changed"}
	if err := env.Client.Update(t.Context(), platform); err != nil {
		t.Fatal(err)
	}
	f.waitCondition(t, cometv1alpha1.NetworkElementOutOfBandManagement, metav1.ConditionUnknown, cometv1alpha1.ReasonCheckPending)
	// The status write queues the element once more. That run must be over
	// too, or it would end the wait.
	f.eventually(t, "the checks are idle", func() bool {
		before := secrets.changedReads()
		time.Sleep(500 * time.Millisecond)

		return before > 1 && secrets.changedReads() == before
	})

	secrets.change("")
	time.Sleep(500 * time.Millisecond)
	f.waitCondition(t, cometv1alpha1.NetworkElementOutOfBandManagement, metav1.ConditionUnknown, cometv1alpha1.ReasonCheckPending)
	var secret corev1.Secret
	if err := f.Get(t.Context(), f.key, &secret); err != nil {
		t.Fatal(err)
	}
	secret.Annotations = map[string]string{"example.com/note": "changed back"}
	if err := f.Update(t.Context(), &secret); err != nil {
		t.Fatal(err)
	}
	pass()
	if s, ok := sessions.Get(f.key); !ok || s != first {
		t.Error("the session was replaced, so the Secret's event was not what ended the wait")
	}
}
