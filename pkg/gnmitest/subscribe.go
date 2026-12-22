// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmitest

import (
	"reflect"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// subscriber is one Subscribe stream. Responses wait in queue until the
// stream's goroutine sends them, which it does only while subscriptions are
// not stalled.
type subscriber struct {
	prefix   *gpb.Path
	paths    []*gpb.Path
	elems    [][]*gpb.PathElem
	enc      gpb.Encoding
	listKeys map[string][]string
	once     bool
	queue    []*gpb.SubscribeResponse
	wake     chan struct{}
	// ended makes the stream end with Unavailable when it next wakes.
	ended bool
}

func (s *subscriber) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// relPath returns a leaf's path relative to the subscription prefix, with the
// origin of subscription path i.
func (s *subscriber) relPath(i int, elems []*gpb.PathElem) *gpb.Path {
	return &gpb.Path{Origin: s.paths[i].GetOrigin(), Elem: elems[len(s.prefix.GetElem()):]}
}

// leavesAt returns the leaves under subscription path i in view.
func (s *subscriber) leavesAt(i int, view map[string]any) map[string]leaf {
	v, ok := lookup(view, s.elems[i])
	if !ok {
		return nil
	}
	return leaves(s.elems[i], v, s.listKeys)
}

// notify queues one notification for subscription path i with an update per
// leaf in upd and a delete per leaf in del. It reports whether it queued one.
func (s *subscriber) notify(i int, upd, del []leaf, ts int64) bool {
	if len(upd) == 0 && len(del) == 0 {
		return false
	}
	n := &gpb.Notification{Timestamp: ts, Prefix: s.prefix}
	for _, l := range upd {
		val, err := encode(l.value, s.enc)
		if err != nil {
			continue
		}
		n.Update = append(n.Update, &gpb.Update{Path: s.relPath(i, l.elems), Val: val})
	}
	for _, l := range del {
		n.Delete = append(n.Delete, s.relPath(i, l.elems))
	}
	s.queue = append(s.queue, &gpb.SubscribeResponse{
		Response: &gpb.SubscribeResponse_Update{Update: n},
	})
	return true
}

// initial queues the current leaves under subscription path i.
func (s *subscriber) initial(i int, view map[string]any, ts int64) {
	now := s.leavesAt(i, view)
	upd := make([]leaf, 0, len(now))
	for _, k := range sortedKeys(now) {
		upd = append(upd, now[k])
	}
	s.notify(i, upd, nil, ts)
}

// diff queues, for each subscription path, one notification with an update
// for every leaf added or changed between before and after and a delete for
// every leaf removed. Subscribing to a container thus reports leaves, as a
// target does without allow_aggregation. When at is set, the removed leaves
// under it are reported as one delete of at instead, as a target may report
// a removed subtree; at must not be above the subscription prefix.
func (s *subscriber) diff(before, after map[string]any, ts int64, at []*gpb.PathElem) {
	if s.once {
		return
	}
	queued := false
	for i := range s.elems {
		old, now := s.leavesAt(i, before), s.leavesAt(i, after)
		var upd, del []leaf
		for _, k := range sortedKeys(now) {
			if o, ok := old[k]; !ok || !reflect.DeepEqual(o.value, now[k].value) {
				upd = append(upd, now[k])
			}
		}
		subtree := false
		for _, k := range sortedKeys(old) {
			if _, ok := now[k]; ok {
				continue
			}
			if at != nil && under(old[k].elems, at) {
				subtree = true
				continue
			}
			del = append(del, old[k])
		}
		if subtree {
			del = append(del, leaf{elems: at})
		}
		if s.notify(i, upd, del, ts) {
			queued = true
		}
	}
	if queued {
		s.signal()
	}
}

// under reports whether elems is at or below at. An element of at without
// keys names every entry of its list.
func under(elems, at []*gpb.PathElem) bool {
	if len(at) > len(elems) {
		return false
	}
	for i, e := range at {
		if e.GetName() != elems[i].GetName() {
			return false
		}
		for k, v := range e.GetKey() {
			if elems[i].GetKey()[k] != v {
				return false
			}
		}
	}
	return true
}

func (srv *server) Subscribe(stream gpb.GNMI_SubscribeServer) error {
	t := srv.t
	req, err := stream.Recv()
	if err != nil {
		return err
	}
	list := req.GetSubscribe()
	if list == nil {
		return status.Error(codes.InvalidArgument, "the first SubscribeRequest must hold a SubscriptionList")
	}
	switch list.GetMode() {
	case gpb.SubscriptionList_STREAM, gpb.SubscriptionList_ONCE:
	default:
		return status.Errorf(codes.Unimplemented, "subscription mode %s is not supported", list.GetMode())
	}
	if err := t.checkEncoding(list.GetEncoding()); err != nil {
		return err
	}
	sub := &subscriber{
		prefix:   list.GetPrefix(),
		enc:      list.GetEncoding(),
		listKeys: t.cfg.ListKeys,
		once:     list.GetMode() == gpb.SubscriptionList_ONCE,
		wake:     make(chan struct{}, 1),
	}
	for _, s := range list.GetSubscription() {
		if list.GetMode() == gpb.SubscriptionList_STREAM {
			switch s.GetMode() {
			case gpb.SubscriptionMode_ON_CHANGE, gpb.SubscriptionMode_TARGET_DEFINED:
			default:
				return status.Errorf(codes.Unimplemented, "stream mode %s is not supported", s.GetMode())
			}
		}
		elems, err := join(list.GetPrefix(), s.GetPath())
		if err != nil {
			return err
		}
		sub.paths = append(sub.paths, s.GetPath())
		sub.elems = append(sub.elems, elems)
	}
	t.mu.Lock()
	if !list.GetUpdatesOnly() {
		view := t.viewLocked()
		ts := t.cfg.Clock.Now().UnixNano()
		for i := range sub.elems {
			sub.initial(i, view, ts)
		}
	}
	sub.queue = append(sub.queue, &gpb.SubscribeResponse{
		Response: &gpb.SubscribeResponse_SyncResponse{SyncResponse: true},
	})
	t.subs[sub] = struct{}{}
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		delete(t.subs, sub)
		t.mu.Unlock()
	}()
	sub.signal()

	ctx := stream.Context()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-sub.wake:
		}
		t.mu.Lock()
		if sub.ended {
			t.mu.Unlock()
			return status.Error(codes.Unavailable, "the target ended the subscription")
		}
		if t.stalledLocked(sub) {
			t.mu.Unlock()
			continue
		}
		out := sub.queue
		sub.queue = nil
		t.mu.Unlock()
		for _, r := range out {
			if err := stream.Send(r); err != nil {
				return err
			}
		}
		if sub.once && len(out) > 0 {
			return nil
		}
	}
}

// queued returns the number of responses waiting across all subscribers.
func (t *Target) queued() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for s := range t.subs {
		n += len(s.queue)
	}
	return n
}
