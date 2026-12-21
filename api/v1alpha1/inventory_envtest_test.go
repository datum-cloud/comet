// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/testenv"
)

// TestInventoryKinds runs every inventory envtest case on one API server.
func TestInventoryKinds(t *testing.T) {
	env := testenv.Start(t)
	ctx := t.Context()
	c := env.Client

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "inventory-"}}
	if err := c.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}

	t.Run("valid objects are accepted", func(t *testing.T) {
		testValidObjects(ctx, t, c, ns.Name)
	})
	t.Run("Platform spec refuses every update", func(t *testing.T) {
		testPlatformImmutable(ctx, t, c, ns.Name)
	})
	t.Run("fleetDeviceRef is settable once and then immutable", func(t *testing.T) {
		testFleetDeviceRef(ctx, t, c, ns.Name)
	})
	t.Run("element name is limited to 242 characters", func(t *testing.T) {
		testElementNameLength(ctx, t, c, ns.Name)
	})
	t.Run("unknown lifecycle is refused", func(t *testing.T) {
		testLifecycle(ctx, t, c, ns.Name)
	})
	t.Run("binding selector and content rules", func(t *testing.T) {
		testBindingRules(ctx, t, c, ns.Name)
	})
	t.Run("discovery lists the kinds in the comet category", func(t *testing.T) {
		testDiscovery(t, env)
	})
}

func validElement(ns, name string) *cometv1alpha1.NetworkElement {
	return &cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Labels: map[string]string{"role": "tor"}},
		Spec: cometv1alpha1.NetworkElementSpec{
			Site:          "site-a",
			Serial:        "SN0001",
			FailureDomain: "rack-1",
			Reach: &cometv1alpha1.ElementReach{
				Role:        "tor",
				PlatformRef: &cometv1alpha1.InventoryObjectReference{Name: "router-os-1"},
				GNMI: &cometv1alpha1.GNMIReach{
					Addresses:     []string{"192.0.2.10"},
					Port:          9339,
					TLSServerName: "element-1.example.com",
					CABundleRef:   &cometv1alpha1.InventorySecretKeyReference{Name: "element-ca"},
				},
				CredentialsRef: &cometv1alpha1.InventoryObjectReference{Name: "element-credentials"},
			},
		},
	}
}

func validPlatform(ns, name string) *cometv1alpha1.Platform {
	return &cometv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: cometv1alpha1.PlatformSpec{
			Provider:         "router-os-provider",
			ProviderPlatform: "router-os",
			SemanticsVersion: "1.0.0",
			Parameters:       &apiextensionsv1.JSON{Raw: []byte(`{"mtu":9100,"bfd":{"intervalMs":300}}`)},
			OwnedPaths:       []string{"/interfaces", "/network-instances/network-instance[name=default]/protocols"},
			NeverOwnedPaths:  []string{"/system/aaa"},
		},
	}
}

func validBinding(ns, name string) *cometv1alpha1.NetworkElementBinding {
	return &cometv1alpha1.NetworkElementBinding{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec: cometv1alpha1.NetworkElementBindingSpec{
			Selector: cometv1alpha1.NetworkElementSelector{Name: "element-1"},
			ElementReach: cometv1alpha1.ElementReach{
				GNMI:           &cometv1alpha1.GNMIReach{Port: 9339},
				CredentialsRef: &cometv1alpha1.InventoryObjectReference{Name: "element-credentials"},
			},
		},
	}
}

// wantInvalid fails unless err is an Invalid error whose message contains
// every substring in want.
func wantInvalid(t *testing.T, err error, want ...string) {
	t.Helper()

	if !apierrors.IsInvalid(err) {
		t.Fatalf("got error %v, want Invalid", err)
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q does not contain %q", err, w)
		}
	}
}

