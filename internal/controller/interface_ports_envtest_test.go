// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"fmt"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// syncedElement is the name of the element that syncElement creates.
const syncedElement = "switch-1"

// syncElement creates the element as the Fleet sync does: labeled as its own,
// with no reach, and no ports until setPorts.
func (f *fixture) syncElement(t *testing.T) {
	t.Helper()
	name := syncedElement
	e := &cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: f.ns, Name: name,
			Labels: map[string]string{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByFleetSync},
		},
		Spec: cometv1alpha1.NetworkElementSpec{
			FleetDeviceRef: &cometv1alpha1.FleetDeviceReference{Name: name, UID: types.UID("uid-" + name)},
			Site:           testSite,
			Serial:         "SN-" + name,
			Lifecycle:      cometv1alpha1.LifecycleActive,
		},
	}
	if err := f.clients[fleetSync].Create(t.Context(), e); err != nil {
		t.Fatal(err)
	}
}

// setPorts writes the element's network ports as the Fleet sync does.
func (f *fixture) setPorts(t *testing.T, ports []string) {
	t.Helper()
	name := syncedElement
	// The controller writes the element's status too, so a conflict is retried.
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		live := &cometv1alpha1.NetworkElement{}
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: name}, live); err != nil {
			return err
		}
		live.Status.NetworkPorts = ports

		return f.clients[fleetSync].Status().Update(t.Context(), live)
	})
	if err != nil {
		t.Fatalf("status write that sets the port list as the sync: %v", err)
	}
}

func (f *fixture) interfaceOf(t *testing.T, name, element, port string, ifaceType cometv1alpha1.InterfaceType) {
	t.Helper()
	i := &cometv1alpha1.Interface{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.ns, Name: name},
		Spec: cometv1alpha1.InterfaceSpec{
			NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: element},
			Name:              cometv1alpha1.InterfaceName(port),
			Type:              ifaceType,
		},
	}
	if err := f.Create(t.Context(), i); err != nil {
		t.Fatal(err)
	}
}

// waitFleetPort waits for the interface's FleetPort condition, for its current
// generation.
func (f *fixture) waitFleetPort(t *testing.T, name string, status metav1.ConditionStatus, reason, message string) {
	t.Helper()
	eventually(t, func() error {
		var i cometv1alpha1.Interface
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: name}, &i); err != nil {
			return err
		}
		c := meta.FindStatusCondition(i.Status.Conditions, cometv1alpha1.InterfaceFleetPort)
		if c == nil || c.Status != status || c.Reason != reason || c.Message != message || c.ObservedGeneration != i.Generation {
			return fmt.Errorf("%s: condition is %+v, want %s %s %q", name, c, status, reason, message)
		}

		return nil
	})
}

// wantNoFleetPort fails if the interface has the condition now, or gets it
// within a short time. The condition of another reconciler is the proof that
// the interface was reconciled.
func (f *fixture) wantNoFleetPort(t *testing.T, name string) {
	t.Helper()
	f.waitIntentCovered(t, name)
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		var i cometv1alpha1.Interface
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: name}, &i); err != nil {
			t.Fatal(err)
		}
		if c := meta.FindStatusCondition(i.Status.Conditions, cometv1alpha1.InterfaceFleetPort); c != nil {
			t.Fatalf("%s has the condition %+v, want none", name, c)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitIntentCovered waits until the coverage reconciler has written its
// condition to the interface, so that every reconciler has seen it.
func (f *fixture) waitIntentCovered(t *testing.T, name string) {
	t.Helper()
	eventually(t, func() error {
		var i cometv1alpha1.Interface
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: name}, &i); err != nil {
			return err
		}
		if meta.FindStatusCondition(i.Status.Conditions, cometv1alpha1.IntentCovered) == nil {
			return fmt.Errorf("%s has no Covered condition yet", name)
		}

		return nil
	})
}

// TestInterfaceFleetPort checks the FleetPort condition of interfaces against
// the ports their element records.
func TestInterfaceFleetPort(t *testing.T) {
	env := startController(t)

	t.Run("a physical interface is checked against the recorded ports", func(t *testing.T) {
		f := newFixture(t, env)
		f.syncElement(t)
		f.setPorts(t, []string{"Ethernet1", "Ethernet2"})
		f.interfaceOf(t, "match", "switch-1", "Ethernet1", cometv1alpha1.InterfaceTypeEthernet)
		f.interfaceOf(t, "missing", "switch-1", "Ethernet9", cometv1alpha1.InterfaceTypeEthernet)

		f.waitFleetPort(t, "match", metav1.ConditionTrue, cometv1alpha1.ReasonFleetPortFound,
			"port Ethernet1 is one of the network ports Fleet records for element switch-1")
		f.waitFleetPort(t, "missing", metav1.ConditionFalse, cometv1alpha1.ReasonFleetPortNotFound,
			"port Ethernet9 is not one of the 2 network ports Fleet records for element switch-1")
	})

	t.Run("a loopback interface gets no condition", func(t *testing.T) {
		f := newFixture(t, env)
		f.syncElement(t)
		f.setPorts(t, []string{"Ethernet1"})
		f.interfaceOf(t, "loopback", "switch-1", "lo0", cometv1alpha1.InterfaceTypeLoopback)
		f.interfaceOf(t, "physical", "switch-1", "Ethernet1", cometv1alpha1.InterfaceTypeEthernet)

		f.waitFleetPort(t, "physical", metav1.ConditionTrue, cometv1alpha1.ReasonFleetPortFound,
			"port Ethernet1 is one of the network ports Fleet records for element switch-1")
		f.wantNoFleetPort(t, "loopback")
	})

	t.Run("an element that records no ports gives its interfaces no condition", func(t *testing.T) {
		f := newFixture(t, env)
		// A hand-authored element, and a synced one whose device has no ports.
		f.element(t, func(*cometv1alpha1.NetworkElement) {})
		f.syncElement(t)
		f.interfaceOf(t, "authored", "element-1", "Ethernet1", cometv1alpha1.InterfaceTypeEthernet)
		f.interfaceOf(t, "no-ports", "switch-1", "Ethernet1", cometv1alpha1.InterfaceTypeEthernet)

		f.wantNoFleetPort(t, "authored")
		f.wantNoFleetPort(t, "no-ports")
	})

	t.Run("a change to the ports reconciles the element's interfaces", func(t *testing.T) {
		f := newFixture(t, env)
		f.syncElement(t)
		f.interfaceOf(t, "port", "switch-1", "Ethernet3", cometv1alpha1.InterfaceTypeEthernet)
		f.wantNoFleetPort(t, "port")

		f.setPorts(t, []string{"Ethernet1"})
		f.waitFleetPort(t, "port", metav1.ConditionFalse, cometv1alpha1.ReasonFleetPortNotFound,
			"port Ethernet3 is not one of the 1 network ports Fleet records for element switch-1")

		f.setPorts(t, []string{"Ethernet1", "Ethernet3"})
		f.waitFleetPort(t, "port", metav1.ConditionTrue, cometv1alpha1.ReasonFleetPortFound,
			"port Ethernet3 is one of the network ports Fleet records for element switch-1")

		// The device loses its ports: the condition goes with them.
		f.setPorts(t, nil)
		eventually(t, func() error {
			var i cometv1alpha1.Interface
			if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: "port"}, &i); err != nil {
				return err
			}
			if c := meta.FindStatusCondition(i.Status.Conditions, cometv1alpha1.InterfaceFleetPort); c != nil {
				return fmt.Errorf("the condition is still %+v", c)
			}

			return nil
		})
	})
}
