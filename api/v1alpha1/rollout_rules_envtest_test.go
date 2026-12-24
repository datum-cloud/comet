// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/comet/api/v1alpha1"
)

const digestC = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

// ruleCase is one write against one CEL rule. run sets up what the write
// needs, failing the test if the setup is refused, and returns the error of
// the write under test. want is a substring of the rule's message, or empty
// when the write must be accepted.
type ruleCase struct {
	name string
	want string
	run  func(ctx context.Context, t *testing.T, c client.Client, name string) error
}

// testRolloutRules runs a refused and an accepted write for every CEL rule
// on the rollout kinds, so deleting any rule fails a case.
func testRolloutRules(ctx context.Context, t *testing.T, c client.Client) {
	for i, tc := range rolloutRuleCases() {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run(ctx, t, c, fmt.Sprintf("rule-%d", i))
			if tc.want == "" {
				if err != nil {
					t.Fatalf("write refused: %v", err)
				}

				return
			}
			wantInvalid(t, err, tc.want)
		})
	}
}

// rolloutRuleCases lists a refused and an accepted write per rule.
func rolloutRuleCases() []ruleCase {
	const (
		msgSetTogether    = "the active revision and its digests are set together"
		msgEpochNames     = "an epoch above zero names the active revision"
		msgEpochZero      = "epoch zero has no active revision"
		msgActiveOwn      = "the active revision is the element's own"
		msgCandidateOwn   = "the candidate revision is the element's own"
		msgRecoveryOwn    = "the recovery target is the element's own"
		msgHandoff        = "sourceHandoff applies only to the Baseline source"
		msgRecoveryActive = "the recovery target is not the revision it recovers from"
		msgCreatedZero    = "a deployment is created at epoch zero"
		msgElementImm     = "networkElementRef is immutable"
		msgEpochStep      = "activationEpoch rises by one per promotion"
		msgActiveEpoch    = "the active revision and its digests change only with a new epoch"
		msgAuthEpoch      = "authorizationRef changes only with a new epoch"
		msgActivation     = "activation changes only with a new epoch"
		msgRecoveryEpoch  = "recovery changes only with a new epoch"
		msgSequenceEpoch  = "releaseSequence changes only with a new epoch"
		msgSequenceFalls  = "releaseSequence never falls"
		msgPromotion      = "a promotion needs a deployment already on the Managed source"
		msgRetired        = "a retired element is not promoted"
		msgThroughShadow  = "an element reaches Managed only through Shadow"
		msgLeaveManaged   = "an element leaves Managed only for Baseline"
		msgRevoked        = "a revoked prefix is lifted only with a new epoch"
		msgTargetDigest   = "a recovery target names its digest"
		msgPeersIP        = "required peers are IP addresses"
		msgRevokedCIDR    = "revoked prefixes are prefixes"
		msgRevocations    = "each revoked prefix has one revocation, and each revocation names a revoked prefix"
		msgRevokedLater   = "a prefix is revoked at an epoch no later than the active one"
		msgRevokedNew     = "a revocation is added or dated again only by a promotion, with its new epoch"
		msgDepName        = "a deployment is named after its network element"
		msgManagedFrom    = "managedFromEpoch is set to the activation epoch when the source becomes Managed"
		msgManagedAbove   = "managedFromEpoch is not above the activation epoch"
	)

	cases := []ruleCase{
		// ConfigRevision.
		{name: "revision with a matching name", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			return c.Create(ctx, revision(n))
		}},
		{name: "revision with a semantics version as long as a Platform allows", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			rev := revision(n)
			rev.Spec.Platform.SemanticsVersion = strings.Repeat("v", 64)

			return c.Create(ctx, rev)
		}},
		{name: "revision metadata update", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			rev := revision(n)
			mustCreate(ctx, t, c, rev)
			rev.Labels = map[string]string{"k": "v"}

			return c.Update(ctx, rev)
		}},

		// ConfigDeployment: identity.
		{name: "deployment named after another element", want: msgDepName, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := deployment(n)
			dep.Name = n + "-other"

			return c.Create(ctx, dep)
		}},
		{name: "deployment named after its element", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			return c.Create(ctx, deployment(n))
		}},
		{name: "deployment element changes", want: msgElementImm, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := deployment(n)
			mustCreate(ctx, t, c, dep)
			dep.Spec.NetworkElementRef.UID = "uid-other"

			return c.Update(ctx, dep)
		}},
		{name: "deployment pause without element change", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := deployment(n)
			mustCreate(ctx, t, c, dep)
			dep.Spec.Paused = true

			return c.Update(ctx, dep)
		}},

		// ConfigDeployment: create.
		{name: "deployment created on Managed", want: msgCreatedZero, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := deployment(n)
			dep.Spec.Source = v1alpha1.ConfigSourceManaged

			return c.Create(ctx, dep)
		}},
		{name: "deployment created on Shadow", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := deployment(n)
			dep.Spec.Source = v1alpha1.ConfigSourceShadow

			return c.Create(ctx, dep)
		}},
		{name: "deployment created with an active revision", want: msgEpochZero, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := deployment(n)
			dep.Spec.ActiveRevisionRef = &v1alpha1.RolloutObjectReference{Name: n + "-" + digestA[:10]}
			dep.Spec.ActivationDependencyDigest = digestA
			dep.Spec.RenderedDigest = digestB

			return c.Create(ctx, dep)
		}},

		// ConfigDeployment: sourceHandoff.
		{name: "deployment on Shadow with sourceHandoff", want: msgHandoff, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := deployment(n)
			dep.Spec.Source = v1alpha1.ConfigSourceShadow
			dep.Spec.SourceHandoff = &v1alpha1.SourceHandoff{BaselineTag: "baseline-1"}

			return c.Create(ctx, dep)
		}},
		{name: "deployment on Baseline with sourceHandoff", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := deployment(n)
			dep.Spec.SourceHandoff = &v1alpha1.SourceHandoff{BaselineTag: "baseline-1"}

			return c.Create(ctx, dep)
		}},

		// ConfigDeployment: source transitions.
		{name: "deployment from Baseline to Managed", want: msgThroughShadow, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := deployment(n)
			mustCreate(ctx, t, c, dep)
			dep.Spec.Source = v1alpha1.ConfigSourceManaged

			return c.Update(ctx, dep)
		}},
		{name: "deployment from Shadow to Managed", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := deployment(n)
			dep.Spec.Source = v1alpha1.ConfigSourceShadow
			mustCreate(ctx, t, c, dep)
			dep.Spec.Source = v1alpha1.ConfigSourceManaged

			return c.Update(ctx, dep)
		}},
		{name: "deployment from Managed to Shadow", want: msgLeaveManaged, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			dep.Spec.Source = v1alpha1.ConfigSourceShadow

			return c.Update(ctx, dep)
		}},
		{name: "deployment from Managed to Baseline without sourceHandoff", want: msgLeaveManaged, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			dep.Spec.Source = v1alpha1.ConfigSourceBaseline

			return c.Update(ctx, dep)
		}},
		{name: "deployment from Managed to Baseline with sourceHandoff", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			dep.Spec.Source = v1alpha1.ConfigSourceBaseline
			dep.Spec.SourceHandoff = &v1alpha1.SourceHandoff{BaselineTag: "baseline-1"}

			return c.Update(ctx, dep)
		}},

		// ConfigDeployment: managedFromEpoch.
		{name: "deployment returned to Managed with managedFromEpoch", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := handedBack(ctx, t, c, n)
			dep.Spec.Source = v1alpha1.ConfigSourceManaged
			dep.Spec.ManagedFromEpoch = 1

			return c.Update(ctx, dep)
		}},
		{name: "deployment returned to Managed without managedFromEpoch", want: msgManagedFrom, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := handedBack(ctx, t, c, n)
			dep.Spec.Source = v1alpha1.ConfigSourceManaged

			return c.Update(ctx, dep)
		}},
		{name: "managedFromEpoch changes on Managed", want: msgManagedFrom, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := promoted(ctx, t, c, n)
			dep.Spec.ManagedFromEpoch = 1

			return c.Update(ctx, dep)
		}},
		{name: "managedFromEpoch changes on Shadow", want: msgManagedFrom, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := handedBack(ctx, t, c, n)
			dep.Spec.ManagedFromEpoch = 1

			return c.Update(ctx, dep)
		}},
		{name: "managedFromEpoch cleared", want: msgManagedFrom, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := returned(ctx, t, c, n)
			dep.Spec.ManagedFromEpoch = 0

			return c.Update(ctx, dep)
		}},
		{name: "managedFromEpoch kept by a promotion", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := returned(ctx, t, c, n)
			promoteTo(dep, digestB)

			return c.Update(ctx, dep)
		}},
		{name: "deployment created with managedFromEpoch above its epoch", want: msgManagedAbove, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := deployment(n)
			dep.Spec.ManagedFromEpoch = 1

			return c.Create(ctx, dep)
		}},

		// ConfigDeployment: promotion shape.
		{name: "promotion", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)

			return c.Update(ctx, dep)
		}},
		{name: "promotion without a rendered digest", want: msgSetTogether, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.RenderedDigest = ""

			return c.Update(ctx, dep)
		}},
		{name: "promotion without an authorization", want: msgEpochNames, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.AuthorizationRef = nil

			return c.Update(ctx, dep)
		}},
		{name: "promotion of another element's revision", want: msgActiveOwn, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.ActiveRevisionRef.Name = "other-" + digestA[:10]

			return c.Update(ctx, dep)
		}},
		{name: "candidate of another element", want: msgCandidateOwn, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := deployment(n)
			dep.Spec.CandidateRevisionRef = &v1alpha1.RolloutObjectReference{Name: "other-" + digestA[:10]}

			return c.Create(ctx, dep)
		}},
		{name: "candidate of its own element", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := deployment(n)
			dep.Spec.CandidateRevisionRef = &v1alpha1.RolloutObjectReference{Name: n + "-" + digestA[:10]}

			return c.Create(ctx, dep)
		}},
		{name: "promotion with another element's recovery target", want: msgRecoveryOwn, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = recoveryTo("other", digestB)

			return c.Update(ctx, dep)
		}},
		{name: "promotion with its own recovery target", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = recoveryTo(n, digestB)

			return c.Update(ctx, dep)
		}},
		{name: "promotion recovering to the active revision", want: msgRecoveryActive, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = recoveryTo(n, digestA)

			return c.Update(ctx, dep)
		}},
		{name: "recovery target without its digest", want: msgTargetDigest, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = recoveryTo(n, digestB)
			dep.Spec.Recovery.TargetDependencyDigest = ""

			return c.Update(ctx, dep)
		}},
		{name: "required peer that is not an address", want: msgPeersIP, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Activation.RequiredPeers = []string{"peer-one"}

			return c.Update(ctx, dep)
		}},
		{name: "required peer that is an address", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Activation.RequiredPeers = []string{"192.0.2.1", "2001:db8::1"}

			return c.Update(ctx, dep)
		}},
		{name: "revoked prefix that is not a prefix", want: msgRevokedCIDR, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = &v1alpha1.Recovery{RevokedPrefixes: []string{"192.0.2.1"}}

			return c.Update(ctx, dep)
		}},
		{name: "revoked prefix that is a prefix", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = revokedAt(1, "192.0.2.0/24")

			return c.Update(ctx, dep)
		}},

		// ConfigDeployment: what may change with the epoch.
		{name: "epoch rises by two", want: msgEpochStep, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.ActivationEpoch = 2

			return c.Update(ctx, dep)
		}},
		{name: "second promotion", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := promoted(ctx, t, c, n)
			promoteTo(dep, digestB)

			return c.Update(ctx, dep)
		}},
		{name: "active revision changes without a new epoch", want: msgActiveEpoch, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := promoted(ctx, t, c, n)
			dep.Spec.ActiveRevisionRef.Name = n + "-" + digestB[:10]
			dep.Spec.ActivationDependencyDigest = digestB

			return c.Update(ctx, dep)
		}},
		{name: "rendered digest changes without a new epoch", want: msgActiveEpoch, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := promoted(ctx, t, c, n)
			dep.Spec.RenderedDigest = digestB

			return c.Update(ctx, dep)
		}},
		{name: "authorization changes without a new epoch", want: msgAuthEpoch, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := promoted(ctx, t, c, n)
			dep.Spec.AuthorizationRef.UID = "uid-release-2"

			return c.Update(ctx, dep)
		}},
		{name: "authorization changes with a new epoch", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := promoted(ctx, t, c, n)
			promoteTo(dep, digestB)
			dep.Spec.AuthorizationRef.UID = "uid-release-2"

			return c.Update(ctx, dep)
		}},
		{name: "activation changes without a new epoch", want: msgActivation, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := promoted(ctx, t, c, n)
			dep.Spec.Activation.StabilizationSeconds = 120

			return c.Update(ctx, dep)
		}},
		{name: "activation changes with a new epoch", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := promoted(ctx, t, c, n)
			promoteTo(dep, digestB)
			dep.Spec.Activation.StabilizationSeconds = 120

			return c.Update(ctx, dep)
		}},
		{name: "recovery changes without a new epoch", want: msgRecoveryEpoch, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := promoted(ctx, t, c, n)
			dep.Spec.Recovery = recoveryTo(n, digestB)

			return c.Update(ctx, dep)
		}},
		{name: "recovery changes with a new epoch", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := promoted(ctx, t, c, n)
			promoteTo(dep, digestB)
			dep.Spec.Recovery = recoveryTo(n, digestA)

			return c.Update(ctx, dep)
		}},
		{name: "release sequence rises without a new epoch", want: msgSequenceEpoch, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := promoted(ctx, t, c, n)
			dep.Spec.ReleaseSequence = 5

			return c.Update(ctx, dep)
		}},
		{name: "release sequence rises with a new epoch", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := promoted(ctx, t, c, n)
			promoteTo(dep, digestB)
			dep.Spec.ReleaseSequence = 5

			return c.Update(ctx, dep)
		}},
		{name: "release sequence falls with a new epoch", want: msgSequenceFalls, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.ReleaseSequence = 5
			mustUpdate(ctx, t, c, dep)
			promoteTo(dep, digestB)
			dep.Spec.ReleaseSequence = 4

			return c.Update(ctx, dep)
		}},
		{name: "release sequence is removed with a new epoch", want: msgSequenceFalls, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.ReleaseSequence = 5
			mustUpdate(ctx, t, c, dep)
			promoteTo(dep, digestB)
			dep.Spec.ReleaseSequence = 0

			return c.Update(ctx, dep)
		}},
		{name: "release sequence stays with a new epoch", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.ReleaseSequence = 5
			mustUpdate(ctx, t, c, dep)
			promoteTo(dep, digestB)

			return c.Update(ctx, dep)
		}},
		{name: "unpause without promotion keeps the epoch", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := promoted(ctx, t, c, n)
			dep.Spec.Paused = true
			mustUpdate(ctx, t, c, dep)
			dep.Spec.Paused = false

			return c.Update(ctx, dep)
		}},

		// ConfigDeployment: who may be promoted.
		{name: "promotion on Shadow", want: msgPromotion, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := deployment(n)
			dep.Spec.Source = v1alpha1.ConfigSourceShadow
			mustCreate(ctx, t, c, dep)
			promoteTo(dep, digestA)

			return c.Update(ctx, dep)
		}},
		{name: "promotion while paused", want: msgPromotion, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			dep.Spec.Paused = true
			mustUpdate(ctx, t, c, dep)
			promoteTo(dep, digestA)

			return c.Update(ctx, dep)
		}},
		{name: "unpause and promotion in one write", want: msgPromotion, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			dep.Spec.Paused = true
			mustUpdate(ctx, t, c, dep)
			dep.Spec.Paused = false
			promoteTo(dep, digestA)

			return c.Update(ctx, dep)
		}},
		{name: "unpause then promotion in two writes", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			dep.Spec.Paused = true
			mustUpdate(ctx, t, c, dep)
			dep.Spec.Paused = false
			mustUpdate(ctx, t, c, dep)
			promoteTo(dep, digestA)

			return c.Update(ctx, dep)
		}},
		{name: "promotion after a retiring epoch", want: msgRetired, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = &v1alpha1.Recovery{Retired: true}
			mustUpdate(ctx, t, c, dep)
			promoteTo(dep, digestB)
			dep.Spec.Recovery = &v1alpha1.Recovery{Retired: true}

			return c.Update(ctx, dep)
		}},
		{name: "revoked prefix lifted by a promotion", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = revokedAt(1, "192.0.2.0/24")
			mustUpdate(ctx, t, c, dep)
			promoteTo(dep, digestB)
			dep.Spec.Recovery = revokedAt(2, "198.51.100.0/24")

			return c.Update(ctx, dep)
		}},
		{name: "last revoked prefix lifted by a promotion", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = revokedAt(1, "192.0.2.0/24")
			mustUpdate(ctx, t, c, dep)
			promoteTo(dep, digestB)
			dep.Spec.Recovery = nil

			return c.Update(ctx, dep)
		}},
		{name: "revoked prefix lifted without a new epoch", want: msgRevoked, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = revokedAt(1, "192.0.2.0/24", "198.51.100.0/24")
			mustUpdate(ctx, t, c, dep)
			dep.Spec.Recovery = revokedAt(1, "198.51.100.0/24")

			return c.Update(ctx, dep)
		}},
		{name: "revoked prefix kept by a promotion", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = revokedAt(1, "192.0.2.0/24")
			mustUpdate(ctx, t, c, dep)
			promoteTo(dep, digestB)
			dep.Spec.Recovery = revokedAt(2, "198.51.100.0/24")
			dep.Spec.Recovery.RevokedPrefixes = append(dep.Spec.Recovery.RevokedPrefixes, "192.0.2.0/24")
			dep.Spec.Recovery.Revocations = append(dep.Spec.Recovery.Revocations, v1alpha1.Revocation{Prefix: "192.0.2.0/24", Epoch: 1})

			return c.Update(ctx, dep)
		}},
		{name: "revoked prefix dated again by a promotion", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = revokedAt(1, "192.0.2.0/24")
			mustUpdate(ctx, t, c, dep)
			promoteTo(dep, digestB)
			dep.Spec.Recovery = revokedAt(2, "192.0.2.0/24")

			return c.Update(ctx, dep)
		}},
		{name: "revoked prefix without a revocation", want: msgRevocations, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = &v1alpha1.Recovery{RevokedPrefixes: []string{"192.0.2.0/24"}}

			return c.Update(ctx, dep)
		}},
		{name: "revocation of a prefix not revoked", want: msgRevocations, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = revokedAt(1, "192.0.2.0/24")
			dep.Spec.Recovery.Revocations[0].Prefix = "198.51.100.0/24"

			return c.Update(ctx, dep)
		}},
		{name: "revocation after the active epoch", want: msgRevokedLater, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = revokedAt(2, "192.0.2.0/24")

			return c.Update(ctx, dep)
		}},
		{name: "revocation added with an earlier epoch", want: msgRevokedNew, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = revokedAt(1, "192.0.2.0/24")
			mustUpdate(ctx, t, c, dep)
			promoteTo(dep, digestB)
			dep.Spec.Recovery = revokedAt(1, "192.0.2.0/24", "198.51.100.0/24")

			return c.Update(ctx, dep)
		}},
		{name: "revocation dated earlier by a promotion", want: msgRevokedNew, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			dep := managed(ctx, t, c, n)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = revokedAt(1, "192.0.2.0/24")
			mustUpdate(ctx, t, c, dep)
			promoteTo(dep, digestB)
			dep.Spec.Recovery = revokedAt(2, "192.0.2.0/24")
			mustUpdate(ctx, t, c, dep)
			promoteTo(dep, digestA)
			dep.Spec.Recovery = revokedAt(1, "192.0.2.0/24")

			return c.Update(ctx, dep)
		}},
	}

	return append(append(append(cases, journalRuleCases()...), policyRuleCases()...), releaseRuleCases()...)
}

