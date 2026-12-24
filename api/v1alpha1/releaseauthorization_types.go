// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
)

// ReleaseType is what a release authorizes.
//
// +kubebuilder:validation:Enum=Release;EmergencyWithdrawal;DriftRestore
// +kubebuilder:validation:MaxLength=32
type ReleaseType string

const (
	// ReleaseTypeRelease authorizes ordinary promotions of named
	// revisions.
	ReleaseTypeRelease ReleaseType = "Release"

	// ReleaseTypeEmergencyWithdrawal authorizes only revisions that
	// withdraw the named originations, and may be issued while a release
	// is outstanding.
	ReleaseTypeEmergencyWithdrawal ReleaseType = "EmergencyWithdrawal"

	// ReleaseTypeDriftRestore is a standing authorization to reactivate
	// each selected deployment's committed revision at its committed
	// digest. It never completes, and it holds back no other authorization.
	ReleaseTypeDriftRestore ReleaseType = "DriftRestore"
)

// ReleasePhase is a release's progress.
//
// +kubebuilder:validation:Enum=Pending;Started;Completed;Failed;Cancelled;Unknown
// +kubebuilder:validation:MaxLength=32
type ReleasePhase string

const (
	ReleasePhasePending   ReleasePhase = "Pending"
	ReleasePhaseStarted   ReleasePhase = "Started"
	ReleasePhaseCompleted ReleasePhase = "Completed"
	ReleasePhaseFailed    ReleasePhase = "Failed"
	ReleasePhaseCancelled ReleasePhase = "Cancelled"
	ReleasePhaseUnknown   ReleasePhase = "Unknown"
)

// DomainPhase is one failure domain's progress in a release.
//
// +kubebuilder:validation:Enum=Pending;InProgress;Complete;RolledBack;Split;Stopped
type DomainPhase string

const (
	DomainPhasePending    DomainPhase = "Pending"
	DomainPhaseInProgress DomainPhase = "InProgress"
	DomainPhaseComplete   DomainPhase = "Complete"
	DomainPhaseRolledBack DomainPhase = "RolledBack"
	DomainPhaseSplit      DomainPhase = "Split"

	// DomainPhaseStopped is a domain of a repair that stopped at a member
	// that failed. A repair returns nothing, so the members it changed
	// before keep their repaired revisions.
	DomainPhaseStopped DomainPhase = "Stopped"
)

// LeftBehindCause is why a failed release left a member behind.
//
// +kubebuilder:validation:Enum=Degraded;Split
// +kubebuilder:validation:MaxLength=32
type LeftBehindCause string

const (
	// LeftBehindDegraded is a target whose epoch under the release left its
	// element on no confirmed revision.
	LeftBehindDegraded LeftBehindCause = "Degraded"

	// LeftBehindSplit is a member of a Split domain that is not on the
	// revision that would make the domain whole again.
	LeftBehindSplit LeftBehindCause = "Split"
)

// ReleaseConditionProgressing is True while a release is Started, Unknown while
// it is Unknown because an agent is silent, and False before it starts and once
// it is over. Its reason and message say more.
const ReleaseConditionProgressing = "Progressing"

