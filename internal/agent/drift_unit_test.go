// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	clocktesting "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/internal/providers/reference"
	"go.datum.net/comet/internal/render"
	"go.datum.net/comet/pkg/gnmitest"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// fixedProvider renders one request whatever the revision, and returns config
// as it is.
type fixedProvider struct {
	providerv1alpha1.ProviderClient
	request *gpb.SetRequest
}

func (p fixedProvider) Compile(context.Context, *providerv1alpha1.CompileRequest, ...grpc.CallOption) (*providerv1alpha1.CompileResponse, error) {
	return &providerv1alpha1.CompileResponse{Payload: &providerv1alpha1.Payload{
		Transport: providerv1alpha1.TransportGNMI,
		Body:      &providerv1alpha1.Payload_Gnmi{Gnmi: &providerv1alpha1.GNMIPayload{SetRequest: p.request}},
	}}, nil
}

func (fixedProvider) Normalize(_ context.Context, req *providerv1alpha1.NormalizeRequest, _ ...grpc.CallOption) (*providerv1alpha1.NormalizeResponse, error) {
	return &providerv1alpha1.NormalizeResponse{Payload: req.GetPayload()}, nil
}

func jsonUpdate(path, value string) *gpb.Update {
	return &gpb.Update{Path: gnmitest.MustParsePath(path), Val: &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: []byte(value)}}}
}

// driftOf is the drift report of an element that holds config, against a
// committed revision that renders as one replace per committed update, on a
// platform that owns the paths.
func driftOf(t *testing.T, owned []string, committed, config []*gpb.Update) cometv1alpha1.DriftReport {
	t.Helper()
	platform := testPlatform("reference", "provider-reference", reference.Platform)
	platform.Spec.OwnedPaths, platform.Spec.NeverOwnedPaths = owned, nil
	platform.Status.Declaration = &cometv1alpha1.PlatformDeclaration{SemanticsVersion: platform.Spec.SemanticsVersion}
	in := render.Input{
		Revision: &cometv1alpha1.ConfigRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "leaf1-0123456789"},
			Spec:       cometv1alpha1.ConfigRevisionSpec{Configuration: runtime.RawExtension{Raw: []byte(`{"resources":[]}`)}},
		},
		Platform: platform, OSTrain: reference.OSTrain,
	}
	_, difference, err := compareRevision(t.Context(), fixedProvider{request: &gpb.SetRequest{Replace: committed}}, &gnmi.OwnedConfig{Updates: config}, in)
	if err != nil {
		t.Fatal(err)
	}
	if difference.Class == cometv1alpha1.ChangeClassNoChange {
		t.Fatal("the element does not differ from the committed revision")
	}

	return driftReport(difference)
}

// TestDriftWithholdsValues drifts a leaf that the committed revision's
// request does not set, next to one that it does. The first appears by path
// without its value, in the diff and in the event.
func TestDriftWithholdsValues(t *testing.T) {
	const secret = "s3cr3t-value"
	report := driftOf(t, []string{"/system"},
		[]*gpb.Update{jsonUpdate("/system", `{"config":{"hostname":"leaf1"}}`)},
		[]*gpb.Update{
			jsonUpdate("/system/config/hostname", `"renamed"`),
			jsonUpdate("/system/config/password", `"`+secret+`"`),
		})
	if want := []string{"/system/config/hostname", "/system/config/password"}; !slices.Equal(report.Paths, want) {
		t.Errorf("paths = %q, want %q", report.Paths, want)
	}
	want := `~ /system/config/hostname: "renamed" -> "leaf1"` + "\n" + `- /system/config/password: (value withheld)` + "\n"
	if report.Diff != want || report.DiffTruncated {
		t.Errorf("diff = %q, truncated %t, want %q, whole", report.Diff, report.DiffTruncated, want)
	}
	if strings.Contains(report.Diff+strings.Join(report.Paths, ""), secret) {
		t.Errorf("the report shows a value that the committed revision does not set: %+v", report)
	}

	// The event of a status patch that starts the drift names the paths and
	// holds no value, also not the ones the diff shows.
	recorder := events.NewFakeRecorder(4)
	r := &activationReconciler{events: recorder}
	before := &cometv1alpha1.ConfigDeployment{ObjectMeta: metav1.ObjectMeta{Name: "leaf1"}}
	drifted := before.DeepCopy()
	drifted.Status.Drift = &report
	meta.SetStatusCondition(&drifted.Status.Conditions, metav1.Condition{
		Type: cometv1alpha1.DeploymentConditionDrifted, Status: metav1.ConditionTrue, Reason: cometv1alpha1.DeploymentReasonOutOfBandChange,
	})
	r.driftEvents(before, drifted)
	started := <-recorder.Events
	for _, text := range []string{"Warning " + eventDrifted + " ", "/system/config/hostname", "/system/config/password"} {
		if !strings.Contains(started, text) {
			t.Errorf("event = %q, want it to hold %q", started, text)
		}
	}
	for _, value := range []string{secret, "renamed", `"leaf1"`, withheldValue} {
		if strings.Contains(started, value) {
			t.Errorf("event = %q, want no config value such as %q", started, value)
		}
	}

	// A patch that leaves the deployment drifted records nothing, and the one
	// that clears it one event.
	r.driftEvents(drifted, drifted.DeepCopy())
	r.driftEvents(drifted, before)
	if cleared := <-recorder.Events; !strings.HasPrefix(cleared, "Normal "+eventDriftCleared+" ") || strings.Contains(cleared, "/system") {
		t.Errorf("event = %q, want one Normal %s event that names no path", cleared, eventDriftCleared)
	}
	r.driftEvents(before, before.DeepCopy())
	select {
	case extra := <-recorder.Events:
		t.Errorf("event = %q, want one event per transition", extra)
	default:
	}
}

