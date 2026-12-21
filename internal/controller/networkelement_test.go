// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/testenv"
)

// TestNetworkElementReconciler runs comet-controller's reconcilers, as Setup
// registers them, against one API server. Each case uses its own namespace.
func TestNetworkElementReconciler(t *testing.T) {
	env := testenv.Start(t)
	mgr, err := ctrl.NewManager(env.Config, ctrl.Options{
		Scheme:  env.Scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		// Controller names are unique per process, and -count runs this test
		// more than once in one.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := Setup(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	// Runs before the cleanup that stops the API server.
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	})

	for name, test := range map[string]func(*testing.T, *fixture){
		"the spec wins over a binding":              testSpecWins,
		"two bindings conflict":                     testConflict,
		"deleting a binding unresolves its field":   testBindingDeleted,
		"a binding that stops selecting an element": testSelectorChanged,
		"an element that gains a label":             testLabelAdded,
		"another writer's condition is kept":        testForeignCondition,
		"an invalid selector stops only itself":     testInvalidSelector,
	} {
		t.Run(name, func(t *testing.T) {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "reach-"}}
			if err := env.Client.Create(t.Context(), ns); err != nil {
				t.Fatal(err)
			}
			test(t, &fixture{Client: env.Client, ns: ns.Name})
		})
	}
}

type fixture struct {
	client.Client
	ns string
}

// element creates an element that sets every field, changed by mutate.
func (f *fixture) element(t *testing.T, mutate func(*cometv1alpha1.NetworkElement)) *cometv1alpha1.NetworkElement {
	t.Helper()
	reach := fullReach()
	e := &cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: "element-1", Labels: map[string]string{"role": "tor"}},
		Spec:       cometv1alpha1.NetworkElementSpec{Site: "site-a", Serial: "SN0001", FailureDomain: "rack-1", Reach: &reach},
	}
	mutate(e)
	if err := f.Create(t.Context(), e); err != nil {
		t.Fatal(err)
	}

	return e
}

// binding creates a binding that selects the element by its label.
func (f *fixture) binding(t *testing.T, name string, mutate func(*cometv1alpha1.NetworkElementBindingSpec)) *cometv1alpha1.NetworkElementBinding {
	t.Helper()
	b := testBinding(name, mutate)
	b.Namespace = f.ns
	if b.Spec.Selector.Name == "" && b.Spec.Selector.LabelSelector == nil {
		b.Spec.Selector.LabelSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"role": "tor"}}
	}
	if err := f.Create(t.Context(), &b); err != nil {
		t.Fatal(err)
	}

	return &b
}

// waitReady waits until the element's Ready condition has reason, for the
// element's current generation, with a message that contains every one of
// messages. It returns the element.
func (f *fixture) waitReady(t *testing.T, reason string, messages ...string) *cometv1alpha1.NetworkElement {
	t.Helper()
	var e cometv1alpha1.NetworkElement
	f.wait(t, &e, func() bool {
		c := meta.FindStatusCondition(e.Status.Conditions, cometv1alpha1.NetworkElementReady)

		return c != nil && c.Reason == reason && c.ObservedGeneration == e.Generation && e.Status.ObservedGeneration == e.Generation &&
			(c.Status == metav1.ConditionTrue) == (reason == cometv1alpha1.ReasonResolved) &&
			!slices.ContainsFunc(messages, func(m string) bool { return !strings.Contains(c.Message, m) })
	})

	return &e
}

func (f *fixture) wait(t *testing.T, e *cometv1alpha1.NetworkElement, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: "element-1"}, e); err != nil {
			t.Fatal(err)
		}
		if done() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out; status is %+v", e.Status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func sourceOf(e *cometv1alpha1.NetworkElement, field string) cometv1alpha1.ResolvedFieldSource {
	i := slices.IndexFunc(e.Status.Resolved.Sources, func(s cometv1alpha1.ResolvedFieldSource) bool { return s.Field == field })
	if i < 0 {
		return cometv1alpha1.ResolvedFieldSource{}
	}

	return e.Status.Resolved.Sources[i]
}

func testSpecWins(t *testing.T, f *fixture) {
	f.binding(t, "roles", func(b *cometv1alpha1.NetworkElementBindingSpec) {
		b.Role = "spine"
		b.GNMI = &cometv1alpha1.GNMIReach{Port: 57400}
	})
	f.element(t, func(e *cometv1alpha1.NetworkElement) { e.Spec.Reach.GNMI.Port = 0 })

	// The binding's port shows that the binding was read.
	var e cometv1alpha1.NetworkElement
	f.wait(t, &e, func() bool { return e.Status.Resolved != nil && e.Status.Resolved.GNMI.Port == 57400 })
	if got := e.Status.Resolved.Role; got != "tor" {
		t.Errorf("role = %q, want the element's own, tor", got)
	}
	if got, want := sourceOf(&e, "role"), (cometv1alpha1.ResolvedFieldSource{Field: "role", Source: fromSpec}); got != want {
		t.Errorf("role source = %+v, want %+v", got, want)
	}
	if got, want := sourceOf(&e, "gnmi.port"), (cometv1alpha1.ResolvedFieldSource{Field: "gnmi.port", Source: fromBinding, Binding: "roles"}); got != want {
		t.Errorf("gnmi.port source = %+v, want %+v", got, want)
	}
}

