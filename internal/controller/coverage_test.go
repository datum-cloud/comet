// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

const bfdRefusal = "spec.bfd.enabled: not covered by router-os-1"

// neighborCoverage covers every field testNeighbor sets, and also covers BFD
// if bfd is set.
func neighborCoverage(bfd bool) *cometv1alpha1.PlatformDeclaration {
	d := testDeclaration("BGPNeighbor.spec.address", "BGPNeighbor.spec.addressFamilies", "BGPNeighbor.spec.peerASN")
	if bfd {
		d.Coverage = append(d.Coverage, "BGPNeighbor.spec.bfd")
	}

	return d
}

func testNeighbor(ns string) *cometv1alpha1.BGPNeighbor {
	return &cometv1alpha1.BGPNeighbor{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "element-1-peer"},
		Spec: cometv1alpha1.BGPNeighborSpec{
			NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: "element-1"},
			PeerASN:           64501,
			Address:           "192.0.2.1",
			AddressFamilies:   []cometv1alpha1.AddressFamily{{AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIUnicast}},
		},
	}
}

func setBFD(n *cometv1alpha1.BGPNeighbor) { n.Spec.BFD = &cometv1alpha1.BGPBFD{Enabled: true} }

func (f *fixture) neighbor(t *testing.T, mutate func(*cometv1alpha1.BGPNeighbor)) *cometv1alpha1.BGPNeighbor {
	t.Helper()
	n := testNeighbor(f.ns)
	if mutate != nil {
		mutate(n)
	}
	if err := f.Create(t.Context(), n); err != nil {
		t.Fatal(err)
	}

	return n
}

// waitCovered waits for the neighbor's Covered condition, for its current
// generation.
func (f *fixture) waitCovered(t *testing.T, status metav1.ConditionStatus, reason, message string) *cometv1alpha1.BGPNeighbor {
	t.Helper()
	var n cometv1alpha1.BGPNeighbor
	eventually(t, func() error {
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: "element-1-peer"}, &n); err != nil {
			return err
		}
		c := meta.FindStatusCondition(n.Status.Conditions, cometv1alpha1.IntentCovered)
		if c == nil || c.Status != status || c.Reason != reason || !strings.Contains(c.Message, message) || c.ObservedGeneration != n.Generation || n.Status.ObservedGeneration != n.Generation {
			return fmt.Errorf("status is %+v, want Covered=%s %s with %q", n.Status, status, reason, message)
		}

		return nil
	})

	return &n
}

// waitRefused waits until the webhook's cache holds what makes it refuse to
// create obj. It uses dry runs, which store nothing.
func (f *fixture) waitRefused(t *testing.T, obj client.Object, message string) {
	t.Helper()
	eventually(t, func() error {
		try, ok := obj.DeepCopyObject().(client.Object)
		if !ok {
			return fmt.Errorf("%T is not a client object", obj)
		}
		err := f.Create(t.Context(), try, client.DryRunAll)
		if err == nil {
			return fmt.Errorf("dry-run create admitted, want a refusal with %q", message)
		}
		if !strings.Contains(err.Error(), message) {
			return fmt.Errorf("dry-run create refused without %q: %w", message, err)
		}

		return nil
	})
}

// TestCoverage checks admission and the Covered condition together, since
// both read the platform's declaration.
func TestCoverage(t *testing.T) {
	env := startController(t)

	for name, test := range map[string]func(*testing.T, *fixture){
		"uncovered field refused":           testUncoveredRefused,
		"declaration published later":       testDeclaredLater,
		"declaration changed":               testDeclarationChanged,
		"element moved to another platform": testElementMoved,
		"element not ready":                 testElementNotReady,
		"update":                            testUpdate,
		"element and platform missing":      testMissing,
		"every kind":                        testEveryKind,
	} {
		t.Run(name, func(t *testing.T) { test(t, newFixture(t, env)) })
	}
}

