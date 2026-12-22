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

// domainKey identifies a failure domain by its name and its site. Elements
// with one domain name at two sites are in two domains.
type domainKey struct{ name, site string }

func (k domainKey) String() string { return k.name + " at site " + k.site }

// keyOf returns the key of a recorded domain.
func keyOf(domain *cometv1alpha1.DomainStatus) domainKey {
	return domainKey{domain.Name, domain.Site}
}

// failureDomain returns the element's failure domain: its resolved failure
// domain at its site. It is the zero key for an element that is a domain of
// its own.
func failureDomain(element *cometv1alpha1.NetworkElement) domainKey {
	if element == nil || element.Status.Resolved == nil || element.Status.Resolved.FailureDomain == "" {
		return domainKey{}
	}

	return domainKey{element.Status.Resolved.FailureDomain, element.Spec.Site}
}

// domainMembers returns, for each named failure domain that a target's element
// is a member of, the names of its members in name order. The members are the
// domain's Active elements, enrolled or not. A Decommissioning or Retired
// element takes no new activation, so it is no member, and a release that
// targets it fails that target's checks.
func domainMembers(release *cometv1alpha1.ReleaseAuthorization, elements []cometv1alpha1.NetworkElement) map[domainKey][]string {
	byDomain := map[domainKey][]string{}
	byName := map[string]domainKey{}
	for i := range elements {
		e := &elements[i]
		domain := failureDomain(e)
		if domain != (domainKey{}) && cmp.Or(e.Spec.Lifecycle, cometv1alpha1.LifecycleActive) == cometv1alpha1.LifecycleActive {
			byName[e.Name] = domain
			byDomain[domain] = append(byDomain[domain], e.Name)
		}
	}
	members := map[domainKey][]string{}
	for _, target := range release.Spec.Deployments {
		if domain, ok := byName[target.Deployment]; ok {
			members[domain] = sortedSet(byDomain[domain])
		}
	}

	return members
}

// sortedKeys returns the domains in name order, and by site within a name.
func sortedKeys[V any](domains map[domainKey]V) []domainKey {
	return slices.SortedFunc(maps.Keys(domains), func(a, b domainKey) int {
		return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.site, b.site))
	})
}

