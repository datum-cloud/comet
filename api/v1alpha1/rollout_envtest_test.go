// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package v1alpha1_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/testenv"
)

const (
	namespace = "default"
	digestA   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	digestB   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// TestRolloutKinds checks the schema rules of the revision, rollout and
// enrollment kinds against a real API server.
func TestRolloutKinds(t *testing.T) {
	env := testenv.Start(t)
	ctx := t.Context()
	c := env.Client

	t.Run("discovery lists each kind in the comet category", func(t *testing.T) {
		dc, err := discovery.NewDiscoveryClientForConfig(env.Config)
		if err != nil {
			t.Fatal(err)
		}
		list, err := dc.ServerResourcesForGroupVersion(v1alpha1.GroupVersion.String())
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]string{
			"ConfigRevision":       "crev",
			"ConfigDeployment":     "cdep",
			"ActivationJournal":    "ajournal",
			"RolloutPolicy":        "rpol",
			"ReleaseAuthorization": "relauth",
			"Enrollment":           "enroll",
		}
		for _, r := range list.APIResources {
			short, ok := want[r.Kind]
			if !ok || strings.Contains(r.Name, "/") {
				continue
			}
			delete(want, r.Kind)
			if !r.Namespaced {
				t.Errorf("%s is cluster-scoped, want namespaced", r.Kind)
			}
			if !slices.Contains(r.Categories, "comet") {
				t.Errorf("%s categories %v do not include comet", r.Kind, r.Categories)
			}
			if !slices.Equal(r.ShortNames, []string{short}) {
				t.Errorf("%s short names %v, want [%s]", r.Kind, r.ShortNames, short)
			}
		}
		for kind := range want {
			t.Errorf("discovery does not list %s", kind)
		}
	})

	t.Run("ConfigRevision spec is immutable", func(t *testing.T) {
		rev := revision("el-rev")
		mustCreate(ctx, t, c, rev)
		rev.Spec.Configuration = runtime.RawExtension{Raw: []byte(`{"interfaces":[{"name":"eth9"}]}`)}
		wantInvalid(t, c.Update(ctx, rev), "a revision is immutable")
	})

	t.Run("ConfigRevision is named after its element and digest", func(t *testing.T) {
		rev := revision("el-name")
		rev.Name = "el-name-bbbbbbbbbb"
		wantInvalid(t, c.Create(ctx, rev), "named after its element")
	})

	t.Run("ReleaseAuthorization type rules", func(t *testing.T) {
		target := []v1alpha1.ReleaseTarget{{
			Deployment:                 "el-1",
			DeploymentUID:              "uid-1",
			Revision:                   "el-1-aaaaaaaaaa",
			ActivationDependencyDigest: digestA,
		}}
		selector := &v1alpha1.DeploymentSelector{Names: []string{"el-1"}}
		tests := []struct {
			name    string
			spec    v1alpha1.ReleaseAuthorizationSpec
			wantErr string
		}{
			{
				name: "release with targets",
				spec: v1alpha1.ReleaseAuthorizationSpec{Type: v1alpha1.ReleaseTypeRelease, Deployments: target},
			},
			{
				name:    "release with a selector",
				spec:    v1alpha1.ReleaseAuthorizationSpec{Type: v1alpha1.ReleaseTypeRelease, Deployments: target, DeploymentSelector: selector},
				wantErr: "names its deployment targets and no deploymentSelector",
			},
			{
				name:    "release with no targets",
				spec:    v1alpha1.ReleaseAuthorizationSpec{Type: v1alpha1.ReleaseTypeRelease},
				wantErr: "names its deployment targets and no deploymentSelector",
			},
			{
				name: "emergency withdrawal with targets",
				spec: v1alpha1.ReleaseAuthorizationSpec{
					Type: v1alpha1.ReleaseTypeEmergencyWithdrawal, Deployments: target,
					WithdrawnPrefixes: []string{"192.0.2.0/24"},
				},
			},
			{
				name: "emergency withdrawal with a selector",
				spec: v1alpha1.ReleaseAuthorizationSpec{
					Type: v1alpha1.ReleaseTypeEmergencyWithdrawal, DeploymentSelector: selector,
					WithdrawnPrefixes: []string{"192.0.2.0/24"},
				},
				wantErr: "names its deployment targets and no deploymentSelector",
			},
			{
				name: "drift restore with a selector",
				spec: v1alpha1.ReleaseAuthorizationSpec{Type: v1alpha1.ReleaseTypeDriftRestore, DeploymentSelector: selector},
			},
			{
				name: "drift restore with a label selector",
				spec: v1alpha1.ReleaseAuthorizationSpec{
					Type: v1alpha1.ReleaseTypeDriftRestore,
					DeploymentSelector: &v1alpha1.DeploymentSelector{
						LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"site": "lab"}},
					},
				},
			},
			{
				name:    "drift restore with revision targets",
				spec:    v1alpha1.ReleaseAuthorizationSpec{Type: v1alpha1.ReleaseTypeDriftRestore, DeploymentSelector: selector, Deployments: target},
				wantErr: "a DriftRestore selects deployments with deploymentSelector and names no revision or digest targets",
			},
			{
				name:    "drift restore with no selector",
				spec:    v1alpha1.ReleaseAuthorizationSpec{Type: v1alpha1.ReleaseTypeDriftRestore},
				wantErr: "a DriftRestore selects deployments",
			},
			{
				name: "drift restore with names and labels",
				spec: v1alpha1.ReleaseAuthorizationSpec{
					Type: v1alpha1.ReleaseTypeDriftRestore,
					DeploymentSelector: &v1alpha1.DeploymentSelector{
						Names:         []string{"el-1"},
						LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"site": "lab"}},
					},
				},
				wantErr: "not both",
			},
		}
		for i, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				spec := tt.spec
				spec.ReleaseID = "r1"
				spec.Sequence = 1
				ra := &v1alpha1.ReleaseAuthorization{
					ObjectMeta: metav1.ObjectMeta{Name: "relauth-" + strings.Repeat("x", i+1), Namespace: namespace},
					Spec:       spec,
				}
				err := c.Create(ctx, ra)
				if tt.wantErr == "" {
					if err != nil {
						t.Fatalf("create: %v", err)
					}

					return
				}
				wantInvalid(t, err, tt.wantErr)
			})
		}
	})

	t.Run("ReleaseAuthorization spec is immutable", func(t *testing.T) {
		ra := &v1alpha1.ReleaseAuthorization{
			ObjectMeta: metav1.ObjectMeta{Name: "relauth-immutable", Namespace: namespace},
			Spec: v1alpha1.ReleaseAuthorizationSpec{
				Type: v1alpha1.ReleaseTypeDriftRestore, ReleaseID: "r1", Sequence: 1,
				DeploymentSelector: &v1alpha1.DeploymentSelector{Names: []string{"el-1"}},
			},
		}
		mustCreate(ctx, t, c, ra)
		ra.Spec.Sequence = 2
		wantInvalid(t, c.Update(ctx, ra), "a release authorization is immutable")
	})

	t.Run("ConfigDeployment staged diff is bounded", func(t *testing.T) {
		dep := deployment("el-diff")
		mustCreate(ctx, t, c, dep)
		dep.Status.Staged = &v1alpha1.StagedRevision{
			Revision:       "el-diff-aaaaaaaaaa",
			Digest:         digestA,
			RenderedDigest: digestB,
			Class:          v1alpha1.ChangeClassNoChange,
			Diff:           strings.Repeat("d", v1alpha1.StagedDiffMaxLength),
			ValidatedAt:    metav1.Now(),
		}
		if err := c.Status().Update(ctx, dep); err != nil {
			t.Fatalf("status with a 64 KiB diff: %v", err)
		}
		dep.Status.Staged.Diff = strings.Repeat("d", v1alpha1.StagedDiffMaxLength+1)
		wantInvalid(t, c.Status().Update(ctx, dep), "status.staged.diff")
	})

	t.Run("ConfigDeployment source and promotion rules", func(t *testing.T) {
		atEpochOne := deployment("el-epoch")
		atEpochOne.Spec.ActivationEpoch = 1
		wantInvalid(t, c.Create(ctx, atEpochOne), "a deployment is created at epoch zero")

		dep := deployment("el-src")
		mustCreate(ctx, t, c, dep)

		dep.Spec.Source = v1alpha1.ConfigSourceManaged
		wantInvalid(t, c.Update(ctx, dep), "reaches Managed only through Shadow")

		dep.Spec.Source = v1alpha1.ConfigSourceShadow
		mustUpdate(ctx, t, c, dep)
		dep.Spec.Source = v1alpha1.ConfigSourceManaged
		dep.Spec.Paused = true
		mustUpdate(ctx, t, c, dep)

		promote(dep)
		wantInvalid(t, c.Update(ctx, dep), "on the Managed source and not paused")

		if err := c.Get(ctx, client.ObjectKeyFromObject(dep), dep); err != nil {
			t.Fatal(err)
		}
		dep.Spec.Paused = false
		mustUpdate(ctx, t, c, dep)
		promote(dep)
		mustUpdate(ctx, t, c, dep)

		dep.Spec.Source = v1alpha1.ConfigSourceShadow
		wantInvalid(t, c.Update(ctx, dep), "leaves Managed only for Baseline")

		dep.Spec.Source = v1alpha1.ConfigSourceBaseline
		dep.Spec.SourceHandoff = &v1alpha1.SourceHandoff{BaselineTag: "baseline-1"}
		mustUpdate(ctx, t, c, dep)
	})

	t.Run("RolloutPolicy drift restore names its authorization", func(t *testing.T) {
		tests := []struct {
			name    string
			spec    v1alpha1.RolloutPolicySpec
			wantErr bool
		}{
			{name: "default report", spec: v1alpha1.RolloutPolicySpec{}},
			{
				name: "restore with authorization",
				spec: v1alpha1.RolloutPolicySpec{
					DriftAction:                  v1alpha1.DriftActionRestore,
					DriftRestoreAuthorizationRef: &v1alpha1.RolloutObjectReference{Name: "standing"},
				},
			},
			{name: "restore without authorization", spec: v1alpha1.RolloutPolicySpec{DriftAction: v1alpha1.DriftActionRestore}, wantErr: true},
			{
				name:    "report with authorization",
				spec:    v1alpha1.RolloutPolicySpec{DriftRestoreAuthorizationRef: &v1alpha1.RolloutObjectReference{Name: "standing"}},
				wantErr: true,
			},
		}
		for i, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				p := &v1alpha1.RolloutPolicy{
					ObjectMeta: metav1.ObjectMeta{Name: "rpol-" + strings.Repeat("x", i+1), Namespace: namespace},
					Spec:       tt.spec,
				}
				err := c.Create(ctx, p)
				if !tt.wantErr {
					if err != nil {
						t.Fatalf("create: %v", err)
					}
					if p.Spec.DriftAction == "" || p.Spec.MaxUnavailable != 1 {
						t.Errorf("defaults not applied: driftAction %q, maxUnavailable %d", p.Spec.DriftAction, p.Spec.MaxUnavailable)
					}

					return
				}
				wantInvalid(t, err, "driftRestoreAuthorizationRef is set exactly when driftAction is Restore")
			})
		}
	})

	t.Run("Enrollment", func(t *testing.T) {
		en := &v1alpha1.Enrollment{
			ObjectMeta: metav1.ObjectMeta{Name: "el-enroll", Namespace: namespace},
			Spec:       v1alpha1.EnrollmentSpec{RolloutPolicyRef: v1alpha1.RolloutObjectReference{Name: "default"}},
		}
		mustCreate(ctx, t, c, en)
		if en.Spec.Source != v1alpha1.ConfigSourceBaseline {
			t.Errorf("source defaulted to %q, want Baseline", en.Spec.Source)
		}
		en.Spec.Source = v1alpha1.ConfigSourceManaged
		wantInvalid(t, c.Update(ctx, en), "reaches Managed only through Shadow")
	})

	t.Run("ConfigDeployment is not created on Managed", func(t *testing.T) {
		dep := deployment("el-create-managed")
		dep.Spec.Source = v1alpha1.ConfigSourceManaged
		wantInvalid(t, c.Create(ctx, dep), "not on the Managed source")
	})

	t.Run("ConfigDeployment epoch rises by one", func(t *testing.T) {
		dep := deployment("el-epoch-two")
		dep.Spec.Source = v1alpha1.ConfigSourceShadow
		mustCreate(ctx, t, c, dep)
		dep.Spec.Source = v1alpha1.ConfigSourceManaged
		mustUpdate(ctx, t, c, dep)
		promote(dep)
		dep.Spec.ActivationEpoch = 2
		wantInvalid(t, c.Update(ctx, dep), "rises by one per promotion")
	})

	t.Run("ConfigDeployment drift diff is bounded", func(t *testing.T) {
		dep := deployment("el-drift")
		mustCreate(ctx, t, c, dep)
		dep.Status.Drift = &v1alpha1.DriftReport{
			DetectedAt: metav1.Now(),
			Diff:       strings.Repeat("d", v1alpha1.StagedDiffMaxLength+1),
		}
		wantInvalid(t, c.Status().Update(ctx, dep), "status.drift.diff")
	})

	t.Run("Enrollment source rules", func(t *testing.T) {
		managed := &v1alpha1.Enrollment{
			ObjectMeta: metav1.ObjectMeta{Name: "el-enroll-managed", Namespace: namespace},
			Spec: v1alpha1.EnrollmentSpec{
				Source:           v1alpha1.ConfigSourceManaged,
				RolloutPolicyRef: v1alpha1.RolloutObjectReference{Name: "default"},
			},
		}
		wantInvalid(t, c.Create(ctx, managed), "an enrollment is created on Baseline or Shadow")

		en := &v1alpha1.Enrollment{
			ObjectMeta: metav1.ObjectMeta{Name: "el-enroll-walk", Namespace: namespace},
			Spec: v1alpha1.EnrollmentSpec{
				Source:           v1alpha1.ConfigSourceShadow,
				RolloutPolicyRef: v1alpha1.RolloutObjectReference{Name: "default"},
			},
		}
		mustCreate(ctx, t, c, en)
		en.Spec.Source = v1alpha1.ConfigSourceManaged
		mustUpdate(ctx, t, c, en)
		en.Spec.Source = v1alpha1.ConfigSourceBaseline
		wantInvalid(t, c.Update(ctx, en), "leaves Managed only for Baseline")
		en.Spec.SourceHandoff = &v1alpha1.SourceHandoff{BaselineTag: "baseline-1"}
		mustUpdate(ctx, t, c, en)
		en.Spec.Source = v1alpha1.ConfigSourceShadow
		wantInvalid(t, c.Update(ctx, en), "sourceHandoff applies only to the Baseline source")
	})

	t.Run("ReleaseAuthorization status rules", func(t *testing.T) {
		ra := &v1alpha1.ReleaseAuthorization{
			ObjectMeta: metav1.ObjectMeta{Name: "relauth-status", Namespace: namespace},
			Spec: v1alpha1.ReleaseAuthorizationSpec{
				Type: v1alpha1.ReleaseTypeDriftRestore, ReleaseID: "r1", Sequence: 1,
				DeploymentSelector: &v1alpha1.DeploymentSelector{Names: []string{"el-1"}},
			},
		}
		mustCreate(ctx, t, c, ra)
		ra.Status.Phase = v1alpha1.ReleasePhaseCancelled
		wantInvalid(t, c.Status().Update(ctx, ra), "a release moves only forward")

		ra.Status.Phase = v1alpha1.ReleasePhaseStarted
		now := metav1.Now()
		ra.Status.StartedAt = &now
		if err := c.Status().Update(ctx, ra); err != nil {
			t.Fatalf("first status write as Started: %v", err)
		}
		ra.Status.Phase = v1alpha1.ReleasePhaseCompleted
		wantInvalid(t, c.Status().Update(ctx, ra), "a DriftRestore authorization never completes")
	})

	t.Run("ReleaseAuthorization refuses an empty label selector", func(t *testing.T) {
		ra := &v1alpha1.ReleaseAuthorization{
			ObjectMeta: metav1.ObjectMeta{Name: "relauth-empty-selector", Namespace: namespace},
			Spec: v1alpha1.ReleaseAuthorizationSpec{
				Type: v1alpha1.ReleaseTypeDriftRestore, ReleaseID: "r1", Sequence: 1,
				DeploymentSelector: &v1alpha1.DeploymentSelector{LabelSelector: &metav1.LabelSelector{}},
			},
		}
		wantInvalid(t, c.Create(ctx, ra), "a labelSelector selects by at least one label")
	})

	t.Run("ConfigRevision with no inputs", func(t *testing.T) {
		rev := revision("el-noinputs")
		rev.Spec.Inputs = nil
		mustCreate(ctx, t, c, rev)
	})

	t.Run("RolloutPolicy keeps a zero stabilization window", func(t *testing.T) {
		zero := int32(0)
		p := &v1alpha1.RolloutPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "rpol-zero", Namespace: namespace},
			Spec:       v1alpha1.RolloutPolicySpec{StabilizationSeconds: &zero},
		}
		mustCreate(ctx, t, c, p)
		if p.Spec.StabilizationSeconds == nil || *p.Spec.StabilizationSeconds != 0 {
			t.Errorf("stabilizationSeconds = %v, want 0", p.Spec.StabilizationSeconds)
		}
	})

	t.Run("ActivationJournal high-water mark never falls", func(t *testing.T) {
		j := &v1alpha1.ActivationJournal{
			ObjectMeta: metav1.ObjectMeta{Name: "el-journal", Namespace: namespace},
			Spec: v1alpha1.ActivationJournalSpec{
				NetworkElementRef: v1alpha1.ObjectIdentity{Name: "el-journal", UID: "uid-el"},
				DeploymentUID:     "uid-dep",
				ClusterID:         "cluster-1",
				HighWater:         3,
			},
		}
		mustCreate(ctx, t, c, j)
		j.Spec.HighWater = 2
		wantInvalid(t, c.Update(ctx, j), "never falls")
	})
}