func testUncoveredRefused(t *testing.T, f *fixture) {
	f.platform(t, "router-os-1")
	f.declare(t, "router-os-1", neighborCoverage(false))
	f.element(t, func(*cometv1alpha1.NetworkElement) {})
	f.waitReady(t, cometv1alpha1.ReasonResolved)

	n := testNeighbor(f.ns)
	setBFD(n)
	f.waitRefused(t, n, bfdRefusal)
	if err := f.Create(t.Context(), n); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), bfdRefusal) {
		t.Errorf("create error = %v, want forbidden with %q", err, bfdRefusal)
	}
	if err := f.Get(t.Context(), client.ObjectKeyFromObject(n), n); !apierrors.IsNotFound(err) {
		t.Errorf("get after a refused create = %v, want not found", err)
	}

	f.neighbor(t, nil)
	f.waitCovered(t, metav1.ConditionTrue, cometv1alpha1.ReasonCovered, "router-os-1")
}

func testDeclaredLater(t *testing.T, f *fixture) {
	f.platform(t, "router-os-1")
	f.element(t, func(*cometv1alpha1.NetworkElement) {})
	f.waitReady(t, cometv1alpha1.ReasonResolved)
	f.neighbor(t, setBFD)
	f.waitCovered(t, metav1.ConditionUnknown, cometv1alpha1.ReasonPlatformNotReady, "router-os-1")

	f.declare(t, "router-os-1", neighborCoverage(false))
	f.waitCovered(t, metav1.ConditionFalse, cometv1alpha1.ReasonNotCovered, bfdRefusal)
}

func testDeclarationChanged(t *testing.T, f *fixture) {
	f.platform(t, "router-os-1")
	f.declare(t, "router-os-1", neighborCoverage(true))
	f.element(t, func(*cometv1alpha1.NetworkElement) {})
	f.waitReady(t, cometv1alpha1.ReasonResolved)
	f.neighbor(t, setBFD)
	f.waitCovered(t, metav1.ConditionTrue, cometv1alpha1.ReasonCovered, "")

	f.declare(t, "router-os-1", neighborCoverage(false))
	f.waitCovered(t, metav1.ConditionFalse, cometv1alpha1.ReasonNotCovered, bfdRefusal)

	d := neighborCoverage(false)
	d.SemanticsVersion = "2.0.0"
	f.declare(t, "router-os-1", d)
	f.waitCovered(t, metav1.ConditionUnknown, cometv1alpha1.ReasonPlatformNotReady, cometv1alpha1.ReasonSemanticsVersionMismatch)
}

func testElementMoved(t *testing.T, f *fixture) {
	f.platform(t, "router-os-1")
	f.declare(t, "router-os-1", neighborCoverage(true))
	f.platform(t, "router-os-2")
	f.declare(t, "router-os-2", neighborCoverage(false))
	f.waitPlatform(t, "router-os-2", metav1.ConditionTrue, cometv1alpha1.ReasonDeclarationMatches)
	f.element(t, func(*cometv1alpha1.NetworkElement) {})
	e := f.waitReady(t, cometv1alpha1.ReasonResolved)
	f.neighbor(t, setBFD)
	f.waitCovered(t, metav1.ConditionTrue, cometv1alpha1.ReasonCovered, "router-os-1")

	patch := client.MergeFrom(e.DeepCopy())
	e.Spec.Reach.PlatformRef.Name = "router-os-2"
	if err := f.Patch(t.Context(), e, patch); err != nil {
		t.Fatal(err)
	}
	f.waitCovered(t, metav1.ConditionFalse, cometv1alpha1.ReasonNotCovered, "spec.bfd.enabled: not covered by router-os-2")
}

