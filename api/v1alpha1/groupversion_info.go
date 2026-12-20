// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package v1alpha1 holds the v1alpha1 version of the comet.datumapis.com API
// group. Each kind's file registers it with SchemeBuilder from its own init.
//
// +kubebuilder:object:generate=true
// +groupName=comet.datumapis.com
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	// GroupVersion is the group and version of this package's kinds.
	GroupVersion = schema.GroupVersion{Group: "comet.datumapis.com", Version: "v1alpha1"}

	// SchemeBuilder collects the functions that add this package's kinds to
	// a scheme.
	SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

	// AddToScheme adds this package's kinds to a scheme.
	AddToScheme = SchemeBuilder.AddToScheme
)

// addKnownTypes registers the group version, with no kinds yet, so that
// clients can use the group's list and watch options.
func addKnownTypes(s *runtime.Scheme) error {
	metav1.AddToGroupVersion(s, GroupVersion)

	return nil
}