func testValidObjects(ctx context.Context, t *testing.T, c client.Client, ns string) {
	element := validElement(ns, "valid-element")
	element.Spec.FleetDeviceRef = &cometv1alpha1.FleetDeviceReference{Name: "abcde12345", UID: "11111111-2222-3333-4444-555555555555"}
	if err := c.Create(ctx, element); err != nil {
		t.Fatalf("create NetworkElement: %v", err)
	}
	var gotElement cometv1alpha1.NetworkElement
	if err := c.Get(ctx, client.ObjectKeyFromObject(element), &gotElement); err != nil {
		t.Fatal(err)
	}
	if gotElement.Spec.Lifecycle != cometv1alpha1.LifecycleActive {
		t.Errorf("lifecycle = %q, want default %q", gotElement.Spec.Lifecycle, cometv1alpha1.LifecycleActive)
	}
	if got := gotElement.Spec.Reach.GNMI.CABundleRef.Key; got != "ca.crt" {
		t.Errorf("caBundleRef.key = %q, want default ca.crt", got)
	}

	byName := validBinding(ns, "by-name")
	if err := c.Create(ctx, byName); err != nil {
		t.Fatalf("create NetworkElementBinding by name: %v", err)
	}
	byLabel := validBinding(ns, "by-label")
	byLabel.Spec.Selector = cometv1alpha1.NetworkElementSelector{
		LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "tor"}},
	}
	byLabel.Spec.FailureDomain = "tor-pair-1"
	if err := c.Create(ctx, byLabel); err != nil {
		t.Fatalf("create NetworkElementBinding by label: %v", err)
	}

	platform := validPlatform(ns, "valid-platform")
	if err := c.Create(ctx, platform); err != nil {
		t.Fatalf("create Platform: %v", err)
	}
	var gotPlatform cometv1alpha1.Platform
	if err := c.Get(ctx, client.ObjectKeyFromObject(platform), &gotPlatform); err != nil {
		t.Fatal(err)
	}
	if gotPlatform.Spec.CommitConfirmed {
		t.Error("commitConfirmed = true, want default false")
	}
	if got, want := string(gotPlatform.Spec.Parameters.Raw), `{"bfd":{"intervalMs":300},"mtu":9100}`; got != want {
		t.Errorf("parameters = %s, want %s kept as written", got, want)
	}
}

func testPlatformImmutable(ctx context.Context, t *testing.T, c client.Client, ns string) {
	tests := []struct {
		name   string
		mutate func(*cometv1alpha1.PlatformSpec)
	}{
		{"provider", func(s *cometv1alpha1.PlatformSpec) { s.Provider = "switch-os-provider" }},
		{"providerPlatform", func(s *cometv1alpha1.PlatformSpec) { s.ProviderPlatform = "switch-os" }},
		{"semanticsVersion", func(s *cometv1alpha1.PlatformSpec) { s.SemanticsVersion = "1.1.0" }},
		{"parameters", func(s *cometv1alpha1.PlatformSpec) {
			s.Parameters = &apiextensionsv1.JSON{Raw: []byte(`{"mtu":9100,"bfd":{"intervalMs":100}}`)}
		}},
		{"parameters removed", func(s *cometv1alpha1.PlatformSpec) { s.Parameters = nil }},
		{"ownedPaths", func(s *cometv1alpha1.PlatformSpec) { s.OwnedPaths = append(s.OwnedPaths, "/vlans") }},
		{"neverOwnedPaths", func(s *cometv1alpha1.PlatformSpec) { s.NeverOwnedPaths = []string{"/system"} }},
		{"commitConfirmed", func(s *cometv1alpha1.PlatformSpec) { s.CommitConfirmed = true }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			platform := validPlatform(ns, "immutable-"+strings.ToLower(strings.ReplaceAll(tt.name, " ", "-")))
			if err := c.Create(ctx, platform); err != nil {
				t.Fatalf("create: %v", err)
			}
			tt.mutate(&platform.Spec)
			wantInvalid(t, c.Update(ctx, platform), "Platform spec is immutable")
		})
	}

	t.Run("providerPlatform is required", func(t *testing.T) {
		platform := validPlatform(ns, "no-provider-platform")
		platform.Spec.ProviderPlatform = ""
		wantInvalid(t, c.Create(ctx, platform), "spec.providerPlatform")
	})

	t.Run("metadata change is allowed", func(t *testing.T) {
		platform := validPlatform(ns, "immutable-metadata")
		if err := c.Create(ctx, platform); err != nil {
			t.Fatalf("create: %v", err)
		}
		platform.Labels = map[string]string{"train": "a"}
		if err := c.Update(ctx, platform); err != nil {
			t.Errorf("update labels: %v", err)
		}
	})
}

