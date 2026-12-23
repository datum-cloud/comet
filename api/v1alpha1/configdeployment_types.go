// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Deployment condition types the agent reports.
const (
	DeploymentConditionAccepted              = "Accepted"
	DeploymentConditionStaged                = "Staged"
	DeploymentConditionProgrammed            = "Programmed"
	DeploymentConditionReady                 = "Ready"
	DeploymentConditionDegraded              = "Degraded"
	DeploymentConditionDrifted               = "Drifted"
	DeploymentConditionRecoveryConflict      = "RecoveryConflict"
	DeploymentConditionRequiresAgentRecovery = "RequiresAgentRecovery"
)

// Deployment condition reasons the agent reports.
const (
	DeploymentReasonFailedEpoch         = "FailedEpoch"
	DeploymentReasonDigestMismatch      = "DigestMismatch"
	DeploymentReasonNoEligibleRecovery  = "NoEligibleRecovery"
	DeploymentReasonRecoveryUnverified  = "RecoveryUnverified"
	DeploymentReasonRecoveryConflict    = "RecoveryConflict"
	DeploymentReasonCommitted           = "Committed"
	DeploymentReasonWaitingForPromotion = "WaitingForPromotion"
	DeploymentReasonPromotionRefused    = "PromotionRefused"
	DeploymentReasonInBandManagement    = "InBandManagement"
	DeploymentReasonPaused              = "Paused"

	// DeploymentReasonUnhealthy is a reason of the Ready condition. Unhealthy:
	// a committed revision, past stabilization, fails the health table's
	// required peers or interfaces on a live subscription. A lost session or
	// subscription is not Unhealthy, nor is drift. The rollout manager fails a
	// failure domain whose committed member reports it.
	DeploymentReasonUnhealthy = "Unhealthy"
)

// Reasons of the Accepted condition, with WaitingForPromotion, Paused,
// InBandManagement, RecoveryConflict and the Staged reasons for the element,
// the revision and the provider above. The condition's observedGeneration is
// the generation it describes.
//
// PromotionRefused and DigestMismatch are final: the agent has raised its
// journal's high-water mark to the epoch first, so it never accepts that
// epoch. Every other reason can pass.
const (
	// DeploymentReasonAccepted means the journal holds the active epoch, which
	// the agent accepted.
	DeploymentReasonAccepted = "Accepted"

	// DeploymentReasonActivationNotSupported means this agent cannot apply a
	// revision, so it accepts no epoch.
	DeploymentReasonActivationNotSupported = "ActivationNotSupported"

	// DeploymentReasonNotManaged means the source is not Managed.
	DeploymentReasonNotManaged = "NotManaged"

	// DeploymentReasonJournalMissing means the element has no journal and the
	// deployment has been promoted, so an empty journal could accept a spent
	// epoch again. The element waits for adoption.
	DeploymentReasonJournalMissing = "JournalMissing"

	// DeploymentReasonEpochSpent means the epoch is at or below the journal's
	// high-water mark with no record of it, such as after an adoption.
	DeploymentReasonEpochSpent = "EpochSpent"

	// DeploymentReasonEpochPending means an earlier epoch has no outcome yet.
	DeploymentReasonEpochPending = "EpochPending"

	// DeploymentReasonAuthorizationKindUnsupported means the epoch runs under
	// a kind of ReleaseAuthorization that this agent cannot check, such as a
	// DriftRestore. It is not final: an agent that can check that kind may
	// still accept the epoch.
	DeploymentReasonAuthorizationKindUnsupported = "AuthorizationKindUnsupported"
)

// Reasons of the Programmed and Ready conditions, with Committed and
// FailedEpoch above. Both describe the active epoch, from its journal entry,
// and their observedGeneration is the generation the agent reported for, as
// for Accepted.
const (
	// DeploymentReasonApplying means the agent has accepted the active epoch
	// and is sending it, or is judging its health before it commits it.
	DeploymentReasonApplying = "Applying"

	// DeploymentReasonHealthCheckFailed means the active epoch was applied
	// and its health check failed inside the stabilization window, so the
	// agent did not commit it. The epoch stays Applied and recovery takes it
	// over. A committed revision that loses health later is not this reason.
	DeploymentReasonHealthCheckFailed = "HealthCheckFailed"

	// DeploymentReasonRecovered means the active epoch failed, and a read
	// confirmed that the element is back on the epoch's recovery target.
	DeploymentReasonRecovered = "Recovered"
)

