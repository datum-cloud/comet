// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/providers/reference"
	"go.datum.net/comet/pkg/declaration"
	"go.datum.net/comet/pkg/gnmitest"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

const (
	diffNamespace = "network"
	diffElement   = "leaf1"
	eth1Path      = "/interfaces/interface[name=eth1]"

	// The bounds of the difference a deployment's status holds.
	statusPaths = 512
	statusBytes = cometv1alpha1.StagedDiffMaxLength
)

// diffFixture is an element on a fake target that holds eth1 with an MTU of
// 1500, and the cluster objects of an element whose committed revision sets
// exactly that.
type diffFixture struct {
	*connectFixture
	element  *cometv1alpha1.NetworkElement
	platform *cometv1alpha1.Platform
	revision *cometv1alpha1.ConfigRevision
	journal  *cometv1alpha1.ActivationJournal

	// connect replaces Connect in the command, when set.
	connect func(context.Context, *Config, Target) (*Connection, func(), error)
}

func newDiffFixture(t *testing.T) *diffFixture {
	t.Helper()
	f := &diffFixture{connectFixture: newConnectFixture(t, func(c *gnmitest.Config) {
		c.SoftwareVersion = reference.OSTrain
		// The target sets no component's type itself.
		c.InitialConfig = []byte(`{
			"components": {"component": [{"name": "chassis", "state": {"type": "openconfig-platform-types:CHASSIS"}}]},
			"interfaces": {"interface": [{"name": "eth1", "config": {"name": "eth1", "type": "iana-if-type:ethernetCsmacd", "mtu": 1500}}]}
		}`)
	})}

	f.platform = &cometv1alpha1.Platform{
		ObjectMeta: metav1.ObjectMeta{Namespace: diffNamespace, Name: "reference", UID: "uid-platform"},
		Spec: cometv1alpha1.PlatformSpec{
			Provider:         testProvider,
			ProviderPlatform: referencePlatform,
			SemanticsVersion: referenceVersion,
			NeverOwnedPaths:  []string{"/interfaces/interface[name=mgmt0]"},
		},
	}
	// The platform owns every path the reference provider can own, as its
	// requests replace each of them.
	described, err := reference.New().Describe(t.Context(), &providerv1alpha1.DescribeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range described.GetDeclarations()[0].GetOwnablePaths() {
		f.platform.Spec.OwnedPaths = append(f.platform.Spec.OwnedPaths, declaration.FormatPath(path))
	}
	f.element = &cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Namespace: diffNamespace, Name: diffElement, UID: "uid-element"},
		// The serial the fake target reports, which Connect checks.
		Spec: cometv1alpha1.NetworkElementSpec{Site: "site-1", Serial: testSerial},
		Status: cometv1alpha1.NetworkElementStatus{Resolved: &cometv1alpha1.ResolvedReach{ElementReach: cometv1alpha1.ElementReach{
			PlatformRef: &cometv1alpha1.InventoryObjectReference{Name: f.platform.Name},
			GNMI:        &cometv1alpha1.GNMIReach{Addresses: []string{f.host}, Port: f.port, TLSServerName: testServerName},
		}}},
	}

	raw, err := json.Marshal(cometv1alpha1.RevisionConfiguration{Resources: []cometv1alpha1.RevisionResource{{
		APIVersion: cometv1alpha1.GroupVersion.String(), Kind: "Interface", Name: "eth1",
		Spec: runtime.RawExtension{Raw: []byte(`{"networkElementRef":{"name":"leaf1"},"name":"eth1","type":"Ethernet","mtu":1500}`)},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	f.revision = &cometv1alpha1.ConfigRevision{
		ObjectMeta: metav1.ObjectMeta{Namespace: diffNamespace, Name: diffElement + "-" + digest[:10]},
		Spec: cometv1alpha1.ConfigRevisionSpec{
			Target:                     cometv1alpha1.RevisionTarget{Name: diffElement, UID: string(f.element.UID), Serial: testSerial},
			Platform:                   cometv1alpha1.RevisionPlatform{Name: f.platform.Name, UID: string(f.platform.UID), SemanticsVersion: referenceVersion},
			Configuration:              runtime.RawExtension{Raw: raw},
			SemanticsDigest:            digest,
			ActivationDependencyDigest: digest,
		},
	}
	f.journal = &cometv1alpha1.ActivationJournal{
		ObjectMeta: metav1.ObjectMeta{Namespace: diffNamespace, Name: diffElement},
		Spec: cometv1alpha1.ActivationJournalSpec{
			NetworkElementRef: cometv1alpha1.ObjectIdentity{Name: diffElement, UID: string(f.element.UID)},
			DeploymentUID:     "uid-deployment",
			ClusterID:         "uid-cluster",
			HighWater:         1,
			Committed: &cometv1alpha1.JournalCommit{
				DeploymentUID: "uid-deployment", Epoch: 1, Revision: f.revision.Name,
				ActivationDependencyDigest: digest, RenderedDigest: digest,
			},
		},
	}

	return f
}

// run runs "comet element diff" for the fixture's element against a cluster
// that holds the fixture's objects, and returns the exit code and what the
// command wrote.
func (f *diffFixture) run(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := cometv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	var objects []client.Object
	for _, o := range []client.Object{f.element, f.platform, f.revision, f.journal} {
		// A nil pointer of each type is an object the cluster lacks.
		switch v := o.(type) {
		case *cometv1alpha1.ConfigRevision:
			if v == nil {
				continue
			}
		case *cometv1alpha1.ActivationJournal:
			if v == nil {
				continue
			}
		}
		objects = append(objects, o.DeepCopyObject().(client.Object))
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()

	// The root's --config flag, over the command with the cluster client
	// replaced.
	root := &cobra.Command{Use: "comet", SilenceUsage: true, SilenceErrors: true}
	root.PersistentFlags().String(configFlag, "", "")
	root.AddCommand(newElementDiffCommand(&elementCommand{cluster: &clusterOptions{namespace: diffNamespace}, reader: reader, connect: f.connect}))

	var out, errOut bytes.Buffer
	code = runCommand(t.Context(), root, append([]string{"diff", "--config", f.configFile}, args...), &out, &errOut)

	return code, out.String(), errOut.String()
}

func outOfBand(path, value string) *gpb.SetRequest {
	return &gpb.SetRequest{Update: []*gpb.Update{{
		Path: gnmitest.MustParsePath(path), Val: &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: []byte(value)}},
	}}}
}

// With no change on the target, diff prints nothing and exits 0. After an
// out-of-band change, it prints a line for that path and exits 1.
func TestElementDiff(t *testing.T) {
	f := newDiffFixture(t)
	parent := socketParent(t)
	noKubeconfig(t)

	code, stdout, stderr := f.run(t, diffElement)
	if code != 0 || stdout != "" || stderr != "" {
		t.Fatalf("with no change: exit %d, stdout %q, stderr %q, want 0 and no output", code, stdout, stderr)
	}
	wantNoSocketDir(t, parent)
	if got := f.target.Connections(); got != 0 {
		t.Errorf("target connections after the command = %d, want none left open", got)
	}

	if err := f.target.ChangeOutOfBand(outOfBand(eth1Path+"/config/mtu", "9000")); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr = f.run(t, diffElement)
	if want := "~ " + eth1Path + "/config/mtu: 9000 -> 1500\n"; code != 1 || stdout != want || stderr != "" {
		t.Fatalf("after an out-of-band change: exit %d, stdout %q, stderr %q, want 1 and %q", code, stdout, stderr, want)
	}
	if n := len(f.target.SetRequests()); n != 0 {
		t.Errorf("the target received %d Sets, want none", n)
	}
	wantNoSocketDir(t, parent)
}

// A difference of more leaves than a deployment's status holds is printed in
// full: one line per changed leaf, with nothing cut.
func TestElementDiffPrintsEveryLeaf(t *testing.T) {
	f := newDiffFixture(t)
	socketParent(t)
	noKubeconfig(t)

	// Ports that the committed revision does not name, each with config
	// made by hand.
	const ports = statusPaths + 100
	change := &gpb.SetRequest{}
	for i := range ports {
		name := fmt.Sprintf("eth%d", 1000+i)
		change.Update = append(change.Update, outOfBand("/interfaces/interface[name="+name+"]",
			fmt.Sprintf(`{"name":%q,"config":{"name":%q,"type":"iana-if-type:ethernetCsmacd","description":"by hand","mtu":9000}}`, name, name)).Update...)
	}
	if err := f.target.ChangeOutOfBand(change); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := f.run(t, diffElement)
	if code != 1 || stderr != "" {
		t.Fatalf("exit %d, stderr %q, want 1 and no error", code, stderr)
	}
	lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
	if len(lines) <= statusPaths || len(stdout) <= statusBytes {
		t.Fatalf("%d lines of %d bytes, want more than a status holds, %d paths and %d bytes", len(lines), len(stdout), statusPaths, statusBytes)
	}
	for i := range ports {
		at := fmt.Sprintf("/interfaces/interface[name=eth%d]/config/", 1000+i)
		for _, leaf := range []string{"description", "mtu"} {
			if !strings.Contains(stdout, "- "+at+leaf+": ") {
				t.Fatalf("no line for %s%s", at, leaf)
			}
		}
	}
	for _, line := range lines {
		if !strings.HasPrefix(line, "+ /") && !strings.HasPrefix(line, "- /") && !strings.HasPrefix(line, "~ /") {
			t.Fatalf("line %q is not one changed leaf", line)
		}
	}
}

// Diff on an element whose journal has no commit, or that has no journal,
// fails saying that nothing is committed, and the fake target reports no
// connection.
func TestElementDiffNothingCommitted(t *testing.T) {
	for name, change := range map[string]func(*diffFixture){
		"a journal with no commit": func(f *diffFixture) { f.journal.Spec.Committed = nil },
		"no journal":               func(f *diffFixture) { f.journal = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f := newDiffFixture(t)
			parent := socketParent(t)
			noKubeconfig(t)
			change(f)

			code, stdout, stderr := f.run(t, diffElement)
			if code != 2 || stdout != "" {
				t.Errorf("exit %d, stdout %q, want 2 and no output", code, stdout)
			}
			if want := "nothing is committed for element " + diffNamespace + "/" + diffElement; !strings.Contains(stderr, want) {
				t.Errorf("stderr = %q, want it to say %q", stderr, want)
			}
			if got := f.target.Connections(); got != 0 {
				t.Errorf("target connections = %d, want none", got)
			}
			if n := len(f.target.GetRequests()); n != 0 {
				t.Errorf("the target received %d Gets, want none", n)
			}
			// No provider was started either.
			wantNoSocketDir(t, parent)
		})
	}
}

// Every other failure exits 2, names what is wrong and, when the cluster
// alone shows it, opens no gNMI connection.
func TestElementDiffErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*diffFixture)
		args   []string
		want   string
	}{
		"an unknown element": {
			args: []string{"absent"},
			want: `network element "absent" not found in namespace "` + diffNamespace + `"`,
		},
		"a committed revision that is gone": {
			change: func(f *diffFixture) { f.revision = nil },
			args:   []string{diffElement},
			want:   "does not exist",
		},
		"a revision with another digest": {
			change: func(f *diffFixture) {
				f.journal.Spec.Committed.ActivationDependencyDigest = strings.Repeat("0", 64)
			},
			args: []string{diffElement},
			want: "committed digest " + strings.Repeat("0", 64),
		},
		"a journal made for another element": {
			change: func(f *diffFixture) { f.journal.Spec.NetworkElementRef.UID = "uid-earlier" },
			args:   []string{diffElement},
			want:   "was replaced",
		},
		"no spec.serial and no --serial": {
			change: func(f *diffFixture) { f.element.Spec.Serial = "" },
			args:   []string{diffElement},
			want:   "--serial",
		},
		"a --serial other than spec.serial": {
			args: []string{diffElement, "--serial", "SN0002"},
			want: `spec.serial "` + testSerial + `", but --serial names "SN0002"`,
		},
		"no element named":        {want: "accepts 1 arg(s), received 0"},
		"a flag it does not have": {args: []string{diffElement, "--no-such-flag"}, want: "unknown flag"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDiffFixture(t)
			parent := socketParent(t)
			noKubeconfig(t)
			if tc.change != nil {
				tc.change(f)
			}

			code, stdout, stderr := f.run(t, tc.args...)
			if code != 2 || stdout != "" || !strings.Contains(stderr, tc.want) {
				t.Errorf("exit %d, stdout %q, stderr %q, want 2, no output and an error with %q", code, stdout, stderr, tc.want)
			}
			if got := f.target.Connections(); got != 0 {
				t.Errorf("target connections = %d, want none", got)
			}
			wantNoSocketDir(t, parent)
		})
	}
}