func revision(element string) *v1alpha1.ConfigRevision {
	return &v1alpha1.ConfigRevision{
		ObjectMeta: metav1.ObjectMeta{Name: element + "-" + digestA[:10], Namespace: namespace},
		Spec: v1alpha1.ConfigRevisionSpec{
			Target:                     v1alpha1.RevisionTarget{Name: element, UID: "uid-" + element, Serial: "SN0001"},
			Platform:                   v1alpha1.RevisionPlatform{Name: "switch-os", UID: "uid-plat", SemanticsVersion: "1"},
			Configuration:              runtime.RawExtension{Raw: []byte(`{"interfaces":[{"name":"eth1"}]}`)},
			Inputs:                     []v1alpha1.RevisionInput{},
			SemanticsDigest:            digestB,
			ActivationDependencyDigest: digestA,
		},
	}
}

func deployment(element string) *v1alpha1.ConfigDeployment {
	return &v1alpha1.ConfigDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: element, Namespace: namespace},
		Spec: v1alpha1.ConfigDeploymentSpec{
			NetworkElementRef: v1alpha1.ObjectIdentity{Name: element, UID: "uid-" + element},
			Source:            v1alpha1.ConfigSourceBaseline,
		},
	}
}

// promote raises dep's epoch to activate a revision named for digestA.
func promote(dep *v1alpha1.ConfigDeployment) {
	dep.Spec.ActivationEpoch++
	dep.Spec.ActiveRevisionRef = &v1alpha1.RolloutObjectReference{Name: dep.Name + "-" + digestA[:10]}
	dep.Spec.ActivationDependencyDigest = digestA
	dep.Spec.RenderedDigest = digestB
	dep.Spec.AuthorizationRef = &v1alpha1.ObjectIdentity{Name: "release-1", UID: "uid-release-1"}
	dep.Spec.Activation = &v1alpha1.ActivationSettings{StabilizationSeconds: 60, ApplyTimeoutSeconds: 60}
}

func mustCreate(ctx context.Context, t *testing.T, c client.Client, obj client.Object) {
	t.Helper()
	if err := c.Create(ctx, obj); err != nil {
		t.Fatalf("create %s: %v", obj.GetName(), err)
	}
}

func mustUpdate(ctx context.Context, t *testing.T, c client.Client, obj client.Object) {
	t.Helper()
	if err := c.Update(ctx, obj); err != nil {
		t.Fatalf("update %s: %v", obj.GetName(), err)
	}
}

// wantInvalid fails unless err is an Invalid error whose message contains
// want.
func wantInvalid(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("write accepted, want it refused with %q", want)
	}
	if !apierrors.IsInvalid(err) {
		t.Fatalf("error %v is not Invalid", err)
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error %v does not contain %q", err, want)
	}
}
