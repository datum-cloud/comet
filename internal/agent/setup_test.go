// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"flag"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// parseOptions parses args, after the required flags, as comet-agent does.
func parseOptions(t *testing.T, files providerFiles, args ...string) *Options {
	t.Helper()
	opts := &Options{Version: "test"}
	fs := flag.NewFlagSet("comet-agent", flag.ContinueOnError)
	opts.AddFlags(fs)
	required := []string{"--site=" + testSite, "--provider-tls-cert=" + files.cert, "--provider-tls-key=" + files.key, "--provider-ca=" + files.ca}
	if err := fs.Parse(append(required, args...)); err != nil {
		t.Fatal(err)
	}

	return opts
}

func TestOptionsApplySettings(t *testing.T) {
	files := providerFiles{cert: "cert.pem", key: "key.pem", ca: "ca.pem"}
	opts := parseOptions(t, files)
	if opts.HoldDown != defaultHoldDown || opts.FlapCount != defaultFlapCount || opts.FlapWindow != defaultFlapWindow {
		t.Errorf("unset: hold-down %s, flap count %d, flap window %s, want the defaults %s, %d and %s",
			opts.HoldDown, opts.FlapCount, opts.FlapWindow, defaultHoldDown, defaultFlapCount, defaultFlapWindow)
	}
	if err := opts.Check(); err != nil {
		t.Errorf("unset: %v", err)
	}

	for _, tc := range []struct {
		args []string
		// refused names the flag Check refuses, or is empty.
		refused string
	}{
		{args: []string{"--hold-down=-1s"}, refused: "--hold-down"},
		{args: []string{"--flap-window=-1m"}, refused: "--flap-window"},
		{args: []string{"--flap-count=1"}, refused: "--flap-count"},
		{args: []string{"--flap-count=0"}, refused: "--flap-count"},
		{args: []string{"--flap-count=-3"}, refused: "--flap-count"},
		{args: []string{"--hold-down=0", "--flap-window=0", "--flap-count=2"}},
		{args: []string{"--hold-down=5s", "--flap-window=1h", "--flap-count=5"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			err := parseOptions(t, files, tc.args...).Check()
			switch {
			case tc.refused == "" && err != nil:
				t.Errorf("error = %v, want none", err)
			case tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused)):
				t.Errorf("error = %v, want one naming %s", err, tc.refused)
			}
		})
	}
}

// TestOptionsSetupApplies runs the agent that Options.Setup builds, which
// applies epochs on the real clock: it sends an accepted epoch to its element
// and commits it. The epoch has no stabilization window, so nothing waits on
// the clock.
func TestOptionsSetupApplies(t *testing.T) {
	env := newAgentsEnvWith(t, nil)
	opts := parseOptions(t, env.net.files)
	opts.providerDialer = env.net
	if err := opts.Check(); err != nil {
		t.Fatal(err)
	}
	mgr, err := ctrl.NewManager(env.agent.Config, ctrl.Options{
		Scheme:     env.Scheme,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := opts.Setup(mgr); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- mgr.Start(t.Context()) }()
	t.Cleanup(func() {
		// t.Context ends before the cleanups run.
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	})

	f := activationElement(t, env, "setup-applies")
	revision, rendered := managedWith(t, f, 1500)
	epoch := f.releaseWith(t, "setup-applies", revision, rendered,
		cometv1alpha1.ActivationSettings{StabilizationSeconds: 0, ApplyTimeoutSeconds: 5})

	f.waitStage(t, epoch, cometv1alpha1.ActivationStageCommitted)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionAccepted, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonAccepted)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionProgrammed, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	f.waitDeployment(t, cometv1alpha1.DeploymentConditionReady, metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted)
	if c := f.journal(t).Spec.Committed; c == nil || c.Epoch != epoch || c.RenderedDigest != rendered {
		t.Errorf("committed = %+v, want epoch %d", c, epoch)
	}
	wantSets(t, f, 1)
}