// Progressing condition reasons.
const (
	// ReleaseReasonWaitingForRelease means another authorization has to end
	// first. A started Release has it while an EmergencyWithdrawal beside it is
	// outstanding.
	ReleaseReasonWaitingForRelease = "WaitingForRelease"

	// ReleaseReasonWaitingForPolicy means a target's RolloutPolicy does not
	// exist.
	ReleaseReasonWaitingForPolicy = "WaitingForPolicy"

	// ReleaseReasonWaitingForStaging means the agent has not staged the next
	// target's revision for the deployment's current generation, or does not
	// report Staged as True for it.
	ReleaseReasonWaitingForStaging = "WaitingForStaging"

	// ReleaseReasonWaitingForActivation means a deployment is still activating
	// under another authorization.
	ReleaseReasonWaitingForActivation = "WaitingForActivation"

	ReleaseReasonStartDeadlinePassed = "StartDeadlinePassed"

	// ReleaseReasonSuperseded means an authorization with the same or a higher
	// sequence started before this Release did, or promoted one of its targets,
	// or that an emergency withdrawal took over a member of a failure domain
	// that has not started.
	ReleaseReasonSuperseded = "Superseded"

	// ReleaseReasonStanding is the reason of a started DriftRestore, which
	// restores drift at the deployments it selects and never completes.
	ReleaseReasonStanding = "Standing"

	ReleaseReasonPromoting    = "Promoting"
	ReleaseReasonAgentSilent  = "AgentSilent"
	ReleaseReasonCompleted    = "Completed"
	ReleaseReasonTargetFailed = "TargetFailed"

	// ReleaseReasonWaitingForDomain means the next failure domain cannot start
	// yet: a member is not Ready, not healthy or not staged, the domain's
	// enrollments name different rollout policies, or its site already has
	// as many domains in progress as the policy's maxUnavailable allows.
	ReleaseReasonWaitingForDomain = "WaitingForDomain"

	// ReleaseReasonDomainRolledBack means a member of a failure domain failed,
	// and every member that had committed returned to its previous revision.
	ReleaseReasonDomainRolledBack = "DomainRolledBack"

	// ReleaseReasonDomainSplit means a failure domain could not be returned
	// whole, and its members may run different revisions.
	ReleaseReasonDomainSplit = "DomainSplit"
)

// Progressing condition reasons for a failure domain that can never start
// under the release. They cancel a release that has not started, and fail one
// that has.
const (
	// ReleaseReasonMembershipChanged means a domain's members differ from the
	// ones the controller recorded when it first saw the release. Cut a new
	// release for the current members.
	ReleaseReasonMembershipChanged = "MembershipChanged"

	// ReleaseReasonMemberNotTargeted means a member of a domain is not a
	// target of the release. Every member changes with the domain or none
	// does, so a release names every member, with its committed revision if
	// it does not change.
	ReleaseReasonMemberNotTargeted = "MemberNotTargeted"

	// ReleaseReasonDomainTooLarge means a domain has more than 32 members,
	// or the release's domains more than 1024 in all.
	ReleaseReasonDomainTooLarge = "DomainTooLarge"

	// ReleaseReasonFailureDomainNotNamed means a target's staged change is at
	// or above its rollout policy's explicitFailureDomainsFrom class, or is
	// Disruptive on an element whose platform has no commit-confirmed, and
	// spec.failureDomains does not name its failure domain.
	ReleaseReasonFailureDomainNotNamed = "FailureDomainNotNamed"
)

// ReleaseConditionDomainSplit is True once a failure domain of the release is
// Split. Its message names the domain. It is the condition to alert on: a
// person decides how to repair the domain.
const ReleaseConditionDomainSplit = "DomainSplit"

// ReleaseConditionFailing is True while a release that has met a failure
// waits for its failure domains in progress to return their members. Its
// reason and message are those of the first failure, which the release ends
// with unless a domain is Split. It is removed when the release fails.
const ReleaseConditionFailing = "Failing"

// ReleaseConditionOvertaken is True on an EmergencyWithdrawal once a Release
// has promoted one of its targets at an epoch above the one the withdrawal
// recorded when it started, so that the withdrawal no longer only withdraws
// prefixes there. The withdrawal leaves those targets untouched, goes on with the
// others and then fails. Its message names the targets.
const ReleaseConditionOvertaken = "Overtaken"

// ReleaseConditionTargetStuck is True while the target the release has
// promoted has waited past the controller's --stuck-target-after for the agent
// to accept its epoch, for a reason that can pass. Its reason is the agent's,
// such as EpochSpent, JournalMissing or RecoveryConflict, or NotReported, and
// its message names the deployment. It is removed once the target moves on.
const ReleaseConditionTargetStuck = "TargetStuck"

// ReleaseReasonNotReported is the reason of TargetStuck while the agent has
// reported no Accepted condition for the deployment's current generation,
// though it still writes heartbeats.
const ReleaseReasonNotReported = "NotReported"

// ReleaseConditionRepairFailed is True on a repair that failed. The repair
// stopped at the target that failed, returns nothing and is not retried. It is
// the condition to alert on.
const ReleaseConditionRepairFailed = "RepairFailed"

