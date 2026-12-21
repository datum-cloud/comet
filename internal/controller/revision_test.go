// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// revisionInputs is what a revision is built from, for a test to change.
type revisionInputs struct {
	element   *cometv1alpha1.NetworkElement
	platform  *cometv1alpha1.Platform
	neighbor  *cometv1alpha1.BGPNeighbor
	iface     *cometv1alpha1.Interface
	prefixSet *cometv1alpha1.PrefixSet
}

func testRevisionInputs() *revisionInputs {
	in := &revisionInputs{
		element: &cometv1alpha1.NetworkElement{
			ObjectMeta: metav1.ObjectMeta{Namespace: "comet-system", Name: "element-1", UID: "element-uid", Generation: 1},
			Spec:       cometv1alpha1.NetworkElementSpec{Site: "site-a", Serial: "SN0001"},
		},
		platform: testPlatform("router-os-1"),
		neighbor: testNeighbor("comet-system"),
		iface: &cometv1alpha1.Interface{
			ObjectMeta: metav1.ObjectMeta{Name: "uplink", UID: "interface-uid", Generation: 2},
			Spec: cometv1alpha1.InterfaceSpec{
				NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: "element-1"},
				Name:              "eth0", Type: "Ethernet", AdminState: "Up", Description: "to <spine> & back", MTU: ptr.To[int32](9000),
			},
		},
		prefixSet: &cometv1alpha1.PrefixSet{
			ObjectMeta: metav1.ObjectMeta{Name: "a-set", UID: "set-uid", Generation: 1},
			Spec: cometv1alpha1.PrefixSetSpec{
				NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: "element-1"},
				Mode:              "IPv4",
				Prefixes:          []cometv1alpha1.PrefixSetEntry{{Prefix: "198.51.100.0/24"}},
			},
		},
	}
	in.platform.UID = "platform-uid"
	in.neighbor.UID = "neighbor-uid"
	in.neighbor.Generation = 1

	return in
}

func (in *revisionInputs) items() []intentItem {
	return []intentItem{{"BGPNeighbor", in.neighbor}, {"Interface", in.iface}, {"PrefixSet", in.prefixSet}}
}

func (in *revisionInputs) build(t *testing.T) *cometv1alpha1.ConfigRevision {
	t.Helper()
	rev, err := buildRevision(in.element, in.platform, in.items())
	if err != nil {
		t.Fatal(err)
	}

	return rev
}

// TestBuildRevisionGolden pins the encoding. A change here gives every
// element a new revision.
func TestBuildRevisionGolden(t *testing.T) {
	in := testRevisionInputs()
	rev := in.build(t)

	const wantConfig = `{"resources":[` +
		`{"apiVersion":"comet.datumapis.com/v1alpha1","kind":"BGPNeighbor","name":"element-1-peer","spec":{"address":"192.0.2.1","addressFamilies":[{"afi":"ipv4","safi":"unicast"}],"networkElementRef":{"name":"element-1"},"peerASN":64501}},` +
		`{"apiVersion":"comet.datumapis.com/v1alpha1","kind":"Interface","name":"uplink","spec":{"adminState":"Up","description":"to <spine> & back","mtu":9000,"name":"eth0","networkElementRef":{"name":"element-1"},"type":"Ethernet"}},` +
		`{"apiVersion":"comet.datumapis.com/v1alpha1","kind":"PrefixSet","name":"a-set","spec":{"mode":"IPv4","networkElementRef":{"name":"element-1"},"prefixes":[{"prefix":"198.51.100.0/24"}]}}]}`
	if got := string(rev.Spec.Configuration.Raw); got != wantConfig {
		t.Errorf("configuration\n got %s\nwant %s", got, wantConfig)
	}
	semantics := hexDigest([]byte(wantConfig))
	if rev.Spec.SemanticsDigest != semantics {
		t.Errorf("semanticsDigest = %s, want the configuration's, %s", rev.Spec.SemanticsDigest, semantics)
	}
	identity := `{"platform":{"name":"router-os-1","semanticsVersion":"1.0.0","uid":"platform-uid"},"semanticsDigest":"` + semantics +
		`","target":{"name":"element-1","serial":"SN0001","uid":"element-uid"}}`
	if want := hexDigest([]byte(identity)); rev.Spec.ActivationDependencyDigest != want {
		t.Errorf("activationDependencyDigest = %s, want %s", rev.Spec.ActivationDependencyDigest, want)
	}
	if want := "element-1-" + rev.Spec.ActivationDependencyDigest[:10]; rev.Name != want || rev.Namespace != "comet-system" {
		t.Errorf("revision is %s/%s, want comet-system/%s", rev.Namespace, rev.Name, want)
	}
	if got := revisionElement(rev.Name); got != "element-1" {
		t.Errorf("revisionElement = %q, want element-1", got)
	}

	want := cometv1alpha1.RevisionInput{
		Kind: "Interface", Name: "uplink", UID: "interface-uid", Generation: 2,
		Digest: hexDigest([]byte(`{"adminState":"Up","description":"to <spine> & back","mtu":9000,"name":"eth0","networkElementRef":{"name":"element-1"},"type":"Ethernet"}`)),
	}
	if len(rev.Spec.Inputs) != 3 || rev.Spec.Inputs[1] != want {
		t.Errorf("inputs = %+v, want three, the second %+v", rev.Spec.Inputs, want)
	}
}