func journalRuleCases() []ruleCase {
	const (
		msgName        = "a journal is named after its network element"
		msgEpochs      = "no journaled epoch is above the high-water mark"
		msgCommitted   = "an epoch committed under the bound deployment is not above the high-water mark"
		msgForeign     = "one from an earlier deployment is only carried over unchanged"
		msgDrop        = "a rebind drops the old deployment's epochs and refusal"
		msgPending     = "a journal is not rebound while an epoch is pending"
		msgNotSent     = "only an epoch that failed before its Set is not sent"
		msgNotSentOnce = "notSent is set only as an Accepted epoch moves on, and never changes after"
		msgElement     = "networkElementRef changes only in a rebind, and keeps its name"
		msgRefused     = "a refused epoch is not above the high-water mark"
		msgRevoked     = "revoked prefixes are prefixes"
		msgCluster     = "clusterID is immutable"
		msgHighWater   = "the high-water mark falls only when the journal is rebound"
	)

	return []ruleCase{
		{name: "journal named after another element", want: msgName, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Name = n + "-other"

			return c.Create(ctx, j)
		}},
		{name: "journal named after its element", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			return c.Create(ctx, journal(n))
		}},
		{name: "journal epoch above the high-water mark", want: msgEpochs, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 4)}

			return c.Create(ctx, j)
		}},
		{name: "journal epoch at the high-water mark", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 3)}

			return c.Create(ctx, j)
		}},
		{name: "journal committed above the high-water mark", want: msgCommitted, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Committed = journalCommit(n, 4)

			return c.Create(ctx, j)
		}},
		{name: "journal committed at the high-water mark", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Committed = journalCommit(n, 3)

			return c.Create(ctx, j)
		}},
		{name: "journal element changes", want: msgElement, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			mustCreate(ctx, t, c, j)
			j.Spec.NetworkElementRef.UID = "uid-other"

			return c.Update(ctx, j)
		}},
		{name: "journal element UID changes in a rebind", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			mustCreate(ctx, t, c, j)
			rebind(j)
			j.Spec.NetworkElementRef.UID = "uid-other"

			return c.Update(ctx, j)
		}},
		{name: "journal element name changes in a rebind", want: msgElement, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			mustCreate(ctx, t, c, j)
			rebind(j)
			j.Spec.NetworkElementRef.Name = n + "-other"

			return c.Update(ctx, j)
		}},
		{name: "journal refusal above the high-water mark", want: msgRefused, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Refused = journalRefusal(4)

			return c.Create(ctx, j)
		}},
		{name: "journal refusal at the high-water mark", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Refused = journalRefusal(3)

			return c.Create(ctx, j)
		}},
		{name: "journal rebound with the old refusal", want: msgDrop, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Refused = journalRefusal(3)
			mustCreate(ctx, t, c, j)
			rebind(j)

			return c.Update(ctx, j)
		}},
		{name: "journal rebound drops the refusal", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Refused = journalRefusal(3)
			mustCreate(ctx, t, c, j)
			rebind(j)
			j.Spec.Refused = nil

			return c.Update(ctx, j)
		}},
		{name: "journal epoch revokes a prefix", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 3)}
			j.Spec.Epochs[0].RevokedPrefixes = []string{"192.0.2.0/24", "2001:db8::/32"}

			return c.Create(ctx, j)
		}},
		{name: "journal epoch revokes something not a prefix", want: msgRevoked, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 3)}
			j.Spec.Epochs[0].RevokedPrefixes = []string{"leaf1"}

			return c.Create(ctx, j)
		}},
		{name: "journal cluster changes", want: msgCluster, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			mustCreate(ctx, t, c, j)
			j.Spec.ClusterID = "cluster-2"

			return c.Update(ctx, j)
		}},
		{name: "journal high-water mark rises", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			mustCreate(ctx, t, c, j)
			j.Spec.HighWater = 4

			return c.Update(ctx, j)
		}},
		{name: "journal high-water mark falls on the same deployment", want: msgHighWater, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			mustCreate(ctx, t, c, j)
			j.Spec.HighWater = 0

			return c.Update(ctx, j)
		}},
		{name: "journal rebound without a committed revision", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Committed = journalCommit(n, 3)
			mustCreate(ctx, t, c, j)
			rebind(j)
			j.Spec.Committed = nil

			return c.Update(ctx, j)
		}},
		{name: "journal rebound keeps the committed revision", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Committed = journalCommit(n, 3)
			mustCreate(ctx, t, c, j)
			rebind(j)

			return c.Update(ctx, j)
		}},
		{name: "journal created with a foreign commit", want: msgForeign, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Committed = journalCommit(n, 3)
			j.Spec.Committed.DeploymentUID = "uid-dep-0"

			return c.Create(ctx, j)
		}},
		{name: "journal gains a foreign commit", want: msgForeign, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			mustCreate(ctx, t, c, j)
			j.Spec.Committed = journalCommit(n, 3)
			j.Spec.Committed.DeploymentUID = "uid-dep-0"

			return c.Update(ctx, j)
		}},
		{name: "journal changes the commit it carries over", want: msgForeign, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Committed = journalCommit(n, 3)
			mustCreate(ctx, t, c, j)
			rebind(j)
			j.Spec.Committed.RenderedDigest = digestB

			return c.Update(ctx, j)
		}},
		{name: "journal changes a carried commit after the rebind", want: msgForeign, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Committed = journalCommit(n, 3)
			mustCreate(ctx, t, c, j)
			rebind(j)
			mustUpdate(ctx, t, c, j)
			j.Spec.Committed.Epoch = 4

			return c.Update(ctx, j)
		}},
		{name: "journal epoch accepted beside a carried commit", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Committed = journalCommit(n, 3)
			mustCreate(ctx, t, c, j)
			rebind(j)
			mustUpdate(ctx, t, c, j)
			j.Spec.HighWater = 1
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 1)}
			j.Spec.Epochs[0].Stage = v1alpha1.ActivationStageAccepted

			return c.Update(ctx, j)
		}},
		{name: "journal first commit after a rebind", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Committed = journalCommit(n, 3)
			mustCreate(ctx, t, c, j)
			rebind(j)
			mustUpdate(ctx, t, c, j)
			j.Spec.HighWater = 1
			j.Spec.Committed = journalCommit(n, 1)
			j.Spec.Committed.DeploymentUID = j.Spec.DeploymentUID

			return c.Update(ctx, j)
		}},
		{name: "journal rebound with the old epochs", want: msgDrop, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 3)}
			mustCreate(ctx, t, c, j)
			j.Spec.DeploymentUID = "uid-dep-2"

			return c.Update(ctx, j)
		}},
		{name: "journal rebound after its epochs finished", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 3)}
			mustCreate(ctx, t, c, j)
			rebind(j)

			return c.Update(ctx, j)
		}},
		{name: "journal rebound while an epoch is Accepted", want: msgPending, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 3)}
			j.Spec.Epochs[0].Stage = v1alpha1.ActivationStageAccepted
			j.Spec.Epochs[0].RecoveryTarget = n + "-" + digestB[:10]
			mustCreate(ctx, t, c, j)
			rebind(j)

			return c.Update(ctx, j)
		}},
		{name: "journal rebound while an epoch is Applied", want: msgPending, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 3)}
			j.Spec.Epochs[0].Stage = v1alpha1.ActivationStageApplied
			j.Spec.Epochs[0].RecoveryTarget = n + "-" + digestB[:10]
			mustCreate(ctx, t, c, j)
			rebind(j)

			return c.Update(ctx, j)
		}},
		{name: "journal rebound while an epoch is ApplyFailed", want: msgPending, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 3)}
			j.Spec.Epochs[0].Stage = v1alpha1.ActivationStageApplyFailed
			j.Spec.Epochs[0].RecoveryTarget = n + "-" + digestB[:10]
			mustCreate(ctx, t, c, j)
			rebind(j)

			return c.Update(ctx, j)
		}},
		{name: "journal epoch ApplyFailed and not sent", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 3)}
			j.Spec.Epochs[0].Stage, j.Spec.Epochs[0].NotSent = v1alpha1.ActivationStageApplyFailed, true

			return c.Create(ctx, j)
		}},
		{name: "journal epoch Recovered and not sent", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 3)}
			j.Spec.Epochs[0].Stage, j.Spec.Epochs[0].NotSent = v1alpha1.ActivationStageRecovered, true

			return c.Create(ctx, j)
		}},
		{name: "journal epoch Applied and not sent", want: msgNotSent, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 3)}
			j.Spec.Epochs[0].Stage, j.Spec.Epochs[0].NotSent = v1alpha1.ActivationStageApplied, true

			return c.Create(ctx, j)
		}},
		{name: "journal epoch Committed and not sent", want: msgNotSent, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 3)}
			j.Spec.Epochs[0].NotSent = true

			return c.Create(ctx, j)
		}},
		{name: "journal epoch Degraded and not sent", want: msgNotSent, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 3)}
			j.Spec.Epochs[0].Stage, j.Spec.Epochs[0].NotSent = v1alpha1.ActivationStageDegraded, true

			return c.Create(ctx, j)
		}},
		{name: "journal epoch not sent as it leaves Accepted", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 3)}
			j.Spec.Epochs[0].Stage = v1alpha1.ActivationStageAccepted
			mustCreate(ctx, t, c, j)
			j.Spec.Epochs[0].Stage, j.Spec.Epochs[0].NotSent = v1alpha1.ActivationStageApplyFailed, true
			mustUpdate(ctx, t, c, j)
			j.Spec.Epochs[0].Stage = v1alpha1.ActivationStageRecovered

			return c.Update(ctx, j)
		}},
		{name: "journal epoch marked not sent after it failed", want: msgNotSentOnce, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 3)}
			j.Spec.Epochs[0].Stage = v1alpha1.ActivationStageApplyFailed
			mustCreate(ctx, t, c, j)
			j.Spec.Epochs[0].NotSent = true

			return c.Update(ctx, j)
		}},
		{name: "journal epoch loses not sent", want: msgNotSentOnce, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			j := journal(n)
			j.Spec.Epochs = []v1alpha1.JournalEpoch{journalEpoch(n, 3)}
			j.Spec.Epochs[0].Stage, j.Spec.Epochs[0].NotSent = v1alpha1.ActivationStageApplyFailed, true
			mustCreate(ctx, t, c, j)
			j.Spec.Epochs[0].Stage, j.Spec.Epochs[0].NotSent = v1alpha1.ActivationStageRecovered, false

			return c.Update(ctx, j)
		}},
	}
}