// An element that is not ready admits uncovered intent. Its platform is
// resolved and ready, so Covered still names the field.
func testElementNotReady(t *testing.T, f *fixture) {
	f.platform(t, "router-os-1")
	f.declare(t, "router-os-1", neighborCoverage(false))
	f.element(t, func(e *cometv1alpha1.NetworkElement) { e.Spec.Reach.CredentialsRef = nil })
	f.waitReady(t, cometv1alpha1.ReasonFieldUnresolved, "credentialsRef")

	f.neighbor(t, setBFD)
	f.waitCovered(t, metav1.ConditionFalse, cometv1alpha1.ReasonNotCovered, bfdRefusal)

	// The webhook now has the element and the platform in its cache.
	other := testNeighbor(f.ns)
	other.Name = "element-1-other"
	setBFD(other)
	if err := f.Create(t.Context(), other); err != nil {
		t.Errorf("create for an element that is not ready: %v", err)
	}
}

func testUpdate(t *testing.T, f *fixture) {
	f.platform(t, "router-os-1")
	f.element(t, func(*cometv1alpha1.NetworkElement) {})
	f.waitReady(t, cometv1alpha1.ReasonResolved)
	f.neighbor(t, setBFD)
	f.declare(t, "router-os-1", neighborCoverage(false))
	n := f.waitCovered(t, metav1.ConditionFalse, cometv1alpha1.ReasonNotCovered, bfdRefusal)
	other := testNeighbor(f.ns)
	other.Name = "element-1-other"
	setBFD(other)
	f.waitRefused(t, other, bfdRefusal)

	patch := client.MergeFrom(n.DeepCopy())
	n.Labels["example.com/team"] = "network"
	if err := f.Patch(t.Context(), n, patch); err != nil {
		t.Errorf("an update that leaves spec unchanged: %v", err)
	}

	changed := n.DeepCopy()
	changed.Spec.PeerASN = 64502
	if err := f.Patch(t.Context(), changed, client.MergeFrom(n)); err == nil || !strings.Contains(err.Error(), bfdRefusal) {
		t.Errorf("a spec update that keeps the uncovered field: error = %v, want one with %q", err, bfdRefusal)
	}

	fixed := n.DeepCopy()
	fixed.Spec.BFD = nil
	if err := f.Patch(t.Context(), fixed, client.MergeFrom(n)); err != nil {
		t.Errorf("an update that removes the uncovered field: %v", err)
	}
	f.waitCovered(t, metav1.ConditionTrue, cometv1alpha1.ReasonCovered, "")
}

func testMissing(t *testing.T, f *fixture) {
	f.neighbor(t, setBFD)
	f.waitCovered(t, metav1.ConditionUnknown, cometv1alpha1.ReasonElementNotFound, "element-1")

	f.element(t, func(e *cometv1alpha1.NetworkElement) { e.Spec.Reach.PlatformRef = nil })
	e := f.waitReady(t, cometv1alpha1.ReasonFieldUnresolved, "platformRef")
	f.waitCovered(t, metav1.ConditionUnknown, cometv1alpha1.ReasonPlatformUnresolved, "element-1")

	patch := client.MergeFrom(e.DeepCopy())
	e.Spec.Reach.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: "router-os-1"}
	if err := f.Patch(t.Context(), e, patch); err != nil {
		t.Fatal(err)
	}
	f.waitCovered(t, metav1.ConditionUnknown, cometv1alpha1.ReasonPlatformNotFound, "router-os-1")

	p := f.platform(t, "router-os-1")
	f.waitCovered(t, metav1.ConditionUnknown, cometv1alpha1.ReasonPlatformNotReady, "router-os-1")

	if err := f.Delete(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	f.waitCovered(t, metav1.ConditionUnknown, cometv1alpha1.ReasonPlatformNotFound, "router-os-1")
}

