// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/testenv"
)

// Connecting by name to an element with resolved reach settings opens one
// session. An element without them fails with an error that names it.
func TestConnectByName(t *testing.T) {
	env := testenv.Start(t)
	f := newConnectFixture(t)
	parent := socketParent(t)
	noKubeconfig(t)
	ctx := t.Context()
	const namespace = "default"

	platform := &cometv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "reference"},
		Spec: cometv1alpha1.PlatformSpec{
			Provider:         testProvider,
			ProviderPlatform: referencePlatform,
			SemanticsVersion: referenceVersion,
			OwnedPaths:       []string{"/interfaces"},
		},
	}
	if err := env.Client.Create(ctx, platform); err != nil {
		t.Fatal(err)
	}
	newElement := func(name string, resolved *cometv1alpha1.ResolvedReach) {
		t.Helper()
		element := &cometv1alpha1.NetworkElement{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec:       cometv1alpha1.NetworkElementSpec{Site: "site-1", Serial: testSerial},
		}
		if err := env.Client.Create(ctx, element); err != nil {
			t.Fatal(err)
		}
		if resolved == nil {
			return
		}
		element.Status.Resolved = resolved
		if err := env.Client.Status().Update(ctx, element); err != nil {
			t.Fatal(err)
		}
	}
	// What the controller writes: the address, port and name to verify, and
	// the platform.
	newElement("resolved", &cometv1alpha1.ResolvedReach{ElementReach: cometv1alpha1.ElementReach{
		PlatformRef: &cometv1alpha1.InventoryObjectReference{Name: platform.Name},
		GNMI:        &cometv1alpha1.GNMIReach{Addresses: []string{f.host}, Port: f.port, TLSServerName: testServerName},
	}})
	newElement("unresolved", nil)
	newElement("no-platform", &cometv1alpha1.ResolvedReach{ElementReach: cometv1alpha1.ElementReach{
		GNMI: &cometv1alpha1.GNMIReach{Addresses: []string{f.host}, Port: f.port},
	}})

	t.Run("resolved", func(t *testing.T) {
		conn, cleanup, err := Connect(ctx, f.config(t), Target{Element: "resolved", Namespace: namespace, Reader: env.Client})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		if got := f.target.Connections(); got != 1 {
			t.Errorf("target connections = %d, want 1", got)
		}
		if conn.Element == nil || conn.Element.Name != "resolved" || conn.Platform.Name != platform.Name {
			t.Errorf("element = %v, platform = %q, want the objects read from the cluster", conn.Element, conn.Platform.Name)
		}
		if conn.Declaration.GetSemanticsVersion() != referenceVersion {
			t.Errorf("declaration version = %q, want %q", conn.Declaration.GetSemanticsVersion(), referenceVersion)
		}
		cleanup()
		wantNoSocketDir(t, parent)
	})

	// "absent" is in no cluster.
	for _, name := range []string{"unresolved", "no-platform", "absent"} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Connect(ctx, f.config(t), Target{Element: name, Namespace: namespace, Reader: env.Client})
			if err == nil {
				t.Fatal("Connect succeeded")
			}
			if !strings.Contains(err.Error(), "element "+namespace+"/"+name) {
				t.Errorf("error = %q, want it to name the element", err)
			}
			wantNoSocketDir(t, parent)
		})
	}
}

