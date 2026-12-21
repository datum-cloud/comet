// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// ConfigRevision is one immutable, resolved configuration for one network
// element: the typed specs of every intent object for the element, captured
// at one moment, with the identities and digests that make an activation
// reproducible. It carries no secret material and no rendered gNMI, because
// the controller cannot render; the agent renders it through the platform's
// provider at staging.
//
// The controller creates revisions and never updates them. A revision is
// named after its element and the first ten hex digits of its activation
// dependency digest, so identical inputs map to one object.
//
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope=Namespaced,shortName=crev,categories=comet
// +kubebuilder:printcolumn:name="ELEMENT",type="string",JSONPath=".spec.target.name"
// +kubebuilder:printcolumn:name="PLATFORM",type="string",JSONPath=".spec.platform.name"
// +kubebuilder:printcolumn:name="DIGEST",type="string",JSONPath=".spec.activationDependencyDigest",priority=1
// +kubebuilder:printcolumn:name="AGE",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:validation:XValidation:rule="self.metadata.name == self.spec.target.name + '-' + self.spec.activationDependencyDigest.substring(0, 10)",message="a revision is named after its element and the first ten digits of its activation dependency digest"
type ConfigRevision struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec ConfigRevisionSpec `json:"spec"`
}

// ConfigRevisionSpec is a revision's content. It is immutable.
//
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a revision is immutable; a new configuration is a new revision"
type ConfigRevisionSpec struct {
	// Target is the network element this revision configures.
	Target RevisionTarget `json:"target"`

	// Platform identifies the platform and provider semantics the
	// revision targets.
	Platform RevisionPlatform `json:"platform"`

	// Configuration is the resolved typed specs of every intent object
	// for the element, as a RevisionConfiguration: an object whose resources
	// list holds the apiVersion, kind, name and spec of each, sorted by kind
	// and name. It is validated by the controller that writes it
	// rather than by this schema, which would otherwise repeat every intent
	// kind's rules.
	// +kubebuilder:validation:Schemaless
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Type=object
	Configuration runtime.RawExtension `json:"configuration"`

	// Inputs lists every object the configuration was resolved from, as it
	// was when the revision was created. It is not part of the digests:
	// intent that returns to an earlier state gets the earlier revision,
	// whose inputs hold the earlier generations.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=4096
	Inputs []RevisionInput `json:"inputs,omitempty"`

	// SemanticsDigest is the SHA-256, in hex, of the configuration in
	// canonical JSON.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	SemanticsDigest string `json:"semanticsDigest"`

	// ActivationDependencyDigest is the SHA-256, in hex, over the target
	// identity, the semantics digest, the platform identity and the
	// provider semantics version. Two revisions with the same digest
	// activate identically.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	ActivationDependencyDigest string `json:"activationDependencyDigest"`
}

// RevisionConfiguration is the content of spec.configuration.
type RevisionConfiguration struct {
	// Resources are the element's intent objects, sorted by kind and name.
	// It is empty for an element with no intent.
	Resources []RevisionResource `json:"resources"`
}

// RevisionResource is one intent object in a revision. It carries no other
// metadata and no status.
type RevisionResource struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`

	// Spec is the object's spec.
	Spec runtime.RawExtension `json:"spec"`
}

// RevisionTarget is the network element a revision configures, by name,
// UID and serial, so a recreated element or a swapped chassis never
// inherits a revision.
type RevisionTarget struct {
	// Name is the NetworkElement's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=242
	Name string `json:"name"`

	// UID is the NetworkElement's UID.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	UID string `json:"uid"`

	// Serial is the element's serial when the revision was resolved.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	Serial string `json:"serial"`
}

// RevisionPlatform identifies the platform a revision targets.
type RevisionPlatform struct {
	// Name is the Platform's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// UID is the Platform's UID.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=36
	UID string `json:"uid"`

	// SemanticsVersion is the provider semantics version the platform
	// pins. A change that alters rendered output for the same input bumps
	// it.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	SemanticsVersion string `json:"semanticsVersion"`
}

// ConfigRevisionList is a list of ConfigRevision resources.
//
// +kubebuilder:object:root=true
type ConfigRevisionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ConfigRevision `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &ConfigRevision{}, &ConfigRevisionList{})

		return nil
	})
}