func policyRuleCases() []ruleCase {
	const msgPeers = "a peer is optional or in maintenance, not both"

	return []ruleCase{
		{name: "policy peer both optional and in maintenance", want: msgPeers, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			return c.Create(ctx, policyWithPeers(n, "peer-a", "peer-a"))
		}},
		{name: "policy peers optional and in maintenance apart", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			return c.Create(ctx, policyWithPeers(n, "peer-a", "peer-b"))
		}},
	}
}

func releaseRuleCases() []ruleCase {
	const (
		msgWithdrawal  = "an emergency withdrawal names the prefixes it withdraws, and only it does"
		msgReactivate  = "only a Release reactivates"
		msgRetire      = "only a Release retires"
		msgRestore     = "only a Release restores prefixes"
		msgRepair      = "only a Release repairs, and a repair restores no prefix and retires nothing"
		msgStartEpochs = "start epochs are recorded when the release starts"
		msgStartFixed  = "start epochs never change once recorded"
		msgRestoreCIDR = "restored prefixes are prefixes"
		msgCIDR        = "withdrawn prefixes are prefixes"
		msgStartedAt   = "a started release records when it started"
		msgOnlyFailed  = "only a failed release verifies recovery"
		msgVerified    = "verified recovery stays verified"
		msgForward     = "a release moves only forward"
		msgCleared     = "a release's status cannot be cleared once it has a phase"
		msgNeverDone   = "a DriftRestore authorization never completes"
		msgImmutable   = "a release authorization is immutable"
		withdrawPrefix = "192.0.2.0/24"
	)

	return []ruleCase{
		{name: "release metadata update", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)
			ra.Labels = map[string]string{"k": "v"}

			return c.Update(ctx, ra)
		}},
		{name: "release spec change", want: msgImmutable, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)
			ra.Spec.ReleaseID = "r2"

			return c.Update(ctx, ra)
		}},
		{name: "emergency withdrawal without prefixes", want: msgWithdrawal, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			return c.Create(ctx, release(n, v1alpha1.ReleaseTypeEmergencyWithdrawal))
		}},
		{name: "release with withdrawn prefixes", want: msgWithdrawal, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			ra.Spec.WithdrawnPrefixes = []string{withdrawPrefix}

			return c.Create(ctx, ra)
		}},
		{name: "emergency withdrawal with prefixes", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeEmergencyWithdrawal)
			ra.Spec.WithdrawnPrefixes = []string{withdrawPrefix}

			return c.Create(ctx, ra)
		}},
		{name: "emergency withdrawal with 64 prefixes", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			return c.Create(ctx, withdrawalOfPrefixes(n, 64))
		}},
		{name: "emergency withdrawal with 65 prefixes", want: "spec.withdrawnPrefixes: Too many: 65: must have at most 64 items", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			return c.Create(ctx, withdrawalOfPrefixes(n, 65))
		}},
		{name: "emergency withdrawal with a withdrawn address", want: msgCIDR, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeEmergencyWithdrawal)
			ra.Spec.WithdrawnPrefixes = []string{"192.0.2.1"}

			return c.Create(ctx, ra)
		}},
		{name: "repair", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			ra.Spec.Repair = true

			return c.Create(ctx, ra)
		}},
		{name: "emergency withdrawal repairs", want: msgRepair, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeEmergencyWithdrawal)
			ra.Spec.WithdrawnPrefixes = []string{withdrawPrefix}
			ra.Spec.Repair = true

			return c.Create(ctx, ra)
		}},
		{name: "repair restores prefixes", want: msgRepair, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			ra.Spec.Repair, ra.Spec.RestoredPrefixes = true, []string{withdrawPrefix}

			return c.Create(ctx, ra)
		}},
		{name: "repair retires", want: msgRepair, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			ra.Spec.Repair = true
			ra.Spec.Deployments[0].Retire = true

			return c.Create(ctx, ra)
		}},
		{name: "release restores prefixes", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			ra.Spec.RestoredPrefixes = []string{withdrawPrefix}

			return c.Create(ctx, ra)
		}},
		{name: "emergency withdrawal restores prefixes", want: msgRestore, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeEmergencyWithdrawal)
			ra.Spec.WithdrawnPrefixes = []string{withdrawPrefix}
			ra.Spec.RestoredPrefixes = []string{"198.51.100.0/24"}

			return c.Create(ctx, ra)
		}},
		{name: "release restores an address", want: msgRestoreCIDR, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			ra.Spec.RestoredPrefixes = []string{"192.0.2.1"}

			return c.Create(ctx, ra)
		}},
		{name: "release restores 65 prefixes", want: "spec.restoredPrefixes: Too many: 65: must have at most 64 items", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			for i := range 65 {
				ra.Spec.RestoredPrefixes = append(ra.Spec.RestoredPrefixes, fmt.Sprintf("192.0.2.%d/32", i))
			}

			return c.Create(ctx, ra)
		}},
		{name: "emergency withdrawal reactivates", want: msgReactivate, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeEmergencyWithdrawal)
			ra.Spec.WithdrawnPrefixes = []string{withdrawPrefix}
			ra.Spec.Deployments[0].Reactivate = true

			return c.Create(ctx, ra)
		}},
		{name: "emergency withdrawal retires", want: msgRetire, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeEmergencyWithdrawal)
			ra.Spec.WithdrawnPrefixes = []string{withdrawPrefix}
			ra.Spec.Deployments[0].Retire = true

			return c.Create(ctx, ra)
		}},
		{name: "release retires", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			ra.Spec.Deployments[0].Retire = true

			return c.Create(ctx, ra)
		}},
		{name: "release reactivates", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			ra.Spec.Deployments[0].Reactivate = true

			return c.Create(ctx, ra)
		}},
		{name: "release started without startedAt", want: msgStartedAt, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)
			ra.Status.Phase = v1alpha1.ReleasePhaseStarted

			return c.Status().Update(ctx, ra)
		}},
		{name: "release started with startedAt", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)

			return setPhase(ctx, c, ra, v1alpha1.ReleasePhaseStarted)
		}},
		{name: "release started with start epochs", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)
			ra.Status.StartEpochs = []v1alpha1.StartEpoch{{Deployment: "element-1", Epoch: 3}}

			return setPhase(ctx, c, ra, v1alpha1.ReleasePhaseStarted)
		}},
		{name: "start epochs without a start", want: msgStartEpochs, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)
			ra.Status.Phase = v1alpha1.ReleasePhasePending
			ra.Status.StartEpochs = []v1alpha1.StartEpoch{{Deployment: "element-1", Epoch: 3}}

			return c.Status().Update(ctx, ra)
		}},
		{name: "start epochs changed", want: msgStartFixed, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)
			ra.Status.StartEpochs = []v1alpha1.StartEpoch{{Deployment: "element-1", Epoch: 3}}
			mustStatus(ctx, t, c, ra, v1alpha1.ReleasePhaseStarted)
			ra.Status.StartEpochs[0].Epoch = 4

			return c.Status().Update(ctx, ra)
		}},
		{name: "start epochs cleared", want: msgStartFixed, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)
			ra.Status.StartEpochs = []v1alpha1.StartEpoch{{Deployment: "element-1", Epoch: 3}}
			mustStatus(ctx, t, c, ra, v1alpha1.ReleasePhaseStarted)
			ra.Status.StartEpochs = nil

			return c.Status().Update(ctx, ra)
		}},
		{name: "release first written as Cancelled", want: msgForward, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)

			return setPhase(ctx, c, ra, v1alpha1.ReleasePhaseCancelled)
		}},
		{name: "release from Pending to Started", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)
			mustStatus(ctx, t, c, ra, v1alpha1.ReleasePhasePending)

			return setPhase(ctx, c, ra, v1alpha1.ReleasePhaseStarted)
		}},
		{name: "release from Started to Completed", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)
			mustStatus(ctx, t, c, ra, v1alpha1.ReleasePhaseStarted)

			return setPhase(ctx, c, ra, v1alpha1.ReleasePhaseCompleted)
		}},
		{name: "started release status cleared", want: msgCleared, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)
			mustStatus(ctx, t, c, ra, v1alpha1.ReleasePhaseStarted)

			return c.Status().Patch(ctx, ra, client.RawPatch(types.MergePatchType, []byte(`{"status":null}`)))
		}},
		{name: "completed release back to Pending", want: msgForward, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)
			mustStatus(ctx, t, c, ra, v1alpha1.ReleasePhaseStarted)
			mustStatus(ctx, t, c, ra, v1alpha1.ReleasePhaseCompleted)

			return setPhase(ctx, c, ra, v1alpha1.ReleasePhasePending)
		}},
		{name: "failed release back to Pending", want: msgForward, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)
			mustStatus(ctx, t, c, ra, v1alpha1.ReleasePhaseStarted)
			mustStatus(ctx, t, c, ra, v1alpha1.ReleasePhaseFailed)

			return setPhase(ctx, c, ra, v1alpha1.ReleasePhasePending)
		}},
		{name: "drift restore completes", want: msgNeverDone, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeDriftRestore)
			mustCreate(ctx, t, c, ra)
			mustStatus(ctx, t, c, ra, v1alpha1.ReleasePhaseStarted)

			return setPhase(ctx, c, ra, v1alpha1.ReleasePhaseCompleted)
		}},
		{name: "started release verifies recovery", want: msgOnlyFailed, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)
			mustStatus(ctx, t, c, ra, v1alpha1.ReleasePhaseStarted)
			ra.Status.RecoveryVerified = true

			return c.Status().Update(ctx, ra)
		}},
		{name: "failed release verifies recovery", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)
			mustStatus(ctx, t, c, ra, v1alpha1.ReleasePhaseStarted)
			ra.Status.Phase = v1alpha1.ReleasePhaseFailed
			ra.Status.RecoveryVerified = true

			return c.Status().Update(ctx, ra)
		}},
		{name: "verified recovery cleared", want: msgVerified, run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)
			mustStatus(ctx, t, c, ra, v1alpha1.ReleasePhaseStarted)
			ra.Status.Phase = v1alpha1.ReleasePhaseFailed
			ra.Status.RecoveryVerified = true
			if err := c.Status().Update(ctx, ra); err != nil {
				t.Fatalf("verify recovery: %v", err)
			}
			ra.Status.RecoveryVerified = false

			return c.Status().Update(ctx, ra)
		}},
		{name: "verified recovery kept", run: func(ctx context.Context, t *testing.T, c client.Client, n string) error {
			ra := release(n, v1alpha1.ReleaseTypeRelease)
			mustCreate(ctx, t, c, ra)
			mustStatus(ctx, t, c, ra, v1alpha1.ReleasePhaseStarted)
			ra.Status.Phase = v1alpha1.ReleasePhaseFailed
			ra.Status.RecoveryVerified = true
			if err := c.Status().Update(ctx, ra); err != nil {
				t.Fatalf("verify recovery: %v", err)
			}
			now := metav1.Now()
			ra.Status.FinishedAt = &now

			return c.Status().Update(ctx, ra)
		}},
	}
}

