// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"errors"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// referenceCase is one kind of reference. The target is named "target", both
// as an object and, for an Interface, as spec.name.
type referenceCase struct {
	field  string
	from   cometv1alpha1.IntentObject
	target cometv1alpha1.IntentObject
}

func referenceCases() []referenceCase {
	type (
		families = []cometv1alpha1.BGPFamilySettings
		term     = cometv1alpha1.PolicyTerm
	)
	ref := &cometv1alpha1.LocalObjectRef{Name: "target"}
	port := ptr.To[cometv1alpha1.InterfaceName]("target")
	transport := &cometv1alpha1.BGPTransport{LocalAddress: ptr.To("target")}
	policy := func(t term) *cometv1alpha1.PolicyDefinition {
		return &cometv1alpha1.PolicyDefinition{Spec: cometv1alpha1.PolicyDefinitionSpec{Terms: []term{t}}}
	}
	// A set of the type its reference needs, so the case does not also
	// contradict.
	standardSet := &cometv1alpha1.CommunitySet{Spec: cometv1alpha1.CommunitySetSpec{Type: cometv1alpha1.CommunitySetTypeStandard}}
	largeSet := &cometv1alpha1.CommunitySet{Spec: cometv1alpha1.CommunitySetSpec{Type: cometv1alpha1.CommunitySetTypeLarge}}

	return []referenceCase{
		{"spec.peerGroupRef", &cometv1alpha1.BGPNeighbor{Spec: cometv1alpha1.BGPNeighborSpec{PeerGroupRef: ref}}, &cometv1alpha1.BGPPeerGroup{}},
		{"spec.interface", &cometv1alpha1.BGPNeighbor{Spec: cometv1alpha1.BGPNeighborSpec{Interface: port}}, &cometv1alpha1.Interface{}},
		{"spec.transport.localAddress", &cometv1alpha1.BGPNeighbor{Spec: cometv1alpha1.BGPNeighborSpec{Transport: transport}}, &cometv1alpha1.Interface{}},
		{"spec.familySettings[0].importPolicyRef", &cometv1alpha1.BGPNeighbor{Spec: cometv1alpha1.BGPNeighborSpec{FamilySettings: families{{ImportPolicyRef: ref}}}}, &cometv1alpha1.PolicyDefinition{}},
		{"spec.familySettings[0].exportPolicyRef", &cometv1alpha1.BGPNeighbor{Spec: cometv1alpha1.BGPNeighborSpec{FamilySettings: families{{ExportPolicyRef: ref}}}}, &cometv1alpha1.PolicyDefinition{}},
		{"spec.transport.localAddress", &cometv1alpha1.BGPPeerGroup{Spec: cometv1alpha1.BGPPeerGroupSpec{Transport: transport}}, &cometv1alpha1.Interface{}},
		{"spec.addressFamilies[0].importPolicyRef", &cometv1alpha1.BGPPeerGroup{Spec: cometv1alpha1.BGPPeerGroupSpec{AddressFamilies: families{{ImportPolicyRef: ref}}}}, &cometv1alpha1.PolicyDefinition{}},
		{"spec.addressFamilies[0].exportPolicyRef", &cometv1alpha1.BGPPeerGroup{Spec: cometv1alpha1.BGPPeerGroupSpec{AddressFamilies: families{{ExportPolicyRef: ref}}}}, &cometv1alpha1.PolicyDefinition{}},
		{"spec.policyRef", &cometv1alpha1.BGPNetwork{Spec: cometv1alpha1.BGPNetworkSpec{PolicyRef: ref}}, &cometv1alpha1.PolicyDefinition{}},
		{"spec.terms[0].match.prefixSetRef", policy(term{Match: cometv1alpha1.PolicyMatch{PrefixSetRef: ref}}), &cometv1alpha1.PrefixSet{}},
		{"spec.terms[0].match.communitySetRef", policy(term{Match: cometv1alpha1.PolicyMatch{CommunitySetRef: ref}}), standardSet},
		{"spec.terms[0].match.largeCommunitySetRef", policy(term{Match: cometv1alpha1.PolicyMatch{LargeCommunitySetRef: ref}}), largeSet},
		{"spec.terms[0].set.deleteCommunitySetRef", policy(term{Set: &cometv1alpha1.PolicySetActions{DeleteCommunitySetRef: ref}}), standardSet},
		{"spec.terms[0].set.deleteLargeCommunitySetRef", policy(term{Set: &cometv1alpha1.PolicySetActions{DeleteLargeCommunitySetRef: ref}}), largeSet},
		{"spec.sviInterfaceRef", &cometv1alpha1.VLAN{Spec: cometv1alpha1.VLANSpec{SVIInterfaceRef: ref}}, &cometv1alpha1.Interface{}},
		{"spec.aggregate.members[0]", &cometv1alpha1.Interface{Spec: cometv1alpha1.InterfaceSpec{Name: "bond0", Aggregate: &cometv1alpha1.InterfaceAggregate{Members: []cometv1alpha1.InterfaceName{*port}}}}, &cometv1alpha1.Interface{}},
		{"spec.subinterface.parent", &cometv1alpha1.Interface{Spec: cometv1alpha1.InterfaceSpec{Name: "eth0.10", Subinterface: &cometv1alpha1.InterfaceSubinterface{Parent: *port}}}, &cometv1alpha1.Interface{}},
		{"spec.interface", &cometv1alpha1.StaticRoute{Spec: cometv1alpha1.StaticRouteSpec{Interface: port}}, &cometv1alpha1.Interface{}},
	}
}