// withheldValue is what a diff shows in place of a value that the committed
// revision's request does not set.
const withheldValue = "(value withheld)"

// TestDriftReportBounds checks that a report stays within the schema of
// status.drift, and says when it was cut short.
func TestDriftReportBounds(t *testing.T) {
	// many has n leaves whose value has the given length.
	many := func(n, length int) string {
		leaves := map[string]string{}
		for i := range n {
			leaves[fmt.Sprintf("%04d", i)] = strings.Repeat("x", length)
		}
		out, err := json.Marshal(leaves)
		if err != nil {
			t.Fatal(err)
		}

		return string(out)
	}
	for _, tc := range []struct {
		name      string
		leaves    string
		wantPaths int
		truncated bool
		wantDiff  func(int) bool
	}{
		{"within the bounds", many(100, 100), 100, false, func(n int) bool { return n < cometv1alpha1.StagedDiffMaxLength }},
		// 100 lines of over 1000 bytes are more than 64 KiB.
		{"a diff over 64 KiB", many(100, 1000), 100, true, func(n int) bool { return n > cometv1alpha1.StagedDiffMaxLength-1100 }},
		{"over 512 paths", many(maxDriftPaths+88, 1), maxDriftPaths, true, func(n int) bool { return n > 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The committed revision sets the leaves, and the element has none.
			report := driftOf(t, []string{"/a"}, []*gpb.Update{jsonUpdate("/a", tc.leaves)}, nil)
			if len(report.Paths) != tc.wantPaths || report.DiffTruncated != tc.truncated {
				t.Errorf("%d paths, diffTruncated %t, want %d and %t", len(report.Paths), report.DiffTruncated, tc.wantPaths, tc.truncated)
			}
			if n := len(report.Diff); n > cometv1alpha1.StagedDiffMaxLength || !tc.wantDiff(n) {
				t.Errorf("the diff has %d bytes, want it cut to at most %d and no further than a line", n, cometv1alpha1.StagedDiffMaxLength)
			}
			if !strings.HasSuffix(report.Diff, "\n") || !utf8.ValidString(report.Diff) {
				t.Errorf("the diff ends in %q, want whole lines", report.Diff[max(0, len(report.Diff)-20):])
			}
			if len(report.Paths) > maxDriftPaths || !slices.IsSorted(report.Paths) || len(slices.Compact(slices.Clone(report.Paths))) != len(report.Paths) {
				t.Errorf("%d paths, want at most %d, sorted, each once", len(report.Paths), maxDriftPaths)
			}
			for _, p := range report.Paths {
				if len(p) > maxDriftPath {
					t.Errorf("a path has %d bytes, want at most %d", len(p), maxDriftPath)
				}
			}
		})
	}
}

