// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package manager

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ctrl "sigs.k8s.io/controller-runtime"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

func TestRunVersion(t *testing.T) {
	isolateKubeconfig(t)
	var stdout, stderr bytes.Buffer
	if code := Run("comet-test", "v1.2.3", []string{"--version"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	if got, want := stdout.String(), "comet-test version v1.2.3\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
}

func TestRunBadArguments(t *testing.T) {
	isolateKubeconfig(t)
	tests := map[string][]string{
		"unknown flag":        {"--bogus"},
		"positional argument": {"bogus"},
	}
	for name, args := range tests {
		t.Run(name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := Run("comet-test", "v1.2.3", args, &stdout, &stderr); code != 2 {
				t.Errorf("exit code = %d, want 2", code)
			}
			if stderr.Len() == 0 {
				t.Error("stderr is empty, want the reason")
			}
		})
	}
}

// A component's own flags are parsed with the manager's and then checked,
// except with --version.
func TestRunWithFlags(t *testing.T) {
	isolateKubeconfig(t)
	for name, tc := range map[string]struct {
		args   []string
		code   int
		stderr string
	}{
		"unset":        {nil, 2, `Error: site "" refused`},
		"set":          {[]string{"--site=site-a", "--leader-elect"}, 2, `Error: site "site-a" refused`},
		"with version": {[]string{"--version"}, 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var site *string
			// The check always fails, so that Run never sets the process's
			// logger, which TestRunNoKubeconfig reads.
			flags := Flags{
				Add:   func(fs *flag.FlagSet) { site = fs.String("site", "", "") },
				Check: func() error { return fmt.Errorf("site %q refused", *site) },
			}
			var stdout, stderr bytes.Buffer
			if code := RunWithFlags("comet-test", "v1.2.3", tc.args, &stdout, &stderr, flags); code != tc.code {
				t.Errorf("exit code = %d, want %d (stderr %q)", code, tc.code, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.stderr) {
				t.Errorf("stderr = %q, want %q", stderr.String(), tc.stderr)
			}
		})
	}
}

// A component that must not run beside another replica refuses to start without
// leader election.
func TestRunNeedsLeaderElection(t *testing.T) {
	isolateKubeconfig(t)
	const refusal = "Error: comet-test needs --leader-elect: only one may write"
	for name, tc := range map[string]struct {
		args   []string
		code   int
		stderr string
	}{
		"unset":        {nil, 2, refusal},
		"switched off": {[]string{"--leader-elect=false"}, 2, refusal},
		// It gets as far as the component's own check.
		"set":          {[]string{"--leader-elect"}, 2, "Error: checked"},
		"with version": {[]string{"--version"}, 0, ""},
	} {
		t.Run(name, func(t *testing.T) {
			flags := Flags{Check: func() error { return errors.New("checked") }, LeaderElectionReason: "only one may write"}
			var stdout, stderr bytes.Buffer
			if code := RunWithFlags("comet-test", "v1.2.3", tc.args, &stdout, &stderr, flags); code != tc.code {
				t.Errorf("exit code = %d, want %d (stderr %q)", code, tc.code, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.stderr) {
				t.Errorf("stderr = %q, want %q", stderr.String(), tc.stderr)
			}
		})
	}
}

// Without a kubeconfig the manager fails before it starts.
func TestRunNoKubeconfig(t *testing.T) {
	isolateKubeconfig(t)
	var stdout, stderr bytes.Buffer
	if code := Run("comet-test", "v1.2.3", nil, &stdout, &stderr); code != 1 {
		t.Fatalf("exit code = %d, want 1 (stderr %q)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "load kubeconfig") {
		t.Errorf("stderr = %q, want the kubeconfig error", stderr.String())
	}
}

// Run calls the setups in order, with a manager whose scheme knows comet's
// kinds, and fails without starting the manager when one fails.
func TestRunSetups(t *testing.T) {
	isolateKubeconfig(t)
	// Nothing listens here; the manager is never started.
	const kubeconfig = `apiVersion: v1
kind: Config
clusters: [{name: test, cluster: {server: "http://127.0.0.1:1"}}]
contexts: [{name: test, context: {cluster: test}}]
current-context: test
`
	if err := os.WriteFile(os.Getenv("KUBECONFIG"), []byte(kubeconfig), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls []string
	first := func(mgr ctrl.Manager) error {
		calls = append(calls, "first")
		if !mgr.GetScheme().Recognizes(cometv1alpha1.GroupVersion.WithKind("NetworkElement")) {
			t.Error("the manager's scheme does not know NetworkElement")
		}

		return nil
	}
	second := func(ctrl.Manager) error {
		calls = append(calls, "second")

		return errors.New("setup refused")
	}
	third := func(ctrl.Manager) error {
		calls = append(calls, "third")

		return nil
	}
	var stdout, stderr bytes.Buffer
	args := []string{"--health-probe-bind-address=0"}
	if code := Run("comet-test", "v1.2.3", args, &stdout, &stderr, first, second, third); code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if got := strings.Join(calls, " "); got != "first second" {
		t.Errorf("setups called = %q, want first second", got)
	}

	// Run logs the error, but controller-runtime keeps the first logger a
	// process sets, which an earlier test's Run may have done. So the error
	// itself is checked on start.
	err := start("comet-test", "0", "0", false, []Setup{second})
	if err == nil || err.Error() != "set up comet-test: setup refused" {
		t.Errorf("start error = %v, want the setup error", err)
	}
}

// A component's own flags are parsed next to the manager's, and need no check.
func TestRunWithFlagsUnchecked(t *testing.T) {
	isolateKubeconfig(t)
	var site string
	bind := func(fs *flag.FlagSet) { fs.StringVar(&site, "site", "", "The site.") }
	var stdout, stderr bytes.Buffer
	if code := RunWithFlags("comet-test", "v1.2.3", []string{"--site=site-a", "--version"}, &stdout, &stderr, Flags{Add: bind}); code != 0 {
		t.Errorf("exit code = %d, want 0 (stderr %q)", code, stderr.String())
	}
	if site != "site-a" {
		t.Errorf("site = %q, want site-a", site)
	}
	if code := Run("comet-test", "v1.2.3", []string{"--site=site-a", "--version"}, &stdout, &stderr); code != 2 {
		t.Errorf("exit code without the flag = %d, want 2", code)
	}
}

// isolateKubeconfig points every kubeconfig source the manager reads at
// nothing, so a test can never reach a developer's cluster: KUBECONFIG names
// a missing file, HOME is empty, and the in-cluster variables are unset.
func isolateKubeconfig(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("KUBECONFIG", filepath.Join(home, "missing-kubeconfig"))
	for _, name := range []string{"KUBERNETES_SERVICE_HOST", "KUBERNETES_SERVICE_PORT"} {
		t.Setenv(name, "") // restores the original value after the test
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("unset %s: %v", name, err)
		}
	}
}
