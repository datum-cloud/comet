// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// The bounds on a release's recorded membership. Domains are disjoint, so 1024
// names keep status.domains far below the size limit of an object.
const (
	maxDomainMembers  = 32
	maxReleaseMembers = 1024
)

// failureDomain returns the element's resolved failure domain, or "" for an
// element that is a domain of its own.
func failureDomain(element *cometv1alpha1.NetworkElement) string {
	if element == nil || element.Status.Resolved == nil {
		return ""
	}

	return element.Status.Resolved.FailureDomain
}

// domainMembers returns, for each named failure domain that a target's element
// is a member of, the names of its members in name order. The members are the
// domain's Active elements, enrolled or not. A Decommissioning or Retired
// element takes no new activation, so it is no member, and a release that
// targets it fails that target's checks.
func domainMembers(release *cometv1alpha1.ReleaseAuthorization, elements []cometv1alpha1.NetworkElement) map[string][]string {
	byDomain := map[string][]string{}
	byName := map[string]string{}
	for i := range elements {
		e := &elements[i]
		domain := failureDomain(e)
		if domain != "" && cmp.Or(e.Spec.Lifecycle, cometv1alpha1.LifecycleActive) == cometv1alpha1.LifecycleActive {
			byName[e.Name] = domain
			byDomain[domain] = append(byDomain[domain], e.Name)
		}
	}
	members := map[string][]string{}
	for _, target := range release.Spec.Deployments {
		if domain := byName[target.Deployment]; domain != "" {
			members[domain] = sortedSet(byDomain[domain])
		}
	}

	return members
}

// checkDomainSizes returns a targetError if a domain has more members than
// status can record.
func checkDomainSizes(members map[string][]string) error {
	total := 0
	for _, domain := range slices.Sorted(maps.Keys(members)) {
		n := len(members[domain])
		if n > maxDomainMembers {
			return &targetError{cometv1alpha1.ReleaseReasonDomainTooLarge,
				fmt.Sprintf("failure domain %s has %d members, and a release can take at most %d", domain, n, maxDomainMembers)}
		}
		total += n
	}
	if total > maxReleaseMembers {
		return &targetError{cometv1alpha1.ReleaseReasonDomainTooLarge,
			fmt.Sprintf("the release's failure domains have %d members, and a release can take at most %d", total, maxReleaseMembers)}
	}

	return nil
}

// recordDomains returns the status of each domain before it starts, in name
// order.
func recordDomains(members map[string][]string) []cometv1alpha1.DomainStatus {
	var domains []cometv1alpha1.DomainStatus
	for _, name := range slices.Sorted(maps.Keys(members)) {
		domains = append(domains, cometv1alpha1.DomainStatus{Name: name, Phase: cometv1alpha1.DomainPhasePending, Members: members[name]})
	}

	return domains
}