// Reasons of the Degraded condition, with NoEligibleRecovery and
// RecoveryUnverified above, which also give Programmed and Ready for an epoch
// recovery left Degraded. The condition is True while the element is on no
// confirmed revision, and absent otherwise.
const (
	// DeploymentReasonCommittedMismatch means the element's owned config
	// differs from the revision committed there: its baseline was reloaded,
	// or it changed while its journal was lost or its session was down. A
	// release that reactivates the committed revision clears it, and so does
	// a drift comparison that finds the element on that revision again.
	DeploymentReasonCommittedMismatch = "CommittedMismatch"

	// DeploymentReasonNothingCommitted means the element's journal was lost
	// after the deployment was promoted on Managed, and no commit since is
	// recorded, so the agent cannot tell what the element runs.
	DeploymentReasonNothingCommitted = "NothingCommitted"
)

// Reasons of the Drifted condition. It is absent while the deployment is not
// on Managed or has nothing committed, and until the agent has compared.
const (
	// DeploymentReasonOutOfBandChange means the element's owned config
	// differs from the committed revision after a change the agent did not
	// make. status.drift holds the paths and a redacted diff.
	DeploymentReasonOutOfBandChange = "OutOfBandChange"

	// DeploymentReasonMatchesCommitted means the element's owned config
	// matches the committed revision.
	DeploymentReasonMatchesCommitted = "MatchesCommitted"
)

// Reasons of the RequiresAgentRecovery condition, with NoEligibleRecovery
// above. It is True when nothing but the agent can undo the active epoch on
// the element.
const (
	// DeploymentReasonCommitConfirmed means the agent sent the active epoch
	// with the commit-confirmed extension, so the element reverts on its own
	// if the agent does not confirm it.
	DeploymentReasonCommitConfirmed = "CommitConfirmed"

	// DeploymentReasonCommitConfirmedUnsupported means the element's Platform
	// does not declare commit-confirmed.
	DeploymentReasonCommitConfirmedUnsupported = "CommitConfirmedUnsupported"
)

// DeploymentReasonJournalBound is the reason of RecoveryConflict=False: the
// journal is bound to this deployment and this cluster.
const DeploymentReasonJournalBound = "JournalBound"

// Reasons of the Staged condition, with DeploymentReasonPaused above. The
// condition's observedGeneration is the generation it describes.
const (
	// DeploymentReasonStaged means status.staged is the current candidate's
	// comparison with the element's current config.
	DeploymentReasonStaged = "Staged"

	// DeploymentReasonBaselineSource means the source is Baseline, under
	// which the agent stages nothing.
	DeploymentReasonBaselineSource = "BaselineSource"

	// DeploymentReasonNoCandidate means the deployment names no candidate.
	DeploymentReasonNoCandidate = "NoCandidate"

	// DeploymentReasonElementNotReady means the element is missing, not
	// Ready, or not the one the deployment names.
	DeploymentReasonElementNotReady = "ElementNotReady"

	// DeploymentReasonPlatformNotSupported means the element's platform
	// cannot render for it.
	DeploymentReasonPlatformNotSupported = "PlatformNotSupported"

	// DeploymentReasonNoSession means the agent holds no verified session to
	// the element.
	DeploymentReasonNoSession = "NoSession"

	// DeploymentReasonSubscriptionPending means the agent waits for the
	// element to accept a subscription to the owned paths.
	DeploymentReasonSubscriptionPending = "SubscriptionPending"

	// DeploymentReasonSubscriptionFailed means the element refused or ended
	// the subscription. Without one, the agent would miss a change.
	DeploymentReasonSubscriptionFailed = "SubscriptionFailed"

	// DeploymentReasonRevisionNotFound means the candidate does not exist.
	DeploymentReasonRevisionNotFound = "RevisionNotFound"

	// DeploymentReasonRevisionMismatch means the candidate was made for
	// another element or platform.
	DeploymentReasonRevisionMismatch = "RevisionMismatch"

	// DeploymentReasonCompileRefused means the provider refused the
	// candidate's config.
	DeploymentReasonCompileRefused = "CompileRefused"

	// DeploymentReasonRequestRefused means the agent refused the rendered
	// request, such as one that touches a never-owned path.
	DeploymentReasonRequestRefused = "RequestRefused"

	// DeploymentReasonProviderUnavailable means the provider is not connected
	// or did not answer.
	DeploymentReasonProviderUnavailable = "ProviderUnavailable"

	// DeploymentReasonReadFailed means the element's config was not read.
	DeploymentReasonReadFailed = "ReadFailed"

	// DeploymentReasonConfigChanging means the element's config changed while
	// the agent compared it.
	DeploymentReasonConfigChanging = "ConfigChanging"
)