// Connecting by name compares the serial the element reports with spec.serial
// and refuses another one naming both. A Retired element is refused before
// any gNMI connection.
func TestConnectByNameIdentity(t *testing.T) {
	env := testenv.Start(t)
	f := newConnectFixture(t)
	parent := socketParent(t)
	noKubeconfig(t)
	ctx := t.Context()
	const (
		namespace   = "default"
		otherSerial = "SN0002"
	)

	platform := &cometv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "reference"},
		Spec: cometv1alpha1.PlatformSpec{
			Provider:         testProvider,
			ProviderPlatform: referencePlatform,
			SemanticsVersion: referenceVersion,
			OwnedPaths:       []string{"/interfaces"},
		},
	}
	if err := env.Client.Create(ctx, platform); err != nil {
		t.Fatal(err)
	}
	newElement := func(name, serial string, lifecycle cometv1alpha1.Lifecycle) {
		t.Helper()
		element := &cometv1alpha1.NetworkElement{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec:       cometv1alpha1.NetworkElementSpec{Site: "site-1", Serial: serial, Lifecycle: lifecycle},
		}
		if err := env.Client.Create(ctx, element); err != nil {
			t.Fatal(err)
		}
		element.Status.Resolved = &cometv1alpha1.ResolvedReach{ElementReach: cometv1alpha1.ElementReach{
			PlatformRef: &cometv1alpha1.InventoryObjectReference{Name: platform.Name},
			GNMI:        &cometv1alpha1.GNMIReach{Addresses: []string{f.host}, Port: f.port, TLSServerName: testServerName},
		}}
		if err := env.Client.Status().Update(ctx, element); err != nil {
			t.Fatal(err)
		}
	}
	newElement("other-serial", otherSerial, cometv1alpha1.LifecycleActive)
	newElement("same-serial", testSerial, cometv1alpha1.LifecycleActive)
	newElement("retired", testSerial, cometv1alpha1.LifecycleRetired)
	newElement("no-serial", "", cometv1alpha1.LifecycleActive)

	t.Run("another serial", func(t *testing.T) {
		_, _, err := Connect(ctx, f.config(t), Target{Element: "other-serial", Namespace: namespace, Reader: env.Client})
		if err == nil {
			t.Fatal("Connect returned a session to an element that reports another serial")
		}
		for _, want := range []string{`"` + testSerial + `"`, `"` + otherSerial + `"`, "element " + namespace + "/other-serial"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want it to hold %s", err, want)
			}
		}
		// The session that read the serial is closed.
		wantNoConnections(t, f.target)
		wantNoSocketDir(t, parent)
	})

	t.Run("matching serial", func(t *testing.T) {
		conn, cleanup, err := Connect(ctx, f.config(t), Target{Element: "same-serial", Namespace: namespace, Reader: env.Client})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		if got := f.target.Connections(); got != 1 {
			t.Errorf("target connections = %d, want 1", got)
		}
		if conn.Element.Spec.Serial != testSerial {
			t.Errorf("element serial = %q, want %q", conn.Element.Spec.Serial, testSerial)
		}
		cleanup()
		wantNoConnections(t, f.target)
		wantNoSocketDir(t, parent)
	})

	t.Run("retired", func(t *testing.T) {
		gets := len(f.target.GetRequests())
		// With no binary for the provider, a check that came after the
		// provider lookup would fail naming the provider instead.
		cfg := f.config(t)
		delete(cfg.Providers, testProvider)
		_, _, err := Connect(ctx, cfg, Target{Element: "retired", Namespace: namespace, Reader: env.Client})
		if err == nil {
			t.Fatal("Connect returned a session to a Retired element")
		}
		for _, want := range []string{"element " + namespace + "/retired", "Retired"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want it to hold %q", err, want)
			}
		}
		if got := f.target.Connections(); got != 0 {
			t.Errorf("target connections = %d, want none", got)
		}
		if got := len(f.target.GetRequests()); got != gets {
			t.Errorf("the target received %d Get requests for a Retired element", got-gets)
		}
		wantNoSocketDir(t, parent)
	})

	t.Run("no serial", func(t *testing.T) {
		gets := len(f.target.GetRequests())
		// With no binary for the provider, a check that came after the
		// provider lookup would fail naming the provider instead.
		cfg := f.config(t)
		delete(cfg.Providers, testProvider)
		_, _, err := Connect(ctx, cfg, Target{Element: "no-serial", Namespace: namespace, Reader: env.Client})
		if err == nil {
			t.Fatal("Connect returned a session to an element with no serial to verify")
		}
		for _, want := range []string{"element " + namespace + "/no-serial", "--serial"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want it to hold %q", err, want)
			}
		}
		if got := f.target.Connections(); got != 0 {
			t.Errorf("target connections = %d, want none", got)
		}
		if got := len(f.target.GetRequests()); got != gets {
			t.Errorf("the target received %d Get requests for an element with no serial", got-gets)
		}
		wantNoSocketDir(t, parent)
	})

	t.Run("no serial, matching expected serial", func(t *testing.T) {
		_, cleanup, err := Connect(ctx, f.config(t), Target{Element: "no-serial", Namespace: namespace, Serial: testSerial, Reader: env.Client})
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		if got := f.target.Connections(); got != 1 {
			t.Errorf("target connections = %d, want 1", got)
		}
		cleanup()
		wantNoConnections(t, f.target)
		wantNoSocketDir(t, parent)
	})

	t.Run("no serial, another expected serial", func(t *testing.T) {
		_, _, err := Connect(ctx, f.config(t), Target{Element: "no-serial", Namespace: namespace, Serial: otherSerial, Reader: env.Client})
		if err == nil {
			t.Fatal("Connect returned a session to an element that reports another serial than the expected one")
		}
		for _, want := range []string{`"` + testSerial + `"`, `"` + otherSerial + `"`, "element " + namespace + "/no-serial"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want it to hold %s", err, want)
			}
		}
		wantNoConnections(t, f.target)
		wantNoSocketDir(t, parent)
	})

	// The spec's serial is the one compared. An expected serial that
	// contradicts it is refused before any connection.
	t.Run("expected serial other than the spec's", func(t *testing.T) {
		cfg := f.config(t)
		delete(cfg.Providers, testProvider)
		_, _, err := Connect(ctx, cfg, Target{Element: "same-serial", Namespace: namespace, Serial: otherSerial, Reader: env.Client})
		if err == nil {
			t.Fatal("Connect accepted an expected serial that differs from spec.serial")
		}
		for _, want := range []string{`"` + testSerial + `"`, `"` + otherSerial + `"`, "element " + namespace + "/same-serial"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error = %q, want it to hold %s", err, want)
			}
		}
		if got := f.target.Connections(); got != 0 {
			t.Errorf("target connections = %d, want none", got)
		}
		wantNoSocketDir(t, parent)
	})
}
