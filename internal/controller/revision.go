// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/revisions"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

const (
	// revisionDigits are the digits of the activation dependency digest in a
	// revision's name, after the element's name and a hyphen. comet-agent
	// checks names by the same rule.
	revisionDigits = revisions.NameDigits

	// maxRevisionBytes bounds a revision's JSON. etcd refuses a request over
	// 1.5 MiB by default, with an error the API server passes on without a
	// reason.
	maxRevisionBytes = 1 << 20

	// maxRevisionObjects is the schema's bound on spec.inputs.
	maxRevisionObjects = 4096
)

func revisionTarget(element *cometv1alpha1.NetworkElement) cometv1alpha1.RevisionTarget {
	return cometv1alpha1.RevisionTarget{Name: element.Name, UID: string(element.UID), Serial: element.Spec.Serial}
}

func revisionPlatform(platform *cometv1alpha1.Platform) cometv1alpha1.RevisionPlatform {
	return cometv1alpha1.RevisionPlatform{Name: platform.Name, UID: string(platform.UID), SemanticsVersion: platform.Spec.SemanticsVersion}
}

// buildRevision returns the revision of element on platform that holds items.
// The order of items does not change it.
func buildRevision(element *cometv1alpha1.NetworkElement, platform *cometv1alpha1.Platform, items []intentItem) (*cometv1alpha1.ConfigRevision, error) {
	items = slices.Clone(items)
	slices.SortFunc(items, compareItems)

	config := cometv1alpha1.RevisionConfiguration{Resources: []cometv1alpha1.RevisionResource{}}
	var inputs []cometv1alpha1.RevisionInput
	for _, item := range items {
		raw, err := specJSON(item.obj)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", item, err)
		}
		spec, err := providerv1alpha1.Canonicalize(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", item, err)
		}
		config.Resources = append(config.Resources, cometv1alpha1.RevisionResource{
			APIVersion: cometv1alpha1.GroupVersion.String(),
			Kind:       item.kind,
			Name:       item.obj.GetName(),
			Spec:       runtime.RawExtension{Raw: spec},
		})
		inputs = append(inputs, cometv1alpha1.RevisionInput{
			Kind:       item.kind,
			Name:       item.obj.GetName(),
			UID:        string(item.obj.GetUID()),
			Generation: item.obj.GetGeneration(),
			Digest:     hexDigest(spec),
		})
	}
	configuration, err := providerv1alpha1.CanonicalJSON(config)
	if err != nil {
		return nil, fmt.Errorf("encode configuration: %w", err)
	}

	spec := cometv1alpha1.ConfigRevisionSpec{
		Target:          revisionTarget(element),
		Platform:        revisionPlatform(platform),
		Configuration:   runtime.RawExtension{Raw: configuration},
		Inputs:          inputs,
		SemanticsDigest: hexDigest(configuration),
	}
	identity, err := providerv1alpha1.CanonicalJSON(struct {
		Target          cometv1alpha1.RevisionTarget   `json:"target"`
		Platform        cometv1alpha1.RevisionPlatform `json:"platform"`
		SemanticsDigest string                         `json:"semanticsDigest"`
	}{spec.Target, spec.Platform, spec.SemanticsDigest})
	if err != nil {
		return nil, fmt.Errorf("encode revision identity: %w", err)
	}
	spec.ActivationDependencyDigest = hexDigest(identity)

	return &cometv1alpha1.ConfigRevision{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: element.Namespace,
			Name:      element.Name + "-" + spec.ActivationDependencyDigest[:revisionDigits],
			Labels:    map[string]string{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByCometController},
		},
		Spec: spec,
	}, nil
}

// compareItems orders intent by kind, then name.
func compareItems(a, b intentItem) int {
	return cmp.Or(strings.Compare(a.kind, b.kind), strings.Compare(a.obj.GetName(), b.obj.GetName()))
}

// revisionElement is the name of the element a revision is for, from the
// revision's name. The schema ties the two, so a revision's metadata is
// enough to find its element.
func revisionElement(revision string) string {
	return revision[:max(0, len(revision)-revisionDigits-1)]
}

// revisionTooLarge says why rev cannot be stored, or returns "".
func revisionTooLarge(rev *cometv1alpha1.ConfigRevision) (string, error) {
	raw, err := json.Marshal(rev)
	if err != nil {
		return "", fmt.Errorf("encode revision: %w", err)
	}
	if len(raw) <= maxRevisionBytes && len(rev.Spec.Inputs) <= maxRevisionObjects {
		return "", nil
	}

	var config cometv1alpha1.RevisionConfiguration
	if err := json.Unmarshal(rev.Spec.Configuration.Raw, &config); err != nil {
		return "", fmt.Errorf("decode configuration: %w", err)
	}
	slices.SortStableFunc(config.Resources, func(a, b cometv1alpha1.RevisionResource) int {
		return cmp.Compare(len(b.Spec.Raw), len(a.Spec.Raw))
	})
	var largest []string
	for _, r := range config.Resources[:min(3, len(config.Resources))] {
		largest = append(largest, fmt.Sprintf("%s/%s (%d bytes)", r.Kind, r.Name, len(r.Spec.Raw)))
	}

	return fmt.Sprintf("the revision would hold %d objects in %d bytes, and the limits are %d objects and %d bytes; the largest are %s",
		len(config.Resources), len(raw), maxRevisionObjects, maxRevisionBytes, strings.Join(largest, ", ")), nil
}

// sameRevision reports whether stored holds what want does. It computes the
// digest of the stored configuration again, because nothing else ties the
// two. Inputs may differ: they are not part of a revision's identity.
func sameRevision(stored, want *cometv1alpha1.ConfigRevision) bool {
	configuration, err := providerv1alpha1.Canonicalize(stored.Spec.Configuration.Raw)

	return err == nil &&
		stored.Spec.Target == want.Spec.Target &&
		stored.Spec.Platform == want.Spec.Platform &&
		stored.Spec.ActivationDependencyDigest == want.Spec.ActivationDependencyDigest &&
		stored.Spec.SemanticsDigest == want.Spec.SemanticsDigest &&
		hexDigest(configuration) == want.Spec.SemanticsDigest
}

func hexDigest(b []byte) string {
	sum := sha256.Sum256(b)

	return hex.EncodeToString(sum[:])
}