// StagedDiffMaxLength bounds a staged or drift diff in status. The full
// diff is available from `comet element diff`.
const StagedDiffMaxLength = 65536

// ConfigDeployment is the single activation point of one network element:
// the revision the agent stages and the revision it applies.
//
// The controller creates a deployment only for an element that has an
// Enrollment, and is the only writer of its spec. It copies source,
// sourceHandoff, paused and rebind from the element's Enrollment, and
// promotes a revision by raising the activation epoch together with the
// active revision, its digests, the release it is promoted under, the
// activation settings and the recovery target, in one update. The agent
// writes its status. It is named after the element and created at epoch
// zero.
//
// Admission checks the shape of a promotion, not that its authorization
// exists and covers this deployment, revision and digest: the rollout
// manager checks that before writing, and the agent again before applying.
//
// The agent binds its journal to the deployment's UID. The agent refuses a
// recreated deployment's UID with RecoveryConflict until spec.rebind names
// the old one. On rebind the agent binds the journal to the new UID and
// resets its high-water mark, so the new deployment's epochs start again
// from zero.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=cdep,categories=comet
// +kubebuilder:printcolumn:name="ELEMENT",type="string",JSONPath=".spec.networkElementRef.name"
// +kubebuilder:printcolumn:name="SOURCE",type="string",JSONPath=".spec.source"
// +kubebuilder:printcolumn:name="PAUSED",type="boolean",JSONPath=".spec.paused"
// +kubebuilder:printcolumn:name="ACTIVE",type="string",JSONPath=".spec.activeRevisionRef.name"
// +kubebuilder:printcolumn:name="EPOCH",type="integer",JSONPath=".spec.activationEpoch"
// +kubebuilder:printcolumn:name="APPLIED",type="string",JSONPath=".status.appliedRevision"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:validation:XValidation:rule="self.metadata.name == self.spec.networkElementRef.name",message="a deployment is named after its network element"
type ConfigDeployment struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   ConfigDeploymentSpec   `json:"spec"`
	Status ConfigDeploymentStatus `json:"status,omitempty"`
}

