// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/testenv"
)

// The revisions of the fixture deployment, each with a name of its own.
const (
	showNamespace = "show"

	currentDigest   = "1111111111111111111111111111111111111111111111111111111111111111"
	activeDigest    = "2222222222222222222222222222222222222222222222222222222222222222"
	recoveryDigest  = "3333333333333333333333333333333333333333333333333333333333333333"
	renderedDigest  = "4444444444444444444444444444444444444444444444444444444444444444"
	currentRevision = "leaf1-1111111111"
	activeRevision  = "leaf1-2222222222"
	recoveryName    = "leaf1-3333333333"
	candidateName   = "leaf1-aaaaaaaaaa"
	stagedRevision  = "leaf1-bbbbbbbbbb"
	appliedRevision = "leaf1-cccccccccc"
)

// wantShown is what show prints for the fixture element and deployment.
const wantShown = `Element show/leaf1
  Current revision:  leaf1-1111111111
  Conditions:
    TYPE            STATUS  REASON    MESSAGE
    IntentResolved  True    Resolved  The intent resolves to a revision.
    Ready           True    Resolved  -

Deployment
  Source:              Managed
  Candidate revision:  leaf1-aaaaaaaaaa
  Active revision:     leaf1-2222222222
  Recovery revision:   leaf1-3333333333
  Applied revision:    leaf1-cccccccccc
  Applied epoch:       1
  Staged revision:     leaf1-bbbbbbbbbb
  Staged class:        SessionReset
  Drift detected:      2026-12-01T10:30:00Z
  Drift paths:
    /interfaces/interface[name=eth1]/config/mtu
    /interfaces/interface[name=eth2]/config/description
  Conditions:
    TYPE     STATUS  REASON           MESSAGE
    Drifted  True    OutOfBandChange  The element differs from its committed revision at 2 paths.
    Staged   True    Staged           -
`

// wantNotEnrolled is what show prints for an element with no deployment.
const wantNotEnrolled = `Element show/spare1
  Current revision:  -
  Conditions: -

Deployment
  Not enrolled: the element has no ConfigDeployment.
`

