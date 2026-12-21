// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"fmt"
	"net/netip"
	"slices"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/pkg/declaration"
)

// outcome is what a check gives a condition.
type outcome struct {
	status          metav1.ConditionStatus
	reason, message string
}

// managedElement is what checkOutOfBand reads. A *gnmi.Session is one.
type managedElement interface {
	RemoteAddr() netip.Addr
	InterfaceAddresses(ctx context.Context) ([]gnmi.InterfaceAddress, error)
	NetworkInstances(ctx context.Context, named []string) ([]gnmi.NetworkInstance, error)
	Redact(text string) string
}

// checkOutOfBand reports whether the element is managed out of band: every
// interface that holds the address the session is connected to is at or under
// one of the platform's never-owned paths, and in a network instance. So is
// every network instance that holds it, and none is the default one. comet
// could otherwise cut its own session off with a change it makes.
//
// It reads the element each time, so it can run again before an activation.
// An error means that the element could not be read. Its text and the
// outcome's are fit for a status.
func checkOutOfBand(ctx context.Context, session managedElement, neverOwnedPaths []string) (outcome, error) {
	never := parsePaths(neverOwnedPaths)
	if len(never) == 0 {
		return inBand("the platform has no neverOwnedPaths, so comet could own the management interface"), nil
	}

	remote := session.RemoteAddr()
	addresses, err := session.InterfaceAddresses(ctx)
	if err != nil {
		return outcome{}, err
	}
	holders := slices.DeleteFunc(addresses, func(a gnmi.InterfaceAddress) bool { return a.Address != remote })
	if !remote.IsValid() || len(holders) == 0 {
		return outcome{metav1.ConditionFalse, cometv1alpha1.ReasonManagementAddressNotFound,
			fmt.Sprintf("no interface of the element holds the session's address %s", remote)}, nil
	}

	instances, err := session.NetworkInstances(ctx, namedInstances(never))
	if err != nil {
		return outcome{}, err
	}
	for _, holder := range holders {
		path := &gpb.Path{Elem: []*gpb.PathElem{{Name: "interfaces"}, {Name: "interface", Key: map[string]string{"name": holder.Interface}}}}
		if !slices.ContainsFunc(never, func(p *gpb.Path) bool { return declaration.Under(path, p) }) {
			return inBand("the session's address %s is on interface %q, which is under none of the platform's neverOwnedPaths",
				remote, session.Redact(holder.Interface)), nil
		}

		found := false
		for i := range instances {
			if !instances[i].Holds(holder) {
				continue
			}
			found = true
			if instances[i].Default {
				return inBand("the session's address %s is on interface %q in the default network instance %q",
					remote, session.Redact(holder.Interface), session.Redact(instances[i].Name)), nil
			}
			path := &gpb.Path{Elem: []*gpb.PathElem{{Name: "network-instances"}, {Name: "network-instance", Key: map[string]string{"name": instances[i].Name}}}}
			if !slices.ContainsFunc(never, func(p *gpb.Path) bool { return declaration.Under(path, p) }) {
				return inBand("the session's address %s is on interface %q in network instance %q, which is under none of the platform's neverOwnedPaths",
					remote, session.Redact(holder.Interface), session.Redact(instances[i].Name)), nil
			}
		}
		if !found {
			return inBand("the session's address %s is on interface %q, which the element reports in no network instance",
				remote, session.Redact(holder.Interface)), nil
		}
	}

	return outcome{metav1.ConditionTrue, cometv1alpha1.ReasonManagementOutOfBand,
		fmt.Sprintf("the session's address %s is on interface %q, which is never owned, as is its network instance",
			remote, session.Redact(holders[0].Interface))}, nil
}

func inBand(format string, args ...any) outcome {
	return outcome{metav1.ConditionFalse, cometv1alpha1.ReasonInBandManagement, fmt.Sprintf(format, args...)}
}

// parsePaths parses the paths and skips one that does not parse, which so
// protects nothing.
func parsePaths(paths []string) []*gpb.Path {
	var out []*gpb.Path
	for _, s := range paths {
		if p, err := declaration.ParsePath(s); err == nil {
			out = append(out, p)
		}
	}

	return out
}

// namedInstances returns the network instances the paths name.
func namedInstances(paths []*gpb.Path) []string {
	var out []string
	for _, p := range paths {
		if len(p.GetElem()) < 2 || declaration.ElemName(p.GetElem()[1].GetName()) != "network-instance" {
			continue
		}
		if name := p.GetElem()[1].GetKey()["name"]; name != "" && name != "*" {
			out = append(out, name)
		}
	}

	return out
}
