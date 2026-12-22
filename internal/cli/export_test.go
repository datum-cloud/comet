// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/testenv"
)

// goldenInventory is the file the export must write for the fixture elements.
// It lives in the SSH tool's test data, where a test next to its loader reads
// it too: the two sides share the file, not code.
const goldenInventory = "../sshtool/inventory/testdata/exported.golden.yaml"

// fixture describes one element of the export test.
type fixture struct {
	name          string
	site          string
	lifecycle     cometv1alpha1.Lifecycle
	ready         metav1.ConditionStatus
	role          string
	failureDomain string
	addresses     []string
	platform      string
}

// fixtures are a Ready element with site, role and failure domain, a Ready
// element with no failure domain, an element that is not Ready and a Retired
// element. They are created out of name order.
var fixtures = []fixture{
	{
		name: "tor1", site: "site-b", ready: metav1.ConditionTrue,
		role: "tor", addresses: []string{"192.0.2.21"}, platform: "switch-os",
	},
	{
		name: "old1", site: "site-a", lifecycle: cometv1alpha1.LifecycleRetired, ready: metav1.ConditionTrue,
		role: "edge", failureDomain: "pair-1", addresses: []string{"192.0.2.31"}, platform: "router-os",
	},
	{
		name: "edge1", site: "site-a", ready: metav1.ConditionTrue,
		role: "edge", failureDomain: "pair-1", addresses: []string{"192.0.2.11", "192.0.2.12"}, platform: "router-os",
	},
	{
		name: "agg1", site: "site-a", ready: metav1.ConditionFalse,
		role: "agg", failureDomain: "pair-2", addresses: []string{"192.0.2.41"}, platform: "router-os",
	},
}

func (f fixture) element(namespace string) *cometv1alpha1.NetworkElement {
	e := &cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: f.name},
		Spec:       cometv1alpha1.NetworkElementSpec{Site: f.site, Lifecycle: f.lifecycle},
	}
	e.Status.Resolved = &cometv1alpha1.ResolvedReach{
		ElementReach: cometv1alpha1.ElementReach{
			Role:        f.role,
			PlatformRef: &cometv1alpha1.InventoryObjectReference{Name: f.platform},
			GNMI:        &cometv1alpha1.GNMIReach{Addresses: f.addresses, Port: cometv1alpha1.DefaultGNMIPort},
		},
		FailureDomain: f.failureDomain,
	}
	meta.SetStatusCondition(&e.Status.Conditions, metav1.Condition{
		Type:   cometv1alpha1.NetworkElementReady,
		Status: f.ready,
		Reason: cometv1alpha1.ReasonResolved,
	})

	return e
}

// execute runs "comet element" with args and returns what it wrote to
// standard output.
func execute(t *testing.T, args ...string) (string, error) {
	t.Helper()

	var stdout bytes.Buffer

	cmd := NewElementCommand()
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetArgs(args)
	cmd.SetOut(&stdout)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetContext(t.Context())

	err := cmd.Execute()

	return stdout.String(), err
}