// TestReportDrift checks what the agent writes for each state of its last
// comparison, and that detectedAt stays from the first difference.
func TestReportDrift(t *testing.T) {
	clk := clocktesting.NewFakeClock(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	key := client.ObjectKey{Namespace: installNamespace, Name: "leaf1"}
	journal := func(committed int64) *cometv1alpha1.ActivationJournal {
		j := &cometv1alpha1.ActivationJournal{Spec: cometv1alpha1.ActivationJournalSpec{DeploymentUID: "uid-d"}}
		if committed != 0 {
			j.Spec.Committed = &cometv1alpha1.JournalCommit{DeploymentUID: "uid-d", Epoch: committed, Revision: "leaf1-0123456789"}
		}

		return j
	}
	deployment := func(source cometv1alpha1.ConfigSource) *cometv1alpha1.ConfigDeployment {
		d := &cometv1alpha1.ConfigDeployment{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, UID: "uid-d"}}
		d.Spec.Source = source

		return d
	}
	found := func(paths ...string) *driftFinding {
		return &driftFinding{revision: "leaf1-0123456789", report: cometv1alpha1.DriftReport{Paths: paths, Diff: "- " + paths[0] + ": (value withheld)\n"}}
	}
	r := &activationReconciler{clock: clk, watches: newConfigWatches(clk)}
	// apply writes the report as patchReport does.
	apply := func(d *cometv1alpha1.ConfigDeployment, j *cometv1alpha1.ActivationJournal) {
		if o := r.reportDrift(d, j); o != nil {
			meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{Type: cometv1alpha1.DeploymentConditionDrifted, Status: o.status, Reason: o.reason, Message: o.message})
		}
	}
	condition := func(d *cometv1alpha1.ConfigDeployment) *metav1.Condition {
		return meta.FindStatusCondition(d.Status.Conditions, cometv1alpha1.DeploymentConditionDrifted)
	}

	d := deployment(cometv1alpha1.ConfigSourceManaged)
	apply(d, journal(2))
	if condition(d) != nil || d.Status.Drift != nil {
		t.Fatalf("before any comparison: Drifted %+v, drift %+v, want neither", condition(d), d.Status.Drift)
	}

	r.setDrift(key, &driftState{uid: "uid-d", committed: 2, known: true, found: found("/a")})
	apply(d, journal(2))
	first := d.Status.Drift
	if c := condition(d); c == nil || c.Status != metav1.ConditionTrue || c.Reason != cometv1alpha1.DeploymentReasonOutOfBandChange || first == nil || !first.DetectedAt.Time.Equal(clk.Now()) {
		t.Fatalf("drifted: Drifted %+v, drift %+v, want True with the time of the comparison", c, first)
	}

	// A second change later keeps the time, and a report that did not change
	// leaves the status as it is.
	clk.Step(time.Hour)
	r.setDrift(key, &driftState{uid: "uid-d", committed: 2, known: true, found: found("/a", "/b")})
	apply(d, journal(2))
	if got := d.Status.Drift; !got.DetectedAt.Equal(&first.DetectedAt) || !slices.Equal(got.Paths, []string{"/a", "/b"}) {
		t.Errorf("after a second change: drift %+v, want both paths and detectedAt kept at %s", got, first.DetectedAt)
	}
	before := d.DeepCopy()
	clk.Step(time.Hour)
	apply(d, journal(2))
	if !equality.Semantic.DeepEqual(before.Status, d.Status) {
		t.Errorf("the same report changed the status from %+v to %+v", before.Status, d.Status)
	}

	// A comparison that did not decide, and one with an earlier commit, leave
	// the report as it is.
	for name, state := range map[string]*driftState{
		"undecided":         {uid: "uid-d", committed: 2},
		"an earlier commit": {uid: "uid-d", committed: 1, known: true},
		"another UID":       {uid: "uid-old", committed: 2, known: true},
	} {
		r.setDrift(key, state)
		apply(d, journal(2))
		if !equality.Semantic.DeepEqual(before.Status, d.Status) {
			t.Errorf("%s: the status changed from %+v to %+v", name, before.Status, d.Status)
		}
	}

	r.setDrift(key, &driftState{uid: "uid-d", committed: 2, known: true})
	apply(d, journal(2))
	if c := condition(d); c == nil || c.Status != metav1.ConditionFalse || c.Reason != cometv1alpha1.DeploymentReasonMatchesCommitted || d.Status.Drift != nil {
		t.Errorf("matching: Drifted %+v, drift %+v, want False and no report", c, d.Status.Drift)
	}

	// Drift that starts again is detected anew.
	r.setDrift(key, &driftState{uid: "uid-d", committed: 2, known: true, found: found("/a")})
	apply(d, journal(2))
	if got := d.Status.Drift; got == nil || !got.DetectedAt.Time.Equal(clk.Now()) {
		t.Errorf("drifted again: drift %+v, want the time of the new comparison", got)
	}

	// Off Managed, and with nothing committed, there is neither.
	for name, tc := range map[string]struct {
		source    cometv1alpha1.ConfigSource
		committed int64
	}{
		"baseline":          {cometv1alpha1.ConfigSourceBaseline, 2},
		"shadow":            {cometv1alpha1.ConfigSourceShadow, 2},
		"nothing committed": {cometv1alpha1.ConfigSourceManaged, 0},
	} {
		gone := d.DeepCopy()
		gone.Spec.Source = tc.source
		apply(gone, journal(tc.committed))
		if condition(gone) != nil || gone.Status.Drift != nil {
			t.Errorf("%s: Drifted %+v, drift %+v, want neither", name, condition(gone), gone.Status.Drift)
		}
	}
}

