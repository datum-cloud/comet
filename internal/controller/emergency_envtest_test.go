// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// TestEmergencyDeletes runs the commands under "Emergency changes" in
// docs/design.md, with the controller's generated role as its only
// permissions.
func TestEmergencyDeletes(t *testing.T) {
	env := startController(t)
	admin, err := env.Environment.AddUser(envtest.User{Name: "cluster-admin", Groups: []string{"system:masters"}}, &rest.Config{})
	if err != nil {
		t.Fatal(err)
	}
	ctl, err := admin.Kubectl()
	if err != nil {
		t.Fatal(err)
	}
	kubectl := func(args ...string) error {
		_, stderr, err := ctl.Run(args...)
		if err == nil {
			return nil
		}
		message, readErr := io.ReadAll(stderr)
		if readErr != nil {
			t.Fatal(readErr)
		}

		return fmt.Errorf("%w: %s", err, message)
	}
	// Not newFixture, whose cleanup needs the permissions removed below. The API
	// server ends with the test.
	f := &fixture{Client: authoringClient{env.clients[deploymentRepo]}, ns: testNamespace, agent: env.clients[cometAgent], clients: env.clients}
	inventory := &cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "element-2"},
		Spec:       f.element(t, func(*cometv1alpha1.NetworkElement) {}).Spec,
	}
	inventory.Spec.Serial = "SN-element-2"
	// The Fleet sync may not set reach.
	inventory.Spec.Reach = nil
	f.createAs(t, fleetSync, inventory)
	f.enroll(t, baseline)
	d := f.waitDeployment(t, "Baseline", onSource(baseline))

	if err := kubectl("apply", "-f", filepath.Join("..", "..", "config", "rbac", "role.yaml")); err != nil {
		t.Fatal(err)
	}
	if err := kubectl("create", "clusterrolebinding", cometController, "--clusterrole="+cometController,
		"--serviceaccount="+testNamespace+":"+cometController); err != nil {
		t.Fatal(err)
	}
	everything := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "test-identities"}}
	if err := env.Client.Delete(t.Context(), everything); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		writer, resource string
		obj              client.Object
	}{
		{cometController, "configdeployment", d},
		{fleetSync, "networkelement", inventory},
	} {
		t.Run(tc.resource, func(t *testing.T) {
			as := "--as=" + testUsername(tc.writer)
			remove := []string{"-n", testNamespace, "delete", tc.resource, tc.obj.GetName()}
			// The API server takes a moment to see the binding go.
			eventually(t, func() error {
				err := kubectl(append([]string{as, "--dry-run=server"}, remove...)...)
				if err == nil || !strings.Contains(err.Error(), "forbidden: User") {
					return fmt.Errorf("delete as %s alone = %w, want it forbidden by RBAC", tc.writer, err)
				}

				return nil
			})
			// The group passes RBAC, and admission still wants the writer.
			err := kubectl(append([]string{"--as=" + testUsername(stranger), "--as-group=system:masters"}, remove...)...)
			if err == nil || !strings.Contains(err.Error(), "is not the identity of writer "+tc.writer) {
				t.Errorf("delete as another user in the group = %v, want it refused by admission", err)
			}
			if err := kubectl(append([]string{as, "--as-group=system:masters"}, remove...)...); err != nil {
				t.Fatal(err)
			}
		})
	}

	if err := env.Client.Get(t.Context(), client.ObjectKeyFromObject(inventory), &cometv1alpha1.NetworkElement{}); !apierrors.IsNotFound(err) {
		t.Errorf("get the element after its delete = %v, want not found", err)
	}
	// The enrollment is still there, so the controller creates a deployment
	// that nothing has been promoted on.
	eventually(t, func() error {
		created := &cometv1alpha1.ConfigDeployment{}
		if err := env.Client.Get(t.Context(), client.ObjectKeyFromObject(d), created); err != nil {
			return err
		}
		if created.UID == d.UID || created.Spec.ActivationEpoch != 0 || created.Spec.Recovery != nil {
			return fmt.Errorf("deployment = %+v, want a new one", created)
		}

		return nil
	})
}
