// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ActivationJournal is the agent's record of one element's activations,
// bound to a deployment UID and a cluster. It records accepted, applied,
// committed and recovered epochs, so a restarted or failed-over agent never
// re-applies a spent epoch and can finish a pending recovery.
//
// Only the agent writes it. The agent records the Accepted stage with an
// optimistic-concurrency update before it sends a Set, so two agent
// replicas can never both act on one epoch. It is named after the element.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=ajournal,categories=comet
// +kubebuilder:printcolumn:name="ELEMENT",type="string",JSONPath=".spec.networkElementRef.name"
// +kubebuilder:printcolumn:name="HIGH-WATER",type="integer",JSONPath=".spec.highWater"
// +kubebuilder:printcolumn:name="COMMITTED",type="string",JSONPath=".spec.committed.revision"
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:validation:XValidation:rule="self.metadata.name == self.spec.networkElementRef.name",message="a journal is named after its network element"
type ActivationJournal struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec ActivationJournalSpec `json:"spec"`
}

// ActivationJournalSpec is the journal's content.
//
// +kubebuilder:validation:XValidation:rule="!has(self.epochs) || self.epochs.all(e, e.epoch <= self.highWater)",message="no journaled epoch is above the high-water mark"
// +kubebuilder:validation:XValidation:rule="!has(self.committed) || self.committed.deploymentUID != self.deploymentUID || self.committed.epoch <= self.highWater",message="an epoch committed under the bound deployment is not above the high-water mark"
// +kubebuilder:validation:XValidation:rule="!has(self.committed) || self.committed.deploymentUID == self.deploymentUID || (oldSelf.hasValue() && has(oldSelf.value().committed) && self.committed == oldSelf.value().committed)",message="a commit is recorded under the bound deployment; one from an earlier deployment is only carried over unchanged",optionalOldSelf=true
// +kubebuilder:validation:XValidation:rule="self.networkElementRef == oldSelf.networkElementRef",message="networkElementRef is immutable"
// +kubebuilder:validation:XValidation:rule="self.clusterID == oldSelf.clusterID",message="clusterID is immutable"
// +kubebuilder:validation:XValidation:rule="self.highWater >= oldSelf.highWater || self.deploymentUID != oldSelf.deploymentUID",message="the high-water mark falls only when the journal is rebound to a new deployment UID"
// +kubebuilder:validation:XValidation:rule="self.deploymentUID == oldSelf.deploymentUID || !has(self.epochs) || size(self.epochs) == 0",message="a rebind drops the old deployment's epochs"
// +kubebuilder:validation:XValidation:rule="self.deploymentUID == oldSelf.deploymentUID || !has(oldSelf.epochs) || oldSelf.epochs.all(e, !(e.stage in ['Accepted', 'Applied', 'ApplyFailed']))",message="a journal is not rebound while an epoch is pending; record its outcome first"
type ActivationJournalSpec struct {
	// NetworkElementRef is the element this journal records, by name and
	// UID.
	NetworkElementRef ObjectIdentity `json:"networkElementRef"`

	// DeploymentUID is the ConfigDeployment UID the journal is bound to. It
	// changes only when the deployment's spec.rebind names this UID. In the
	// same write the agent resets highWater, drops epochs and carries
	// committed over unchanged.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	DeploymentUID string `json:"deploymentUID"`

	// ClusterID is the cluster the journal is bound to.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	ClusterID string `json:"clusterID"`

	// HighWater is the highest epoch the journal accepted for
	// deploymentUID. It falls only in the write that rebinds the journal to
	// a new deployment UID.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=9007199254740991
	HighWater int64 `json:"highWater"`

	// Committed is the last epoch committed on the element: the revision
	// the agent compares the element with after a restart or a drift. A
	// rebind keeps it, so it may name an earlier deployment until the first
	// commit under the bound one.
	// +optional
	Committed *JournalCommit `json:"committed,omitempty"`

	// Epochs are the most recent epochs of deploymentUID and their last
	// stage. The agent records the outcome of a pending epoch before it
	// rebinds the journal, and the rebind drops them all.
	// +optional
	// +listType=map
	// +listMapKey=epoch
	// +kubebuilder:validation:MaxItems=64
	Epochs []JournalEpoch `json:"epochs,omitempty"`
}

// JournalCommit is a committed epoch.
type JournalCommit struct {
	// DeploymentUID is the ConfigDeployment UID the epoch was committed
	// under. Epoch counts promotions of that deployment.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	DeploymentUID string `json:"deploymentUID"`

	// +kubebuilder:validation:Minimum=1
	Epoch int64 `json:"epoch"`

	// Revision is the committed ConfigRevision.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Revision string `json:"revision"`

	// ActivationDependencyDigest is the revision's digest.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	ActivationDependencyDigest string `json:"activationDependencyDigest"`

	// RenderedDigest is the digest of the SetRequest that was applied.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	RenderedDigest string `json:"renderedDigest"`

	// CommittedAt is when the epoch was committed.
	CommittedAt metav1.Time `json:"committedAt"`
}

// JournalEpoch is one epoch's journal entry.
type JournalEpoch struct {
	// +kubebuilder:validation:Minimum=1
	Epoch int64 `json:"epoch"`

	// Revision is the epoch's ConfigRevision.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Revision string `json:"revision"`

	// ActivationDependencyDigest is the revision's digest.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	ActivationDependencyDigest string `json:"activationDependencyDigest"`

	// RenderedDigest is the digest of the SetRequest the agent rendered.
	// +optional
	// +kubebuilder:validation:Pattern=`^([0-9a-f]{64})?$`
	RenderedDigest string `json:"renderedDigest,omitempty"`

	// AuthorizationRef is the ReleaseAuthorization the epoch ran under.
	// +optional
	AuthorizationRef *ObjectIdentity `json:"authorizationRef,omitempty"`

	// RecoveryTarget is the revision the epoch may recover to.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	RecoveryTarget string `json:"recoveryTarget,omitempty"`

	// Stage is the epoch's last journaled stage.
	Stage ActivationStage `json:"stage"`

	// UpdatedAt is when the stage was recorded.
	UpdatedAt metav1.Time `json:"updatedAt"`

	// Detail explains a failure.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Detail string `json:"detail,omitempty"`
}

// ActivationJournalList is a list of ActivationJournal resources.
//
// +kubebuilder:object:root=true
type ActivationJournalList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ActivationJournal `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &ActivationJournal{}, &ActivationJournalList{})

		return nil
	})
}