// TestDriftFollows checks when a comparison starts afresh. A subscription
// that replaced another counts its changes from zero, so an equal count says
// nothing of the changes between.
func TestDriftFollows(t *testing.T) {
	session, watch := &gnmi.Session{}, &configWatch{}
	last := &driftState{uid: "uid-d", session: session, watch: watch}
	if !last.follows("uid-d", session, watch) {
		t.Error("the comparison does not follow its own deployment, session and subscription")
	}
	for name, follows := range map[string]bool{
		"no comparison":        (*driftState)(nil).follows("uid-d", session, watch),
		"another deployment":   last.follows("uid-new", session, watch),
		"another session":      last.follows("uid-d", &gnmi.Session{}, watch),
		"another subscription": last.follows("uid-d", session, &configWatch{}),
	} {
		if follows {
			t.Errorf("%s: the comparison follows, want the next to start afresh", name)
		}
	}
}

// TestOthersChange checks which differences are drift: not the one a session
// starts with, and not what a failed epoch and its recovery leave, which the
// agent sent itself.
func TestOthersChange(t *testing.T) {
	epoch := func(stage cometv1alpha1.ActivationStage, notSent bool) *cometv1alpha1.JournalEpoch {
		return &cometv1alpha1.JournalEpoch{Epoch: 2, Stage: stage, NotSent: notSent}
	}
	for name, tc := range map[string]struct {
		first, ended, differed bool
		latest                 *cometv1alpha1.JournalEpoch
		want                   bool
	}{
		"first on a session that matched":  {first: true, latest: epoch(cometv1alpha1.ActivationStageCommitted, false), want: true},
		"first on a session that differed": {first: true, differed: true, latest: epoch(cometv1alpha1.ActivationStageCommitted, false)},
		"after a commit":                   {ended: true, latest: epoch(cometv1alpha1.ActivationStageCommitted, false), want: true},
		"after a recovery":                 {ended: true, latest: epoch(cometv1alpha1.ActivationStageRecovered, false)},
		"after a Degraded epoch":           {ended: true, latest: epoch(cometv1alpha1.ActivationStageDegraded, false)},
		"after an epoch never sent":        {ended: true, latest: epoch(cometv1alpha1.ActivationStageRecovered, true), want: true},
		"a change on a session":            {differed: true, latest: epoch(cometv1alpha1.ActivationStageRecovered, false), want: true},
	} {
		if got := othersChange(tc.first, tc.ended, tc.differed, tc.latest); got != tc.want {
			t.Errorf("%s: drift = %t, want %t", name, got, tc.want)
		}
	}
}

// TestBaselineMismatched checks which record of a session's comparison a
// drift comparison that matches clears: a CommittedMismatch with the commit
// compared, and nothing else.
func TestBaselineMismatched(t *testing.T) {
	commit := &cometv1alpha1.JournalCommit{Epoch: 3}
	why := func(reason string) *outcome { return &outcome{metav1.ConditionTrue, reason, "why"} }
	for name, tc := range map[string]struct {
		b    baseline
		want bool
	}{
		"a mismatch with the commit":    {b: baseline{committed: 3, degraded: why(cometv1alpha1.DeploymentReasonCommittedMismatch)}, want: true},
		"a session that matched":        {b: baseline{committed: 3}},
		"a mismatch with an older one":  {b: baseline{committed: 2, degraded: why(cometv1alpha1.DeploymentReasonCommittedMismatch)}},
		"nothing committed":             {b: baseline{committed: 3, degraded: why(cometv1alpha1.DeploymentReasonNothingCommitted)}},
		"an epoch's reason, if it held": {b: baseline{committed: 3, degraded: why(cometv1alpha1.DeploymentReasonNoEligibleRecovery)}},
	} {
		if got := tc.b.mismatched(commit); got != tc.want {
			t.Errorf("%s: mismatched = %t, want %t", name, got, tc.want)
		}
	}
}

// TestDriftNote checks that the note of the event fits an event, whatever the
// paths.
func TestDriftNote(t *testing.T) {
	long := strings.Repeat("p", maxDriftPath)
	for name, tc := range map[string]struct {
		paths []string
		want  string
	}{
		"one path":   {[]string{"/a"}, "at /a"},
		"many paths": {[]string{"/a", "/b", "/c", "/d", "/e"}, "at /a, /b, /c, and 2 more"},
		"long paths": {[]string{long, long + "2"}, "at 2 paths that status.drift names"},
		"no path":    {nil, "at an owned path"},
	} {
		note := driftNote("leaf1", &cometv1alpha1.DriftReport{Paths: tc.paths})
		if !strings.HasSuffix(note, tc.want) || len(note) > maxEventNote {
			t.Errorf("%s: note = %q (%d bytes), want it to end in %q within %d bytes", name, note, len(note), tc.want, maxEventNote)
		}
	}
}
