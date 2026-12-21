// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// PlatformChangeClass is how disruptive a change under a path is.
//
// +kubebuilder:validation:Enum=NoChange;NonDisruptive;SessionReset;InterfaceFlap;Disruptive
type PlatformChangeClass string

const (
	// PlatformChangeClassNoChange leaves the element's config as it is.
	PlatformChangeClassNoChange PlatformChangeClass = "NoChange"

	// PlatformChangeClassNonDisruptive changes nothing that carries traffic,
	// such as a description or a policy edit that soft-reconfigures.
	PlatformChangeClassNonDisruptive PlatformChangeClass = "NonDisruptive"

	// PlatformChangeClassSessionReset resets a protocol session.
	PlatformChangeClassSessionReset PlatformChangeClass = "SessionReset"

	// PlatformChangeClassInterfaceFlap flaps an interface.
	PlatformChangeClassInterfaceFlap PlatformChangeClass = "InterfaceFlap"

	// PlatformChangeClassDisruptive is anything more disruptive than an
	// interface flap.
	PlatformChangeClassDisruptive PlatformChangeClass = "Disruptive"
)

// Platform condition types.
const (
	// PlatformReady is true while the published declaration has the
	// semantics version the platform pins and can own every owned path.
	PlatformReady = "Ready"
)

// Reasons of the Platform's Ready condition.
const (
	// ReasonDeclarationMissing means no declaration has been published.
	ReasonDeclarationMissing = "DeclarationMissing"

	// ReasonSemanticsVersionMismatch means the declaration has another
	// semantics version than the platform pins.
	ReasonSemanticsVersionMismatch = "SemanticsVersionMismatch"

	// ReasonPathsNotOwnable means an owned path is not at or under a path
	// the declaration says the provider can own.
	ReasonPathsNotOwnable = "PathsNotOwnable"

	// ReasonDeclarationMatches means the declaration fits the platform.
	ReasonDeclarationMatches = "DeclarationMatches"
)

// PlatformSpec is the compile target for one network OS family and train.
// It cannot change: a change is a new Platform.
type PlatformSpec struct {
	// Provider names the provider Service that serves this platform. The agent
	// calls no provider whose name is not a single DNS label.
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Provider string `json:"provider"`

	// ProviderPlatform is the platform name in the provider's declaration
	// that this platform compiles for. Platforms that pin different semantics
	// versions can name the same one.
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	ProviderPlatform string `json:"providerPlatform"`

	// SemanticsVersion is the provider semantics version this platform pins.
	// The agent refuses a provider that reports a different one.
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	SemanticsVersion string `json:"semanticsVersion"`

	// Parameters are provider-specific defaults, opaque to comet's core and
	// validated by the provider at staging.
	//
	// +optional
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	Parameters *apiextensionsv1.JSON `json:"parameters,omitempty"`

	// OwnedPaths are the gNMI paths this platform's revisions replace. They
	// must be a subset of what the provider declares it can own.
	//
	// +required
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=1024
	OwnedPaths []string `json:"ownedPaths"`

	// NeverOwnedPaths are gNMI paths the provider must not emit and the agent
	// refuses to set, whatever a provider returns.
	//
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=1024
	NeverOwnedPaths []string `json:"neverOwnedPaths,omitempty"`

	// CommitConfirmed says whether this OS train honors the gNMI
	// commit-confirmed extension. Set it only after a lab test proves it.
	//
	// +optional
	// +kubebuilder:default=false
	CommitConfirmed bool `json:"commitConfirmed,omitempty"`
}

// PlatformStatus is the provider's published declaration for a platform.
type PlatformStatus struct {
	// ObservedGeneration is the spec generation the status describes.
	//
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Declaration is what the platform's provider declares for it, published
	// by the agent.
	//
	// +optional
	Declaration *PlatformDeclaration `json:"declaration,omitempty"`

	// Conditions are Ready.
	//
	// +optional
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// PlatformDeclaration is a provider's declaration for one platform.
type PlatformDeclaration struct {
	// SemanticsVersion is the semantics version the provider reports.
	//
	// +optional
	SemanticsVersion string `json:"semanticsVersion,omitempty"`

	// PublishedTime is when the agent published the declaration.
	//
	// +optional
	PublishedTime *metav1.Time `json:"publishedTime,omitempty"`

	// Coverage lists every typed field the provider can render.
	//
	// +optional
	// +listType=set
	Coverage []string `json:"coverage,omitempty"`

	// OwnablePaths are the subtrees the provider can render in full.
	//
	// +optional
	// +listType=set
	OwnablePaths []string `json:"ownablePaths,omitempty"`

	// ChangeClasses map path patterns to the class of a change under them.
	//
	// +optional
	// +listType=atomic
	ChangeClasses []PlatformChangeClassRule `json:"changeClasses,omitempty"`

	// Details holds the rest of the declaration, such as the health table:
	// the canonical JSON of the provider contract's Declaration message,
	// without its name and the fields above.
	//
	// +optional
	// +kubebuilder:validation:Type=object
	// +kubebuilder:pruning:PreserveUnknownFields
	Details *apiextensionsv1.JSON `json:"details,omitempty"`
}

// PlatformChangeClassRule maps a path pattern to a change class.
type PlatformChangeClassRule struct {
	// Path is the gNMI path pattern.
	//
	// +required
	// +kubebuilder:validation:MinLength=1
	Path string `json:"path"`

	// Class is the class of a change under Path.
	//
	// +required
	Class PlatformChangeClass `json:"class"`
}

// Platform is the compile target for one network OS family and train: which
// provider compiles for it and which paths its revisions own. Which vendor a
// platform is lives only in the provider and in the Platform objects an
// operator writes.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=plat,categories=comet
// +kubebuilder:printcolumn:name="Provider",type=string,JSONPath=`.spec.provider`
// +kubebuilder:printcolumn:name="Semantics",type=string,JSONPath=`.spec.semanticsVersion`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Platform struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="Platform spec is immutable; create a new Platform"
	Spec PlatformSpec `json:"spec"`

	// +optional
	Status PlatformStatus `json:"status,omitempty"`
}

// PlatformList is a list of Platforms.
//
// +kubebuilder:object:root=true
type PlatformList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []Platform `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &Platform{}, &PlatformList{})

		return nil
	})
}
