// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/gnmi/proto/gnmi_ext"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/durationpb"
	"k8s.io/apimachinery/pkg/types"
	testingclock "k8s.io/utils/clock/testing"

	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/pkg/gnmitest"
)

// confirmFixture is a session to a fake target, and an applier on a fake
// clock, to run confirm without an API server.
type confirmFixture struct {
	applier *applier
	clock   *testingclock.FakeClock
	target  *gnmitest.Target
	session *gnmi.Session
	commit  *gnmi_ext.Commit
}

func newConfirmFixture(t *testing.T) *confirmFixture {
	t.Helper()
	ca, err := gnmitest.NewCA()
	if err != nil {
		t.Fatal(err)
	}
	serverCert, err := ca.Issue("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	clientCert, err := ca.Issue("agent")
	if err != nil {
		t.Fatal(err)
	}
	target, err := gnmitest.Start(gnmitest.Config{
		Certificate: serverCert, ClientCAs: ca.Pool(), CommitConfirmed: true, InitialConfig: []byte(`{}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(target.Close)
	_, port, err := net.SplitHostPort(target.Addr())
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.ParseInt(port, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	session, err := gnmi.Dial(t.Context(), gnmi.Config{
		Addresses: []string{"127.0.0.1"}, Port: int32(n), RootCAs: ca.Pool(), Certificate: clientCert,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	clk := testingclock.NewFakeClock(time.Unix(1700000000, 0))

	return &confirmFixture{
		applier: &applier{config: applyConfig{clock: clk}},
		clock:   clk,
		target:  target,
		session: session,
		commit:  &gnmi_ext.Commit{Id: "comet-uid-2"},
	}
}

// sendCommit sends the commit that the confirmation is to confirm.
func (f *confirmFixture) sendCommit(t *testing.T) {
	t.Helper()
	commit := &gnmi_ext.Commit{Id: f.commit.GetId(), Action: &gnmi_ext.Commit_Commit{
		Commit: &gnmi_ext.CommitRequest{RollbackDuration: durationpb.New(time.Hour)},
	}}
	req := &gpb.SetRequest{Extension: []*gnmi_ext.Extension{{Ext: &gnmi_ext.Extension_Commit{Commit: commit}}}}
	if err := f.session.Set(t.Context(), req); err != nil {
		t.Fatal(err)
	}
}

func (f *confirmFixture) confirms() int {
	n := 0
	for _, req := range f.target.SetRequests() {
		for _, ext := range req.GetExtension() {
			if ext.GetCommit().GetConfirm() != nil {
				n++
			}
		}
	}

	return n
}

// run runs confirm under ctx, and returns what it returns.
func (f *confirmFixture) run(ctx context.Context) <-chan string {
	out := make(chan string, 1)
	w := &applyWorker{wake: make(chan struct{}, 1)}
	go func() {
		out <- f.applier.confirm(ctx, types.NamespacedName{Name: "leaf1"}, w, nil, f.session, f.commit, 30*time.Second)
	}()

	return out
}

// waitConfirms waits for the target to have received n confirmations, and for
// the agent to wait on its clock.
func (f *confirmFixture) waitConfirms(t *testing.T, n int) {
	t.Helper()
	until(t, "the confirmation is sent and the agent waits", func() bool { return f.confirms() == n && f.clock.HasWaiters() })
}

// A confirmation that gets no answer is not sent again until a backoff has
// passed, and the backoff grows, on a session that stays up.
func TestConfirmBacksOffOnUnavailable(t *testing.T) {
	f := newConfirmFixture(t)
	f.target.FailSets(codes.Unavailable)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out := f.run(ctx)

	f.waitConfirms(t, 1)
	f.clock.Step(resubscribeMin - time.Millisecond)
	if n := f.confirms(); n != 1 {
		t.Fatalf("%d confirmations before the backoff ended, want 1", n)
	}
	f.clock.Step(time.Millisecond)
	f.waitConfirms(t, 2)
	f.clock.Step(resubscribeMin)
	if n := f.confirms(); n != 2 {
		t.Fatalf("%d confirmations after the first backoff again, want 2: the backoff doubles", n)
	}
	f.clock.Step(resubscribeMin)
	f.waitConfirms(t, 3)
	select {
	case got := <-out:
		t.Fatalf("confirm returned %q while the rollback deadline was ahead", got)
	default:
	}

	// The rollback deadline ends it.
	cancel()
	if got := <-out; !strings.Contains(got, "rolled the change back on its own") {
		t.Errorf("confirm returned %q, want the rollback", got)
	}
}

// A confirmation that times out is sent again, and the retry takes.
func TestConfirmRetriedAfterTimeout(t *testing.T) {
	f := newConfirmFixture(t)
	f.sendCommit(t)
	f.target.HoldNextSet()
	out := f.run(t.Context())

	until(t, "the confirmation arrives", func() bool { return f.confirms() == 1 && f.clock.HasWaiters() })
	f.clock.Step(30 * time.Second)
	f.waitConfirms(t, 1)
	select {
	case got := <-out:
		t.Fatalf("confirm returned %q after a timeout, want it to retry", got)
	default:
	}
	f.clock.Step(resubscribeMin)
	if got := <-out; got != "" {
		t.Fatalf("confirm returned %q, want the retry to take", got)
	}
	if n := f.confirms(); n != 2 {
		t.Errorf("%d confirmations, want 2: the timed-out one and its retry", n)
	}
	if f.target.CommitPending() {
		t.Error("the commit is still pending after the retried confirmation")
	}
}

// An element that holds no such commit, when no attempt went unanswered, did
// not take the confirmation: it is a failure, not a success to verify.
func TestConfirmRefusedWithoutLostAttempt(t *testing.T) {
	f := newConfirmFixture(t)
	for _, code := range []codes.Code{codes.NotFound, codes.FailedPrecondition} {
		f.target.FailSets(code)
		got := <-f.run(t.Context())
		if !strings.Contains(got, setRefused) {
			t.Errorf("code %s: confirm returned %q, want the refusal", code, got)
		}
	}
	if n := f.confirms(); n != 2 {
		t.Errorf("%d confirmations, want 2: each refused one is final", n)
	}
}