func TestBuildRevisionOrder(t *testing.T) {
	in := testRevisionInputs()
	want := in.build(t)
	items := in.items()
	for _, order := range [][3]int{{0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {2, 1, 0}} {
		got, err := buildRevision(in.element, in.platform, []intentItem{items[order[0]], items[order[1]], items[order[2]]})
		if err != nil {
			t.Fatal(err)
		}
		if got.Name != want.Name || got.Spec.ActivationDependencyDigest != want.Spec.ActivationDependencyDigest {
			t.Errorf("order %v gives %s, want %s", order, got.Name, want.Name)
		}
	}
}

func TestBuildRevisionDigestChanges(t *testing.T) {
	seen := map[string]string{testRevisionInputs().build(t).Spec.ActivationDependencyDigest: "unchanged"}
	for name, mutate := range map[string]func(*revisionInputs){
		"a leaf":               func(in *revisionInputs) { in.neighbor.Spec.PeerASN++ },
		"an object's name":     func(in *revisionInputs) { in.iface.Name = "uplink-2" },
		"the element's name":   func(in *revisionInputs) { in.element.Name = "element-2" },
		"the element's UID":    func(in *revisionInputs) { in.element.UID = "other" },
		"the element's serial": func(in *revisionInputs) { in.element.Spec.Serial = "SN0002" },
		"the platform's name":  func(in *revisionInputs) { in.platform.Name = "router-os-2" },
		"the platform's UID":   func(in *revisionInputs) { in.platform.UID = "other" },
		"the semantics version": func(in *revisionInputs) {
			in.platform.Spec.SemanticsVersion = "1.0.1"
		},
	} {
		in := testRevisionInputs()
		mutate(in)
		digest := in.build(t).Spec.ActivationDependencyDigest
		if other, ok := seen[digest]; ok {
			t.Errorf("changing %s gives the same digest as %s", name, other)
		}
		seen[digest] = name
	}
}

func TestBuildRevisionIgnoresMetadataAndStatus(t *testing.T) {
	want := testRevisionInputs().build(t)
	for name, mutate := range map[string]func(cometv1alpha1.IntentObject){
		"label":      func(o cometv1alpha1.IntentObject) { o.SetLabels(map[string]string{"example.com/team": "network"}) },
		"annotation": func(o cometv1alpha1.IntentObject) { o.SetAnnotations(map[string]string{"example.com/note": "x"}) },
		"generation": func(o cometv1alpha1.IntentObject) { o.SetGeneration(9) },
		"status": func(o cometv1alpha1.IntentObject) {
			*o.GetIntentStatus() = cometv1alpha1.IntentStatus{ObservedGeneration: 4, Conditions: []metav1.Condition{{Type: "Covered"}}}
		},
	} {
		in := testRevisionInputs()
		for _, item := range in.items() {
			mutate(item.obj)
		}
		got := in.build(t)
		if got.Name != want.Name || string(got.Spec.Configuration.Raw) != string(want.Spec.Configuration.Raw) {
			t.Errorf("a changed %s gives %s, want %s", name, got.Name, want.Name)
		}
	}
}

func TestRevisionTooLarge(t *testing.T) {
	in := testRevisionInputs()
	if message, err := revisionTooLarge(in.build(t)); message != "" || err != nil {
		t.Errorf("a small revision: %q, %v", message, err)
	}

	in.iface.Spec.Description = strings.Repeat("x", maxRevisionBytes)
	message, err := revisionTooLarge(in.build(t))
	if err != nil || !strings.Contains(message, "the largest are Interface/uplink (") {
		t.Errorf("over the size limit: %q, %v; want the interface named first", message, err)
	}

	rev := testRevisionInputs().build(t)
	rev.Spec.Inputs = slices.Repeat(rev.Spec.Inputs[:1], maxRevisionObjects+1)
	if message, err := revisionTooLarge(rev); message == "" || err != nil {
		t.Errorf("over the object limit: %q, %v; want a message", message, err)
	}
}

func TestSameRevision(t *testing.T) {
	want := testRevisionInputs().build(t)
	stored := want.DeepCopy()
	stored.Spec.Inputs[0].Generation = 7
	// The API server returns the same document in another layout.
	var doc any
	if err := json.Unmarshal(want.Spec.Configuration.Raw, &doc); err != nil {
		t.Fatal(err)
	}
	indented, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	stored.Spec.Configuration.Raw = indented
	if !sameRevision(stored, want) {
		t.Error("a revision with other inputs and layout is not the same")
	}

	for name, mutate := range map[string]func(*cometv1alpha1.ConfigRevisionSpec){
		"target":            func(s *cometv1alpha1.ConfigRevisionSpec) { s.Target.UID = "other" },
		"platform":          func(s *cometv1alpha1.ConfigRevisionSpec) { s.Platform.UID = "other" },
		"semantics digest":  func(s *cometv1alpha1.ConfigRevisionSpec) { s.SemanticsDigest = hexDigest(nil) },
		"dependency digest": func(s *cometv1alpha1.ConfigRevisionSpec) { s.ActivationDependencyDigest = hexDigest(nil) },
		"configuration": func(s *cometv1alpha1.ConfigRevisionSpec) {
			s.Configuration = runtime.RawExtension{Raw: []byte(`{"resources":[]}`)}
		},
	} {
		stored := want.DeepCopy()
		mutate(&stored.Spec)
		if sameRevision(stored, want) {
			t.Errorf("a revision with another %s is the same", name)
		}
	}
}
