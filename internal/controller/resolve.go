// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"fmt"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// reachField is one value that is resolved on its own. The values an element
// or a binding supplies are held in a ResolvedReach, so one set of accessors
// reads both and writes the result.
type reachField struct {
	name     string
	optional bool
	// bindingWins makes a binding win over the element's own value.
	bindingWins bool
	isSet       func(*cometv1alpha1.ResolvedReach) bool
	copy        func(dst, src *cometv1alpha1.ResolvedReach)
	// inventory, when set, returns the value the Fleet sync derived for the
	// field, or nil. It ranks below a binding.
	inventory func(*cometv1alpha1.NetworkElementSpec) *cometv1alpha1.ResolvedReach
}

const gnmiPortField = "gnmi.port"

// failureDomainField names the failure domain in sources and conflicts.
const failureDomainField = "failureDomain"

// reachFields are the resolved values, in the order status and messages list
// them.
var reachFields = []reachField{
	{
		name:  "role",
		isSet: func(r *cometv1alpha1.ResolvedReach) bool { return r.Role != "" },
		copy:  func(dst, src *cometv1alpha1.ResolvedReach) { dst.Role = src.Role },
	},
	{
		name:  "platformRef",
		isSet: func(r *cometv1alpha1.ResolvedReach) bool { return r.PlatformRef != nil },
		copy:  func(dst, src *cometv1alpha1.ResolvedReach) { dst.PlatformRef = src.PlatformRef.DeepCopy() },
		inventory: func(s *cometv1alpha1.NetworkElementSpec) *cometv1alpha1.ResolvedReach {
			if s.PlatformRef == nil {
				return nil
			}

			return &cometv1alpha1.ResolvedReach{ElementReach: cometv1alpha1.ElementReach{PlatformRef: s.PlatformRef}}
		},
	},
	gnmiField("gnmi.addresses", false,
		func(g *cometv1alpha1.GNMIReach) bool { return len(g.Addresses) > 0 },
		func(dst, src *cometv1alpha1.GNMIReach) { dst.Addresses = slices.Clone(src.Addresses) }),
	gnmiField(gnmiPortField, false,
		func(g *cometv1alpha1.GNMIReach) bool { return g.Port != 0 },
		func(dst, src *cometv1alpha1.GNMIReach) { dst.Port = src.Port }),
	gnmiField("gnmi.tlsServerName", true,
		func(g *cometv1alpha1.GNMIReach) bool { return g.TLSServerName != "" },
		func(dst, src *cometv1alpha1.GNMIReach) { dst.TLSServerName = src.TLSServerName }),
	gnmiField("gnmi.caBundleRef", false,
		func(g *cometv1alpha1.GNMIReach) bool { return g.CABundleRef != nil },
		func(dst, src *cometv1alpha1.GNMIReach) { dst.CABundleRef = src.CABundleRef.DeepCopy() }),
	{
		name:  "credentialsRef",
		isSet: func(r *cometv1alpha1.ResolvedReach) bool { return r.CredentialsRef != nil },
		copy:  func(dst, src *cometv1alpha1.ResolvedReach) { dst.CredentialsRef = src.CredentialsRef.DeepCopy() },
	},
	{
		name: failureDomainField,
		// The Fleet sync writes the rack to the element's spec, and a binding
		// overrides it where the rack is not the right set.
		bindingWins: true,
		isSet:       func(r *cometv1alpha1.ResolvedReach) bool { return r.FailureDomain != "" },
		copy:        func(dst, src *cometv1alpha1.ResolvedReach) { dst.FailureDomain = src.FailureDomain },
	},
}

// gnmiField is a reachField inside gnmi, which may be nil on either side.
func gnmiField(name string, optional bool, isSet func(*cometv1alpha1.GNMIReach) bool, set func(dst, src *cometv1alpha1.GNMIReach)) reachField {
	return reachField{
		name:     name,
		optional: optional,
		isSet:    func(r *cometv1alpha1.ResolvedReach) bool { return r.GNMI != nil && isSet(r.GNMI) },
		copy: func(dst, src *cometv1alpha1.ResolvedReach) {
			if dst.GNMI == nil {
				dst.GNMI = &cometv1alpha1.GNMIReach{}
			}
			set(dst.GNMI, src.GNMI)
		},
	}
}

// fieldConflict is a field that several bindings supply for one element.
type fieldConflict struct {
	field    string
	bindings []string
}

// resolution is what an element's spec and bindings resolve to.
type resolution struct {
	resolved  *cometv1alpha1.ResolvedReach
	conflicts []fieldConflict
	missing   []string
}

