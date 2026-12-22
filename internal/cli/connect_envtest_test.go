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
			Spec:       cometv1alpha1.NetworkElementSpec{Site: "site-1"},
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