// managed creates a deployment and moves it through Shadow to Managed.
func managed(ctx context.Context, t *testing.T, c client.Client, element string) *v1alpha1.ConfigDeployment {
	t.Helper()
	dep := deployment(element)
	dep.Spec.Source = v1alpha1.ConfigSourceShadow
	mustCreate(ctx, t, c, dep)
	dep.Spec.Source = v1alpha1.ConfigSourceManaged
	mustUpdate(ctx, t, c, dep)

	return dep
}

// promoted returns a Managed deployment at epoch one, running the revision
// for digestA.
func promoted(ctx context.Context, t *testing.T, c client.Client, element string) *v1alpha1.ConfigDeployment {
	t.Helper()
	dep := managed(ctx, t, c, element)
	promoteTo(dep, digestA)
	mustUpdate(ctx, t, c, dep)

	return dep
}

// handedBack returns a deployment promoted to epoch one that left Managed and is
// on Shadow again.
func handedBack(ctx context.Context, t *testing.T, c client.Client, element string) *v1alpha1.ConfigDeployment {
	t.Helper()
	dep := promoted(ctx, t, c, element)
	dep.Spec.Source = v1alpha1.ConfigSourceBaseline
	dep.Spec.SourceHandoff = &v1alpha1.SourceHandoff{BaselineTag: "baseline-1"}
	mustUpdate(ctx, t, c, dep)
	dep.Spec.Source = v1alpha1.ConfigSourceShadow
	dep.Spec.SourceHandoff = nil
	mustUpdate(ctx, t, c, dep)

	return dep
}

