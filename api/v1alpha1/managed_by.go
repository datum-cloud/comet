// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

// ManagedByLabel names the one writer that may change or delete an object.
const ManagedByLabel = "comet.datumapis.com/managed-by"

// ManagedByCometController is comet-controller's value of ManagedByLabel.
const ManagedByCometController = "comet-controller"