// Reasons of a repair, a Release with spec.repair.
const (
	// ReleaseReasonNotLeftBehind means the repair would change a member that
	// no failed release left behind.
	ReleaseReasonNotLeftBehind = "NotLeftBehind"

	// ReleaseReasonNotRepairable means a member of a Split domain has no
	// revision that a release can take it to. It is dealt with once its
	// element is back on Managed, or no longer Active.
	ReleaseReasonNotRepairable = "NotRepairable"

	// ReleaseReasonRepairMismatch means the repair names another revision
	// than the one that repairs the member.
	ReleaseReasonRepairMismatch = "RepairMismatch"

	// ReleaseReasonNothingToRepair means the repair changes no member.
	ReleaseReasonNothingToRepair = "NothingToRepair"

	// ReleaseReasonRepairFailed is the reason of the RepairFailed condition,
	// and of the Progressing condition of a repair that failed in a domain.
	ReleaseReasonRepairFailed = "RepairFailed"

	// ReleaseReasonRepaired means repairs have dealt with every member that a
	// Split domain left behind. It is the reason of the DomainSplit condition
	// once it is False.
	ReleaseReasonRepaired = "Repaired"
)

// Progressing condition reasons for a target that cannot be promoted. It
// cancels a release that has not started, and fails one that has.
const (
	ReleaseReasonDeploymentNotFound    = "DeploymentNotFound"
	ReleaseReasonDeploymentRecreated   = "DeploymentRecreated"
	ReleaseReasonDeploymentNotManaged  = "DeploymentNotManaged"
	ReleaseReasonDeploymentPaused      = "DeploymentPaused"
	ReleaseReasonDeploymentRetired     = "DeploymentRetired"
	ReleaseReasonElementNotActive      = "ElementNotActive"
	ReleaseReasonRevisionNotFound      = "RevisionNotFound"
	ReleaseReasonRevisionOfAnother     = "RevisionOfAnotherElement"
	ReleaseReasonDigestMismatch        = "DigestMismatch"
	ReleaseReasonRevokedPrefix         = "RevokedPrefix"
	ReleaseReasonInputMismatch         = "InputMismatch"
	ReleaseReasonNotCommitted          = "NotCommitted"
	ReleaseReasonTooManyRequiredPeers  = "TooManyRequiredPeers"
	ReleaseReasonFirstPromotionChanges = "FirstPromotionChanges"
	ReleaseReasonPromotionInvalid      = "PromotionInvalid"
)

// Progressing condition reasons for a target of an EmergencyWithdrawal.
const (
	// ReleaseReasonPrefixNotWithdrawn means the target's revision still
	// originates a withdrawn prefix.
	ReleaseReasonPrefixNotWithdrawn = "PrefixNotWithdrawn"

	// ReleaseReasonNotOnlyWithdrawal means the target's revision differs from
	// the committed one in more than the withdrawn prefixes.
	ReleaseReasonNotOnlyWithdrawal = "NotOnlyWithdrawal"

	ReleaseReasonTooManyRevokedPrefixes = "TooManyRevokedPrefixes"

	// ReleaseReasonDeploymentDegraded means the element is on no confirmed
	// revision, so the withdrawal cannot be all that changes.
	ReleaseReasonDeploymentDegraded = "DeploymentDegraded"
)

// Progressing condition reasons for a target of a Release that restores
// prefixes.
const (
	// ReleaseReasonPrefixNotRevoked means the target's deployment does not
	// list a restored prefix as a revoked entry of its own.
	ReleaseReasonPrefixNotRevoked = "PrefixNotRevoked"

	// ReleaseReasonPrefixWithdrawnSince means an EmergencyWithdrawal that
	// started after the Release revoked a restored prefix at the target's
	// deployment, so lifting it would undo the newer withdrawal.
	ReleaseReasonPrefixWithdrawnSince = "PrefixWithdrawnSince"
)