// The export of the fixture elements equals the golden file that comet-ssh's
// loader is tested against: the two Ready devices, with hosts, groups and
// platform names, and no port, username, key or transport.
func TestElementExport(t *testing.T) {
	env := testenv.Start(t)

	want, err := os.ReadFile(goldenInventory)
	if err != nil {
		t.Fatal(err)
	}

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

	ctx := t.Context()

	for _, ns := range []string{"export", "other", "empty"} {
		if err := env.Client.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatalf("create namespace %s: %v", ns, err)
		}
	}

	for _, f := range fixtures {
		e := f.element("export")
		status := e.Status

		if err := env.Client.Create(ctx, e); err != nil {
			t.Fatalf("create element %s: %v", f.name, err)
		}

		e.Status = status
		if err := env.Client.Status().Update(ctx, e); err != nil {
			t.Fatalf("write status of element %s: %v", f.name, err)
		}
	}

	// A Ready element in another namespace is not exported.
	stray := fixture{
		name: "stray1", site: "site-c", ready: metav1.ConditionTrue,
		role: "tor", addresses: []string{"192.0.2.51"}, platform: "switch-os",
	}.element("other")
	strayStatus := stray.Status

	if err := env.Client.Create(ctx, stray); err != nil {
		t.Fatalf("create element stray1: %v", err)
	}

	stray.Status = strayStatus
	if err := env.Client.Status().Update(ctx, stray); err != nil {
		t.Fatalf("write status of element stray1: %v", err)
	}

	t.Run("standard output equals the golden file", func(t *testing.T) {
		got, err := execute(t, "export", "--namespace", "export")
		if err != nil {
			t.Fatalf("export: %v", err)
		}

		if got != string(want) {
			t.Errorf("export wrote:\n%s\nwant %s:\n%s", got, goldenInventory, want)
		}

		for _, key := range []string{"port", "username", "ssh_key", "transport"} {
			if strings.Contains(got, key+":") {
				t.Errorf("export wrote the key %q:\n%s", key, got)
			}
		}
	})

	t.Run("output file replaces an earlier one and leaves no temporary file", func(t *testing.T) {
		dir := t.TempDir()
		out := filepath.Join(dir, "inventory.yaml")

		if err := os.WriteFile(out, []byte("devices: []\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		stdout, err := execute(t, "export", "-n", "export", "--output", out)
		if err != nil {
			t.Fatalf("export: %v", err)
		}

		if stdout != "" {
			t.Errorf("standard output = %q, want empty", stdout)
		}

		got, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}

		if !bytes.Equal(got, want) {
			t.Errorf("%s holds:\n%s\nwant:\n%s", out, got, want)
		}

		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}

		if len(entries) != 1 {
			t.Errorf("%s holds %d files, want only inventory.yaml", dir, len(entries))
		}
	})

	t.Run("a namespace with no exported element is an error and writes nothing", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "inventory.yaml")

		_, err := execute(t, "export", "--namespace", "empty", "--output", out)
		if err == nil || !strings.Contains(err.Error(), "no network element that is Ready and not Retired") {
			t.Fatalf("error = %v, want it to say no element is exported", err)
		}

		if _, err := os.Stat(out); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("stat %s: %v, want not exist", out, err)
		}
	})

	t.Run("an unknown context is an error", func(t *testing.T) {
		if _, err := execute(t, "export", "--namespace", "export", "--context", "missing"); err == nil {
			t.Fatal("export succeeded with a context the kubeconfig does not have")
		}
	})
}

// exportInventory decides what is exported without a cluster.
func TestExportInventory(t *testing.T) {
	elements := make([]cometv1alpha1.NetworkElement, 0, len(fixtures)+1)
	for _, f := range fixtures {
		elements = append(elements, *f.element("export"))
	}

	// An element the controller has not reconciled yet has no conditions.
	elements = append(elements, cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Name: "new1"},
		Spec:       cometv1alpha1.NetworkElementSpec{Site: "site-a"},
	})

	inv, err := exportInventory(elements)
	if err != nil {
		t.Fatalf("exportInventory: %v", err)
	}

	want := []sshDevice{
		{Name: "edge1", Host: "192.0.2.11", Platform: "router-os", Groups: []string{"site-a", "edge", "pair-1"}},
		{Name: "tor1", Host: "192.0.2.21", Platform: "switch-os", Groups: []string{"site-b", "tor"}},
	}
	if !reflect.DeepEqual(inv.Devices, want) {
		t.Errorf("devices = %+v, want %+v", inv.Devices, want)
	}
}

// A Ready element that lacks what a device needs fails the export by name.
func TestExportInventoryRefusesIncompleteElement(t *testing.T) {
	ready := fixtures[0]

	cases := map[string]struct {
		change func(*cometv1alpha1.NetworkElement)
		want   string
	}{
		"no resolved reach": {func(e *cometv1alpha1.NetworkElement) { e.Status.Resolved = nil }, "no resolved management address"},
		"no address":        {func(e *cometv1alpha1.NetworkElement) { e.Status.Resolved.GNMI.Addresses = nil }, "no resolved management address"},
		"control in role":   {func(e *cometv1alpha1.NetworkElement) { e.Status.Resolved.Role = "a\x1bb" }, "contains control characters"},
		"no platform":       {func(e *cometv1alpha1.NetworkElement) { e.Status.Resolved.PlatformRef = nil }, "no resolved platform"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := ready.element("export")
			tc.change(e)

			_, err := exportInventory([]cometv1alpha1.NetworkElement{*e})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), `"tor1"`) {
				t.Fatalf("error = %v, want %q naming the element", err, tc.want)
			}
		})
	}
}

// Empty and repeated values are left out of the groups.
func TestGroups(t *testing.T) {
	if got, want := groups("site-a", "", "site-a", "pair-1"), []string{"site-a", "pair-1"}; !reflect.DeepEqual(got, want) {
		t.Errorf("groups = %v, want %v", got, want)
	}

	if got := groups("", ""); got != nil {
		t.Errorf("groups of empty values = %v, want none", got)
	}
}