// membershipChange returns a targetError naming a domain that has not started
// and whose members differ from the recorded ones, or a domain that a target
// joined since. A domain that has started keeps its members.
func membershipChange(recorded []cometv1alpha1.DomainStatus, live map[string][]string) error {
	list := func(names []string) string { return cmp.Or(joinCapped(names), "none") }
	changed := func(domain string, was, is []string) error {
		return &targetError{cometv1alpha1.ReleaseReasonMembershipChanged,
			fmt.Sprintf("failure domain %s has members %s, and had %s when the release was first seen; cut a new release for its current members",
				domain, list(is), list(was))}
	}
	for _, domain := range recorded {
		if is := live[domain.Name]; domain.Phase == cometv1alpha1.DomainPhasePending && !slices.Equal(is, domain.Members) {
			return changed(domain.Name, domain.Members, is)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(live)) {
		if !slices.ContainsFunc(recorded, func(d cometv1alpha1.DomainStatus) bool { return d.Name == name }) {
			return changed(name, nil, live[name])
		}
	}

	return nil
}

// notTargeted returns a targetError for the first member of a recorded domain
// that the release does not target.
func notTargeted(release *cometv1alpha1.ReleaseAuthorization) error {
	targets := targetsByName(release)
	for _, domain := range release.Status.Domains {
		for _, member := range domain.Members {
			if targets[member] == nil {
				return &targetError{cometv1alpha1.ReleaseReasonMemberNotTargeted,
					fmt.Sprintf("element %s of failure domain %s is not a target; a release names every member of a domain it changes, with its committed revision if it does not change there",
						member, domain.Name)}
			}
		}
	}

	return nil
}

func targetsByName(release *cometv1alpha1.ReleaseAuthorization) map[string]*cometv1alpha1.ReleaseTarget {
	targets := make(map[string]*cometv1alpha1.ReleaseTarget, len(release.Spec.Deployments))
	for i := range release.Spec.Deployments {
		targets[release.Spec.Deployments[i].Deployment] = &release.Spec.Deployments[i]
	}

	return targets
}

// inDomain reports whether a recorded domain of the release has the target as
// a member. Such a target is promoted only with its domain.
func inDomain(release *cometv1alpha1.ReleaseAuthorization, target string) bool {
	return domainOf(release, target) != nil
}

func domainOf(release *cometv1alpha1.ReleaseAuthorization, member string) *cometv1alpha1.DomainStatus {
	for i := range release.Status.Domains {
		if slices.Contains(release.Status.Domains[i].Members, member) {
			return &release.Status.Domains[i]
		}
	}

	return nil
}

// memberPhase is where one member of a failure domain stands under a release.
type memberPhase int

const (
	// memberWaiting has not been promoted under the release.
	memberWaiting memberPhase = iota

	// memberActivating has its forward epoch in flight, recovery included.
	memberActivating

	// memberCommitted has the release's revision committed.
	memberCommitted

	// memberSuperseded committed the revision of an emergency withdrawal that
	// started after the release, so it is not on the release's revision.
	memberSuperseded

	// memberFailed ended its forward epoch without a commit, and its element
	// is on its recovery target or untouched.
	memberFailed

	// memberLost is on no confirmed revision: its epoch left it Degraded or
	// ended when it left Managed, or its deployment is gone or recreated.
	memberLost

	// memberReturning has its return to the previous revision in flight.
	memberReturning

	// memberReturned committed its previous revision again.
	memberReturned

	// memberReturnFailed did not commit its previous revision.
	memberReturnFailed
)

// memberPhaseOf reads a member's phase from its deployment, which is nil if
// there is none. A promotion under the release that is not of the target's
// revision is a return.
func memberPhaseOf(d *cometv1alpha1.ConfigDeployment, release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget,
	authorizations []cometv1alpha1.ReleaseAuthorization) memberPhase {
	if d == nil || string(d.UID) != target.DeploymentUID {
		return memberLost
	}
	if !promotedUnder(d, release) {
		switch stateOf(d, release, target, authorizations) {
		case targetCommitted:
			return memberCommitted
		case targetSuperseded:
			return memberSuperseded
		default:
			return memberWaiting
		}
	}
	outcome := activeOutcome(d)
	if activeRevision(d) != target.Revision || d.Spec.ActivationDependencyDigest != target.ActivationDependencyDigest {
		switch {
		case outcome == epochCommitted:
			return memberReturned
		case outcome.inFlight():
			return memberReturning
		default:
			return memberReturnFailed
		}
	}
	switch outcome {
	case epochCommitted:
		return memberCommitted
	case epochActivating, epochRecovering:
		return memberActivating
	case epochRefused, epochRecovered:
		return memberFailed
	default:
		return memberLost
	}
}

// returnTarget returns the target that takes a member which committed under
// the release back to its previous revision: the recovery target of its
// committed epoch. It returns nil if that epoch had none, and the member
// cannot be returned.
func returnTarget(d *cometv1alpha1.ConfigDeployment, target *cometv1alpha1.ReleaseTarget) *cometv1alpha1.ReleaseTarget {
	r := d.Spec.Recovery
	if r == nil || r.TargetRevisionRef == nil {
		return nil
	}

	return &cometv1alpha1.ReleaseTarget{
		Deployment: target.Deployment, DeploymentUID: target.DeploymentUID,
		Revision: r.TargetRevisionRef.Name, ActivationDependencyDigest: r.TargetDependencyDigest,
	}
}

// returnRevision names the revision a running Release wants on a member of a
// failure domain that it is returning, or "".
func returnRevision(d *cometv1alpha1.ConfigDeployment, release *cometv1alpha1.ReleaseAuthorization) string {
	domain := domainOf(release, d.Name)
	if withdraws(release) || domain == nil || domain.Phase != cometv1alpha1.DomainPhaseInProgress || !returns(domain) || !promotedUnder(d, release) {
		return ""
	}
	target := targetsByName(release)[d.Name]
	if target == nil || target.DeploymentUID != string(d.UID) {
		return ""
	}
	if activeRevision(d) != target.Revision {
		return activeRevision(d)
	}
	if back := returnTarget(d, target); back != nil && activeOutcome(d) == epochCommitted {
		return back.Revision
	}

	return ""
}

// returns reports whether a domain returns the members that committed. A
// domain does once a failure is recorded, except a domain of one that another
// target's failure stopped: its member is all of it, so it keeps what it
// committed.
func returns(domain *cometv1alpha1.DomainStatus) bool {
	return domain.FailedMember != "" && (len(domain.Members) > 1 || slices.Contains(domain.Members, domain.FailedMember))
}

// inProgressDomain returns the release's domain in progress, or nil.
func inProgressDomain(release *cometv1alpha1.ReleaseAuthorization) *cometv1alpha1.DomainStatus {
	for i := range release.Status.Domains {
		if release.Status.Domains[i].Phase == cometv1alpha1.DomainPhaseInProgress {
			return &release.Status.Domains[i]
		}
	}

	return nil
}

// unhealthy reports whether the agent reports that a committed revision lost
// its health, or that the element is Degraded, for the deployment as it is now.
// A lost session or subscription is not a loss of health: the agent then
// reports another reason, and the domain waits.
func unhealthy(d *cometv1alpha1.ConfigDeployment) bool {
	ready := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionReady)
	if ready != nil && ready.ObservedGeneration == d.Generation && ready.Status == metav1.ConditionFalse && ready.Reason == cometv1alpha1.DeploymentReasonUnhealthy {
		return true
	}
	degraded := meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionDegraded)

	return degraded != nil && degraded.ObservedGeneration == d.Generation && degraded.Status == metav1.ConditionTrue
}

