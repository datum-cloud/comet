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

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/internal/providers/reference"
	"go.datum.net/comet/internal/render"
	"go.datum.net/comet/pkg/gnmitest"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// compiler is the reference provider as a client, for Render.
type compiler struct {
	providerv1alpha1.ProviderClient
}

func (compiler) Compile(ctx context.Context, req *providerv1alpha1.CompileRequest, _ ...grpc.CallOption) (*providerv1alpha1.CompileResponse, error) {
	return reference.New().Compile(ctx, req)
}

// bgpNetwork is a BGPNetwork that originates the prefixes.
func bgpNetwork(prefixes ...string) cometv1alpha1.RevisionResource {
	raw, _ := json.Marshal(map[string]any{"networkElementRef": map[string]string{"name": "leaf1"}, "addressFamily": "ipv4", "prefixes": prefixes})

	return cometv1alpha1.RevisionResource{
		APIVersion: cometv1alpha1.GroupVersion.String(), Kind: "BGPNetwork", Name: "networks", Spec: runtime.RawExtension{Raw: raw},
	}
}

// planFixture is an activation of epoch 3 of a deployment whose recovery
// target exists, with the rendered request of its revision.
type planFixture struct {
	applier *applier
	act     *Activation
	target  *cometv1alpha1.ConfigRevision
}

