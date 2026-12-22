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
// +kubebuilder:validation:XValidation:rule="!has(self.refused) || self.refused.epoch <= self.highWater",message="a refused epoch is not above the high-water mark"
// +kubebuilder:validation:XValidation:rule="self.networkElementRef == oldSelf.networkElementRef || (self.deploymentUID != oldSelf.deploymentUID && self.networkElementRef.name == oldSelf.networkElementRef.name)",message="networkElementRef changes only in a rebind, and keeps its name"
// +kubebuilder:validation:XValidation:rule="self.clusterID == oldSelf.clusterID",message="clusterID is immutable"
// +kubebuilder:validation:XValidation:rule="self.highWater >= oldSelf.highWater || self.deploymentUID != oldSelf.deploymentUID",message="the high-water mark falls only when the journal is rebound to a new deployment UID"
// +kubebuilder:validation:XValidation:rule="self.deploymentUID == oldSelf.deploymentUID || ((!has(self.epochs) || size(self.epochs) == 0) && !has(self.refused))",message="a rebind drops the old deployment's epochs and refusal"
// +kubebuilder:validation:XValidation:rule="self.deploymentUID == oldSelf.deploymentUID || !has(oldSelf.epochs) || oldSelf.epochs.all(e, !(e.stage in ['Accepted', 'Applied', 'ApplyFailed']))",message="a journal is not rebound while an epoch is pending; record its outcome first"
type ActivationJournalSpec struct {
	// NetworkElementRef is the element this journal records, by name and
	// UID. Its UID changes only in a rebind, to the element the new
	// deployment names, because a recreated deployment can belong to a
	// recreated element.
	NetworkElementRef ObjectIdentity `json:"networkElementRef"`

	// DeploymentUID is the ConfigDeployment UID the journal is bound to. It
	// changes only when the deployment's spec.rebind names this UID. In the
	// same write the agent resets highWater, drops epochs and refused, and
	// carries committed over unchanged.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	DeploymentUID string `json:"deploymentUID"`

	// ClusterID is the cluster the journal is bound to.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	ClusterID string `json:"clusterID"`

	// HighWater is the highest epoch of deploymentUID that the agent
	// accepted or refused for good. The agent accepts no epoch at or below
	// it. It falls only in the write that rebinds the journal to a new
	// deployment UID.
	//
	// The agent raises it to an epoch before it reports that epoch refused
	// with reason PromotionRefused or DigestMismatch, in the same write that
	// records refused, so a refused epoch can never be accepted later. A
	// refusal that can pass, such as a pause, leaves it as it is.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=9007199254740991
	HighWater int64 `json:"highWater"`

	// Refused is the last epoch of deploymentUID that the agent refused for
	// good, so that it reports the same reason after a restart. An epoch at
	// or below highWater with neither an entry in epochs nor this record was
	// spent elsewhere, such as by an adoption, and is not reported as
	// refused.
	// +optional
	Refused *JournalRefusal `json:"refused,omitempty"`

	// Committed is the last epoch committed on the element: the revision
	// the agent compares the element with on a new session or a drift, if it
	// was committed under the bound deployment UID above the deployment's
	// managedFromEpoch. A rebind keeps it, so it may name an earlier
	// deployment until the first commit under the bound one, and the agent
	// then compares nothing with it.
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

	// EstablishedPeers are the BGP peers of the element's config that have
	// reached Established while the agent watched them. A required peer is
	// required to be up only once it is listed here, so adding one end of a
	// session does not fail health while the other end does not exist yet.
	// The agent drops a peer once it leaves the config. A rebind keeps the
	// list, because it describes the element, not the deployment.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=256
	EstablishedPeers []EstablishedPeer `json:"establishedPeers,omitempty"`
}

// EstablishedPeer is a BGP peer that has been Established. Two unnumbered
// sessions with the same link-local address on different interfaces are two
// peers.
type EstablishedPeer struct {
	// Address is the peer's address.
	// +kubebuilder:validation:MaxLength=45
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="a peer address is an IP address"
	Address string `json:"address"`

	// Interface is the interface an unnumbered session runs on, the
	// element's name for it. Empty for any other session.
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Interface string `json:"interface,omitempty"`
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
//
// +kubebuilder:validation:XValidation:rule="!has(self.notSent) || !self.notSent || self.stage in ['ApplyFailed', 'Recovered']",message="only an epoch that failed before its Set is not sent"
// +kubebuilder:validation:XValidation:rule="(has(self.notSent) && self.notSent) == (has(oldSelf.notSent) && oldSelf.notSent) || oldSelf.stage == 'Accepted'",message="notSent is set only as an Accepted epoch moves on, and never changes after"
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

	// RevokedPrefixes are the prefixes the epoch's promotion revoked. A
	// recovery of the epoch restores no revision that originates one of
	// them, or one that the deployment's current spec revokes. The list is
	// the promotion's own: a later one can name fewer.
	//
	// An epoch journaled before this field existed has it empty, and its
	// recovery uses the deployment's current list. So an empty list does not
	// mean the promotion revoked no prefix.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=43
	// +kubebuilder:validation:XValidation:rule="self.all(p, isCIDR(p))",message="revoked prefixes are prefixes"
	RevokedPrefixes []string `json:"revokedPrefixes,omitempty"`

	// Stage is the epoch's last journaled stage.
	Stage ActivationStage `json:"stage"`

	// UpdatedAt is when the stage was recorded.
	UpdatedAt metav1.Time `json:"updatedAt"`

	// Detail explains a failure.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Detail string `json:"detail,omitempty"`

	// NotSent is true for an epoch that ended ApplyFailed before the agent
	// sent its Set, so the element never held it. The agent sets it in the
	// write that records ApplyFailed, and never before a Set: an epoch that
	// reached its Set, or that an agent left Accepted, does not have it.
	// Absent means the Set may have been sent, which is how an epoch
	// journaled before this field existed reads. Recovery of an epoch with
	// it sends the element nothing and records Recovered.
	// +optional
	NotSent bool `json:"notSent,omitempty"`
}

// JournalRefusal is an epoch the agent refused for good.
type JournalRefusal struct {
	// +kubebuilder:validation:Minimum=1
	Epoch int64 `json:"epoch"`

	// Reason is the Accepted condition's reason: PromotionRefused or
	// DigestMismatch.
	// +kubebuilder:validation:Enum=PromotionRefused;DigestMismatch
	Reason string `json:"reason"`

	// Detail says why.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	Detail string `json:"detail,omitempty"`

	// RefusedAt is when the agent refused it.
	RefusedAt metav1.Time `json:"refusedAt"`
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