// ConfigDeploymentSpec is what the controller asks of the agent for one
// element.
//
// Rules that hold on every write:
// +kubebuilder:validation:XValidation:rule="has(self.activeRevisionRef) == has(self.activationDependencyDigest) && has(self.activeRevisionRef) == has(self.renderedDigest)",message="the active revision and its digests are set together"
// +kubebuilder:validation:XValidation:rule="self.activationEpoch == 0 ? !has(self.activeRevisionRef) : (has(self.activeRevisionRef) && has(self.authorizationRef) && has(self.activation))",message="an epoch above zero names the active revision, its authorization and its activation settings; epoch zero has no active revision"
// +kubebuilder:validation:XValidation:rule="!has(self.activeRevisionRef) || !has(self.activationDependencyDigest) || self.activeRevisionRef.name == self.networkElementRef.name + '-' + self.activationDependencyDigest.substring(0, 10)",message="the active revision is the element's own, named after the element and its digest"
// +kubebuilder:validation:XValidation:rule="!has(self.candidateRevisionRef) || (self.candidateRevisionRef.name.startsWith(self.networkElementRef.name + '-') && size(self.candidateRevisionRef.name) == size(self.networkElementRef.name) + 11)",message="the candidate revision is the element's own, named after the element and a digest prefix"
// +kubebuilder:validation:XValidation:rule="!has(self.recovery) || !has(self.recovery.targetRevisionRef) || !has(self.recovery.targetDependencyDigest) || self.recovery.targetRevisionRef.name == self.networkElementRef.name + '-' + self.recovery.targetDependencyDigest.substring(0, 10)",message="the recovery target is the element's own, named after the element and its digest"
// +kubebuilder:validation:XValidation:rule="!has(self.sourceHandoff) || self.source == 'Baseline'",message="sourceHandoff applies only to the Baseline source"
// +kubebuilder:validation:XValidation:rule="!has(self.recovery) || !has(self.recovery.targetRevisionRef) || !has(self.activeRevisionRef) || self.recovery.targetRevisionRef.name != self.activeRevisionRef.name",message="the recovery target is not the revision it recovers from"
// +kubebuilder:validation:XValidation:rule="!has(self.managedFromEpoch) || self.managedFromEpoch <= self.activationEpoch",message="managedFromEpoch is not above the activation epoch"
// +kubebuilder:validation:XValidation:rule="!has(self.recovery) || !has(self.recovery.revocations) || self.recovery.revocations.all(r, r.epoch <= self.activationEpoch)",message="a prefix is revoked at an epoch no later than the active one"
// Transition rules:
// +kubebuilder:validation:XValidation:rule="!has(self.recovery) || !has(self.recovery.revocations) || self.recovery.revocations.all(r, (self.activationEpoch > oldSelf.activationEpoch && r.epoch == self.activationEpoch) || (has(oldSelf.recovery) && has(oldSelf.recovery.revocations) && oldSelf.recovery.revocations.exists(o, o.prefix == r.prefix && o.epoch == r.epoch)))",message="a revocation is added or dated again only by a promotion, with its new epoch"
// +kubebuilder:validation:XValidation:rule="(has(self.managedFromEpoch) ? self.managedFromEpoch : 0) == (self.source == 'Managed' && oldSelf.source != 'Managed' ? self.activationEpoch : (has(oldSelf.managedFromEpoch) ? oldSelf.managedFromEpoch : 0))",message="managedFromEpoch is set to the activation epoch when the source becomes Managed, and changes at no other time"
// +kubebuilder:validation:XValidation:rule="oldSelf.hasValue() || (self.activationEpoch == 0 && self.source != 'Managed')",message="a deployment is created at epoch zero and not on the Managed source",optionalOldSelf=true
// +kubebuilder:validation:XValidation:rule="self.networkElementRef == oldSelf.networkElementRef",message="networkElementRef is immutable"
// +kubebuilder:validation:XValidation:rule="self.activationEpoch == oldSelf.activationEpoch || self.activationEpoch == oldSelf.activationEpoch + 1",message="activationEpoch rises by one per promotion"
// +kubebuilder:validation:XValidation:rule="self.activationEpoch != oldSelf.activationEpoch || (has(self.activeRevisionRef) ? (has(oldSelf.activeRevisionRef) && self.activeRevisionRef == oldSelf.activeRevisionRef && self.activationDependencyDigest == oldSelf.activationDependencyDigest && self.renderedDigest == oldSelf.renderedDigest) : !has(oldSelf.activeRevisionRef))",message="the active revision and its digests change only with a new epoch"
// +kubebuilder:validation:XValidation:rule="self.activationEpoch != oldSelf.activationEpoch || (has(self.authorizationRef) ? (has(oldSelf.authorizationRef) && self.authorizationRef == oldSelf.authorizationRef) : !has(oldSelf.authorizationRef))",message="authorizationRef changes only with a new epoch"
// +kubebuilder:validation:XValidation:rule="self.activationEpoch != oldSelf.activationEpoch || (has(self.releaseSequence) ? (has(oldSelf.releaseSequence) && self.releaseSequence == oldSelf.releaseSequence) : !has(oldSelf.releaseSequence))",message="releaseSequence changes only with a new epoch"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.releaseSequence) || (has(self.releaseSequence) && self.releaseSequence >= oldSelf.releaseSequence)",message="releaseSequence never falls"
// +kubebuilder:validation:XValidation:rule="self.activationEpoch != oldSelf.activationEpoch || (has(self.activation) ? (has(oldSelf.activation) && self.activation == oldSelf.activation) : !has(oldSelf.activation))",message="activation changes only with a new epoch"
// +kubebuilder:validation:XValidation:rule="self.activationEpoch != oldSelf.activationEpoch || (has(self.recovery) ? (has(oldSelf.recovery) && self.recovery == oldSelf.recovery) : !has(oldSelf.recovery))",message="recovery changes only with a new epoch"
// +kubebuilder:validation:XValidation:rule="self.activationEpoch == oldSelf.activationEpoch || (oldSelf.source == 'Managed' && self.source == 'Managed' && !(has(self.paused) && self.paused) && !(has(oldSelf.paused) && oldSelf.paused))",message="a promotion needs a deployment already on the Managed source, and not paused before or after the write"
// +kubebuilder:validation:XValidation:rule="self.activationEpoch == oldSelf.activationEpoch || !has(oldSelf.recovery) || !has(oldSelf.recovery.retired) || !oldSelf.recovery.retired",message="a retired element is not promoted after its retiring epoch"
// +kubebuilder:validation:XValidation:rule="oldSelf.source != 'Baseline' || self.source != 'Managed'",message="an element reaches Managed only through Shadow"
// +kubebuilder:validation:XValidation:rule="oldSelf.source != 'Managed' || self.source == 'Managed' || (self.source == 'Baseline' && has(self.sourceHandoff))",message="an element leaves Managed only for Baseline, naming the baseline in sourceHandoff"
// +kubebuilder:validation:XValidation:rule="self.activationEpoch > oldSelf.activationEpoch || !has(oldSelf.recovery) || !has(oldSelf.recovery.revokedPrefixes) || (has(self.recovery) && has(self.recovery.revokedPrefixes) && oldSelf.recovery.revokedPrefixes.all(p, p in self.recovery.revokedPrefixes))",message="a revoked prefix is lifted only with a new epoch"
type ConfigDeploymentSpec struct {
	// NetworkElementRef is the NetworkElement this deployment activates,
	// by name and UID.
	NetworkElementRef ObjectIdentity `json:"networkElementRef"`

	// Source is the writer of the element's owned paths, copied from the
	// element's Enrollment. An element moves from Baseline through Shadow
	// to Managed, and leaves Managed only for Baseline with sourceHandoff.
	// +kubebuilder:default=Baseline
	Source ConfigSource `json:"source,omitempty"`

	// ManagedFromEpoch is the activation epoch at which the deployment last
	// moved to the Managed source. The controller sets it in that write, and
	// the schema allows no other change. Unset means zero.
	//
	// The baseline can change the element while it is not Managed. So an
	// epoch committed at or below this one says nothing about what the
	// element runs now: it is no recovery target, and it does not make a
	// revision count as committed.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=9007199254740991
	ManagedFromEpoch int64 `json:"managedFromEpoch,omitempty"`

	// SourceHandoff names the baseline the element returns to when it
	// leaves Managed, copied from the element's Enrollment.
	// +optional
	SourceHandoff *SourceHandoff `json:"sourceHandoff,omitempty"`

	// Paused stops staging, new promotions and drift restore for this
	// element, copied from the element's Enrollment. An epoch the agent
	// already accepted runs to commit, or rolls back, through the normal
	// health checks; nothing is aborted mid-Set. A promotion and an unpause
	// are separate writes. A started release that has not promoted this
	// deployment yet fails.
	// +optional
	Paused bool `json:"paused,omitempty"`

	// Rebind lets the agent accept this deployment although its journal is
	// bound to another deployment UID, copied from the element's
	// Enrollment.
	// +optional
	Rebind *Rebind `json:"rebind,omitempty"`

	// CandidateRevisionRef is the revision the agent stages and diffs
	// without applying.
	// +optional
	CandidateRevisionRef *RolloutObjectReference `json:"candidateRevisionRef,omitempty"`

	// ActiveRevisionRef is the revision the agent applies at
	// activationEpoch.
	// +optional
	ActiveRevisionRef *RolloutObjectReference `json:"activeRevisionRef,omitempty"`

	// ActivationEpoch numbers promotions. It rises by one with each new
	// active revision, and a retry of the same revision is a new epoch.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=9007199254740991
	ActivationEpoch int64 `json:"activationEpoch"`

	// ActivationDependencyDigest is the active revision's digest, so the
	// agent never applies a revision that differs from the one promoted.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	ActivationDependencyDigest string `json:"activationDependencyDigest,omitempty"`

	// RenderedDigest is the SHA-256, in hex, of the canonical gNMI
	// SetRequest the agent rendered at staging. The agent recomputes it
	// before applying and refuses a mismatch.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	RenderedDigest string `json:"renderedDigest,omitempty"`

	// AuthorizationRef is the ReleaseAuthorization the active epoch was
	// promoted under.
	// +optional
	AuthorizationRef *ObjectIdentity `json:"authorizationRef,omitempty"`

	// ReleaseSequence is the highest sequence of a Release or an
	// EmergencyWithdrawal promoted here. Each such promotion raises it to its
	// own sequence if that is higher, and it changes at no other time. A
	// Release with a sequence at or below it cannot promote this deployment,
	// unless it made the last promotion, even once the authorization that
	// raised it is deleted. Unset means no release has promoted it.
	// +optional
	// +kubebuilder:validation:Minimum=1
	ReleaseSequence int64 `json:"releaseSequence,omitempty"`

	// Activation holds the settings the agent applies the active epoch
	// with, copied from the element's rollout policy at promotion so the
	// agent needs nothing else.
	// +optional
	Activation *ActivationSettings `json:"activation,omitempty"`

	// Recovery is what the agent may restore, and what it must never
	// restore, if this activation fails. It changes only with the epoch.
	// +optional
	Recovery *Recovery `json:"recovery,omitempty"`
}

