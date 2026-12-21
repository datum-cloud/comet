// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	// digest. It never completes and does not count toward the one
	// outstanding Release or EmergencyWithdrawal.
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
// +kubebuilder:validation:Enum=Pending;InProgress;Complete;RolledBack;Split
type DomainPhase string

const (
	DomainPhasePending    DomainPhase = "Pending"
	DomainPhaseInProgress DomainPhase = "InProgress"
	DomainPhaseComplete   DomainPhase = "Complete"
	DomainPhaseRolledBack DomainPhase = "RolledBack"
	DomainPhaseSplit      DomainPhase = "Split"
)

// ReleaseAuthorization permits the rollout manager to promote named
// revisions, or, as a DriftRestore, to reactivate committed ones. Its spec
// is immutable. At most one Release or EmergencyWithdrawal is outstanding
// per installation, and sequences only rise; the controller enforces that.
// It reaches the cluster only through the deployment repo.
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
// +kubebuilder:validation:XValidation:rule="self.type == 'Release' || !has(self.deployments) || self.deployments.all(d, !has(d.reactivate) || !d.reactivate)",message="only a Release reactivates"
type ReleaseAuthorizationSpec struct {
	// Type is Release, EmergencyWithdrawal or DriftRestore.
	Type ReleaseType `json:"type"`

	// ReleaseID identifies the release.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	ReleaseID string `json:"releaseID"`

	// Sequence orders releases in the installation. It only rises.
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
	// removes; its revisions may change nothing else.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="self.all(p, isCIDR(p))",message="withdrawn prefixes are prefixes"
	WithdrawnPrefixes []string `json:"withdrawnPrefixes,omitempty"`

	// FailureDomains are the failure domains the release touches.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=63
	FailureDomains []string `json:"failureDomains,omitempty"`

	// InputManifest pins the inputs of a release that changes several
	// mutable objects; a candidate whose inputs differ is not promoted.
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
	// promotes it.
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
type ReleaseAuthorizationStatus struct {
	// Phase is the release's progress. A release is outstanding while
	// Pending, Started or Unknown.
	// +optional
	Phase ReleasePhase `json:"phase,omitempty"`

	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// +optional
	FinishedAt *metav1.Time `json:"finishedAt,omitempty"`

	// RecoveryVerified is set on a Failed release once every touched
	// element is confirmed back on its recovery target.
	// +optional
	RecoveryVerified bool `json:"recoveryVerified,omitempty"`

	// Domains records each failure domain the release touches.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=256
	Domains []DomainStatus `json:"domains,omitempty"`

	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// DomainStatus is one failure domain's progress in a release.
type DomainStatus struct {
	// Name is the failure domain.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`

	// Phase is Pending, InProgress, Complete, RolledBack or Split. A domain
	// is Complete only when every member has committed the new revision.
	Phase DomainPhase `json:"phase"`
}

// Outstanding reports whether the authorization still blocks another
// Release or EmergencyWithdrawal. A DriftRestore never does.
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
