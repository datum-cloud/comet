// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// TestNetworkElementReconciler runs comet-controller's reconcilers, as Setup
// registers them, against one API server.
func TestNetworkElementReconciler(t *testing.T) {
	env := startController(t)

	for name, test := range map[string]func(*testing.T, *fixture){
		"the spec wins over a binding":              testSpecWins,
		"two bindings conflict":                     testConflict,
		"deleting a binding unresolves its field":   testBindingDeleted,
		"a binding that stops selecting an element": testSelectorChanged,
		"an element that gains a label":             testLabelAdded,
		"another writer's condition is kept":        testForeignCondition,
		"an invalid selector stops only itself":     testInvalidSelector,
		"not ready until managed out of band":       testOutOfBand,
	} {
		t.Run(name, func(t *testing.T) {
			test(t, newFixture(t, env))
		})
	}
}

// element creates an element that sets every field, changed by mutate, and
// that the agent has found to be managed out of band.
func (f *fixture) element(t *testing.T, mutate func(*cometv1alpha1.NetworkElement)) *cometv1alpha1.NetworkElement {
	t.Helper()
	e := f.uncheckedElement(t, mutate)
	f.setOutOfBandOf(t, e.Name, metav1.ConditionTrue, cometv1alpha1.ReasonManagementOutOfBand, "passed")

	return e
}

// setOutOfBand writes element-1's OutOfBandManagement condition as the agent
// does.
func (f *fixture) setOutOfBand(t *testing.T, status metav1.ConditionStatus, reason, message string) {
	t.Helper()
	f.setOutOfBandOf(t, "element-1", status, reason, message)
}

func (f *fixture) setOutOfBandOf(t *testing.T, element string, status metav1.ConditionStatus, reason, message string) {
	t.Helper()
	eventually(t, func() error {
		var e cometv1alpha1.NetworkElement
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: element}, &e); err != nil {
			return err
		}
		before := e.DeepCopy()
		meta.SetStatusCondition(&e.Status.Conditions, metav1.Condition{
			Type: cometv1alpha1.NetworkElementOutOfBandManagement, Status: status, Reason: reason, Message: message,
			ObservedGeneration: e.Generation,
		})

		return f.agent.Status().Patch(t.Context(), &e, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	})
}

// uncheckedElement is element without a word from the agent.
func (f *fixture) uncheckedElement(t *testing.T, mutate func(*cometv1alpha1.NetworkElement)) *cometv1alpha1.NetworkElement {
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

func testOutOfBand(t *testing.T, f *fixture) {
	f.uncheckedElement(t, func(*cometv1alpha1.NetworkElement) {})
	f.waitReady(t, cometv1alpha1.ReasonInBandManagement, "has not been checked: the agent has not reported")
	f.setOutOfBand(t, metav1.ConditionFalse, cometv1alpha1.ReasonInBandManagement, "on interface eth1")
	f.waitReady(t, cometv1alpha1.ReasonInBandManagement, "is not managed out of band: on interface eth1")
	f.setOutOfBand(t, metav1.ConditionTrue, cometv1alpha1.ReasonManagementOutOfBand, "passed")
	f.waitReady(t, cometv1alpha1.ReasonResolved)
	f.setOutOfBand(t, metav1.ConditionUnknown, cometv1alpha1.ReasonNoSession, "no session")
	f.waitReady(t, cometv1alpha1.ReasonInBandManagement, "has not been checked: no session")
}

func TestReadyNeedsOutOfBand(t *testing.T) {
	resolved := metav1.Condition{Type: cometv1alpha1.NetworkElementReady, Status: metav1.ConditionTrue, Reason: cometv1alpha1.ReasonResolved, Message: "resolved", ObservedGeneration: 3}
	conflict := metav1.Condition{Type: cometv1alpha1.NetworkElementReady, Status: metav1.ConditionFalse, Reason: cometv1alpha1.ReasonBindingConflict, Message: "conflict", ObservedGeneration: 3}
	check := func(status metav1.ConditionStatus, message string) []metav1.Condition {
		return []metav1.Condition{
			{Type: cometv1alpha1.NetworkElementReachable, Status: metav1.ConditionTrue},
			{Type: cometv1alpha1.NetworkElementOutOfBandManagement, Status: status, Message: message, ObservedGeneration: 3},
		}
	}
	stale := check(metav1.ConditionTrue, "passed")
	stale[1].ObservedGeneration = 2
	for name, tc := range map[string]struct {
		ready       metav1.Condition
		conditions  []metav1.Condition
		wantReason  string
		wantMessage string
	}{
		"missing": {resolved, nil, cometv1alpha1.ReasonInBandManagement, "out-of-band management has not been checked: the agent has not reported on the element"},
		"unknown": {resolved, check(metav1.ConditionUnknown, "no session"), cometv1alpha1.ReasonInBandManagement, "out-of-band management has not been checked: no session"},
		"false":   {resolved, check(metav1.ConditionFalse, "on interface eth1"), cometv1alpha1.ReasonInBandManagement, "the element is not managed out of band: on interface eth1"},
		"true":    {resolved, check(metav1.ConditionTrue, "passed"), cometv1alpha1.ReasonResolved, "resolved"},
		"stale":   {resolved, stale, cometv1alpha1.ReasonInBandManagement, "out-of-band management has not been checked: the agent's result is for an earlier spec"},
		"a binding problem comes first": {
			conflict, check(metav1.ConditionFalse, "on interface eth1"), cometv1alpha1.ReasonBindingConflict, "conflict",
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := needsOutOfBand(tc.ready, tc.conditions)
			if got.Reason != tc.wantReason || got.Message != tc.wantMessage || got.ObservedGeneration != 3 {
				t.Errorf("Ready = %+v, want reason %s and message %q", got, tc.wantReason, tc.wantMessage)
			}
			if (got.Status == metav1.ConditionTrue) != (tc.wantReason == cometv1alpha1.ReasonResolved) {
				t.Errorf("Ready status = %s with reason %s", got.Status, got.Reason)
			}
		})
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
	e.Labels["role"] = "tor"
	if err := f.Patch(t.Context(), e, patch); err != nil {
		t.Fatal(err)
	}
	f.waitReady(t, cometv1alpha1.ReasonResolved)
}

func testForeignCondition(t *testing.T, f *fixture) {
	f.element(t, func(*cometv1alpha1.NetworkElement) {})
	f.waitReady(t, cometv1alpha1.ReasonResolved)
	// The controller's last write to the element, so the lock below holds.
	e := f.waitIntent(t, cometv1alpha1.ReasonPlatformNotReady)

	patch := client.MergeFromWithOptions(e.DeepCopy(), client.MergeFromWithOptimisticLock{})
	meta.SetStatusCondition(&e.Status.Conditions, metav1.Condition{
		Type: cometv1alpha1.NetworkElementReachable, Status: metav1.ConditionTrue, Reason: "SessionUp", Message: "written by the agent",
	})
	e.Status.Observed = &cometv1alpha1.ObservedElement{Serial: "SN0001"}
	if err := f.agent.Status().Patch(t.Context(), e, patch); err != nil {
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
