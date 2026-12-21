// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"fmt"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/testenv"
)

// testPlatform owns every interface but the management one.
func testPlatform(name string) *cometv1alpha1.Platform {
	return &cometv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: cometv1alpha1.PlatformSpec{
			Provider:         "comet-provider-router-os",
			ProviderPlatform: "router-os",
			SemanticsVersion: "1.0.0",
			OwnedPaths:       []string{"/interfaces/interface[name=*]"},
			NeverOwnedPaths:  []string{"/interfaces/interface[name=mgmt0]"},
		},
	}
}

// testDeclaration fits testPlatform and has this coverage.
func testDeclaration(coverage ...string) *cometv1alpha1.PlatformDeclaration {
	return &cometv1alpha1.PlatformDeclaration{
		SemanticsVersion: "1.0.0",
		Coverage:         coverage,
		OwnablePaths:     []string{"/interfaces/interface[name=*]"},
	}
}

// TestPlatformReadiness checks each reason, and an owned path outside, at and
// under an ownable path.
func TestPlatformReadiness(t *testing.T) {
	type decl = cometv1alpha1.PlatformDeclaration
	ownable := func(paths ...string) *decl { return &decl{SemanticsVersion: "1.0.0", OwnablePaths: paths} }
	for name, tc := range map[string]struct {
		owned       []string
		declaration *decl
		want        string
		message     string
	}{
		"no declaration": {
			[]string{"/vlans"}, nil, cometv1alpha1.ReasonDeclarationMissing, "",
		},
		"another semantics version": {
			[]string{"/vlans"}, &decl{SemanticsVersion: "2.0.0", OwnablePaths: []string{"/vlans"}},
			cometv1alpha1.ReasonSemanticsVersionMismatch, `"2.0.0", and the platform pins "1.0.0"`,
		},
		"at an ownable path": {
			[]string{"/vlans"}, ownable("/vlans"), cometv1alpha1.ReasonDeclarationMatches, "",
		},
		"under an ownable path": {
			[]string{"/vlans/vlan[id=10]"}, ownable("/vlans"), cometv1alpha1.ReasonDeclarationMatches, "",
		},
		"every entry of an ownable list": {
			[]string{"/interfaces/interface[name=*]"}, ownable("/interfaces/interface[name=*]"), cometv1alpha1.ReasonDeclarationMatches, "",
		},
		"above an ownable path": {
			[]string{"/interfaces"}, ownable("/interfaces/interface[name=*]"), cometv1alpha1.ReasonPathsNotOwnable, "/interfaces",
		},
		"every entry where one is ownable": {
			[]string{"/interfaces/interface[name=*]"}, ownable("/interfaces/interface[name=eth0]"), cometv1alpha1.ReasonPathsNotOwnable, "",
		},
		"outside every ownable path": {
			[]string{"/vlans", "/system/ntp", "/system/dns"}, ownable("/vlans"), cometv1alpha1.ReasonPathsNotOwnable, ": /system/ntp, /system/dns",
		},
		"nothing ownable": {
			[]string{"/vlans"}, ownable(), cometv1alpha1.ReasonPathsNotOwnable, "/vlans",
		},
		"an ownable path that does not parse": {
			[]string{"/vlans"}, ownable("vlans"), cometv1alpha1.ReasonPathsNotOwnable, "/vlans",
		},
		"an owned path that does not parse": {
			[]string{"vlans"}, ownable("/vlans"), cometv1alpha1.ReasonPathsNotOwnable, "vlans",
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := testPlatform("router-os-1")
			p.Generation = 3
			p.Spec.OwnedPaths = tc.owned
			p.Status.Declaration = tc.declaration
			got := platformReadiness(p)
			if got.Reason != tc.want || !strings.Contains(got.Message, tc.message) {
				t.Errorf("reason %s, message %q; want %s with %q", got.Reason, got.Message, tc.want, tc.message)
			}
			if ready := got.Status == metav1.ConditionTrue; ready != (tc.want == cometv1alpha1.ReasonDeclarationMatches) {
				t.Errorf("status = %s with reason %s", got.Status, got.Reason)
			}
			if got.ObservedGeneration != 3 {
				t.Errorf("observedGeneration = %d, want 3", got.ObservedGeneration)
			}
		})
	}
}

func (f *fixture) platform(t *testing.T, name string) *cometv1alpha1.Platform {
	t.Helper()
	p := testPlatform(name)
	p.Namespace = f.ns
	if err := f.Create(t.Context(), p); err != nil {
		t.Fatal(err)
	}

	return p
}

// declare writes the platform's declaration, as the agent does.
func (f *fixture) declare(t *testing.T, name string, d *cometv1alpha1.PlatformDeclaration) {
	t.Helper()
	var p cometv1alpha1.Platform
	if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: name}, &p); err != nil {
		t.Fatal(err)
	}
	patch := client.MergeFrom(p.DeepCopy())
	p.Status.Declaration = d
	if err := f.agent.Status().Patch(t.Context(), &p, patch); err != nil {
		t.Fatal(err)
	}
}