// ReleaseAuthorization permits the rollout manager to promote named
// revisions, or, as a DriftRestore, to reactivate committed ones. Its spec
// is immutable, and the controller enforces the order between them. A Release
// starts only while no other started Release and no EmergencyWithdrawal is
// outstanding in the installation, and its sequence must be above that of every
// one that has started. An EmergencyWithdrawal waits only while another one is
// Started or Unknown, or is Pending with a lower sequence. It reaches the
// cluster only through the deployment repo.
//
// Admission refuses to delete a Release or EmergencyWithdrawal that has
// started and is still outstanding.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=relauth,categories=comet
// +kubebuilder:printcolumn:name="TYPE",type="string",JSONPath=".spec.type"
// +kubebuilder:printcolumn:name="RELEASE",type="string",JSONPath=".spec.releaseID"
// +kubebuilder:printcolumn:name="SEQUENCE",type="integer",JSONPath=".spec.sequence"
// +kubebuilder:printcolumn:name="PHASE",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:validation:XValidation:rule="self.spec.type != 'DriftRestore' || !has(self.status) || !has(self.status.phase) || self.status.phase != 'Completed'",message="a DriftRestore authorization never completes"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || !has(oldSelf.status.phase) || (has(self.status) && has(self.status.phase))",message="a release's status cannot be cleared once it has a phase"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || !has(oldSelf.status.recoveryVerified) || !oldSelf.status.recoveryVerified || (has(self.status) && has(self.status.recoveryVerified) && self.status.recoveryVerified)",message="verified recovery stays verified"
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.status) || !has(oldSelf.status.startEpochs) || (has(self.status) && has(self.status.startEpochs) && self.status.startEpochs == oldSelf.status.startEpochs)",message="start epochs never change once recorded"
type ReleaseAuthorization struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   ReleaseAuthorizationSpec   `json:"spec"`
	Status ReleaseAuthorizationStatus `json:"status,omitempty"`
}

// ReleaseAuthorizationSpec is what a release permits.
//
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a release authorization is immutable"
// +kubebuilder:validation:XValidation:rule="self.type != 'DriftRestore' || (has(self.deploymentSelector) && !has(self.deployments) && !has(self.withdrawnPrefixes) && !has(self.inputManifest))",message="a DriftRestore selects deployments with deploymentSelector and names no revision or digest targets"
// +kubebuilder:validation:XValidation:rule="self.type == 'DriftRestore' || (has(self.deployments) && size(self.deployments) > 0 && !has(self.deploymentSelector))",message="a Release or EmergencyWithdrawal names its deployment targets and no deploymentSelector"
// +kubebuilder:validation:XValidation:rule="(self.type == 'EmergencyWithdrawal') == (has(self.withdrawnPrefixes) && size(self.withdrawnPrefixes) > 0)",message="an emergency withdrawal names the prefixes it withdraws, and only it does"
// +kubebuilder:validation:XValidation:rule="self.type == 'Release' || !has(self.restoredPrefixes)",message="only a Release restores prefixes"
// +kubebuilder:validation:XValidation:rule="self.type == 'Release' || !has(self.deployments) || self.deployments.all(d, !has(d.reactivate) || !d.reactivate)",message="only a Release reactivates"
// +kubebuilder:validation:XValidation:rule="self.type == 'Release' || !has(self.deployments) || self.deployments.all(d, !has(d.retire) || !d.retire)",message="only a Release retires"
// +kubebuilder:validation:XValidation:rule="!has(self.repair) || !self.repair || (self.type == 'Release' && !has(self.restoredPrefixes) && (!has(self.deployments) || self.deployments.all(d, !has(d.retire) || !d.retire)))",message="only a Release repairs, and a repair restores no prefix and retires nothing"
type ReleaseAuthorizationSpec struct {
	// Type is Release, EmergencyWithdrawal or DriftRestore.
	Type ReleaseType `json:"type"`

	// ReleaseID identifies the release.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	ReleaseID string `json:"releaseID"`

	// Sequence orders releases in the installation. It only rises: a Release
	// is cancelled if one with the same or a higher sequence has started, or
	// if a target's deployment has a releaseSequence at or above it. An
	// EmergencyWithdrawal is not, but later releases must exceed its sequence.
	// +kubebuilder:validation:Minimum=1
	Sequence int64 `json:"sequence"`

	// Deployments lists each deployment, revision and digest a Release or
	// EmergencyWithdrawal may activate. A DriftRestore has none.
	// +optional
	// +listType=map
	// +listMapKey=deployment
	// +kubebuilder:validation:MaxItems=256
	Deployments []ReleaseTarget `json:"deployments,omitempty"`

	// DeploymentSelector selects the deployments a DriftRestore covers.
	// Only a DriftRestore has one.
	// +optional
	DeploymentSelector *DeploymentSelector `json:"deploymentSelector,omitempty"`

	// WithdrawnPrefixes are the originations an EmergencyWithdrawal
	// removes; its revisions may change nothing else. There are at most 64,
	// because each promotion adds them to the deployment's revoked prefixes,
	// which hold 64 in all.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="self.all(p, isCIDR(p))",message="withdrawn prefixes are prefixes"
	WithdrawnPrefixes []string `json:"withdrawnPrefixes,omitempty"`

	// RestoredPrefixes are revoked prefixes a Release lifts, so that its
	// targets may originate them again. Each must be a whole entry of every
	// target deployment's revoked prefixes, and the promotion removes it in
	// the write that raises the epoch. A target gets that promotion even
	// when its revision is already committed. Only a Release restores.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="self.all(p, isCIDR(p))",message="restored prefixes are prefixes"
	RestoredPrefixes []string `json:"restoredPrefixes,omitempty"`

	// Repair marks a Release that repairs the members that failed releases
	// and withdrawals left behind, and starts while they are outstanding. Each
	// target either keeps its committed revision or is such a member: one in
	// a Split domain goes to the revision recorded for it, and a Degraded one
	// to its committed revision with reactivate, or, after a failed
	// EmergencyWithdrawal, to a revision that differs from that one only by
	// originating none of the deployment's revoked prefixes. A repair stops
	// at the first target that fails and returns nothing. Only a Release
	// repairs, and a repair restores no prefix and retires nothing.
	// +optional
	Repair bool `json:"repair,omitempty"`

	// FailureDomains are the failure domains the release touches, by name. A
	// name covers the domain of that name at every site. A Release must name
	// the domain of each target whose staged change is at or above its
	// rollout policy's explicitFailureDomainsFrom, or is Disruptive on an
	// element whose platform has no commit-confirmed. A repair names none.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=63
	FailureDomains []string `json:"failureDomains,omitempty"`

	// InputManifest pins the inputs of a release that changes several
	// mutable objects; a candidate whose inputs differ is not promoted. It
	// lists the inputs of every target's revision and no others. Only kind,
	// name and digest are compared, because a revision that is used again
	// keeps its first UIDs and generations.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=4096
	InputManifest []RevisionInput `json:"inputManifest,omitempty"`

	// StartDeadline is the last time the release may start. Passing it
	// stops a start; it never ends a release whose outcome is unknown.
	// +optional
	StartDeadline *metav1.Time `json:"startDeadline,omitempty"`
}

