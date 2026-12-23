// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/utils/clock"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// kindWriters are the writers of one kind, as managed-by label values.
type kindWriters struct {
	// object may create an object labeled as theirs, and then update and
	// delete it.
	object []string

	// status may write the status of any object of the kind.
	status []string

	// ownStatus may write the status of the objects labeled as theirs.
	ownStatus []string
}

const (
	deploymentRepo  = cometv1alpha1.ManagedByDeploymentRepo
	fleetSync       = cometv1alpha1.ManagedByFleetSync
	cometGalactic   = cometv1alpha1.ManagedByCometGalactic
	cometController = cometv1alpha1.ManagedByCometController
	cometAgent      = cometv1alpha1.ManagedByCometAgent
)

// authored is a kind the deployment repo writes and the controller reports on.
var authored = kindWriters{object: []string{deploymentRepo}, status: []string{cometController}}

// writersByKind is the writer columns of the kind table in docs/design.md#api,
// which is the source of truth; TestWriterTableMatchesDesign fails if they
// differ. A kind without a status subresource has no status writers. The two
// status writers of a ConfigDeployment each have their own fields, which
// checkDeploymentStatus keeps apart.
var writersByKind = map[string]kindWriters{
	"NetworkElement": {
		object:    []string{fleetSync, deploymentRepo},
		status:    []string{cometController, cometAgent},
		ownStatus: []string{fleetSync},
	},
	"NetworkElementBinding": authored,
	"Platform":              {object: []string{deploymentRepo}, status: []string{cometController, cometAgent}},
	"Interface":             authored,
	"VLAN":                  authored,
	"BGPInstance":           authored,
	"BGPNeighbor": {
		object:    []string{deploymentRepo, cometGalactic},
		status:    []string{cometController},
		ownStatus: []string{cometGalactic},
	},
	"BGPPeerGroup":         {object: []string{deploymentRepo, cometGalactic}, status: []string{cometController}},
	"PolicyDefinition":     authored,
	"PrefixSet":            authored,
	"CommunitySet":         authored,
	"BGPNetwork":           authored,
	"StaticRoute":          authored,
	"ConfigRevision":       {object: []string{cometController}},
	"ConfigDeployment":     {object: []string{cometController}, status: []string{cometAgent, cometController}},
	"ActivationJournal":    {object: []string{cometAgent}},
	"RolloutPolicy":        {object: []string{deploymentRepo}},
	"ReleaseAuthorization": authored,
	"Enrollment":           authored,
}

// requiredWriters exist in every installation. The others belong to optional
// components.
var (
	requiredWriters = []string{deploymentRepo, cometController, cometAgent}
	optionalWriters = []string{fleetSync, cometGalactic}
)

const serviceAccountPrefix = "system:serviceaccount:"

// Config is what the webhooks need to know about the installation.
type Config struct {
	// InstallationNamespace is the one namespace that holds comet objects.
	InstallationNamespace string

	// WriterIdentities maps each managed-by label value to the one username
	// that writes under it.
	WriterIdentities map[string]string

	// Site is the site this cluster serves. The Fleet sync may write only the
	// network elements of this site, so it is required when the fleet-sync
	// identity is set.
	Site string

	// NamespaceController and GarbageCollector are the usernames of the
	// Kubernetes controllers that finish deletions. Both are the same user in
	// a cluster whose controllers share one credential.
	NamespaceController string
	GarbageCollector    string

	// StuckTargetAfter is how long a promoted target may wait for the agent
	// to accept its epoch, for a reason that can pass, before its release
	// reports it as stuck.
	StuckTargetAfter time.Duration

	// clock replaces the release reconciler's clock in tests.
	clock clock.PassiveClock
}