// Diff compares an element that has no spec.serial once --serial names the
// serial the target reports, and one that has a spec.serial with the same
// --serial. A device that reports another serial than --serial names is
// refused.
func TestElementDiffSerial(t *testing.T) {
	for name, tc := range map[string]struct {
		specSerial string
		serial     string
		wantCode   int
		wantErr    string
	}{
		"no spec.serial and a matching --serial": {"", testSerial, 0, ""},
		"a spec.serial and the same --serial":    {testSerial, testSerial, 0, ""},
		"no spec.serial and another --serial":    {"", "SN0002", 2, `reports serial "` + testSerial + `", want serial "SN0002"`},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDiffFixture(t)
			parent := socketParent(t)
			noKubeconfig(t)
			f.element.Spec.Serial = tc.specSerial

			code, stdout, stderr := f.run(t, diffElement, "--serial", tc.serial)
			if code != tc.wantCode || stdout != "" {
				t.Fatalf("exit %d, stdout %q, stderr %q, want %d and no output", code, stdout, stderr, tc.wantCode)
			}
			if tc.wantErr == "" && stderr != "" || !strings.Contains(stderr, tc.wantErr) {
				t.Errorf("stderr = %q, want %q", stderr, tc.wantErr)
			}
			if tc.wantCode == 0 && len(f.target.GetRequests()) == 0 {
				t.Error("the target received no Get, want the element's config read")
			}
			wantNoSocketDir(t, parent)
		})
	}
}