// ReleaseTarget is one deployment a release may activate.
type ReleaseTarget struct {
	// Deployment is the ConfigDeployment's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Deployment string `json:"deployment"`

	// DeploymentUID is its UID, so a recreated deployment is not covered.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	DeploymentUID string `json:"deploymentUID"`

	// Revision is the ConfigRevision to activate.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Revision string `json:"revision"`

	// ActivationDependencyDigest is that revision's digest.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	ActivationDependencyDigest string `json:"activationDependencyDigest"`

	// Retire decommissions the element with this promotion: its revision
	// is the last it runs, nothing is restored over it and no later release
	// promotes it. It promotes the revision even if it is already committed,
	// and the element must still be Active. Only a Release retires. A retired
	// member of a failure domain leaves the domain without its return
	// target, so the domain ends Split if another member fails after the
	// retire commits.
	// +optional
	Retire bool `json:"retire,omitempty"`

	// Reactivate promotes the revision as a new epoch even when the
	// deployment already reports it committed, so an element whose
	// baseline was reloaded or whose journal was lost runs it again. Only a
	// Release reactivates.
	// +optional
	Reactivate bool `json:"reactivate,omitempty"`
}

// DeploymentSelector selects deployments by name or by label, not both.
// An empty label selector, which would match every deployment, is refused.
//
// +kubebuilder:validation:XValidation:rule="has(self.names) != has(self.labelSelector)",message="select deployments by names or by labelSelector, not both"
// +kubebuilder:validation:XValidation:rule="!has(self.labelSelector) || (has(self.labelSelector.matchLabels) && size(self.labelSelector.matchLabels) > 0) || (has(self.labelSelector.matchExpressions) && size(self.labelSelector.matchExpressions) > 0)",message="a labelSelector selects by at least one label"
type DeploymentSelector struct {
	// Names are ConfigDeployment names.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	Names []string `json:"names,omitempty"`

	// LabelSelector selects ConfigDeployments by label.
	// +optional
	LabelSelector *metav1.LabelSelector `json:"labelSelector,omitempty"`
}