// BindFlags adds the flags that set c, with their defaults.
func (c *Config) BindFlags(fs *flag.FlagSet) {
	fs.StringVar(&c.InstallationNamespace, "installation-namespace", "comet-system",
		"The namespace that holds comet's objects. Admission refuses to write one anywhere else.")
	fs.StringVar(&c.NamespaceController, "namespace-controller-username", serviceAccountPrefix+"kube-system:namespace-controller",
		"The username of the Kubernetes namespace controller, which may delete comet objects.")
	fs.StringVar(&c.GarbageCollector, "garbage-collector-username", serviceAccountPrefix+"kube-system:generic-garbage-collector",
		"The username of the Kubernetes garbage collector, which may remove its finalizers from comet objects being deleted.")
	fs.StringVar(&c.Site, "site", "",
		"The site this cluster serves. Admission refuses a network element of any other site from the fleet-sync writer. "+
			"Required with --writer-identity=fleet-sync=...")
	fs.Func("writer-identity",
		fmt.Sprintf("A managed-by label value and the username that writes under it, as value=username. "+
			"Repeat it for each writer. Required: %s. Optional: %s.",
			strings.Join(requiredWriters, ", "), strings.Join(optionalWriters, ", ")),
		c.addWriterIdentity)
	fs.DurationVar(&c.StuckTargetAfter, "stuck-target-after", defaultStuckTargetAfter,
		"How long a promoted target may wait for the agent to accept its epoch, for a reason that can pass, "+
			"before its release sets TargetStuck, emits an event and counts it in comet_release_stuck_targets.")
}

// defaultStuckTargetAfter matches the design's alert for an unreachable
// element. It is well past the default heartbeat timeout and the agent's
// reconnect backoff, so a short wait clears before it.
const defaultStuckTargetAfter = 10 * time.Minute

func (c *Config) addWriterIdentity(s string) error {
	value, username, ok := strings.Cut(s, "=")
	if !ok {
		return errors.New("want value=username")
	}
	if !slices.Contains(requiredWriters, value) && !slices.Contains(optionalWriters, value) {
		return fmt.Errorf("unknown writer %q", value)
	}
	if _, ok := c.WriterIdentities[value]; ok {
		return fmt.Errorf("writer %s is set twice", value)
	}
	if c.WriterIdentities == nil {
		c.WriterIdentities = map[string]string{}
	}
	c.WriterIdentities[value] = username

	return nil
}

// validate checks that the writers and the Kubernetes controllers can be told
// apart by username, and that no required one is missing.
func (c *Config) validate() error {
	var errs []error
	if c.InstallationNamespace == "" {
		errs = append(errs, errors.New("the installation namespace is empty"))
	}
	if c.StuckTargetAfter <= 0 {
		errs = append(errs, fmt.Errorf("--stuck-target-after %s is not positive", c.StuckTargetAfter))
	}
	if _, ok := c.WriterIdentities[fleetSync]; ok && c.Site == "" {
		errs = append(errs, errors.New("writer fleet-sync is set and --site is not"))
	}
	for _, value := range requiredWriters {
		if _, ok := c.WriterIdentities[value]; !ok {
			errs = append(errs, fmt.Errorf("writer %s has no identity", value))
		}
	}
	users := map[string]string{}
	for _, system := range []struct{ name, username string }{
		{"the namespace controller", c.NamespaceController},
		{"the garbage collector", c.GarbageCollector},
	} {
		if err := checkUsername(system.username); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", system.name, err))
		}
		users[system.username] = system.name
	}
	for _, value := range slices.Concat(requiredWriters, optionalWriters) {
		username, ok := c.WriterIdentities[value]
		if !ok {
			continue
		}
		if err := checkUsername(username); err != nil {
			errs = append(errs, fmt.Errorf("writer %s: %w", value, err))
		}
		if other, ok := users[username]; ok {
			errs = append(errs, fmt.Errorf("writer %s: username %q is also %s", value, username, other))
		}
		users[username] = "writer " + value
	}

	return errors.Join(errs...)
}

// checkUsername refuses a username no request can carry.
func checkUsername(username string) error {
	if username == "" || strings.TrimSpace(username) != username {
		return fmt.Errorf("username %q is empty or has space around it", username)
	}
	if account, ok := strings.CutPrefix(username, serviceAccountPrefix); ok {
		namespace, name, ok := strings.Cut(account, ":")
		if !ok || namespace == "" || name == "" || strings.Contains(name, ":") {
			return fmt.Errorf("username %q is not %s<namespace>:<name>", username, serviceAccountPrefix)
		}
	}

	return nil
}
