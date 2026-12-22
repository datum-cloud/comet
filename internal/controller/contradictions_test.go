// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"errors"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

func seconds(s int) *metav1.Duration {
	return &metav1.Duration{Duration: time.Duration(s) * time.Second}
}

// timers are a keepalive and a hold time in seconds; 0 leaves one unset and
// -1 sets it to zero.
type timers struct{ keepalive, hold int }

func (tm timers) durations() (keepalive, hold *metav1.Duration) {
	set := func(s int) *metav1.Duration {
		switch s {
		case 0:
			return nil
		case -1:
			return seconds(0)
		}

		return seconds(s)
	}

	return set(tm.keepalive), set(tm.hold)
}

// inPeerGroup is a neighbor in group "spines" and that group, with the
// timers each sets.
func inPeerGroup(neighbor, group timers) []intentItem {
	n := &cometv1alpha1.BGPNeighbor{
		ObjectMeta: metav1.ObjectMeta{Name: "peer"},
		Spec:       cometv1alpha1.BGPNeighborSpec{PeerGroupRef: &cometv1alpha1.LocalObjectRef{Name: "spines"}},
	}
	n.Spec.KeepaliveTime, n.Spec.HoldTime = neighbor.durations()
	g := &cometv1alpha1.BGPPeerGroup{ObjectMeta: metav1.ObjectMeta{Name: "spines"}}
	g.Spec.KeepaliveTime, g.Spec.HoldTime = group.durations()

	return []intentItem{{"BGPNeighbor", n}, {"BGPPeerGroup", g}}
}

func namedInterface(name, ifName string) intentItem {
	return intentItem{"Interface", &cometv1alpha1.Interface{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       cometv1alpha1.InterfaceSpec{Name: cometv1alpha1.InterfaceName(ifName)},
	}}
}

func numberedVLAN(name string, id cometv1alpha1.VLANID) intentItem {
	return intentItem{"VLAN", &cometv1alpha1.VLAN{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       cometv1alpha1.VLANSpec{VLANID: id},
	}}
}

// policyUsing is a policy whose one term names CommunitySet "target" in the
// field that term sets, and that set, of type typ.
func policyUsing(term cometv1alpha1.PolicyTerm, typ cometv1alpha1.CommunitySetType) []intentItem {
	return []intentItem{
		{"CommunitySet", &cometv1alpha1.CommunitySet{
			ObjectMeta: metav1.ObjectMeta{Name: "target"},
			Spec:       cometv1alpha1.CommunitySetSpec{Type: typ, Entries: []string{"64500:1"}},
		}},
		{"PolicyDefinition", &cometv1alpha1.PolicyDefinition{
			ObjectMeta: metav1.ObjectMeta{Name: "policy"},
			Spec:       cometv1alpha1.PolicyDefinitionSpec{Terms: []cometv1alpha1.PolicyTerm{term}},
		}},
	}
}