func newPlanFixture(t *testing.T, target ...cometv1alpha1.RevisionResource) *planFixture {
	t.Helper()
	platform := referencePlatform(t, "reference", "provider-reference")
	platform.UID = "platform-uid"
	platform.Spec.CommitConfirmed = true
	element := &cometv1alpha1.NetworkElement{
		ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: "leaf1", UID: "element-uid"},
		Spec:       cometv1alpha1.NetworkElementSpec{Serial: testSerial},
	}
	revision := newRevision(t, element, platform, eth1Intent(9000))
	recovery := newRevision(t, element, platform, append([]cometv1alpha1.RevisionResource{eth1Intent(1500)}, target...)...)
	resp, err := reference.New().Describe(t.Context(), &providerv1alpha1.DescribeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := render.Render(t.Context(), compiler{}, render.Input{
		Revision: revision, Platform: platform, UnusedPort: resp.GetDeclarations()[0].GetUnusedPort(), OSTrain: reference.OSTrain,
		Interfaces: []gnmi.Interface{{Name: "eth1", Type: "ethernetCsmacd", Configured: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	d := &cometv1alpha1.ConfigDeployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: "leaf1", UID: "deployment-uid"},
		Spec: cometv1alpha1.ConfigDeploymentSpec{
			NetworkElementRef: cometv1alpha1.ObjectIdentity{Name: element.Name, UID: string(element.UID)},
			ActivationEpoch:   3,
			ActiveRevisionRef: &cometv1alpha1.RolloutObjectReference{Name: revision.Name},
			RenderedDigest:    rendered.Digest,
			Activation:        &cometv1alpha1.ActivationSettings{StabilizationSeconds: 60, ApplyTimeoutSeconds: 30},
			Recovery: &cometv1alpha1.Recovery{
				TargetRevisionRef:      &cometv1alpha1.RolloutObjectReference{Name: recovery.Name},
				TargetDependencyDigest: recovery.Spec.ActivationDependencyDigest,
				RevokedPrefixes:        []string{"192.0.2.0/24"},
				Revocations:            []cometv1alpha1.Revocation{{Prefix: "192.0.2.0/24", Epoch: 3}},
			},
		},
	}
	scheme := runtime.NewScheme()
	if err := cometv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(recovery).Build()

	return &planFixture{
		applier: &applier{live: live},
		act:     &Activation{Deployment: d, Platform: platform, Revision: revision, Rendered: rendered},
		target:  recovery,
	}
}

func commitExtensionOf(req *gpb.SetRequest) int {
	n := 0
	for _, ext := range req.GetExtension() {
		if ext.GetCommit() != nil {
			n++
		}
	}

	return n
}

// TestCommitConfirmedRequest checks the Set an activation sends where the
// platform declares commit-confirmed.
func TestCommitConfirmedRequest(t *testing.T) {
	t.Run("eligible", func(t *testing.T) {
		f := newPlanFixture(t)
		commit, reason, why, err := f.applier.plan(t.Context(), f.act)
		if err != nil || commit == nil {
			t.Fatalf("plan = %v, %s, %q, %v, want a commit", commit, reason, why, err)
		}
		if commit.GetId() != "comet-deployment-uid-3" {
			t.Errorf("commit ID = %q, want one from the deployment UID and the epoch", commit.GetId())
		}
		if got := commit.GetCommit().GetRollbackDuration().AsDuration(); got != 90*time.Second {
			t.Errorf("rollback duration = %s, want 90s: the window of 60s and the apply timeout of 30s", got)
		}
		req := applyRequest(f.act.Rendered, commit)
		if n := commitExtensionOf(req); n != 1 || req.GetExtension()[0].GetCommit() != commit {
			t.Errorf("the Set carries %d commit extensions, want the one planned", n)
		}
		if len(f.act.Rendered.Request.GetExtension()) != 0 {
			t.Error("applyRequest changed the rendered request")
		}
		if got, err := render.RequestDigest(req); err != nil || got != f.act.Rendered.Digest || got != f.act.Deployment.Spec.RenderedDigest {
			t.Errorf("the Set's rendered digest = %s, %v, want the promoted %s", got, err, f.act.Rendered.Digest)
		}
	})
	for _, tc := range []struct {
		name   string
		target []cometv1alpha1.RevisionResource
		change func(*planFixture)
		reason string
		why    string
	}{
		{
			name: "target originates a revoked prefix", target: []cometv1alpha1.RevisionResource{bgpNetwork("192.0.2.128/25")},
			reason: cometv1alpha1.DeploymentReasonNoEligibleRecovery, why: "originates 192.0.2.128/25, which is revoked",
		},
		{
			name:   "no commit-confirmed",
			change: func(f *planFixture) { f.act.Platform.Spec.CommitConfirmed = false },
			reason: cometv1alpha1.DeploymentReasonCommitConfirmedUnsupported, why: "does not declare commit-confirmed",
		},
		{
			name:   "no recovery target",
			change: func(f *planFixture) { f.act.Deployment.Spec.Recovery.TargetRevisionRef = nil },
			reason: cometv1alpha1.DeploymentReasonNoEligibleRecovery, why: "names no recovery target",
		},
		{
			name:   "retired",
			change: func(f *planFixture) { f.act.Deployment.Spec.Recovery.Retired = true },
			reason: cometv1alpha1.DeploymentReasonNoEligibleRecovery, why: "retires the element",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPlanFixture(t, tc.target...)
			if tc.change != nil {
				tc.change(f)
			}
			commit, reason, why, err := f.applier.plan(t.Context(), f.act)
			if err != nil || commit != nil || reason != tc.reason || !strings.Contains(why, tc.why) {
				t.Errorf("plan = %v, %s, %q, %v, want no commit, reason %s and %q", commit, reason, why, err, tc.reason, tc.why)
			}
			if n := commitExtensionOf(applyRequest(f.act.Rendered, commit)); n != 0 {
				t.Errorf("the Set carries %d commit extensions, want none", n)
			}
		})
	}
}

func TestRecoveryEligibility(t *testing.T) {
	f := newPlanFixture(t, bgpNetwork("198.51.100.0/24"))
	for _, tc := range []struct {
		name    string
		change  func(*cometv1alpha1.ConfigDeployment, *cometv1alpha1.ConfigRevision) *cometv1alpha1.ConfigRevision
		revoked []string
		want    string
	}{
		{name: "eligible", revoked: []string{"192.0.2.0/24"}},
		{name: "nothing revoked"},
		{name: "revoked prefix", revoked: []string{"198.51.100.0/23"}, want: "originates 198.51.100.0/24"},
		{
			name: "no recovery",
			change: func(d *cometv1alpha1.ConfigDeployment, r *cometv1alpha1.ConfigRevision) *cometv1alpha1.ConfigRevision {
				d.Spec.Recovery = nil

				return r
			},
			want: "names no recovery target",
		},
		{
			name: "missing",
			change: func(*cometv1alpha1.ConfigDeployment, *cometv1alpha1.ConfigRevision) *cometv1alpha1.ConfigRevision {
				return nil
			},
			want: "does not exist",
		},
		{
			name: "other digest",
			change: func(d *cometv1alpha1.ConfigDeployment, r *cometv1alpha1.ConfigRevision) *cometv1alpha1.ConfigRevision {
				d.Spec.Recovery.TargetDependencyDigest = otherDigest

				return r
			},
			want: "has digest",
		},
		{
			name: "replaced element",
			change: func(_ *cometv1alpha1.ConfigDeployment, r *cometv1alpha1.ConfigRevision) *cometv1alpha1.ConfigRevision {
				r.Spec.Target.UID = "earlier-element-uid"

				return r
			},
			want: "was made for element UID earlier-element-uid",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, target := f.act.Deployment.DeepCopy(), f.target.DeepCopy()
			if tc.change != nil {
				target = tc.change(d, target)
			}
			got, err := recoveryEligibility(d, target, tc.revoked)
			if err != nil || (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("recoveryEligibility = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

// TestCheckReturn checks the refusal of a return to a revision that
// originates a revoked prefix (#133).
func TestCheckReturn(t *testing.T) {
	f := newPlanFixture(t)
	previous := newRevision(t, &cometv1alpha1.NetworkElement{ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: "leaf1", UID: "element-uid"}},
		f.act.Platform, eth1Intent(1500), bgpNetwork("192.0.2.0/25"))
	d := f.act.Deployment.DeepCopy()
	d.Spec.ActiveRevisionRef.Name, d.Spec.ActivationDependencyDigest = previous.Name, previous.Spec.ActivationDependencyDigest
	release := &cometv1alpha1.ReleaseAuthorization{Spec: cometv1alpha1.ReleaseAuthorizationSpec{Deployments: []cometv1alpha1.ReleaseTarget{{
		Deployment: d.Name, Revision: f.act.Revision.Name, ActivationDependencyDigest: f.act.Revision.Spec.ActivationDependencyDigest,
	}}}}

	v, err := checkReturn(d, release, previous)
	if err != nil || v == nil || !v.final || v.reason != cometv1alpha1.DeploymentReasonPromotionRefused || !strings.Contains(v.message, "originates 192.0.2.0/25") {
		t.Errorf("a return to a revision that originates a revoked prefix: verdict %+v, %v, want final PromotionRefused", v, err)
	}
	d.Spec.Recovery.RevokedPrefixes = []string{"203.0.113.0/24"}
	if v, err := checkReturn(d, release, previous); err != nil || v != nil {
		t.Errorf("a return to a revision that originates no revoked prefix: verdict %+v, %v, want none", v, err)
	}
	// The release's own revision is the controller's to check.
	d.Spec.Recovery.RevokedPrefixes = []string{"192.0.2.0/24"}
	release.Spec.Deployments[0].Revision, release.Spec.Deployments[0].ActivationDependencyDigest = previous.Name, previous.Spec.ActivationDependencyDigest
	if v, err := checkReturn(d, release, previous); err != nil || v != nil {
		t.Errorf("the release's own revision: verdict %+v, %v, want none", v, err)
	}
	// A drift restore names no revision, so no release checked the committed
	// one against what is revoked now.
	restore := &cometv1alpha1.ReleaseAuthorization{Spec: cometv1alpha1.ReleaseAuthorizationSpec{Type: cometv1alpha1.ReleaseTypeDriftRestore}}
	v, err = checkReturn(d, restore, previous)
	if err != nil || v == nil || !v.final || v.reason != cometv1alpha1.DeploymentReasonPromotionRefused || !strings.Contains(v.message, "originates 192.0.2.0/25") {
		t.Errorf("a drift restore of a revision that originates a revoked prefix: verdict %+v, %v, want final PromotionRefused", v, err)
	}
	d.Spec.Recovery.RevokedPrefixes = []string{"203.0.113.0/24"}
	if v, err := checkReturn(d, restore, previous); err != nil || v != nil {
		t.Errorf("a drift restore of a revision that originates no revoked prefix: verdict %+v, %v, want none", v, err)
	}
}

// Leaves of the reference platform's health table.
func peerState(address string) string {
	return fmt.Sprintf("/network-instances/network-instance[name=default]/protocols/protocol[identifier=BGP][name=BGP]/bgp/neighbors/neighbor[neighbor-address=%s]/state/session-state", address)
}

// eth1OperState is eth1's oper-status leaf, the only interface the judge's
// cases require.
const eth1OperState = "/interfaces/interface[name=eth1]/state/oper-status"

func leafAt(t *testing.T, path, value string) gnmi.Leaf {
	t.Helper()
	l := gnmi.Leaf{Path: gnmitest.MustParsePath(path)}
	if value != "" {
		l.Value = &gpb.TypedValue{Value: &gpb.TypedValue_JsonIetfVal{JsonIetfVal: fmt.Appendf(nil, "%q", value)}}
	}

	return l
}

func referenceHealth(t *testing.T) []*providerv1alpha1.HealthRule {
	t.Helper()
	resp, err := reference.New().Describe(t.Context(), &providerv1alpha1.DescribeRequest{})
	if err != nil {
		t.Fatal(err)
	}

	return resp.GetDeclarations()[0].GetHealth()
}

func TestHealthJudge(t *testing.T) {
	table := referenceHealth(t)
	old, added, unnumbered := peer{address: "192.0.2.1"}, peer{address: "192.0.2.2"}, peer{address: "fe80::1", iface: "eth2"}
	established := []cometv1alpha1.EstablishedPeer{{Address: "192.0.2.1"}, {Address: "fe80::1", Interface: "eth3"}, {Address: "203.0.113.9"}}
	newJudge := func() *healthJudge {
		return newHealthJudge(table, []string{"eth1"}, []peer{old, added, unnumbered}, established)
	}

	t.Run("paths", func(t *testing.T) {
		var got []string
		for _, p := range newJudge().paths() {
			got = append(got, watchKey(p))
		}
		want := []string{peerState("192.0.2.1"), peerState("192.0.2.2"), peerState("fe80::1"), eth1OperState}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("paths = %v, want one leaf per peer address and interface, and no wildcard: %v", got, want)
		}
	})
	t.Run("healthy", func(t *testing.T) {
		j := newJudge()
		j.observe(leafAt(t, peerState("192.0.2.1"), "ESTABLISHED"))
		j.observe(leafAt(t, eth1OperState, "UP"))
		if pending, why := j.verdict(); !pending || why != "" {
			t.Errorf("before the sync: verdict = %v, %q, want pending", pending, why)
		}
		j.sync()
		// A new peer whose remote end does not exist yet is not required.
		if pending, why := j.verdict(); pending || why != "" {
			t.Errorf("verdict = %v, %q, want healthy", pending, why)
		}
	})
	t.Run("established before and down now", func(t *testing.T) {
		j := newJudge()
		j.observe(leafAt(t, eth1OperState, "UP"))
		j.observe(leafAt(t, peerState("192.0.2.1"), "ACTIVE"))
		j.sync()
		if _, why := j.verdict(); why != "required peer 192.0.2.1 is not Established" {
			t.Errorf("verdict = %q, want the peer established in an earlier epoch", why)
		}
	})
	t.Run("new peer drops once up", func(t *testing.T) {
		j := newJudge()
		j.observe(leafAt(t, eth1OperState, "UP"))
		j.observe(leafAt(t, peerState("192.0.2.1"), "ESTABLISHED"))
		j.sync()
		j.observe(leafAt(t, peerState("192.0.2.2"), "ESTABLISHED"))
		if _, why := j.verdict(); why != "" {
			t.Fatalf("verdict = %q, want healthy", why)
		}
		j.observe(leafAt(t, peerState("192.0.2.2"), ""))
		if _, why := j.verdict(); why != "required peer 192.0.2.2 is not Established" {
			t.Errorf("verdict = %q, want the peer that came up and went", why)
		}
	})
	t.Run("interface down", func(t *testing.T) {
		j := newJudge()
		j.observe(leafAt(t, peerState("192.0.2.1"), "ESTABLISHED"))
		j.observe(leafAt(t, eth1OperState, "DOWN"))
		j.sync()
		if _, why := j.verdict(); why != "required interface eth1 is not up" {
			t.Errorf("verdict = %q, want eth1 down", why)
		}
	})
	t.Run("config changed", func(t *testing.T) {
		j := newJudge()
		j.observe(leafAt(t, peerState("192.0.2.1"), "ESTABLISHED"))
		j.observe(leafAt(t, eth1OperState, "UP"))
		j.sync()
		j.configChanged("the owned config changed")
		if _, why := j.verdict(); why != "the owned config changed" {
			t.Errorf("verdict = %q, want the config change", why)
		}
		j.restart()
		if pending, _ := j.verdict(); !pending {
			t.Error("a restarted judge is not pending")
		}
	})
	t.Run("two rules for a subject", func(t *testing.T) {
		const adminState = "/interfaces/interface[name=eth1]/state/admin-status"
		up := &gpb.TypedValue{Value: &gpb.TypedValue_StringVal{StringVal: "UP"}}
		two := append(slices.Clone(table), &providerv1alpha1.HealthRule{
			Subject: providerv1alpha1.HealthSubject_HEALTH_SUBJECT_INTERFACE,
			Path:    gnmitest.MustParsePath("/interfaces/interface[name=*]/state/admin-status"), UpValues: []*gpb.TypedValue{up},
		})
		j := newHealthJudge(two, []string{"eth1"}, nil, nil)
		if n := len(j.paths()); n != 2 {
			t.Fatalf("%d paths, want one per rule", n)
		}
		j.observe(leafAt(t, eth1OperState, "UP"))
		j.sync()
		if _, why := j.verdict(); why != "required interface eth1 is not up" {
			t.Errorf("one rule up: verdict = %q, want eth1 not up", why)
		}
		j.observe(leafAt(t, adminState, "UP"))
		if _, why := j.verdict(); why != "" {
			t.Errorf("both rules up: verdict = %q, want healthy", why)
		}
		j.observe(leafAt(t, eth1OperState, "DOWN"))
		if _, why := j.verdict(); why != "required interface eth1 is not up" {
			t.Errorf("the first rule down again: verdict = %q, want eth1 not up", why)
		}
	})
	t.Run("unknown subject", func(t *testing.T) {
		broken := append(slices.Clone(table), &providerv1alpha1.HealthRule{Subject: 7, Path: gnmitest.MustParsePath("/system/state")})
		j := newHealthJudge(broken, nil, nil, nil)
		j.sync()
		if _, why := j.verdict(); !strings.Contains(why, "cannot judge") {
			t.Errorf("verdict = %q, want not healthy for a rule with an unknown subject", why)
		}
	})
	t.Run("no rule for a required subject", func(t *testing.T) {
		j := newHealthJudge(table[:1], []string{"eth1"}, nil, nil)
		j.sync()
		if _, why := j.verdict(); !strings.Contains(why, "has no interface health rule") {
			t.Errorf("verdict = %q, want not healthy without an interface rule", why)
		}
	})
	t.Run("a rule that names no key", func(t *testing.T) {
		j := newHealthJudge([]*providerv1alpha1.HealthRule{{
			Subject: providerv1alpha1.HealthSubject_HEALTH_SUBJECT_INTERFACE, Path: gnmitest.MustParsePath("/interfaces/state"),
		}}, []string{"eth1"}, nil, nil)
		j.sync()
		if _, why := j.verdict(); !strings.Contains(why, "does not name each interface") {
			t.Errorf("verdict = %q, want not healthy", why)
		}
	})
	t.Run("established peers without a health table", func(t *testing.T) {
		// The judge the agent uses when it cannot read the health table
		// learns nothing, but drops the peer that left the config.
		j := &healthJudge{broken: "the agent could not read the health table"}
		got := j.establishedPeers([]peer{old}, established)
		if want := []cometv1alpha1.EstablishedPeer{{Address: "192.0.2.1"}}; !slices.Equal(got, want) {
			t.Errorf("establishedPeers = %v, want %v", got, want)
		}
	})
	t.Run("seeded peer", func(t *testing.T) {
		j := newJudge()
		// Before the Set, the new peer is Established, and the old one down.
		j.seeding = true
		j.observe(leafAt(t, peerState("192.0.2.2"), "ESTABLISHED"))
		j.observe(leafAt(t, peerState("192.0.2.1"), "ACTIVE"))
		j.seed()
		j.seeding = false
		j.restart()
		if got := j.awaited(); !slices.Equal(got, []peer{added}) {
			t.Fatalf("awaited = %v, want the new peer only: the old one is required already", got)
		}
		// The Set resets its session: it may be down until it is seen up.
		j.observe(leafAt(t, eth1OperState, "UP"))
		j.observe(leafAt(t, peerState("192.0.2.1"), "ESTABLISHED"))
		j.observe(leafAt(t, peerState("192.0.2.2"), "ACTIVE"))
		j.sync()
		if _, why := j.verdict(); why != "" {
			t.Fatalf("seeded peer down after the Set: verdict = %q, want healthy", why)
		}
		if got := j.establishedPeers([]peer{old, added, unnumbered}, nil); !slices.Contains(got, cometv1alpha1.EstablishedPeer{Address: "192.0.2.2"}) {
			t.Errorf("establishedPeers = %v, want the seeded peer recorded", got)
		}
		j.observe(leafAt(t, peerState("192.0.2.2"), "ESTABLISHED"))
		if got := j.awaited(); len(got) != 0 {
			t.Errorf("awaited = %v, want none while the peer is up", got)
		}
		// A second reset is no failure either: the window waits again.
		j.observe(leafAt(t, peerState("192.0.2.2"), "ACTIVE"))
		if _, why := j.verdict(); why != "" {
			t.Errorf("seeded peer down again: verdict = %q, want healthy", why)
		}
		if got := j.awaited(); !slices.Equal(got, []peer{added}) {
			t.Errorf("awaited = %v, want the seeded peer while it is down", got)
		}
	})
	t.Run("established peers", func(t *testing.T) {
		j := newJudge()
		j.observe(leafAt(t, peerState("192.0.2.2"), "ESTABLISHED"))
		j.observe(leafAt(t, peerState("fe80::1"), "ESTABLISHED"))
		// The config still has the unnumbered session on eth3; 203.0.113.9 left it.
		configured := []peer{old, added, unnumbered, {address: "fe80::1", iface: "eth3"}}
		got := j.establishedPeers(configured, established)
		want := []cometv1alpha1.EstablishedPeer{
			{Address: "192.0.2.1"}, {Address: "fe80::1", Interface: "eth3"}, {Address: "192.0.2.2"}, {Address: "fe80::1", Interface: "eth2"},
		}
		if !slices.Equal(got, want) {
			t.Errorf("establishedPeers = %v, want %v", got, want)
		}
	})
}

// TestCapPeers checks that an epoch with more established peers than the
// journal records fails its health check with the reason, rather than retry a
// commit the API server refuses.
func TestCapPeers(t *testing.T) {
	peersOf := func(n int) []cometv1alpha1.EstablishedPeer {
		var out []cometv1alpha1.EstablishedPeer
		for i := range n {
			out = append(out, cometv1alpha1.EstablishedPeer{Address: fmt.Sprintf("2001:db8::%x", i+1)})
		}

		return out
	}
	if got, why := capPeers(peersOf(256), "leaf1", 3); len(got) != 256 || why != "" {
		t.Errorf("256 peers: kept %d, why %q; want all 256 and no failure", len(got), why)
	}
	got, why := capPeers(peersOf(257), "leaf1", 3)
	if len(got) != 256 {
		t.Errorf("257 peers: kept %d, want 256, the most the journal records", len(got))
	}
	if want := "element leaf1 has 257 established BGP peers, more than the 256 the journal records, so the agent cannot commit epoch 3"; why != want {
		t.Errorf("257 peers: why = %q, want %q", why, want)
	}
}

// TestTooManyPeers checks that an element with more peers Established before
// the Set than the journal records gets no Set, with the count in the reason.
func TestTooManyPeers(t *testing.T) {
	if why := tooManyPeers(256, "leaf1", 3); why != "" {
		t.Errorf("256 peers: why = %q, want the Set sent", why)
	}
	if want := "element leaf1 has 257 established BGP peers before the Set of epoch 3, more than the 256 the journal records"; tooManyPeers(257, "leaf1", 3) != want {
		t.Errorf("257 peers: why = %q, want %q", tooManyPeers(257, "leaf1", 3), want)
	}
}

func TestRequiredPeers(t *testing.T) {
	element := &cometv1alpha1.NetworkElement{ObjectMeta: metav1.ObjectMeta{Namespace: installNamespace, Name: "leaf1"}}
	neighbor := func(name, address string, iface *string) cometv1alpha1.RevisionResource {
		raw, _ := json.Marshal(cometv1alpha1.BGPNeighborSpec{Address: address, Interface: (*cometv1alpha1.InterfaceName)(iface)})

		return cometv1alpha1.RevisionResource{Kind: "BGPNeighbor", Name: name, Spec: runtime.RawExtension{Raw: raw}}
	}
	revision := newRevision(t, element, &cometv1alpha1.Platform{},
		neighbor("a", "192.0.2.1", nil), neighbor("b", "fe80::1", ptr.To("eth2")), neighbor("c", "fe80::1", ptr.To("eth3")), neighbor("d", "2001:db8::0:1", nil))
	peers, err := revisionPeers(revision)
	if err != nil {
		t.Fatal(err)
	}
	got := requiredPeers(peers, []string{"fe80::1", "2001:db8::1"})
	want := []peer{{address: "fe80::1", iface: "eth2"}, {address: "fe80::1", iface: "eth3"}, {address: "2001:db8::1"}}
	if !slices.Equal(got, want) {
		t.Errorf("requiredPeers = %v, want both sessions of the link-local address and the canonical form: %v", got, want)
	}
}