// returned returns a deployment that is back on Managed since epoch one.
func returned(ctx context.Context, t *testing.T, c client.Client, element string) *v1alpha1.ConfigDeployment {
	t.Helper()
	dep := handedBack(ctx, t, c, element)
	dep.Spec.Source = v1alpha1.ConfigSourceManaged
	dep.Spec.ManagedFromEpoch = 1
	mustUpdate(ctx, t, c, dep)

	return dep
}

// promoteTo raises dep's epoch to activate the element's revision for
// digest, with no recovery target.
func promoteTo(dep *v1alpha1.ConfigDeployment, digest string) {
	dep.Spec.ActivationEpoch++
	dep.Spec.ActiveRevisionRef = &v1alpha1.RolloutObjectReference{Name: dep.Spec.NetworkElementRef.Name + "-" + digest[:10]}
	dep.Spec.ActivationDependencyDigest = digest
	dep.Spec.RenderedDigest = digestC
	dep.Spec.AuthorizationRef = &v1alpha1.ObjectIdentity{Name: "release-1", UID: "uid-release-1"}
	dep.Spec.Activation = &v1alpha1.ActivationSettings{StabilizationSeconds: 60, ApplyTimeoutSeconds: 60}
	dep.Spec.Recovery = nil
}

// revokedAt revokes the prefixes, each recorded at the epoch.
func revokedAt(epoch int64, prefixes ...string) *v1alpha1.Recovery {
	r := &v1alpha1.Recovery{RevokedPrefixes: prefixes}
	for _, p := range prefixes {
		r.Revocations = append(r.Revocations, v1alpha1.Revocation{Prefix: p, Epoch: epoch})
	}

	return r
}