// resolveReach resolves element's effective reach and failure domain from its
// spec and the bindings that select it, by the rules in
// docs/design.md#network-element. The order of bindings does not change the
// result.
func resolveReach(element *cometv1alpha1.NetworkElement, bindings []cometv1alpha1.NetworkElementBinding) resolution {
	spec := &cometv1alpha1.ResolvedReach{FailureDomain: element.Spec.FailureDomain}
	if element.Spec.Reach != nil {
		spec.ElementReach = *element.Spec.Reach
	}

	res := resolution{resolved: &cometv1alpha1.ResolvedReach{}}
	out := res.resolved
	for _, f := range reachFields {
		var from *cometv1alpha1.ResolvedReach
		var suppliers []string
		for i := range bindings {
			supplied := &cometv1alpha1.ResolvedReach{
				ElementReach:  bindings[i].Spec.ElementReach,
				FailureDomain: bindings[i].Spec.FailureDomain,
			}
			if f.isSet(supplied) {
				from = supplied
				suppliers = append(suppliers, bindings[i].Name)
			}
		}

		inSpec := f.isSet(spec)
		switch {
		case inSpec && (!f.bindingWins || len(suppliers) == 0):
			f.copy(out, spec)
			out.Sources = append(out.Sources, cometv1alpha1.ResolvedFieldSource{Field: f.name, Source: cometv1alpha1.ResolvedSourceSpec})
		case len(suppliers) > 1:
			slices.Sort(suppliers)
			res.conflicts = append(res.conflicts, fieldConflict{field: f.name, bindings: suppliers})
		case len(suppliers) == 1:
			f.copy(out, from)
			out.Sources = append(out.Sources, cometv1alpha1.ResolvedFieldSource{Field: f.name, Source: cometv1alpha1.ResolvedSourceBinding, Binding: suppliers[0]})
			out.Bindings = append(out.Bindings, suppliers[0])
		case f.inventory != nil && f.inventory(&element.Spec) != nil:
			f.copy(out, f.inventory(&element.Spec))
			out.Sources = append(out.Sources, cometv1alpha1.ResolvedFieldSource{Field: f.name, Source: cometv1alpha1.ResolvedSourceInventory})
		case f.name == gnmiPortField:
			f.copy(out, &cometv1alpha1.ResolvedReach{ElementReach: cometv1alpha1.ElementReach{
				GNMI: &cometv1alpha1.GNMIReach{Port: cometv1alpha1.DefaultGNMIPort},
			}})
			out.Sources = append(out.Sources, cometv1alpha1.ResolvedFieldSource{Field: f.name, Source: cometv1alpha1.ResolvedSourceDefault})
		case !f.optional:
			res.missing = append(res.missing, f.name)
		}
	}
	slices.Sort(out.Bindings)
	out.Bindings = slices.Compact(out.Bindings)

	return res
}

// keepFailureDomain carries the failure domain from the previously resolved
// reach, with its source, into the resolution while two bindings conflict over
// it. A failure domain that dropped out of status.resolved would take the
// element out of its domain, so a member's epoch in flight would stop holding
// the domain busy and a restore at another member could start beside it.
func (r *resolution) keepFailureDomain(previous *cometv1alpha1.ResolvedReach) {
	if previous == nil || previous.FailureDomain == "" || r.resolved.FailureDomain != "" ||
		!slices.ContainsFunc(r.conflicts, func(c fieldConflict) bool { return c.field == failureDomainField }) {
		return
	}
	r.resolved.FailureDomain = previous.FailureDomain
	for _, s := range previous.Sources {
		if s.Field != failureDomainField {
			continue
		}
		r.resolved.Sources = append(r.resolved.Sources, s)
		if s.Source == cometv1alpha1.ResolvedSourceBinding && s.Binding != "" {
			r.resolved.Bindings = append(r.resolved.Bindings, s.Binding)
			slices.Sort(r.resolved.Bindings)
			r.resolved.Bindings = slices.Compact(r.resolved.Bindings)
		}
	}
}

// readyCondition is the element's Ready condition for r. A conflict gives the
// reason even when fields are missing too, and the message names both.
func (r resolution) readyCondition(generation int64) metav1.Condition {
	c := metav1.Condition{
		Type:               cometv1alpha1.NetworkElementReady,
		Status:             metav1.ConditionTrue,
		Reason:             cometv1alpha1.ReasonResolved,
		Message:            "every required field is resolved",
		ObservedGeneration: generation,
	}

	var problems []string
	for _, conflict := range r.conflicts {
		problems = append(problems, fmt.Sprintf("%s is supplied by more than one binding: %s", conflict.field, joinCapped(conflict.bindings)))
	}
	if len(r.missing) > 0 {
		problems = append(problems, "no value for "+strings.Join(r.missing, ", "))
	}
	switch {
	case len(r.conflicts) > 0:
		c.Reason = cometv1alpha1.ReasonBindingConflict
	case len(r.missing) > 0:
		c.Reason = cometv1alpha1.ReasonFieldUnresolved
	default:
		return c
	}
	c.Status = metav1.ConditionFalse
	c.Message = strings.Join(problems, "; ")

	return c
}

// maxNamed bounds the items a message lists. A condition message holds at
// most 32768 characters. The longest here name 10 bindings of 253 characters
// for each of 8 fields, or 10 paths of 1024.
const maxNamed = 10

func joinCapped(names []string) string {
	if len(names) <= maxNamed {
		return strings.Join(names, ", ")
	}

	return fmt.Sprintf("%s and %d more", strings.Join(names[:maxNamed], ", "), len(names)-maxNamed)
}

// selects reports whether binding selects the element with this name and
// labels. The two are in the same namespace.
func selects(binding *cometv1alpha1.NetworkElementBinding, name string, elementLabels map[string]string) (bool, error) {
	if binding.Spec.Selector.LabelSelector == nil {
		return binding.Spec.Selector.Name == name, nil
	}
	selector, err := metav1.LabelSelectorAsSelector(binding.Spec.Selector.LabelSelector)
	if err != nil {
		return false, fmt.Errorf("binding %s: label selector: %w", binding.Name, err)
	}

	return selector.Matches(labels.Set(elementLabels)), nil
}