func TestContradictions(t *testing.T) {
	const (
		standard = cometv1alpha1.CommunitySetTypeStandard
		large    = cometv1alpha1.CommunitySetTypeLarge
	)
	ref := &cometv1alpha1.LocalObjectRef{Name: "target"}
	matchStandard := cometv1alpha1.PolicyTerm{Match: cometv1alpha1.PolicyMatch{CommunitySetRef: ref}}
	matchLarge := cometv1alpha1.PolicyTerm{Match: cometv1alpha1.PolicyMatch{LargeCommunitySetRef: ref}}
	deleteStandard := cometv1alpha1.PolicyTerm{Set: &cometv1alpha1.PolicySetActions{DeleteCommunitySetRef: ref}}
	deleteLarge := cometv1alpha1.PolicyTerm{Set: &cometv1alpha1.PolicySetActions{DeleteLargeCommunitySetRef: ref}}

	for _, tc := range []struct {
		name  string
		items []intentItem
		// want holds, for each message expected, strings it contains.
		want [][]string
	}{
		{
			name:  "keepalive on the neighbor, hold time on the group",
			items: inPeerGroup(timers{keepalive: 90}, timers{hold: 60}),
			want:  [][]string{{"BGPNeighbor/peer spec.keepaliveTime 1m30s from BGPNeighbor/peer", "spec.holdTime 1m0s from BGPPeerGroup/spines"}},
		},
		{
			name:  "keepalive on the group, hold time on the neighbor",
			items: inPeerGroup(timers{hold: 60}, timers{keepalive: 90}),
			want:  [][]string{{"BGPNeighbor/peer spec.keepaliveTime 1m30s from BGPPeerGroup/spines", "spec.holdTime 1m0s from BGPNeighbor/peer"}},
		},
		{
			name:  "keepalive equal to the inherited hold time",
			items: inPeerGroup(timers{keepalive: 60}, timers{hold: 60}),
			want:  [][]string{{"BGPNeighbor/peer", "BGPPeerGroup/spines"}},
		},
		{
			name:  "neighbor's hold time overrides the group's",
			items: inPeerGroup(timers{hold: 30}, timers{keepalive: 40, hold: 120}),
			want:  [][]string{{"spec.keepaliveTime 40s from BGPPeerGroup/spines", "spec.holdTime 30s from BGPNeighbor/peer"}},
		},
		{
			name:  "keepalive less than the inherited hold time",
			items: inPeerGroup(timers{keepalive: 59}, timers{hold: 60}),
		},
		{
			name:  "neighbor's keepalive overrides the group's",
			items: inPeerGroup(timers{keepalive: 20}, timers{keepalive: 90, hold: 60}),
		},
		{
			name:  "inherited hold time of zero",
			items: inPeerGroup(timers{keepalive: 90}, timers{hold: -1}),
		},
		{
			name:  "keepalive unset on both",
			items: inPeerGroup(timers{}, timers{hold: 60}),
		},
		{
			name:  "hold time unset on both",
			items: inPeerGroup(timers{keepalive: 90}, timers{}),
		},
		{
			name: "neighbor in no peer group",
			items: []intentItem{
				{"BGPNeighbor", &cometv1alpha1.BGPNeighbor{ObjectMeta: metav1.ObjectMeta{Name: "peer"}, Spec: cometv1alpha1.BGPNeighborSpec{KeepaliveTime: seconds(90)}}},
				inPeerGroup(timers{}, timers{hold: 60})[1],
			},
		},
		{
			name:  "two interfaces with one name",
			items: []intentItem{namedInterface("a", "eth0"), namedInterface("b", "eth0"), namedInterface("c", "eth1")},
			want:  [][]string{{"Interface/a, Interface/b have the same spec.name eth0"}},
		},
		{
			name:  "three interfaces with one name",
			items: []intentItem{namedInterface("a", "eth0"), namedInterface("b", "eth0"), namedInterface("c", "eth0")},
			want:  [][]string{{"Interface/a, Interface/b, Interface/c have the same spec.name eth0"}},
		},
		{
			name:  "interfaces with different names",
			items: []intentItem{namedInterface("a", "eth0"), namedInterface("b", "eth0.10")},
		},
		{
			name:  "two VLANs with one ID",
			items: []intentItem{numberedVLAN("a", 100), numberedVLAN("b", 100)},
			want:  [][]string{{"VLAN/a, VLAN/b have the same spec.vlanID 100"}},
		},
		{
			name:  "VLANs with different IDs",
			items: []intentItem{numberedVLAN("a", 100), numberedVLAN("b", 101)},
		},
		{
			name:  "match.communitySetRef to a large set",
			items: policyUsing(matchStandard, large),
			want:  [][]string{{"PolicyDefinition/policy spec.terms[0].match.communitySetRef: CommunitySet/target has spec.type large, want standard"}},
		},
		{name: "match.communitySetRef to a standard set", items: policyUsing(matchStandard, standard)},
		{
			name:  "match.largeCommunitySetRef to a standard set",
			items: policyUsing(matchLarge, standard),
			want:  [][]string{{"PolicyDefinition/policy spec.terms[0].match.largeCommunitySetRef: CommunitySet/target has spec.type standard, want large"}},
		},
		{name: "match.largeCommunitySetRef to a large set", items: policyUsing(matchLarge, large)},
		{
			name:  "set.deleteCommunitySetRef to a large set",
			items: policyUsing(deleteStandard, large),
			want:  [][]string{{"PolicyDefinition/policy spec.terms[0].set.deleteCommunitySetRef: CommunitySet/target has spec.type large, want standard"}},
		},
		{name: "set.deleteCommunitySetRef to a standard set", items: policyUsing(deleteStandard, standard)},
		{
			name:  "set.deleteLargeCommunitySetRef to a standard set",
			items: policyUsing(deleteLarge, standard),
			want:  [][]string{{"PolicyDefinition/policy spec.terms[0].set.deleteLargeCommunitySetRef: CommunitySet/target has spec.type standard, want large"}},
		},
		{name: "set.deleteLargeCommunitySetRef to a large set", items: policyUsing(deleteLarge, large)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := contradictions(tc.items)
			if len(got) != len(tc.want) {
				t.Fatalf("contradictions = %q, want %d", got, len(tc.want))
			}
			for i, parts := range tc.want {
				for _, part := range parts {
					if !strings.Contains(got[i], part) {
						t.Errorf("message %q does not contain %q", got[i], part)
					}
				}
			}
		})
	}
}

// TestContradictionsPerElement checks that objects on two elements do not
// contradict each other, and that build reports those on one element.
func TestContradictionsPerElement(t *testing.T) {
	for name, other := range map[string]string{"another element": "element-2", "same element": "element-1"} {
		t.Run(name, func(t *testing.T) {
			var objects []client.Object
			for i, element := range []string{"element-1", other} {
				suffix := []string{"-a", "-b"}[i]
				iface := &cometv1alpha1.Interface{Spec: cometv1alpha1.InterfaceSpec{Name: "eth0"}}
				onElement(iface, element, element+suffix)
				vlan := &cometv1alpha1.VLAN{Spec: cometv1alpha1.VLANSpec{VLANID: 100}}
				onElement(vlan, element, element+suffix)
				objects = append(objects, iface, vlan)
			}
			element := readyElement()
			platform := testPlatform("router-os-1")
			platform.Namespace = element.Namespace
			platform.Status.Declaration = testDeclaration("Interface.spec", "VLAN.spec")
			r := fakeReconciler(append(objects, element, platform)...)

			_, err := r.build(t.Context(), element)
			if other == "element-2" {
				if err != nil {
					t.Errorf("build: %v, want no error", err)
				}

				return
			}
			var unresolved *unresolvedError
			if !errors.As(err, &unresolved) || unresolved.reason != cometv1alpha1.ReasonIntentContradiction {
				t.Fatalf("build: %v, want IntentContradiction", err)
			}
			for _, want := range []string{
				"Interface/element-1-a, Interface/element-1-b have the same spec.name eth0",
				"VLAN/element-1-a, VLAN/element-1-b have the same spec.vlanID 100",
			} {
				if !strings.Contains(unresolved.message, want) {
					t.Errorf("message %q does not contain %q", unresolved.message, want)
				}
			}
		})
	}
}