// ActivationSettings are the rollout policy's settings for one epoch,
// resolved by the rollout manager.
type ActivationSettings struct {
	// StabilizationSeconds is how long an applied revision must stay
	// healthy before the agent commits it.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=3600
	StabilizationSeconds int32 `json:"stabilizationSeconds"`

	// ApplyTimeoutSeconds bounds one Set.
	// +kubebuilder:validation:Minimum=5
	// +kubebuilder:validation:Maximum=900
	ApplyTimeoutSeconds int32 `json:"applyTimeoutSeconds"`

	// RequiredPeers are the peer addresses that must reach Established for
	// the activation to count as healthy.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:items:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="self.all(a, isIP(a))",message="required peers are IP addresses"
	RequiredPeers []string `json:"requiredPeers,omitempty"`

	// RequiredInterfaces are the interface names that must be oper-up for
	// the activation to count as healthy.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	RequiredInterfaces []string `json:"requiredInterfaces,omitempty"`
}

// Recovery is what a failed activation may fall back to.
//
// +kubebuilder:validation:XValidation:rule="has(self.targetRevisionRef) == has(self.targetDependencyDigest)",message="a recovery target names its digest"
// +kubebuilder:validation:XValidation:rule="has(self.revocations) == has(self.revokedPrefixes) && (!has(self.revocations) || (size(self.revocations) == size(self.revokedPrefixes) && self.revocations.all(r, r.prefix in self.revokedPrefixes)))",message="each revoked prefix has one revocation, and each revocation names a revoked prefix"
type Recovery struct {
	// TargetRevisionRef is the revision the agent restores on a confirmed
	// failure of this activation. Unset means no rollback: the agent
	// reports NoEligibleRecovery.
	// +optional
	TargetRevisionRef *RolloutObjectReference `json:"targetRevisionRef,omitempty"`

	// TargetDependencyDigest is the recovery target's digest.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	TargetDependencyDigest string `json:"targetDependencyDigest,omitempty"`

	// RevokedPrefixes are prefixes no recovery target may originate. An
	// EmergencyWithdrawal adds them. Only a promotion, which raises the
	// epoch, removes one, under a Release that restores it.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="self.all(p, isCIDR(p))",message="revoked prefixes are prefixes"
	RevokedPrefixes []string `json:"revokedPrefixes,omitempty"`

	// Revocations records, for each revoked prefix, the activation epoch
	// whose promotion revoked it last. A release that restores a prefix
	// refuses to lift an entry revoked after it started, whether or not the
	// withdrawal that revoked it still exists. It lists the same prefixes as
	// revokedPrefixes, and changes only in a promotion.
	// +optional
	// +listType=map
	// +listMapKey=prefix
	// +kubebuilder:validation:MaxItems=64
	Revocations []Revocation `json:"revocations,omitempty"`

	// Retired means the element is decommissioned; no revision may be
	// restored. It is set with the element's last promotion and cannot be
	// cleared.
	// +optional
	Retired bool `json:"retired,omitempty"`
}