// Show on a fixture element and deployment prints the conditions, each
// revision name, the staged class and the drift paths. An element with no
// deployment prints that it is not enrolled. An unknown element exits
// non-zero naming it.
func TestElementShow(t *testing.T) {
	env := testenv.Start(t)
	ctx := t.Context()

	user, err := env.Environment.AddUser(envtest.User{Name: "operator", Groups: []string{"system:masters"}}, nil)
	if err != nil {
		t.Fatalf("add user: %v", err)
	}
	kubeconfig, err := user.KubeConfig()
	if err != nil {
		t.Fatalf("kubeconfig: %v", err)
	}
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, kubeconfig, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", path)

	if err := env.Client.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: showNamespace}}); err != nil {
		t.Fatal(err)
	}
	at := metav1.NewTime(time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC))

	// What the controller writes on an element whose intent resolves.
	element := &cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Namespace: showNamespace, Name: "leaf1"},
		Spec:       cometv1alpha1.NetworkElementSpec{Site: "site-1"},
	}
	if err := env.Client.Create(ctx, element); err != nil {
		t.Fatal(err)
	}
	element.Status.CurrentRevisionRef = &cometv1alpha1.RevisionReference{Name: currentRevision, Digest: currentDigest}
	element.Status.Conditions = []metav1.Condition{
		{Type: cometv1alpha1.NetworkElementReady, Status: metav1.ConditionTrue, Reason: cometv1alpha1.ReasonResolved, LastTransitionTime: at},
		{Type: cometv1alpha1.NetworkElementIntentResolved, Status: metav1.ConditionTrue, Reason: cometv1alpha1.ReasonResolved, Message: "The intent resolves to a revision.", LastTransitionTime: at},
	}
	if err := env.Client.Status().Update(ctx, element); err != nil {
		t.Fatal(err)
	}
	if err := env.Client.Create(ctx, &cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Namespace: showNamespace, Name: "spare1"},
		Spec:       cometv1alpha1.NetworkElementSpec{Site: "site-1"},
	}); err != nil {
		t.Fatal(err)
	}

	// A deployment reaches a promoted epoch only as the API allows: created
	// on Shadow at epoch zero, moved to Managed, then promoted.
	deployment := &cometv1alpha1.ConfigDeployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: showNamespace, Name: element.Name},
		Spec: cometv1alpha1.ConfigDeploymentSpec{
			NetworkElementRef:    cometv1alpha1.ObjectIdentity{Name: element.Name, UID: string(element.UID)},
			Source:               cometv1alpha1.ConfigSourceShadow,
			CandidateRevisionRef: &cometv1alpha1.RolloutObjectReference{Name: candidateName},
		},
	}
	if err := env.Client.Create(ctx, deployment); err != nil {
		t.Fatal(err)
	}
	deployment.Spec.Source = cometv1alpha1.ConfigSourceManaged
	if err := env.Client.Update(ctx, deployment); err != nil {
		t.Fatalf("move the deployment to Managed: %v", err)
	}
	deployment.Spec.ActivationEpoch = 1
	deployment.Spec.ActiveRevisionRef = &cometv1alpha1.RolloutObjectReference{Name: activeRevision}
	deployment.Spec.ActivationDependencyDigest = activeDigest
	deployment.Spec.RenderedDigest = renderedDigest
	deployment.Spec.AuthorizationRef = &cometv1alpha1.ObjectIdentity{Name: "release-1", UID: "uid-release-1"}
	deployment.Spec.ReleaseSequence = 1
	deployment.Spec.Activation = &cometv1alpha1.ActivationSettings{StabilizationSeconds: 30, ApplyTimeoutSeconds: 60}
	deployment.Spec.Recovery = &cometv1alpha1.Recovery{
		TargetRevisionRef:      &cometv1alpha1.RolloutObjectReference{Name: recoveryName},
		TargetDependencyDigest: recoveryDigest,
	}
	if err := env.Client.Update(ctx, deployment); err != nil {
		t.Fatalf("promote the deployment: %v", err)
	}
	// What the agent reports.
	deployment.Status.AppliedEpoch = 1
	deployment.Status.AppliedRevision = appliedRevision
	deployment.Status.Staged = &cometv1alpha1.StagedRevision{
		Revision: stagedRevision, Digest: currentDigest, RenderedDigest: renderedDigest,
		Class: cometv1alpha1.ChangeClassSessionReset, ValidatedAt: at,
	}
	deployment.Status.Drift = &cometv1alpha1.DriftReport{
		DetectedAt: at,
		Paths:      []string{"/interfaces/interface[name=eth1]/config/mtu", "/interfaces/interface[name=eth2]/config/description"},
	}
	deployment.Status.Conditions = []metav1.Condition{
		{Type: cometv1alpha1.DeploymentConditionStaged, Status: metav1.ConditionTrue, Reason: cometv1alpha1.DeploymentReasonStaged, LastTransitionTime: at},
		{Type: cometv1alpha1.DeploymentConditionDrifted, Status: metav1.ConditionTrue, Reason: cometv1alpha1.DeploymentReasonOutOfBandChange, Message: "The element differs from its committed revision at 2 paths.", LastTransitionTime: at},
	}
	if err := env.Client.Status().Update(ctx, deployment); err != nil {
		t.Fatalf("write the deployment's status: %v", err)
	}

	// show runs the whole command line, as comet does.
	show := func(t *testing.T, name string) (code int, stdout, stderr string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code = runCommand(ctx, newRootCommand("test"), []string{"element", "show", name, "--namespace", showNamespace}, &out, &errOut)

		return code, out.String(), errOut.String()
	}

	t.Run("an element and its deployment", func(t *testing.T) {
		code, stdout, stderr := show(t, "leaf1")
		if code != 0 || stderr != "" {
			t.Fatalf("exit %d, stderr %q, want 0 and no error", code, stderr)
		}
		if stdout != wantShown {
			t.Errorf("show printed:\n%s\nwant:\n%s", stdout, wantShown)
		}
		// The acceptance list, item by item, so that a change of layout
		// cannot drop one unseen.
		for _, want := range []string{
			"IntentResolved", "Ready", "Drifted", "Staged", "OutOfBandChange",
			currentRevision, candidateName, activeRevision, recoveryName, appliedRevision, stagedRevision,
			string(cometv1alpha1.ChangeClassSessionReset),
			"/interfaces/interface[name=eth1]/config/mtu", "/interfaces/interface[name=eth2]/config/description",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("show does not print %q", want)
			}
		}
	})

	t.Run("an element with no deployment", func(t *testing.T) {
		code, stdout, stderr := show(t, "spare1")
		if code != 0 || stderr != "" {
			t.Fatalf("exit %d, stderr %q, want 0 and no error", code, stderr)
		}
		if stdout != wantNotEnrolled {
			t.Errorf("show printed:\n%s\nwant:\n%s", stdout, wantNotEnrolled)
		}
	})

	t.Run("an unknown element", func(t *testing.T) {
		code, stdout, stderr := show(t, "absent")
		if code == 0 || stdout != "" {
			t.Errorf("exit %d, stdout %q, want a failure and no output", code, stdout)
		}
		if want := `network element "absent" not found in namespace "` + showNamespace + `"`; !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to say %q", stderr, want)
		}
	})
}