func kindOf(obj any) string { return reflect.TypeOf(obj).Elem().Name() }

// onElement puts obj on the element, with a name of its own.
func onElement(obj cometv1alpha1.IntentObject, element, name string) {
	obj.SetNamespace("comet-system")
	obj.SetName(name)
	reflect.ValueOf(obj).Elem().FieldByName("Spec").FieldByName("NetworkElementRef").
		Set(reflect.ValueOf(cometv1alpha1.NetworkElementRef{Name: element}))
	if i, ok := obj.(*cometv1alpha1.Interface); ok && i.Spec.Name == "" {
		i.Spec.Name = cometv1alpha1.InterfaceName(name)
	}
}

// TestReferences resolves one object of each kind of reference, with its
// target on the same element, missing, and on another element.
func TestReferences(t *testing.T) {
	var coverage []string
	for _, kind := range cometv1alpha1.IntentKinds() {
		coverage = append(coverage, kindOf(kind)+".spec")
	}
	for _, tc := range referenceCases() {
		kind := kindOf(tc.from)
		t.Run(kind+" "+tc.field, func(t *testing.T) {
			for name, target := range map[string]string{"same element": "element-1", "missing": "", "another element": "element-2"} {
				from, ok := tc.from.DeepCopyObject().(cometv1alpha1.IntentObject)
				if !ok {
					t.Fatal("not an intent object")
				}
				onElement(from, "element-1", "referrer")
				objects := []client.Object{from}
				if target != "" {
					to, ok := tc.target.DeepCopyObject().(cometv1alpha1.IntentObject)
					if !ok {
						t.Fatal("not an intent object")
					}
					onElement(to, target, "target")
					objects = append(objects, to)
				}
				element := readyElement()
				platform := testPlatform("router-os-1")
				platform.Namespace = element.Namespace
				platform.Status.Declaration = testDeclaration(coverage...)
				r := fakeReconciler(append(objects, element, platform)...)

				_, err := r.build(t.Context(), element)
				if target == "element-1" {
					if err != nil {
						t.Errorf("%s: %v", name, err)
					}

					continue
				}
				var unresolved *unresolvedError
				if !errors.As(err, &unresolved) || unresolved.reason != cometv1alpha1.ReasonReferenceNotFound {
					t.Errorf("%s: error = %v, want ReferenceNotFound", name, err)

					continue
				}
				for _, want := range []string{kind + "/referrer " + tc.field + ":", kindOf(tc.target), "target"} {
					if !strings.Contains(unresolved.message, want) {
						t.Errorf("%s: message %q does not contain %q", name, unresolved.message, want)
					}
				}
			}
		})
	}
}

// TestLocalAddressIsNotAReference checks that an address is not looked up as
// an interface.
func TestLocalAddressIsNotAReference(t *testing.T) {
	for _, address := range []string{"192.0.2.1", "2001:db8::1"} {
		n := testNeighbor("")
		n.Spec.Transport = &cometv1alpha1.BGPTransport{LocalAddress: &address}
		if got := danglingReferences([]intentItem{{"BGPNeighbor", n}}); len(got) != 0 {
			t.Errorf("localAddress %s: %v, want no reference", address, got)
		}
	}
}

// TestEveryReferenceIsChecked fails when an intent kind gains a field that
// names an object or an interface and TestReferences has no case for it.
func TestEveryReferenceIsChecked(t *testing.T) {
	index := regexp.MustCompile(`\[\d+\]`)
	var checked []string
	for _, tc := range referenceCases() {
		checked = append(checked, kindOf(tc.from)+"."+index.ReplaceAllString(tc.field, ""))
	}
	for _, kind := range cometv1alpha1.IntentKinds() {
		spec, _ := reflect.TypeOf(kind).Elem().FieldByName("Spec")
		for _, field := range referenceFields(kindOf(kind)+".spec", spec.Type) {
			// An interface's own name is not a reference.
			if field != "Interface.spec.name" && !slices.Contains(checked, field) {
				t.Errorf("no reference case for %s", field)
			}
		}
	}
}

func referenceFields(path string, typ reflect.Type) []string {
	for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice {
		typ = typ.Elem()
	}
	switch typ {
	case reflect.TypeFor[cometv1alpha1.LocalObjectRef](), reflect.TypeFor[cometv1alpha1.InterfaceName]():
		return []string{path}
	case reflect.TypeFor[metav1.Duration]():
		return nil
	}
	if typ.Kind() != reflect.Struct {
		return nil
	}
	var out []string
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		out = append(out, referenceFields(path+"."+name, typ.Field(i).Type)...)
	}

	return out
}
