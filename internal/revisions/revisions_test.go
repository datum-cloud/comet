// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package revisions

import (
	"encoding/json"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

func revisionWith(t *testing.T, resources ...cometv1alpha1.RevisionResource) *cometv1alpha1.ConfigRevision {
	t.Helper()
	raw, err := json.Marshal(cometv1alpha1.RevisionConfiguration{Resources: resources})
	if err != nil {
		t.Fatal(err)
	}

	return &cometv1alpha1.ConfigRevision{Spec: cometv1alpha1.ConfigRevisionSpec{Configuration: runtime.RawExtension{Raw: raw}}}
}

func resource(kind, name, spec string) cometv1alpha1.RevisionResource {
	return cometv1alpha1.RevisionResource{Kind: kind, Name: name, Spec: runtime.RawExtension{Raw: []byte(spec)}}
}

func TestOriginatedWithin(t *testing.T) {
	revision := revisionWith(t,
		resource("Interface", "eth1", `{"name":"eth1"}`),
		resource("BGPNetwork", "v4", `{"prefixes":["192.0.2.0/25","198.51.100.0/24"]}`),
		resource("BGPNetwork", "v6", `{"prefixes":["2001:db8:1::/48"]}`),
	)
	for _, tc := range []struct {
		name     string
		prefixes []string
		want     string
	}{
		{"none revoked", nil, ""},
		{"the same prefix", []string{"198.51.100.0/24"}, "198.51.100.0/24"},
		{"inside a broader one", []string{"192.0.2.0/24"}, "192.0.2.0/25"},
		{"a narrower one does not cover it", []string{"192.0.2.0/26"}, ""},
		{"a revoked prefix with host bits", []string{"192.0.2.1/24"}, "192.0.2.0/25"},
		{"another family", []string{"2001:db8::/32"}, "2001:db8:1::/48"},
		{"unrelated", []string{"203.0.113.0/24", "2001:db8:2::/48"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := OriginatedWithin(revision, tc.prefixes)
			if err != nil || got != tc.want {
				t.Errorf("OriginatedWithin(%v) = %q, %v, want %q", tc.prefixes, got, err, tc.want)
			}
		})
	}
}

func TestOriginatedWithinRefuses(t *testing.T) {
	if _, err := OriginatedWithin(revisionWith(t), []string{"not a prefix"}); err == nil {
		t.Error("a revoked entry that is no prefix gave no error")
	}
	bad := revisionWith(t, resource("BGPNetwork", "bad", `{"prefixes":["192.0.2.0"]}`))
	if _, err := OriginatedWithin(bad, []string{"192.0.2.0/24"}); err == nil {
		t.Error("an originated entry that is no prefix gave no error")
	}
	broken := &cometv1alpha1.ConfigRevision{Spec: cometv1alpha1.ConfigRevisionSpec{Configuration: runtime.RawExtension{Raw: []byte("{")}}}
	if _, err := OriginatedWithin(broken, []string{"192.0.2.0/24"}); err == nil {
		t.Error("a configuration that does not decode gave no error")
	}
}

func TestSpecs(t *testing.T) {
	revision := revisionWith(t,
		resource("BGPNeighbor", "b", `{"address":"192.0.2.2"}`),
		resource("Interface", "eth1", `{"name":"eth1"}`),
		resource("BGPNeighbor", "a", `{"address":"fe80::1","interface":"eth1"}`),
	)
	neighbors, err := Specs[cometv1alpha1.BGPNeighborSpec](revision, "BGPNeighbor")
	if err != nil {
		t.Fatal(err)
	}
	if len(neighbors) != 2 || neighbors[0].Name != "b" || neighbors[1].Spec.Address != "fe80::1" ||
		neighbors[1].Spec.Interface == nil || *neighbors[1].Spec.Interface != "eth1" {
		t.Errorf("Specs = %+v, want b and a in the revision's order", neighbors)
	}
}