// Revocation is when a revoked prefix was revoked.
type Revocation struct {
	// Prefix is an entry of revokedPrefixes.
	// +kubebuilder:validation:MaxLength=43
	Prefix string `json:"prefix"`

	// Epoch is the activation epoch of the promotion that revoked the
	// prefix, or revoked it again.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=9007199254740991
	Epoch int64 `json:"epoch"`
}

// ConfigDeploymentStatus is what the agent observed, and in driftRestore what
// the controller recorded.
type ConfigDeploymentStatus struct {
	// ObservedGeneration is the spec generation that staged was computed for.
	// The agent writes both in one update. While it cannot stage, such as
	// when paused, both stay as they are.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// EffectiveSource is the source the agent is acting on. It stays Managed
	// after spec.source leaves Managed until the agent has stopped writing the
	// element: no epoch is pending in the journal and no worker holds one.
	// Empty means the agent has not reported it.
	// +optional
	EffectiveSource ConfigSource `json:"effectiveSource,omitempty"`

	// BoundDeploymentUID is the deployment UID the agent's journal is bound
	// to; a UID here other than the object's own is a RecoveryConflict.
	// +optional
	// +kubebuilder:validation:MaxLength=36
	BoundDeploymentUID string `json:"boundDeploymentUID,omitempty"`

	// ClusterID is the cluster the agent's journal is bound to.
	// +optional
	// +kubebuilder:validation:MaxLength=36
	ClusterID string `json:"clusterID,omitempty"`

	// Staged reports the candidate the agent rendered and diffed without
	// applying.
	// +optional
	Staged *StagedRevision `json:"staged,omitempty"`

	// Drift reports a change on an owned path the agent did not make.
	// +optional
	Drift *DriftReport `json:"drift,omitempty"`

	// DriftRestore is comet-controller's record of the drift restores it
	// promoted at the deployment in a row. It is the one status field that
	// the controller writes, and the agent leaves it as it is.
	// +optional
	DriftRestore *DriftRestoreRecord `json:"driftRestore,omitempty"`

	// AppliedEpoch is the last epoch the agent committed. The applied fields
	// come only from a commit recorded under the deployment UID the journal
	// is bound to, and are empty after a rebind until the first commit
	// under this deployment.
	// +optional
	AppliedEpoch int64 `json:"appliedEpoch,omitempty"`

	// AppliedRevision is the revision of the last committed epoch.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	AppliedRevision string `json:"appliedRevision,omitempty"`

	// AppliedDigest is that revision's activation dependency digest.
	// +optional
	// +kubebuilder:validation:Pattern=`^([0-9a-f]{64})?$`
	AppliedDigest string `json:"appliedDigest,omitempty"`

	// AppliedRenderedDigest is the rendered digest the agent applied.
	// +optional
	// +kubebuilder:validation:Pattern=`^([0-9a-f]{64})?$`
	AppliedRenderedDigest string `json:"appliedRenderedDigest,omitempty"`

	// JournalHighWater is the journal's highWater while it is bound to this
	// deployment UID: the highest epoch accepted or refused for good.
	// +optional
	JournalHighWater int64 `json:"journalHighWater,omitempty"`

	// Epochs reports the journal's last stage for the most recent epochs,
	// newest first, so the rollout manager knows a failed epoch is spent.
	// +optional
	// +listType=map
	// +listMapKey=epoch
	// +kubebuilder:validation:MaxItems=16
	Epochs []EpochStatus `json:"epochs,omitempty"`

	// HeartbeatTime is the agent's last report.
	// +optional
	HeartbeatTime *metav1.Time `json:"heartbeatTime,omitempty"`

	// AgentVersion is the reporting agent's build.
	// +optional
	// +kubebuilder:validation:MaxLength=64
	AgentVersion string `json:"agentVersion,omitempty"`

	// Conditions are Accepted, Staged, Programmed, Ready, Degraded,
	// Drifted, RecoveryConflict and RequiresAgentRecovery.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// EpochStatus is one epoch's journaled outcome.
type EpochStatus struct {
	// +kubebuilder:validation:Minimum=1
	Epoch int64 `json:"epoch"`

	// +kubebuilder:validation:MaxLength=253
	Revision string `json:"revision"`

	Stage ActivationStage `json:"stage"`

	// RecoveryTarget is the recovery target journaled with the epoch.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	RecoveryTarget string `json:"recoveryTarget,omitempty"`

	// Detail explains a failure.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Detail string `json:"detail,omitempty"`

	// NotSent is the journal's notSent: true for an epoch that ended
	// ApplyFailed before the agent sent its Set, so the element never held
	// it. Recovery sends such an epoch nothing either, so a Recovered epoch
	// with it changed nothing on the element, and the rollout manager reads
	// it as it reads a refused one. Absent means the Set may have been sent.
	// +optional
	NotSent bool `json:"notSent,omitempty"`
}

// StagedRevision is a rendered, unapplied candidate. It is bounded: the
// diff is redacted and truncated, and `comet element diff` shows the full
// one.
type StagedRevision struct {
	// Revision is the candidate's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Revision string `json:"revision"`

	// Digest is its activation dependency digest.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	Digest string `json:"digest"`

	// RenderedDigest is the SHA-256, in hex, of the canonical gNMI
	// SetRequest the agent rendered.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	RenderedDigest string `json:"renderedDigest"`

	// Class classifies what applying it would disturb.
	Class ChangeClass `json:"class"`

	// Paths are the changed paths, the most disruptive first. It holds at
	// most 512 paths and 128 KiB.
	// +optional
	// +listType=map
	// +listMapKey=path
	// +kubebuilder:validation:MaxItems=512
	Paths []StagedPath `json:"paths,omitempty"`

	// Diff is the redacted diff, truncated at 64 KiB.
	// +optional
	// +kubebuilder:validation:MaxLength=65536
	Diff string `json:"diff,omitempty"`

	// DiffTruncated is true when Paths or Diff leaves anything out. Class
	// covers what was left out too.
	// +optional
	DiffTruncated bool `json:"diffTruncated,omitempty"`

	// ValidatedAt is when the agent first staged this result. A later
	// comparison that gives the same result keeps the time, so it does not
	// tell how recent the last comparison is.
	ValidatedAt metav1.Time `json:"validatedAt"`
}

// StagedPath is the change to one owned path.
type StagedPath struct {
	// Path is the changed path, in gNMI path string form. A path that is too
	// long is cut to an ancestor, and the value of a list key that neither
	// the platform nor the candidate names is withheld.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Path string `json:"path"`

	// Class classifies the change at this path.
	Class ChangeClass `json:"class"`
}

// DriftReport is a change on owned paths that the agent did not make.
type DriftReport struct {
	// DetectedAt is when the agent first saw the drift.
	DetectedAt metav1.Time `json:"detectedAt"`

	// Paths are the owned paths that differ from the committed revision.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=512
	// +kubebuilder:validation:items:MaxLength=1024
	Paths []string `json:"paths,omitempty"`

	// Diff is the redacted diff against the committed revision, truncated
	// at 64 KiB.
	// +optional
	// +kubebuilder:validation:MaxLength=65536
	Diff string `json:"diff,omitempty"`

	// DiffTruncated is true when Diff was cut short.
	// +optional
	DiffTruncated bool `json:"diffTruncated,omitempty"`
}

// DriftRestoreRecord counts the drift restores that comet-controller promoted
// at a deployment in a row. Each further restore waits longer after the last
// one, as docs/design.md#drift says.
type DriftRestoreRecord struct {
	// Count is the number of restores promoted in a row. It returns to 0
	// when a release commits at the deployment, or when the deployment has
	// stayed free of drift for the reset window.
	// +kubebuilder:validation:Minimum=0
	Count int32 `json:"count"`

	// Epoch is the activation epoch of the last restore counted, so that no
	// restore is counted twice.
	// +kubebuilder:validation:Minimum=1
	Epoch int64 `json:"epoch"`

	// LastPromotedAt is when the controller recorded that restore, on its own
	// clock. The wait before the next restore counts from it.
	LastPromotedAt metav1.Time `json:"lastPromotedAt"`
}

// ConfigDeploymentList is a list of ConfigDeployment resources.
//
// +kubebuilder:object:root=true
type ConfigDeploymentList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ConfigDeployment `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &ConfigDeployment{}, &ConfigDeploymentList{})

		return nil
	})
}