// ReleaseAuthorizationStatus is a release's progress.
//
// +kubebuilder:validation:XValidation:rule="!has(self.phase) || !(self.phase in ['Started', 'Completed', 'Failed']) || has(self.startedAt)",message="a started release records when it started"
// +kubebuilder:validation:XValidation:rule="!has(self.recoveryVerified) || !self.recoveryVerified || (has(self.phase) && self.phase == 'Failed')",message="only a failed release verifies recovery"
// +kubebuilder:validation:XValidation:rule="oldSelf.?phase.orValue('None') == 'None' ? (!has(self.phase) || self.phase in ['Pending', 'Started']) : (has(self.phase) && (self.phase == oldSelf.?phase.orValue('None') || (oldSelf.?phase.orValue('None') == 'Pending' && self.phase in ['Started', 'Cancelled']) || (oldSelf.?phase.orValue('None') == 'Started' && self.phase in ['Completed', 'Failed', 'Unknown']) || (oldSelf.?phase.orValue('None') == 'Unknown' && self.phase in ['Started', 'Completed', 'Failed'])))",message="a release moves only forward: Pending to Started or Cancelled, Started to Completed, Failed or Unknown, Unknown to a known phase",optionalOldSelf=true
// +kubebuilder:validation:XValidation:rule="!has(self.startEpochs) || has(self.startedAt)",message="start epochs are recorded when the release starts"
type ReleaseAuthorizationStatus struct {
	// Phase is the release's progress. A release is outstanding while
	// Pending, Started or Unknown, and while Failed without
	// recoveryVerified.
	// +optional
	Phase ReleasePhase `json:"phase,omitempty"`

	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`

	// RecoveryVerified is set on a Failed release once every target that
	// failed is confirmed back on its recovery target, and repairs have dealt
	// with every member in leftBehind. A target counts no more if nothing was
	// applied to its element, if its deployment is gone or recreated, or if
	// the agent reports that the element left Managed. A member left behind
	// counts once a repair commits its revision (see leftBehind).
	// +optional
	RecoveryVerified bool `json:"recoveryVerified,omitempty"`

	// LeftBehind records each target the failed release left Degraded, and
	// each member of a Split domain that is not on the revision that makes
	// the domain whole again. A repair (spec.repair) can start while the
	// release is outstanding only to deal with these members. Entries are
	// added and never removed.
	// +optional
	// +listType=map
	// +listMapKey=deployment
	// +kubebuilder:validation:MaxItems=256
	LeftBehind []LeftBehindMember `json:"leftBehind,omitempty"`

	// Domains records each failure domain the release touches. A domain is
	// identified by its site and its name.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +listMapKey=site
	// +kubebuilder:validation:MaxItems=256
	Domains []DomainStatus `json:"domains,omitempty"`

	// StartEpochs records each target deployment's activation epoch when
	// the release started. A Release that restores prefixes does not lift
	// one that a deployment revoked at a later epoch, and an
	// EmergencyWithdrawal leaves a target that a Release promoted at a later
	// epoch to a new withdrawal. It is written with
	// the Started phase and never changes.
	// +optional
	// +listType=map
	// +listMapKey=deployment
	// +kubebuilder:validation:MaxItems=256
	StartEpochs []StartEpoch `json:"startEpochs,omitempty"`

	// TargetWait is the target whose epoch the agent has not accepted yet,
	// for a reason that can pass, and since when the controller has seen it
	// wait. It sets TargetStuck once the wait passes the controller's
	// --stuck-target-after, and is removed once the target moves on.
	// +optional
	TargetWait *TargetWait `json:"targetWait,omitempty"`

	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// TargetWait is a promoted target that waits for the agent to accept its
// epoch.
type TargetWait struct {
	// Deployment is the ConfigDeployment's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Deployment string `json:"deployment"`

	// Epoch is the activation epoch that waits.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=9007199254740991
	Epoch int64 `json:"epoch"`

	// Since is when the controller first saw the epoch wait. A change of the
	// agent's reason keeps it.
	Since metav1.Time `json:"since"`
}

// StartEpoch is a target deployment's activation epoch when its release
// started.
type StartEpoch struct {
	// Deployment is the ConfigDeployment's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Deployment string `json:"deployment"`

	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=9007199254740991
	Epoch int64 `json:"epoch"`
}

// LeftBehindMember is a member that a failed release left for a repair.
//
// A Degraded member is dealt with once it commits an epoch above Epoch under
// the same deployment UID, or once its deployment is gone, recreated or has
// left Managed. A Split member is dealt with once it commits Revision above
// Epoch, or once its element is back on Managed since the split (under a new
// deployment UID, or with managedFromEpoch at or above Epoch), or is no
// longer Active.
type LeftBehindMember struct {
	// Deployment is the ConfigDeployment's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Deployment string `json:"deployment"`

	// DeploymentUID is the UID the release named for it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	DeploymentUID string `json:"deploymentUID"`

	// Cause is Degraded or Split.
	Cause LeftBehindCause `json:"cause"`

	// Epoch is the deployment's activation epoch when the member was
	// recorded, or zero if the deployment was gone.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=9007199254740991
	Epoch int64 `json:"epoch"`

	// Revision is the ConfigRevision that makes a Split domain whole again at
	// this member: the one it ran before the release. It is empty for a
	// Degraded member, and for a Split member that no release can repair.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Revision string `json:"revision,omitempty"`

	// ActivationDependencyDigest is that revision's digest.
	// +optional
	// +kubebuilder:validation:Pattern=`^([0-9a-f]{64})?$`
	ActivationDependencyDigest string `json:"activationDependencyDigest,omitempty"`
}

// DomainStatus is one failure domain's progress in a release.
type DomainStatus struct {
	// Name is the failure domain.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// Site is the site of the domain's members. Domains of one name at two
	// sites are two domains.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Site string `json:"site"`

	// Phase is Pending, InProgress, Complete, RolledBack, Split or, for a
	// repair that failed, Stopped. A domain is Complete only when every
	// member has committed the new revision, or, in a domain of one, was left
	// to an emergency withdrawal.
	Phase DomainPhase `json:"phase"`

	// Members are the domain's Active NetworkElements, enrolled or not, as
	// the controller first saw them. A domain whose members have
	// changed since does not start.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=253
	Members []string `json:"members,omitempty"`

	// FailedMember is the member whose failure, or loss of health after it
	// committed, stopped the domain, or the target in no domain whose failure
	// did. Once it is set, the domain promotes nothing new and returns the
	// members that committed; a domain of one that another target stopped
	// keeps what its member committed.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	FailedMember string `json:"failedMember,omitempty"`
}

// Outstanding reports whether the authorization still blocks another
// Release. An EmergencyWithdrawal waits for less, and a DriftRestore blocks
// nothing.
func (r *ReleaseAuthorization) Outstanding() bool {
	if r.Spec.Type == ReleaseTypeDriftRestore {
		return false
	}
	switch r.Status.Phase {
	case ReleasePhaseCompleted, ReleasePhaseCancelled:
		return false
	case ReleasePhaseFailed:
		return !r.Status.RecoveryVerified
	default:
		return true
	}
}

// Selects reports whether the authorization's deploymentSelector matches the
// deployment, by name or by the labels copied from its enrollment. An
// authorization without a selector, and a selector that cannot be read or
// that is empty, selects nothing. comet-controller and comet-agent share it,
// so they cannot disagree on what a DriftRestore covers.
func (r *ReleaseAuthorization) Selects(d *ConfigDeployment) bool {
	s := r.Spec.DeploymentSelector
	if s == nil {
		return false
	}
	if s.LabelSelector == nil {
		return slices.Contains(s.Names, d.Name)
	}
	selector, err := metav1.LabelSelectorAsSelector(s.LabelSelector)

	return err == nil && !selector.Empty() && selector.Matches(labels.Set(d.Labels))
}

// ReleaseAuthorizationList is a list of ReleaseAuthorization resources.
//
// +kubebuilder:object:root=true
type ReleaseAuthorizationList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ReleaseAuthorization `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &ReleaseAuthorization{}, &ReleaseAuthorizationList{})

		return nil
	})
}