// testIntent returns a valid object of every intent kind, by kind.
func testIntent() map[string]cometv1alpha1.IntentObject {
	ref := cometv1alpha1.NetworkElementRef{Name: "element-1"}
	const prefix = "198.51.100.0/24"
	return map[string]cometv1alpha1.IntentObject{
		"Interface":        &cometv1alpha1.Interface{Spec: cometv1alpha1.InterfaceSpec{NetworkElementRef: ref, Name: "eth0", Type: "Ethernet"}},
		"VLAN":             &cometv1alpha1.VLAN{Spec: cometv1alpha1.VLANSpec{NetworkElementRef: ref, VLANID: 10}},
		"BGPInstance":      &cometv1alpha1.BGPInstance{Spec: cometv1alpha1.BGPInstanceSpec{NetworkElementRef: ref, LocalASN: 64500, RouterID: "192.0.2.1", AddressFamilies: []cometv1alpha1.AddressFamily{{AFI: "ipv4", SAFI: "unicast"}}}},
		"BGPNeighbor":      testNeighbor(testNamespace),
		"BGPPeerGroup":     &cometv1alpha1.BGPPeerGroup{Spec: cometv1alpha1.BGPPeerGroupSpec{NetworkElementRef: ref, AddressFamilies: []cometv1alpha1.BGPFamilySettings{{AFI: "ipv4", SAFI: "unicast"}}}},
		"PolicyDefinition": &cometv1alpha1.PolicyDefinition{Spec: cometv1alpha1.PolicyDefinitionSpec{NetworkElementRef: ref, Terms: []cometv1alpha1.PolicyTerm{{Sequence: 10, Action: "permit"}}}},
		"PrefixSet":        &cometv1alpha1.PrefixSet{Spec: cometv1alpha1.PrefixSetSpec{NetworkElementRef: ref, Mode: "IPv4", Prefixes: []cometv1alpha1.PrefixSetEntry{{Prefix: prefix}}}},
		"CommunitySet":     &cometv1alpha1.CommunitySet{Spec: cometv1alpha1.CommunitySetSpec{NetworkElementRef: ref, Type: "standard", Entries: []string{"64500:1"}}},
		"BGPNetwork":       &cometv1alpha1.BGPNetwork{Spec: cometv1alpha1.BGPNetworkSpec{NetworkElementRef: ref, AddressFamily: "ipv4", Prefixes: []cometv1alpha1.IPPrefix{prefix}}},
		"StaticRoute":      &cometv1alpha1.StaticRoute{Spec: cometv1alpha1.StaticRouteSpec{NetworkElementRef: ref, AddressFamily: "ipv4", Destination: prefix, Action: "Discard"}},
	}
}

// testEveryKind checks that the webhook refuses, and a reconciler reports on,
// each of the ten kinds.
func testEveryKind(t *testing.T, f *fixture) {
	objects := testIntent()
	f.platform(t, "router-os-1")
	f.element(t, func(*cometv1alpha1.NetworkElement) {})
	f.waitReady(t, cometv1alpha1.ReasonResolved)
	for kind, obj := range objects {
		obj.SetNamespace(f.ns)
		// The one name a BGPInstance can have.
		obj.SetName("element-1-default")
		if err := f.Create(t.Context(), obj); err != nil {
			t.Fatalf("create %s: %v", kind, err)
		}
	}
	f.declare(t, "router-os-1", testDeclaration())

	kinds := cometv1alpha1.IntentKinds()
	if len(kinds) != len(objects) {
		t.Errorf("IntentKinds returns %d kinds, want %d", len(kinds), len(objects))
	}
	for _, empty := range kinds {
		kind := reflect.TypeOf(empty).Elem().Name()
		t.Run(kind, func(t *testing.T) {
			obj, ok := objects[kind]
			if !ok {
				t.Fatal("no test object")
			}
			eventually(t, func() error {
				if err := f.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
					return err
				}
				if !meta.IsStatusConditionFalse(obj.GetIntentStatus().Conditions, cometv1alpha1.IntentCovered) {
					return fmt.Errorf("status is %+v, want Covered=False", obj.GetIntentStatus())
				}

				return nil
			})
			// Admission runs before the check that the name is free.
			obj.SetResourceVersion("")
			f.waitRefused(t, obj, "not covered by router-os-1")
		})
	}
}
