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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/testenv"
)

const galacticNamespace = "show-galactic"

// wantGalacticSessions is what show prints for an element whose neighbors
// carry Galactic status: one line per neighbor in name order, an empty field
// as "-", a neighbor with no status and one of another element left out.
const wantGalacticSessions = `Element show-galactic/edge1
  Current revision:  -
  Conditions: -

Deployment
  Not enrolled: the element has no ConfigDeployment.

Galactic sessions
  NEIGHBOR      NODE    PEER STATE   FABRIC REVISION
  edge1-spine1  node-a  ESTABLISHED  fabric-0a1b2c
  edge1-spine2  node-b  -            -
  edge1-spine3  -       -            -
`

// Show on an element whose neighbors carry Galactic status prints the node,
// the peer state and the fabric revision of each. Show on an element whose
// neighbors carry none prints no Galactic section, whether the element has
// no neighbors or only neighbors without the status.
func TestElementShowGalacticSessions(t *testing.T) {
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

	if err := env.Client.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: galacticNamespace}}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"edge1", "edge2", "edge3"} {
		if err := env.Client.Create(ctx, &cometv1alpha1.NetworkElement{
			ObjectMeta: metav1.ObjectMeta{Namespace: galacticNamespace, Name: name},
			Spec:       cometv1alpha1.NetworkElementSpec{Site: "site-1"},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// neighbor creates a neighbor of an element and, when galactic is not
	// nil, writes that status, as comet-galactic does.
	neighbor := func(name, element, address string, galactic *cometv1alpha1.BGPNeighborGalacticStatus) {
		t.Helper()
		n := &cometv1alpha1.BGPNeighbor{
			ObjectMeta: metav1.ObjectMeta{Namespace: galacticNamespace, Name: name},
			Spec: cometv1alpha1.BGPNeighborSpec{
				NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: element},
				PeerASN:           64497,
				Address:           address,
				AddressFamilies:   []cometv1alpha1.AddressFamily{{AFI: cometv1alpha1.AFIIPv4, SAFI: cometv1alpha1.SAFIUnicast}},
			},
		}
		if err := env.Client.Create(ctx, n); err != nil {
			t.Fatalf("create neighbor %s: %v", name, err)
		}
		if galactic == nil {
			return
		}
		n.Status.Galactic = galactic
		if err := env.Client.Status().Update(ctx, n); err != nil {
			t.Fatalf("write the status of neighbor %s: %v", name, err)
		}
	}
	// Created out of name order, to see the output sorted.
	neighbor("edge1-spine3", "edge1", "192.0.2.3", &cometv1alpha1.BGPNeighborGalacticStatus{})
	neighbor("edge1-spine2", "edge1", "192.0.2.2", &cometv1alpha1.BGPNeighborGalacticStatus{Node: "node-b"})
	neighbor("edge1-spine1", "edge1", "192.0.2.1", &cometv1alpha1.BGPNeighborGalacticStatus{
		Node: "node-a", PeerState: "ESTABLISHED", FabricRevision: "fabric-0a1b2c",
	})
	neighbor("edge1-plain", "edge1", "192.0.2.4", nil)
	// Another element's neighbor with the status is not edge1's.
	neighbor("edge3-spine1", "edge3", "192.0.2.5", &cometv1alpha1.BGPNeighborGalacticStatus{Node: "node-c"})
	// edge2 has neighbors, none with the status.
	neighbor("edge2-spine1", "edge2", "192.0.2.6", nil)

	show := func(t *testing.T, name string) (code int, stdout, stderr string) {
		t.Helper()
		var out, errOut bytes.Buffer
		code = runCommand(ctx, newRootCommand("test"), []string{"element", "show", name, "--namespace", galacticNamespace}, &out, &errOut)

		return code, out.String(), errOut.String()
	}

	t.Run("neighbors with Galactic status", func(t *testing.T) {
		code, stdout, stderr := show(t, "edge1")
		if code != 0 || stderr != "" {
			t.Fatalf("exit %d, stderr %q, want 0 and no error", code, stderr)
		}
		if stdout != wantGalacticSessions {
			t.Errorf("show printed:\n%s\nwant:\n%s", stdout, wantGalacticSessions)
		}
		for _, want := range []string{"node-a", "ESTABLISHED", "fabric-0a1b2c"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("show does not print %q", want)
			}
		}
		for _, absent := range []string{"edge1-plain", "edge3-spine1", "node-c"} {
			if strings.Contains(stdout, absent) {
				t.Errorf("show prints %q, which is not a Galactic session of the element", absent)
			}
		}
	})

	t.Run("neighbors with no Galactic status", func(t *testing.T) {
		code, stdout, stderr := show(t, "edge2")
		if code != 0 || stderr != "" {
			t.Fatalf("exit %d, stderr %q, want 0 and no error", code, stderr)
		}
		if strings.Contains(stdout, "Galactic") {
			t.Errorf("show prints a Galactic section for an element whose neighbors carry no status:\n%s", stdout)
		}
		if !strings.Contains(stdout, "Deployment") {
			t.Errorf("show does not print the deployment section:\n%s", stdout)
		}
	})
}