func testConflict(t *testing.T, f *fixture) {
	f.element(t, func(e *cometv1alpha1.NetworkElement) { e.Spec.Reach.CredentialsRef = nil })
	f.binding(t, "creds-a", func(b *cometv1alpha1.NetworkElementBindingSpec) {
		b.CredentialsRef = &cometv1alpha1.InventoryObjectReference{Name: "one"}
	})
	second := f.binding(t, "creds-b", func(b *cometv1alpha1.NetworkElementBindingSpec) {
		b.CredentialsRef = &cometv1alpha1.InventoryObjectReference{Name: "two"}
	})
	e := f.waitReady(t, cometv1alpha1.ReasonBindingConflict, "credentialsRef", "creds-a", "creds-b")
	if got := e.Status.Resolved.CredentialsRef; got != nil {
		t.Errorf("credentialsRef = %+v, want unset", got)
	}

	if err := f.Delete(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	e = f.waitReady(t, cometv1alpha1.ReasonResolved)
	if got := e.Status.Resolved.CredentialsRef; got == nil || got.Name != "one" {
		t.Errorf("credentialsRef = %+v, want the remaining binding's", got)
	}
}

func testBindingDeleted(t *testing.T, f *fixture) {
	f.element(t, func(e *cometv1alpha1.NetworkElement) { e.Spec.Reach.PlatformRef = nil })
	b := f.binding(t, "platform", func(b *cometv1alpha1.NetworkElementBindingSpec) {
		b.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: "router-os-1"}
	})
	f.waitReady(t, cometv1alpha1.ReasonResolved)

	if err := f.Delete(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	e := f.waitReady(t, cometv1alpha1.ReasonFieldUnresolved, "platformRef")
	if got := e.Status.Resolved.PlatformRef; got != nil {
		t.Errorf("platformRef = %+v, want unset", got)
	}
}

func testSelectorChanged(t *testing.T, f *fixture) {
	f.element(t, func(e *cometv1alpha1.NetworkElement) { e.Spec.Reach.Role = "" })
	b := f.binding(t, "role", func(b *cometv1alpha1.NetworkElementBindingSpec) { b.Role = "tor" })
	f.waitReady(t, cometv1alpha1.ReasonResolved)

	b.Spec.Selector = cometv1alpha1.NetworkElementSelector{Name: "element-2"}
	if err := f.Update(t.Context(), b); err != nil {
		t.Fatal(err)
	}
	e := f.waitReady(t, cometv1alpha1.ReasonFieldUnresolved, "role")
	if e.Status.Resolved.Role != "" || len(e.Status.Resolved.Bindings) != 0 {
		t.Errorf("resolved = %+v, want no role and no bindings", e.Status.Resolved)
	}
}

func testLabelAdded(t *testing.T, f *fixture) {
	e := f.element(t, func(e *cometv1alpha1.NetworkElement) {
		e.Labels = nil
		e.Spec.Reach.Role = ""
	})
	f.binding(t, "role", func(b *cometv1alpha1.NetworkElementBindingSpec) { b.Role = "tor" })
	f.waitReady(t, cometv1alpha1.ReasonFieldUnresolved, "role")

	patch := client.MergeFrom(e.DeepCopy())
	e.Labels = map[string]string{"role": "tor"}
	if err := f.Patch(t.Context(), e, patch); err != nil {
		t.Fatal(err)
	}
	f.waitReady(t, cometv1alpha1.ReasonResolved)
}

func testForeignCondition(t *testing.T, f *fixture) {
	f.element(t, func(*cometv1alpha1.NetworkElement) {})
	e := f.waitReady(t, cometv1alpha1.ReasonResolved)

	patch := client.MergeFromWithOptions(e.DeepCopy(), client.MergeFromWithOptimisticLock{})
	meta.SetStatusCondition(&e.Status.Conditions, metav1.Condition{
		Type: cometv1alpha1.NetworkElementReachable, Status: metav1.ConditionTrue, Reason: "SessionUp", Message: "written by the agent",
	})
	e.Status.Observed = &cometv1alpha1.ObservedElement{Serial: "SN0001"}
	if err := f.Status().Patch(t.Context(), e, patch); err != nil {
		t.Fatal(err)
	}
	want := *meta.FindStatusCondition(e.Status.Conditions, cometv1alpha1.NetworkElementReachable)

	specPatch := client.MergeFrom(e.DeepCopy())
	e.Spec.Reach.Role = ""
	if err := f.Patch(t.Context(), e, specPatch); err != nil {
		t.Fatal(err)
	}
	e = f.waitReady(t, cometv1alpha1.ReasonFieldUnresolved, "role")
	if got := meta.FindStatusCondition(e.Status.Conditions, cometv1alpha1.NetworkElementReachable); got == nil || *got != want {
		t.Errorf("Reachable = %+v, want %+v", got, want)
	}
	if e.Status.Observed == nil || e.Status.Observed.Serial != "SN0001" {
		t.Errorf("observed = %+v, want it kept", e.Status.Observed)
	}
}

func testInvalidSelector(t *testing.T, f *fixture) {
	f.binding(t, "broken", func(b *cometv1alpha1.NetworkElementBindingSpec) {
		b.Role = "spine"
		b.Selector.LabelSelector = &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "role", Operator: "Near"}},
		}
	})
	f.binding(t, "role", func(b *cometv1alpha1.NetworkElementBindingSpec) { b.Role = "tor" })
	f.element(t, func(e *cometv1alpha1.NetworkElement) { e.Spec.Reach.Role = "" })
	e := f.waitReady(t, cometv1alpha1.ReasonResolved)
	if got := e.Status.Resolved.Role; got != "tor" {
		t.Errorf("role = %q, want tor", got)
	}
}