func recoveryTo(element, digest string) *v1alpha1.Recovery {
	return &v1alpha1.Recovery{
		TargetRevisionRef:      &v1alpha1.RolloutObjectReference{Name: element + "-" + digest[:10]},
		TargetDependencyDigest: digest,
	}
}

func journal(element string) *v1alpha1.ActivationJournal {
	return &v1alpha1.ActivationJournal{
		ObjectMeta: metav1.ObjectMeta{Name: element, Namespace: namespace},
		Spec: v1alpha1.ActivationJournalSpec{
			NetworkElementRef: v1alpha1.ObjectIdentity{Name: element, UID: "uid-" + element},
			DeploymentUID:     "uid-dep-1",
			ClusterID:         "cluster-1",
			HighWater:         3,
		},
	}
}

// rebind binds j to a new deployment as the agent does: it resets the
// high-water mark, drops the epochs and leaves committed alone.
func rebind(j *v1alpha1.ActivationJournal) {
	j.Spec.DeploymentUID = "uid-dep-2"
	j.Spec.HighWater = 0
	j.Spec.Epochs = nil
}

func journalEpoch(element string, epoch int64) v1alpha1.JournalEpoch {
	return v1alpha1.JournalEpoch{
		Epoch:                      epoch,
		Revision:                   element + "-" + digestA[:10],
		ActivationDependencyDigest: digestA,
		Stage:                      v1alpha1.ActivationStageCommitted,
		UpdatedAt:                  metav1.Now(),
	}
}

