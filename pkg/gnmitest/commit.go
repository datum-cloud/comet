// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmitest

import (
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/gnmi/proto/gnmi_ext"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/utils/clock"
)

// DefaultRollbackDuration is the rollback duration of a commit that sets
// none, as the gNMI commit-confirmed specification gives it.
const DefaultRollbackDuration = 10 * time.Minute

// pendingCommit is a commit-confirmed commit awaiting confirmation.
type pendingCommit struct {
	id       string
	previous map[string]any
	gen      uint64
	timer    clock.Timer
}

// commitExtension returns req's commit extension, or nil when it has none.
func commitExtension(req *gpb.SetRequest) (*gnmi_ext.Commit, error) {
	var commit *gnmi_ext.Commit
	for _, ext := range req.GetExtension() {
		if c := ext.GetCommit(); c != nil {
			if commit != nil {
				return nil, status.Error(codes.InvalidArgument, "more than one commit extension")
			}
			commit = c
		}
	}
	return commit, nil
}

// commitLocked handles a Set carrying the commit extension.
func (t *Target) commitLocked(req *gpb.SetRequest, c *gnmi_ext.Commit, refuse bool) ([]*gpb.UpdateResult, error) {
	if c.GetId() == "" {
		return nil, status.Error(codes.InvalidArgument, "commit extension has no id")
	}
	if cr := c.GetCommit(); cr != nil {
		if t.pending != nil {
			return nil, status.Errorf(codes.FailedPrecondition, "commit %q is already pending", t.pending.id)
		}
		d := DefaultRollbackDuration
		if cr.GetRollbackDuration() != nil {
			d = cr.GetRollbackDuration().AsDuration()
			if err := checkDuration(d); err != nil {
				return nil, err
			}
		}
		next, results, err := applyOps(t.tree, req, refuse)
		if err != nil {
			return nil, err
		}
		previous := t.tree
		t.changeLocked(func() { t.tree = next })
		t.pending = &pendingCommit{id: c.GetId(), previous: previous}
		t.armLocked(d)
		return results, nil
	}
	if len(req.GetDelete())+len(req.GetReplace())+len(req.GetUpdate())+len(req.GetUnionReplace()) > 0 {
		return nil, status.Error(codes.InvalidArgument, "a confirm, cancel or set-rollback-duration Set carries no operations")
	}
	if t.pending == nil {
		return nil, status.Error(codes.FailedPrecondition, "no commit is pending")
	}
	if t.pending.id != c.GetId() {
		return nil, status.Errorf(codes.InvalidArgument, "commit %q is pending, not %q", t.pending.id, c.GetId())
	}

	switch a := c.GetAction().(type) {
	case *gnmi_ext.Commit_Confirm:
		t.pending.timer.Stop()
		t.pending = nil
	case *gnmi_ext.Commit_Cancel:
		t.pending.timer.Stop()
		t.restoreLocked()
	case *gnmi_ext.Commit_SetRollbackDuration:
		d := a.SetRollbackDuration.GetRollbackDuration().AsDuration()
		if err := checkDuration(d); err != nil {
			return nil, err
		}
		t.pending.timer.Stop()
		t.armLocked(d)
	default:
		return nil, status.Error(codes.InvalidArgument, "commit extension has no action")
	}
	return nil, nil
}

func checkDuration(d time.Duration) error {
	if d <= 0 {
		return status.Error(codes.InvalidArgument, "commit needs a positive rollback duration")
	}
	return nil
}

// armLocked starts the pending commit's rollback timer. The callback runs the
// rollback on its own goroutine: a fake clock calls it while holding its own
// lock, and the rollback takes the target's.
func (t *Target) armLocked(d time.Duration) {
	t.commitGen++
	gen := t.commitGen
	t.pending.gen = gen
	t.pending.timer = t.cfg.Clock.AfterFunc(d, func() { go t.lapse(gen) })
}

// lapse rolls back the pending commit armed as gen, if it is still pending.
func (t *Target) lapse(gen uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pending == nil || t.pending.gen != gen {
		return
	}
	t.restoreLocked()
}

// restoreLocked returns the tree's config to what it was before the pending
// commit. Operational state is not config: it stays as it is now, except
// under a node the commit removed, which comes back with its earlier state.
func (t *Target) restoreLocked() {
	previous := carryState(t.tree, deepCopy(t.pending.previous), true).(map[string]any)
	t.pending = nil
	t.changeLocked(func() { t.tree = previous })
}