func testFleetDeviceRef(ctx context.Context, t *testing.T, c client.Client, ns string) {
	element := validElement(ns, "fleet-ref")
	if err := c.Create(ctx, element); err != nil {
		t.Fatalf("create without fleetDeviceRef: %v", err)
	}

	set := &cometv1alpha1.FleetDeviceReference{Name: "abcde12345", UID: "11111111-2222-3333-4444-555555555555"}
	element.Spec.FleetDeviceRef = set.DeepCopy()
	if err := c.Update(ctx, element); err != nil {
		t.Fatalf("setting fleetDeviceRef on an element with none: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*cometv1alpha1.NetworkElementSpec)
	}{
		{"change name", func(s *cometv1alpha1.NetworkElementSpec) { s.FleetDeviceRef.Name = "fghij67890" }},
		{"change uid", func(s *cometv1alpha1.NetworkElementSpec) {
			s.FleetDeviceRef.UID = "66666666-7777-8888-9999-000000000000"
		}},
		{"remove", func(s *cometv1alpha1.NetworkElementSpec) { s.FleetDeviceRef = nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var current cometv1alpha1.NetworkElement
			if err := c.Get(ctx, client.ObjectKeyFromObject(element), &current); err != nil {
				t.Fatal(err)
			}
			tt.mutate(&current.Spec)
			wantInvalid(t, c.Update(ctx, &current), "fleetDeviceRef is immutable once set")
		})
	}

	t.Run("other fields still change", func(t *testing.T) {
		var current cometv1alpha1.NetworkElement
		if err := c.Get(ctx, client.ObjectKeyFromObject(element), &current); err != nil {
			t.Fatal(err)
		}
		current.Spec.Lifecycle = cometv1alpha1.LifecycleDecommissioning
		if err := c.Update(ctx, &current); err != nil {
			t.Errorf("update lifecycle with fleetDeviceRef set: %v", err)
		}
	})
}

// testElementNameLength checks the limit that leaves room for a
// ConfigRevision's name: the element name, a hyphen and ten hex digits.
func testElementNameLength(ctx context.Context, t *testing.T, c client.Client, ns string) {
	t.Run("242 characters are accepted", func(t *testing.T) {
		if err := c.Create(ctx, validElement(ns, strings.Repeat("a", 242))); err != nil {
			t.Errorf("create: %v", err)
		}
	})
	t.Run("243 characters are refused", func(t *testing.T) {
		wantInvalid(t, c.Create(ctx, validElement(ns, strings.Repeat("a", 243))),
			"metadata.name must be at most 242 characters", "ConfigRevision")
	})
}

func testLifecycle(ctx context.Context, t *testing.T, c client.Client, ns string) {
	element := validElement(ns, "lifecycle-unknown")
	element.Spec.Lifecycle = "Retiring"
	wantInvalid(t, c.Create(ctx, element), "spec.lifecycle", "Unsupported value")

	element = validElement(ns, "lifecycle-update")
	if err := c.Create(ctx, element); err != nil {
		t.Fatalf("create: %v", err)
	}
	for _, l := range []cometv1alpha1.Lifecycle{cometv1alpha1.LifecycleDecommissioning, cometv1alpha1.LifecycleRetired} {
		element.Spec.Lifecycle = l
		if err := c.Update(ctx, element); err != nil {
			t.Errorf("update lifecycle to %s: %v", l, err)
		}
	}
	element.Spec.Lifecycle = "Retiring"
	wantInvalid(t, c.Update(ctx, element), "spec.lifecycle", "Unsupported value")
}

func testBindingRules(ctx context.Context, t *testing.T, c client.Client, ns string) {
	tests := []struct {
		name   string
		mutate func(*cometv1alpha1.NetworkElementBindingSpec)
		want   string
	}{
		{"both name and labelSelector", func(s *cometv1alpha1.NetworkElementBindingSpec) {
			s.Selector.LabelSelector = &metav1.LabelSelector{}
		}, "set exactly one of name or labelSelector"},
		{"neither name nor labelSelector", func(s *cometv1alpha1.NetworkElementBindingSpec) {
			s.Selector = cometv1alpha1.NetworkElementSelector{}
		}, "set exactly one of name or labelSelector"},
		{"no supplied field", func(s *cometv1alpha1.NetworkElementBindingSpec) {
			s.ElementReach = cometv1alpha1.ElementReach{}
		}, "a binding must supply at least one of"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			binding := validBinding(ns, "refused")
			tt.mutate(&binding.Spec)
			wantInvalid(t, c.Create(ctx, binding), tt.want)
		})
	}
}

func testDiscovery(t *testing.T, env *testenv.Env) {
	dc, err := discovery.NewDiscoveryClientForConfig(env.Config)
	if err != nil {
		t.Fatal(err)
	}
	list, err := dc.ServerResourcesForGroupVersion(cometv1alpha1.GroupVersion.String())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		kind      string
		shortName string
	}{
		"networkelements":        {"NetworkElement", "ne"},
		"networkelementbindings": {"NetworkElementBinding", "nebind"},
		"platforms":              {"Platform", "plat"},
	}
	for plural, w := range want {
		t.Run(plural, func(t *testing.T) {
			i := slices.IndexFunc(list.APIResources, func(r metav1.APIResource) bool { return r.Name == plural })
			if i < 0 {
				t.Fatalf("discovery does not list %s", plural)
			}
			r := list.APIResources[i]
			if r.Kind != w.kind {
				t.Errorf("kind = %s, want %s", r.Kind, w.kind)
			}
			if !r.Namespaced {
				t.Error("not namespaced")
			}
			if !slices.Equal(r.ShortNames, []string{w.shortName}) {
				t.Errorf("short names = %v, want [%s]", r.ShortNames, w.shortName)
			}
			if !slices.Contains(r.Categories, "comet") {
				t.Errorf("categories = %v, want comet", r.Categories)
			}
		})
	}
}