// waitPlatform waits for the platform's Ready condition, for its current
// generation.
func (f *fixture) waitPlatform(t *testing.T, name string, status metav1.ConditionStatus, reason string) {
	t.Helper()
	eventually(t, func() error {
		var p cometv1alpha1.Platform
		if err := f.Get(t.Context(), client.ObjectKey{Namespace: f.ns, Name: name}, &p); err != nil {
			return err
		}
		c := meta.FindStatusCondition(p.Status.Conditions, cometv1alpha1.PlatformReady)
		if c == nil || c.Status != status || c.Reason != reason || c.ObservedGeneration != p.Generation || p.Status.ObservedGeneration != p.Generation {
			return fmt.Errorf("status is %+v, want Ready=%s %s", p.Status, status, reason)
		}

		return nil
	})
}

func TestPlatform(t *testing.T) {
	env := startController(t)

	t.Run("the declaration decides Ready", func(t *testing.T) {
		f := newFixture(t, env)
		f.platform(t, "router-os-1")
		f.waitPlatform(t, "router-os-1", metav1.ConditionFalse, cometv1alpha1.ReasonDeclarationMissing)

		d := testDeclaration()
		d.SemanticsVersion = "2.0.0"
		f.declare(t, "router-os-1", d)
		f.waitPlatform(t, "router-os-1", metav1.ConditionFalse, cometv1alpha1.ReasonSemanticsVersionMismatch)

		d = testDeclaration()
		d.OwnablePaths = []string{"/vlans"}
		f.declare(t, "router-os-1", d)
		f.waitPlatform(t, "router-os-1", metav1.ConditionFalse, cometv1alpha1.ReasonPathsNotOwnable)

		f.declare(t, "router-os-1", testDeclaration())
		f.waitPlatform(t, "router-os-1", metav1.ConditionTrue, cometv1alpha1.ReasonDeclarationMatches)
	})

	for name, tc := range map[string]struct {
		mutate func(*cometv1alpha1.PlatformSpec)
		want   string
	}{
		"never-owned path refused": {
			func(s *cometv1alpha1.PlatformSpec) { s.OwnedPaths = append(s.OwnedPaths, s.NeverOwnedPaths[0]) },
			"spec.ownedPaths[1]: /interfaces/interface[name=mgmt0] conflicts with never-owned path /interfaces/interface[name=mgmt0]",
		},
		"owned path that does not parse refused": {
			func(s *cometv1alpha1.PlatformSpec) { s.OwnedPaths = []string{"/interfaces/"} },
			"spec.ownedPaths[0]:",
		},
		"never-owned path that does not parse refused": {
			func(s *cometv1alpha1.PlatformSpec) { s.NeverOwnedPaths = []string{"/system/"} },
			"spec.neverOwnedPaths[0]:",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, env)
			p := testPlatform("router-os-1")
			p.Namespace = f.ns
			tc.mutate(&p.Spec)
			if err := f.Create(t.Context(), p); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("create error = %v, want one with %q", err, tc.want)
			}
			if err := f.Get(t.Context(), client.ObjectKeyFromObject(p), p); !apierrors.IsNotFound(err) {
				t.Errorf("get after a refused create = %v, want not found", err)
			}
		})
	}
}

// TestUnchangedStatusIsNotWritten reconciles each object twice with no manager
// running. The second pass has nothing new to say, so it must write nothing: a
// write would trigger the reconciler again without end.
func TestUnchangedStatusIsNotWritten(t *testing.T) {
	env := testenv.Start(t)
	f := &fixture{Client: env.Client, ns: "default", agent: env.Client}
	platform := f.platform(t, "router-os-1")
	f.declare(t, "router-os-1", testDeclaration("BGPNeighbor.spec.peerASN"))
	element := f.element(t, func(*cometv1alpha1.NetworkElement) {})
	neighbor := f.neighbor(t, nil)

	// In this order, so that the element's platform is resolved for the
	// neighbor.
	for _, step := range []struct {
		name string
		r    reconcile.Reconciler
		obj  client.Object
	}{
		{"platform", &platformReconciler{client: f.Client}, platform},
		{"element", &networkElementReconciler{client: f.Client}, element},
		{"neighbor", &coverageReconciler{client: f.Client, scheme: env.Scheme, gvk: cometv1alpha1.GroupVersion.WithKind("BGPNeighbor")}, neighbor},
	} {
		t.Run(step.name, func(t *testing.T) {
			key := client.ObjectKeyFromObject(step.obj)
			version := func() string {
				if err := f.Get(t.Context(), key, step.obj); err != nil {
					t.Fatal(err)
				}

				return step.obj.GetResourceVersion()
			}
			run := func() {
				if _, err := step.r.Reconcile(t.Context(), reconcile.Request{NamespacedName: key}); err != nil {
					t.Fatal(err)
				}
			}
			created := version()
			run()
			first := version()
			if first == created {
				t.Error("the first reconcile wrote nothing")
			}
			// A condition's time has a resolution of one second, so a second
			// write within it could go unseen.
			time.Sleep(1100 * time.Millisecond)
			run()
			if second := version(); second != first {
				t.Errorf("resourceVersion went from %s to %s with an unchanged result", first, second)
			}
		})
	}
}
