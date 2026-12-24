// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

const (
	fromSpec    = cometv1alpha1.ResolvedSourceSpec
	fromBinding = cometv1alpha1.ResolvedSourceBinding
	fromDefault = cometv1alpha1.ResolvedSourceDefault

	fromInventory = cometv1alpha1.ResolvedSourceInventory
)

// fullReach sets every reach field.
func fullReach() cometv1alpha1.ElementReach {
	return cometv1alpha1.ElementReach{
		Role:        "tor",
		PlatformRef: &cometv1alpha1.InventoryObjectReference{Name: "router-os-1"},
		GNMI: &cometv1alpha1.GNMIReach{
			Addresses:     []string{"192.0.2.10"},
			Port:          6030,
			TLSServerName: "element-1.example.com",
			CABundleRef:   &cometv1alpha1.InventorySecretKeyReference{Name: "element-ca", Key: "ca.crt"},
		},
		CredentialsRef: &cometv1alpha1.InventoryObjectReference{Name: "element-credentials"},
	}
}

func testBinding(name string, mutate func(*cometv1alpha1.NetworkElementBindingSpec)) cometv1alpha1.NetworkElementBinding {
	b := cometv1alpha1.NetworkElementBinding{ObjectMeta: metav1.ObjectMeta{Name: name}}
	mutate(&b.Spec)

	return b
}