func journalRefusal(epoch int64) *v1alpha1.JournalRefusal {
	return &v1alpha1.JournalRefusal{Epoch: epoch, Reason: v1alpha1.DeploymentReasonPromotionRefused, Detail: "refused", RefusedAt: metav1.Now()}
}

func journalCommit(element string, epoch int64) *v1alpha1.JournalCommit {
	return &v1alpha1.JournalCommit{
		DeploymentUID:              "uid-dep-1",
		Epoch:                      epoch,
		Revision:                   element + "-" + digestA[:10],
		ActivationDependencyDigest: digestA,
		RenderedDigest:             digestC,
		CommittedAt:                metav1.Now(),
	}
}

func policyWithPeers(name, optional, maintenance string) *v1alpha1.RolloutPolicy {
	return &v1alpha1.RolloutPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: v1alpha1.RolloutPolicySpec{
			OptionalPeers:    []v1alpha1.RolloutObjectReference{{Name: optional}},
			MaintenancePeers: []v1alpha1.RolloutObjectReference{{Name: maintenance}},
		},
	}
}

// release returns an authorization of type typ with the fields that type
// needs: a target for Release and EmergencyWithdrawal, a selector for
// DriftRestore. An EmergencyWithdrawal still needs its prefixes.
func release(name string, typ v1alpha1.ReleaseType) *v1alpha1.ReleaseAuthorization {
	ra := &v1alpha1.ReleaseAuthorization{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       v1alpha1.ReleaseAuthorizationSpec{Type: typ, ReleaseID: "r1", Sequence: 1},
	}
	if typ == v1alpha1.ReleaseTypeDriftRestore {
		ra.Spec.DeploymentSelector = &v1alpha1.DeploymentSelector{Names: []string{"el-1"}}
	} else {
		ra.Spec.Deployments = []v1alpha1.ReleaseTarget{{
			Deployment:                 "el-1",
			DeploymentUID:              "uid-1",
			Revision:                   "el-1-" + digestA[:10],
			ActivationDependencyDigest: digestA,
		}}
	}

	return ra
}

// withdrawalOfPrefixes returns an EmergencyWithdrawal of n prefixes.
func withdrawalOfPrefixes(name string, n int) *v1alpha1.ReleaseAuthorization {
	ra := release(name, v1alpha1.ReleaseTypeEmergencyWithdrawal)
	for i := range n {
		ra.Spec.WithdrawnPrefixes = append(ra.Spec.WithdrawnPrefixes, fmt.Sprintf("192.0.2.%d/32", i))
	}

	return ra
}

// setPhase writes phase to ra's status, with startedAt set, and returns the
// error.
func setPhase(ctx context.Context, c client.Client, ra *v1alpha1.ReleaseAuthorization, phase v1alpha1.ReleasePhase) error {
	now := metav1.Now()
	ra.Status.Phase = phase
	ra.Status.StartedAt = &now

	return c.Status().Update(ctx, ra)
}

func mustStatus(ctx context.Context, t *testing.T, c client.Client, ra *v1alpha1.ReleaseAuthorization, phase v1alpha1.ReleasePhase) {
	t.Helper()
	if err := setPhase(ctx, c, ra, phase); err != nil {
		t.Fatalf("set phase %s: %v", phase, err)
	}
}
