// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1

// ManagedByLabel names an object's writer. Every comet object carries it, and
// admission lets only the identity behind its value change the object.
const ManagedByLabel = "comet.datumapis.com/managed-by"

// Values of ManagedByLabel.
const (
	// ManagedByDeploymentRepo is the identity that applies the deployment
	// repo.
	ManagedByDeploymentRepo = "deployment-repo"

	// ManagedByFleetSync is comet-inventory-fleet.
	ManagedByFleetSync = "fleet-sync"

	// ManagedByCometGalactic is comet-galactic.
	ManagedByCometGalactic = "comet-galactic"

	// ManagedByCometController is comet-controller.
	ManagedByCometController = "comet-controller"

	// ManagedByCometAgent is comet-agent.
	ManagedByCometAgent = "comet-agent"
)