func TestResolveReach(t *testing.T) {
	type spec = cometv1alpha1.NetworkElementSpec
	type bindingSpec = cometv1alpha1.NetworkElementBindingSpec
	type source = cometv1alpha1.ResolvedFieldSource

	tests := []struct {
		name string
		// element changes an element that sets every field.
		element  func(*spec)
		bindings []cometv1alpha1.NetworkElementBinding
		// want changes the result of that element with no bindings.
		want          func(*cometv1alpha1.ResolvedReach)
		wantSources   []source // the entries that are not from the spec
		wantUnset     []string // fields with no source
		wantConflicts []fieldConflict
		wantMissing   []string
	}{
		{name: "the spec alone"},
		{
			name: "the spec wins over a binding",
			bindings: []cometv1alpha1.NetworkElementBinding{testBinding("a", func(b *bindingSpec) {
				b.ElementReach = fullReach()
				b.Role = "spine"
				b.GNMI.Port = 57400
			})},
		},
		{
			name:    "the spec's reach wins over the platform the sync derived",
			element: func(s *spec) { s.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: "derived"} },
		},
		{
			name: "a binding wins over the platform the sync derived",
			element: func(s *spec) {
				s.Reach.PlatformRef = nil
				s.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: "derived"}
			},
			bindings: []cometv1alpha1.NetworkElementBinding{testBinding("a", func(b *bindingSpec) {
				b.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: "bound"}
			})},
			want: func(r *cometv1alpha1.ResolvedReach) {
				r.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: "bound"}
				r.Bindings = []string{"a"}
			},
			wantSources: []source{{Field: "platformRef", Source: fromBinding, Binding: "a"}},
		},
		{
			name: "the platform the sync derived applies when nothing else sets one",
			element: func(s *spec) {
				s.Reach.PlatformRef = nil
				s.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: "derived"}
			},
			want: func(r *cometv1alpha1.ResolvedReach) {
				r.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: "derived"}
			},
			wantSources: []source{{Field: "platformRef", Source: fromInventory}},
		},
		{
			name: "two bindings' platforms conflict although the sync derived one",
			element: func(s *spec) {
				s.Reach.PlatformRef = nil
				s.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: "derived"}
			},
			bindings: []cometv1alpha1.NetworkElementBinding{
				testBinding("a", func(b *bindingSpec) { b.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: "one"} }),
				testBinding("b", func(b *bindingSpec) { b.PlatformRef = &cometv1alpha1.InventoryObjectReference{Name: "two"} }),
			},
			want:          func(r *cometv1alpha1.ResolvedReach) { r.PlatformRef = nil },
			wantUnset:     []string{"platformRef"},
			wantConflicts: []fieldConflict{{field: "platformRef", bindings: []string{"a", "b"}}},
		},
		{
			name:    "two bindings supply different gnmi fields",
			element: func(s *spec) { s.Reach.GNMI = nil },
			bindings: []cometv1alpha1.NetworkElementBinding{
				testBinding("b", func(b *bindingSpec) {
					b.GNMI = &cometv1alpha1.GNMIReach{Port: 57400, CABundleRef: &cometv1alpha1.InventorySecretKeyReference{Name: "site-ca"}}
				}),
				testBinding("a", func(b *bindingSpec) { b.GNMI = &cometv1alpha1.GNMIReach{Addresses: []string{"192.0.2.20"}} }),
			},
			want: func(r *cometv1alpha1.ResolvedReach) {
				r.GNMI = &cometv1alpha1.GNMIReach{
					Addresses:   []string{"192.0.2.20"},
					Port:        57400,
					CABundleRef: &cometv1alpha1.InventorySecretKeyReference{Name: "site-ca"},
				}
				r.Bindings = []string{"a", "b"}
			},
			wantSources: []source{{Field: "gnmi.addresses", Source: fromBinding, Binding: "a"}, {Field: "gnmi.port", Source: fromBinding, Binding: "b"}, {Field: "gnmi.caBundleRef", Source: fromBinding, Binding: "b"}},
			wantUnset:   []string{"gnmi.tlsServerName"},
		},
		{
			name:    "two bindings supply one field with different values",
			element: func(s *spec) { s.Reach.CredentialsRef = nil },
			bindings: []cometv1alpha1.NetworkElementBinding{
				testBinding("b", func(b *bindingSpec) { b.CredentialsRef = &cometv1alpha1.InventoryObjectReference{Name: "two"} }),
				testBinding("a", func(b *bindingSpec) { b.CredentialsRef = &cometv1alpha1.InventoryObjectReference{Name: "one"} }),
			},
			want:          func(r *cometv1alpha1.ResolvedReach) { r.CredentialsRef = nil },
			wantUnset:     []string{"credentialsRef"},
			wantConflicts: []fieldConflict{{field: "credentialsRef", bindings: []string{"a", "b"}}},
		},
		{
			name:    "two bindings supply one field with equal values",
			element: func(s *spec) { s.Reach.GNMI.Port = 0 },
			bindings: []cometv1alpha1.NetworkElementBinding{
				testBinding("a", func(b *bindingSpec) { b.GNMI = &cometv1alpha1.GNMIReach{Port: 57400} }),
				testBinding("b", func(b *bindingSpec) { b.GNMI = &cometv1alpha1.GNMIReach{Port: 57400} }),
			},
			// The default port does not hide the conflict.
			want:          func(r *cometv1alpha1.ResolvedReach) { r.GNMI.Port = 0 },
			wantUnset:     []string{"gnmi.port"},
			wantConflicts: []fieldConflict{{field: "gnmi.port", bindings: []string{"a", "b"}}},
		},
		{
			name: "the spec hides a conflict",
			bindings: []cometv1alpha1.NetworkElementBinding{
				testBinding("a", func(b *bindingSpec) { b.Role = "spine" }),
				testBinding("b", func(b *bindingSpec) { b.Role = "border" }),
			},
		},
		{
			name:     "a binding's failure domain wins over the spec's",
			bindings: []cometv1alpha1.NetworkElementBinding{testBinding("pair", func(b *bindingSpec) { b.FailureDomain = "tor-pair-1" })},
			want: func(r *cometv1alpha1.ResolvedReach) {
				r.FailureDomain = "tor-pair-1"
				r.Bindings = []string{"pair"}
			},
			wantSources: []source{{Field: "failureDomain", Source: fromBinding, Binding: "pair"}},
		},
		{
			name: "two bindings' failure domains conflict although the spec sets one",
			bindings: []cometv1alpha1.NetworkElementBinding{
				testBinding("a", func(b *bindingSpec) { b.FailureDomain = "tor-pair-1" }),
				testBinding("b", func(b *bindingSpec) { b.FailureDomain = "tor-pair-2" }),
			},
			want:          func(r *cometv1alpha1.ResolvedReach) { r.FailureDomain = "" },
			wantUnset:     []string{"failureDomain"},
			wantConflicts: []fieldConflict{{field: "failureDomain", bindings: []string{"a", "b"}}},
		},
		{
			name: "the port defaults and the TLS server name is optional",
			element: func(s *spec) {
				s.Reach.GNMI.Port = 0
				s.Reach.GNMI.TLSServerName = ""
			},
			want: func(r *cometv1alpha1.ResolvedReach) {
				r.GNMI.Port = 9339
				r.GNMI.TLSServerName = ""
			},
			wantSources: []source{{Field: "gnmi.port", Source: fromDefault}},
			wantUnset:   []string{"gnmi.tlsServerName"},
		},
		{
			name: "nothing set",
			element: func(s *spec) {
				s.Reach = nil
				s.FailureDomain = ""
			},
			want: func(r *cometv1alpha1.ResolvedReach) {
				*r = cometv1alpha1.ResolvedReach{ElementReach: cometv1alpha1.ElementReach{GNMI: &cometv1alpha1.GNMIReach{Port: 9339}}}
			},
			wantSources: []source{{Field: "gnmi.port", Source: fromDefault}},
			wantUnset:   []string{"role", "platformRef", "gnmi.addresses", "gnmi.tlsServerName", "gnmi.caBundleRef", "credentialsRef", "failureDomain"},
			wantMissing: []string{"role", "platformRef", "gnmi.addresses", "gnmi.caBundleRef", "credentialsRef", "failureDomain"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reach := fullReach()
			element := &cometv1alpha1.NetworkElement{Spec: spec{FailureDomain: "rack-1", Reach: &reach}}
			if tt.element != nil {
				tt.element(&element.Spec)
			}
			want := cometv1alpha1.ResolvedReach{ElementReach: fullReach(), FailureDomain: "rack-1"}
			if tt.want != nil {
				tt.want(&want)
			}
			for _, f := range reachFields {
				i := slices.IndexFunc(tt.wantSources, func(s source) bool { return s.Field == f.name })
				switch {
				case i >= 0:
					want.Sources = append(want.Sources, tt.wantSources[i])
				case !slices.Contains(tt.wantUnset, f.name):
					want.Sources = append(want.Sources, source{Field: f.name, Source: fromSpec})
				}
			}

			// The order the bindings are listed in changes nothing.
			reversed := slices.Clone(tt.bindings)
			slices.Reverse(reversed)
			for order, bindings := range map[string][]cometv1alpha1.NetworkElementBinding{"listed": tt.bindings, "reversed": reversed} {
				got := resolveReach(element, bindings)
				if !equality.Semantic.DeepEqual(*got.resolved, want) {
					t.Errorf("%s: resolved = %+v, want %+v", order, *got.resolved, want)
				}
				if !slices.EqualFunc(got.conflicts, tt.wantConflicts, func(a, b fieldConflict) bool {
					return a.field == b.field && slices.Equal(a.bindings, b.bindings)
				}) {
					t.Errorf("%s: conflicts = %v, want %v", order, got.conflicts, tt.wantConflicts)
				}
				if !slices.Equal(got.missing, tt.wantMissing) {
					t.Errorf("%s: missing = %v, want %v", order, got.missing, tt.wantMissing)
				}
			}
		})
	}
}