// healthy reports whether a member can take part in a domain that starts.
func healthy(d *cometv1alpha1.ConfigDeployment) bool {
	if unhealthy(d) {
		return false
	}

	return d.Spec.ActivationEpoch == 0 || activeOutcome(d) != epochDegraded
}

// notReady returns the reason and message why a member of a domain that is to
// start cannot take the change yet, or "".
func notReady(release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget, objects *targetObjects,
	authorizations []cometv1alpha1.ReleaseAuthorization) (reason, message string) {
	d, e := objects.deployment, objects.enrollment
	domainWaits := cometv1alpha1.ReleaseReasonWaitingForDomain
	switch phase := memberPhaseOf(d, release, target, authorizations); {
	case objects.element == nil || !meta.IsStatusConditionTrue(objects.element.Status.Conditions, cometv1alpha1.NetworkElementReady):
		return domainWaits, fmt.Sprintf("network element %s is not Ready", target.Deployment)
	case d.Spec.Paused || e != nil && e.Spec.Paused:
		return domainWaits, fmt.Sprintf("deployment %s is paused", d.Name)
	case !healthy(d):
		return domainWaits, fmt.Sprintf("deployment %s is not healthy", d.Name)
	case phase == memberWaiting:
		if why := awaitingStaging(d, target); why != "" {
			return cometv1alpha1.ReleaseReasonWaitingForStaging, why
		}
	}

	return "", ""
}

// policyConflict names the rollout policies that the enrollments of a domain's
// members name, if they are more than one, or returns "".
func policyConflict(enrollments []*cometv1alpha1.Enrollment) string {
	var names []string
	for _, e := range enrollments {
		if e != nil && e.DeletionTimestamp.IsZero() {
			names = append(names, e.Spec.RolloutPolicyRef.Name)
		}
	}
	if names = sortedSet(names); len(names) > 1 {
		return strings.Join(names, ", ")
	}

	return ""
}

// domainInProgress returns a running Release that has the deployment's failure
// domain in progress, returns included, and the domain's name. An emergency
// withdrawal promotes nothing there until the domain finishes.
func domainInProgress(deployment string, authorizations []cometv1alpha1.ReleaseAuthorization) (*cometv1alpha1.ReleaseAuthorization, string) {
	for i := range authorizations {
		a := &authorizations[i]
		if withdraws(a) || !running(a) {
			continue
		}
		if domain := domainOf(a, deployment); domain != nil && domain.Phase == cometv1alpha1.DomainPhaseInProgress {
			return a, domain.Name
		}
	}

	return nil, ""
}

// split reports whether a domain of the release is Split, which leaves
// recovery to a person.
func split(release *cometv1alpha1.ReleaseAuthorization) bool {
	return slices.ContainsFunc(release.Status.Domains, func(d cometv1alpha1.DomainStatus) bool { return d.Phase == cometv1alpha1.DomainPhaseSplit })
}