// checkDomainSizes returns a targetError if a domain has more members than
// status can record.
func checkDomainSizes(members map[domainKey][]string) error {
	total := 0
	for _, domain := range sortedKeys(members) {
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
// order and by site within a name.
func recordDomains(members map[domainKey][]string) []cometv1alpha1.DomainStatus {
	var domains []cometv1alpha1.DomainStatus
	for _, key := range sortedKeys(members) {
		domains = append(domains, cometv1alpha1.DomainStatus{Name: key.name, Site: key.site, Phase: cometv1alpha1.DomainPhasePending, Members: members[key]})
	}

	return domains
}

// membershipChange returns a targetError naming a domain that has not started
// and whose members differ from the recorded ones, or a domain that a target
// joined since. A domain that has started keeps its members.
func membershipChange(recorded []cometv1alpha1.DomainStatus, live map[domainKey][]string) error {
	list := func(names []string) string { return cmp.Or(joinCapped(names), "none") }
	changed := func(domain domainKey, was, is []string) error {
		return &targetError{cometv1alpha1.ReleaseReasonMembershipChanged,
			fmt.Sprintf("failure domain %s has members %s, and had %s when the release was first seen; cut a new release for its current members",
				domain, list(is), list(was))}
	}
	for i := range recorded {
		domain := &recorded[i]
		if is := live[keyOf(domain)]; domain.Phase == cometv1alpha1.DomainPhasePending && !slices.Equal(is, domain.Members) {
			return changed(keyOf(domain), domain.Members, is)
		}
	}
	for _, key := range sortedKeys(live) {
		if !slices.ContainsFunc(recorded, func(d cometv1alpha1.DomainStatus) bool { return keyOf(&d) == key }) {
			return changed(key, nil, live[key])
		}
	}

	return nil
}

// notTargeted returns a targetError for the first member of a recorded domain
// that the release does not target.
func notTargeted(release *cometv1alpha1.ReleaseAuthorization) error {
	targets := targetsByName(release)
	for i := range release.Status.Domains {
		domain := &release.Status.Domains[i]
		for _, member := range domain.Members {
			if targets[member] == nil {
				return &targetError{cometv1alpha1.ReleaseReasonMemberNotTargeted,
					fmt.Sprintf("element %s of failure domain %s is not a target; a release names every member of a domain it changes, with its committed revision if it does not change there",
						member, keyOf(domain))}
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

// stopping reports whether the release has met a failure, after which no
// failure domain starts.
func stopping(release *cometv1alpha1.ReleaseAuthorization) bool {
	return meta.FindStatusCondition(release.Status.Conditions, cometv1alpha1.ReleaseConditionFailing) != nil ||
		slices.ContainsFunc(release.Status.Domains, func(d cometv1alpha1.DomainStatus) bool {
			return d.FailedMember != "" || d.Phase == cometv1alpha1.DomainPhaseRolledBack || d.Phase == cometv1alpha1.DomainPhaseSplit ||
				d.Phase == cometv1alpha1.DomainPhaseStopped
		})
}

// domainsInProgress returns the failure domains in progress under any
// authorization: those a running Release has InProgress, and those with a
// member whose epoch is in flight under an authorization that is not over,
// such as an emergency withdrawal. A withdrawal promotes one target at a time and
// returns none, so it holds a domain only while that target's epoch is in
// flight. The release's own domains are read from release, which may be
// newer than its copy in authorizations.
func domainsInProgress(release *cometv1alpha1.ReleaseAuthorization, authorizations []cometv1alpha1.ReleaseAuthorization,
	deployments map[string]*cometv1alpha1.ConfigDeployment, elements map[string]*cometv1alpha1.NetworkElement) map[domainKey]bool {
	busy := map[domainKey]bool{}
	releases := []*cometv1alpha1.ReleaseAuthorization{release}
	for i := range authorizations {
		if a := &authorizations[i]; a.UID != release.UID && a.Spec.Type == cometv1alpha1.ReleaseTypeRelease && running(a) {
			releases = append(releases, a)
		}
	}
	for _, a := range releases {
		for i := range a.Status.Domains {
			if d := &a.Status.Domains[i]; d.Phase == cometv1alpha1.DomainPhaseInProgress {
				busy[keyOf(d)] = true
			}
		}
	}
	// An epoch whose authorization is over holds nothing. An element with no
	// failure domain is not Ready, so it has no epoch in flight to count.
	for _, name := range inFlight(deployments, authorizations) {
		if key := failureDomain(elements[name]); key != (domainKey{}) {
			busy[key] = true
		}
	}

	return busy
}

// inProgressAt counts the domains in progress at the site.
func inProgressAt(busy map[domainKey]bool, site string) int {
	n := 0
	for key := range busy {
		if key.site == site {
			n++
		}
	}

	return n
}

// maxUnavailable is how many failure domains at one site the policy lets be
// in progress at once. Unset means the schema's default of 1.
func maxUnavailable(policy *cometv1alpha1.RolloutPolicy) int {
	return max(int(policy.Spec.MaxUnavailable), 1)
}

// busyFor leaves out of busy the members of the release's other failure
// domains in progress, which activate beside the domain's own members.
func busyFor(release *cometv1alpha1.ReleaseAuthorization, domain *cometv1alpha1.DomainStatus, busy []string) []string {
	return slices.DeleteFunc(slices.Clone(busy), func(name string) bool {
		other := domainOf(release, name)

		return other != nil && other != domain && other.Phase == cometv1alpha1.DomainPhaseInProgress
	})
}

// mustNameDomain reports whether a Release has to name the failure domain of
// a target whose staged change is of this class: when the class is at or above
// the policy's explicitFailureDomainsFrom (Disruptive if unset), and when it
// is Disruptive on an element whose platform has no commit-confirmed, whatever
// the policy says. explicitFailureDomainsFrom is at most Disruptive, so the
// second rule decides nothing that the first does not yet.
func mustNameDomain(class, from cometv1alpha1.ChangeClass, commitConfirmed bool) bool {
	from = cmp.Or(from, cometv1alpha1.ChangeClassDisruptive)

	return class.AtLeast(from) || class == cometv1alpha1.ChangeClassDisruptive && !commitConfirmed
}

// unnamedDomain returns a targetError if the target's staged change needs its
// failure domain named in a Release's spec.failureDomains, and the release
// does not name it. A name covers the domain of that name at every site. Only
// a result staged for the target's revision counts; a target that is not
// staged yet is checked again before its promotion. platform is nil if the
// element's platform does not exist.
func unnamedDomain(release *cometv1alpha1.ReleaseAuthorization, target *cometv1alpha1.ReleaseTarget, objects *targetObjects,
	policy *cometv1alpha1.RolloutPolicy, platform *cometv1alpha1.Platform) error {
	domain, d := failureDomain(objects.element), objects.deployment
	// A repair names nothing: it only takes members back to what they ran.
	if release.Spec.Type != cometv1alpha1.ReleaseTypeRelease || repairs(release) || domain == (domainKey{}) || slices.Contains(release.Spec.FailureDomains, domain.name) ||
		d == nil || awaitingStaging(d, target) != "" {
		return nil
	}
	class, from := d.Status.Staged.Class, cmp.Or(policy.Spec.ExplicitFailureDomainsFrom, cometv1alpha1.ChangeClassDisruptive)
	commitConfirmed := platform != nil && platform.Spec.CommitConfirmed
	if !mustNameDomain(class, from, commitConfirmed) {
		return nil
	}
	why := fmt.Sprintf("rollout policy %s needs the domain of every change from %s named", policy.Name, from)
	if !class.AtLeast(from) {
		why = fmt.Sprintf("platform %s has no commit-confirmed", resolvedPlatform(objects.element))
	}

	return &targetError{cometv1alpha1.ReleaseReasonFailureDomainNotNamed,
		fmt.Sprintf("failure domain %s is not named in spec.failureDomains: deployment %s has a %s change staged, and %s", domain, d.Name, class, why)}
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
func domainInProgress(deployment string, authorizations []cometv1alpha1.ReleaseAuthorization) (*cometv1alpha1.ReleaseAuthorization, domainKey) {
	for i := range authorizations {
		a := &authorizations[i]
		if withdraws(a) || !running(a) {
			continue
		}
		if domain := domainOf(a, deployment); domain != nil && domain.Phase == cometv1alpha1.DomainPhaseInProgress {
			return a, keyOf(domain)
		}
	}

	return nil, domainKey{}
}

// split reports whether a domain of the release is Split, which leaves
// recovery to a person.
func split(release *cometv1alpha1.ReleaseAuthorization) bool {
	return slices.ContainsFunc(release.Status.Domains, func(d cometv1alpha1.DomainStatus) bool { return d.Phase == cometv1alpha1.DomainPhaseSplit })
}