// The resolved values share no memory with the spec, so writing status cannot
// change a cached object.
func TestResolveReachCopies(t *testing.T) {
	reach := fullReach()
	element := &cometv1alpha1.NetworkElement{Spec: cometv1alpha1.NetworkElementSpec{Reach: &reach}}
	got := resolveReach(element, nil).resolved
	got.PlatformRef.Name = "changed"
	got.GNMI.Addresses[0] = "changed"
	got.GNMI.CABundleRef.Name = "changed"
	got.CredentialsRef.Name = "changed"
	if !equality.Semantic.DeepEqual(reach, fullReach()) {
		t.Errorf("the spec changed to %+v", reach)
	}
}

func TestReadyCondition(t *testing.T) {
	many := make([]string, 0, 12)
	for i := range 12 {
		many = append(many, fmt.Sprintf("b%02d", i))
	}
	tests := []struct {
		name         string
		res          resolution
		wantStatus   metav1.ConditionStatus
		wantReason   string
		wantMessages []string
	}{
		{"resolved", resolution{}, metav1.ConditionTrue, "Resolved", nil},
		{"missing", resolution{missing: []string{"role", "platformRef"}}, metav1.ConditionFalse, "FieldUnresolved", []string{"role, platformRef"}},
		{
			"conflict and missing",
			resolution{conflicts: []fieldConflict{{"role", []string{"a", "b"}}}, missing: []string{"platformRef"}},
			metav1.ConditionFalse, "BindingConflict",
			[]string{"role", "a, b", "platformRef"},
		},
		{"many bindings", resolution{conflicts: []fieldConflict{{"role", many}}}, metav1.ConditionFalse, "BindingConflict", []string{"b09 and 2 more"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := tt.res.readyCondition(7)
			if c.Type != "Ready" || c.Status != tt.wantStatus || c.Reason != tt.wantReason || c.ObservedGeneration != 7 {
				t.Errorf("condition = %+v, want Ready %s %s at generation 7", c, tt.wantStatus, tt.wantReason)
			}
			for _, want := range tt.wantMessages {
				if !strings.Contains(c.Message, want) {
					t.Errorf("message %q does not contain %q", c.Message, want)
				}
			}
		})
	}
}