// The --serial flag reaches Connect as the serial the element must report,
// with the element still named, and without it no serial is passed.
func TestElementDiffSerialFlag(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"with --serial": {[]string{diffElement, "--serial", "SN0009"}, "SN0009"},
		"without":       {[]string{diffElement}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDiffFixture(t)
			noKubeconfig(t)
			var got *Target
			f.connect = func(_ context.Context, _ *Config, target Target) (*Connection, func(), error) {
				got = &target

				return nil, nil, errors.New("stopped by the test")
			}

			code, _, stderr := f.run(t, tc.args...)
			if code != 2 || !strings.Contains(stderr, "stopped by the test") {
				t.Fatalf("exit %d, stderr %q, want 2 and the test's error", code, stderr)
			}
			if got == nil {
				t.Fatal("diff did not connect")
			}
			if got.Serial != tc.want || got.Element != diffElement || got.Namespace != diffNamespace {
				t.Errorf("target = serial %q, element %s/%s, want serial %q and element %s/%s", got.Serial, got.Namespace, got.Element, tc.want, diffNamespace, diffElement)
			}
			if got.offCluster() {
				t.Error("the target reaches the element by flags, want by name")
			}
		})
	}
}

// A failure of any other command still exits 1.
func TestRunCommandExitCodes(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := runCommand(t.Context(), newRootCommand("test"), []string{"exec"}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "comet-ssh exec") {
		t.Errorf("exit %d, stderr %q, want 1 and the pointer to comet-ssh", code, errOut.String())
	}
}
