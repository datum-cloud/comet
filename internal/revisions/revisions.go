// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package revisions reads the intent a ConfigRevision holds. comet-controller
// and comet-agent share it, so they cannot disagree on what a revision
// configures.
package revisions

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// NameDigits are the digits of the activation dependency digest in a
// revision's name, after the element's name and a hyphen.
const NameDigits = 10

// Name is the name of the element's revision with the activation dependency
// digest, and false for a digest too short to name one.
func Name(element, digest string) (string, bool) {
	if len(digest) < NameDigits {
		return "", false
	}

	return element + "-" + digest[:NameDigits], true
}

// Named is one object of a revision.
type Named[S any] struct {
	Name string
	Spec S
}

// Specs decodes the revision's objects of one kind, in the revision's order.
func Specs[S any](revision *cometv1alpha1.ConfigRevision, kind string) ([]Named[S], error) {
	var config cometv1alpha1.RevisionConfiguration
	if err := json.Unmarshal(revision.Spec.Configuration.Raw, &config); err != nil {
		return nil, fmt.Errorf("decode configuration of revision %s: %w", revision.Name, err)
	}
	var specs []Named[S]
	for _, resource := range config.Resources {
		if resource.Kind != kind {
			continue
		}
		s := Named[S]{Name: resource.Name}
		if err := json.Unmarshal(resource.Spec.Raw, &s.Spec); err != nil {
			return nil, fmt.Errorf("decode %s %s of revision %s: %w", kind, resource.Name, revision.Name, err)
		}
		specs = append(specs, s)
	}

	return specs, nil
}

// OriginatedWithin returns the first prefix the revision originates that is
// one of prefixes or inside one, or "". A revision originates the prefixes of
// its BGPNetworks.
func OriginatedWithin(revision *cometv1alpha1.ConfigRevision, prefixes []string) (string, error) {
	if len(prefixes) == 0 {
		return "", nil
	}
	var covers []netip.Prefix
	for _, s := range prefixes {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return "", fmt.Errorf("parse a revoked or withdrawn prefix: %w", err)
		}
		covers = append(covers, p.Masked())
	}
	networks, err := Specs[cometv1alpha1.BGPNetworkSpec](revision, "BGPNetwork")
	if err != nil {
		return "", err
	}
	for _, network := range networks {
		for _, originated := range network.Spec.Prefixes {
			p, err := netip.ParsePrefix(string(originated))
			if err != nil {
				return "", fmt.Errorf("parse a prefix of BGPNetwork %s: %w", network.Name, err)
			}
			if slices.ContainsFunc(covers, func(cover netip.Prefix) bool { return cover.Bits() <= p.Bits() && cover.Contains(p.Addr()) }) {
				return string(originated), nil
			}
		}
	}

	return "", nil
}