func TestSelects(t *testing.T) {
	type selector = cometv1alpha1.NetworkElementSelector
	tor := map[string]string{"role": "tor"}
	tests := []struct {
		name     string
		selector selector
		want     bool
		wantErr  bool
	}{
		{name: "name matches", selector: selector{Name: "element-1"}, want: true},
		{name: "name differs", selector: selector{Name: "element-2"}},
		{name: "label matches", selector: selector{LabelSelector: &metav1.LabelSelector{MatchLabels: tor}}, want: true},
		{name: "label differs", selector: selector{LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "spine"}}}},
		{name: "empty selector", selector: selector{LabelSelector: &metav1.LabelSelector{}}, want: true},
		{name: "invalid operator", selector: selector{LabelSelector: &metav1.LabelSelector{
			MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "role", Operator: "Near"}},
		}}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := testBinding("b", func(s *cometv1alpha1.NetworkElementBindingSpec) { s.Selector = tt.selector })
			got, err := selects(&b, "element-1", tor)
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("selects = %v, %v, want %v, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

// A conflict over the failure domain keeps the domain the element was in, so
// that its epoch in flight still holds the domain and a restore at another
// member of it stays blocked.
func TestKeepFailureDomain(t *testing.T) {
	setsDomain := func(s *cometv1alpha1.NetworkElementBindingSpec) { s.FailureDomain = "rack-2" }
	element := &cometv1alpha1.NetworkElement{
		Spec: cometv1alpha1.NetworkElementSpec{Site: "site-a", FailureDomain: "rack-1"},
	}
	bindings := []cometv1alpha1.NetworkElementBinding{testBinding("a", setsDomain), testBinding("b", setsDomain)}
	previous := &cometv1alpha1.ResolvedReach{
		FailureDomain: "rack-9",
		Sources:       []cometv1alpha1.ResolvedFieldSource{{Field: "failureDomain", Source: fromBinding, Binding: "c"}},
	}

	res := resolveReach(element, bindings)
	if res.resolved.FailureDomain != "" {
		t.Fatalf("resolved failure domain = %q, want none before it is kept", res.resolved.FailureDomain)
	}
	res.keepFailureDomain(previous)
	if got := res.resolved.FailureDomain; got != "rack-9" {
		t.Errorf("failure domain = %q, want rack-9", got)
	}
	if !slices.Contains(res.resolved.Bindings, "c") {
		t.Errorf("bindings = %v, want the previous source c", res.resolved.Bindings)
	}
	if len(res.conflicts) != 1 || res.conflicts[0].field != "failureDomain" {
		t.Errorf("conflicts = %v, want the failure domain conflict still reported", res.conflicts)
	}
	if got := res.readyCondition(1); got.Reason != cometv1alpha1.ReasonBindingConflict || got.Status != metav1.ConditionFalse {
		t.Errorf("Ready = %s/%s, want False/BindingConflict", got.Status, got.Reason)
	}
	// Keeping the domain does not make the element a member of anything else.
	domain := failureDomain(&cometv1alpha1.NetworkElement{
		Spec:   element.Spec,
		Status: cometv1alpha1.NetworkElementStatus{Resolved: res.resolved},
	})
	if want := (domainKey{"rack-9", "site-a"}); domain != want {
		t.Errorf("failureDomain() = %v, want %v", domain, want)
	}

	t.Run("no conflict over the domain", func(t *testing.T) {
		res := resolveReach(element, []cometv1alpha1.NetworkElementBinding{testBinding("a", setsDomain)})
		res.keepFailureDomain(previous)
		if got := res.resolved.FailureDomain; got != "rack-2" {
			t.Errorf("failure domain = %q, want rack-2 from the binding", got)
		}
	})
	t.Run("nothing to keep", func(t *testing.T) {
		res := resolveReach(element, bindings)
		res.keepFailureDomain(nil)
		res.keepFailureDomain(&cometv1alpha1.ResolvedReach{})
		if got := res.resolved.FailureDomain; got != "" {
			t.Errorf("failure domain = %q, want none", got)
		}
	})
}

// A restore at one member of a pair is blocked while the other's epoch is in
// flight, also after the other's two bindings conflict over its failure
// domain.
func TestRestoreBlockedAfterDomainConflict(t *testing.T) {
	rack := domainKey{"rack-1", "site-a"}
	partner := member("element-2")
	partner.element.Spec.Site = "site-a"
	partner.element.Status.Resolved.FailureDomain = "rack-1"
	partner.commit(partner.revision)
	partner.deployment.Spec.ActivationEpoch = 5
	reportStage(partner.deployment, cometv1alpha1.ActivationStageApplied)

	conflict := resolveReach(partner.element, []cometv1alpha1.NetworkElementBinding{
		testBinding("a", func(s *cometv1alpha1.NetworkElementBindingSpec) { s.FailureDomain = "rack-2" }),
		testBinding("b", func(s *cometv1alpha1.NetworkElementBindingSpec) { s.FailureDomain = "rack-3" }),
	})
	conflict.keepFailureDomain(partner.element.Status.Resolved)
	partner.element.Status.Resolved = conflict.resolved

	if got := failureDomain(partner.element); got != rack {
		t.Fatalf("failureDomain() = %v, want %v", got, rack)
	}
	why := restoreBlocked("element-1", rack, testPolicy(), map[domainKey]bool{}, []cometv1alpha1.NetworkElement{*partner.element},
		map[string]*cometv1alpha1.ConfigDeployment{"element-2": partner.deployment},
		map[string]*cometv1alpha1.Enrollment{"element-2": partner.enrollment})
	if !strings.Contains(why, "element-2") {
		t.Errorf("blocked = %q, want the partner named as holding the domain", why)
	}
}
