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
	prefix *gpb.Path
	paths  []*gpb.Path
	elems  [][]*gpb.PathElem
	enc    gpb.Encoding
	once   bool
	queue  []*gpb.SubscribeResponse
	wake   chan struct{}
}

func (s *subscriber) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// update queues the value of path i, or its deletion when it is absent.
func (s *subscriber) update(i int, v any, present bool, ts int64) {
	n := &gpb.Notification{Timestamp: ts, Prefix: s.prefix}
	if present {
		val, err := encode(v, s.enc)
		if err != nil {
			return
		}
		n.Update = []*gpb.Update{{Path: s.paths[i], Val: val}}
	} else {
		n.Delete = []*gpb.Path{s.paths[i]}
	}
	s.queue = append(s.queue, &gpb.SubscribeResponse{
		Response: &gpb.SubscribeResponse_Update{Update: n},
	})
}

// diff queues one notification for each subscribed path whose value differs
// between before and after.
func (s *subscriber) diff(before, after map[string]any, ts int64) {
	if s.once {
		return
	}
	queued := false
	for i, elems := range s.elems {
		ov, ook := lookup(before, elems)
		nv, nok := lookup(after, elems)
		if ook == nok && reflect.DeepEqual(ov, nv) {
			continue
		}
		if !ook && !nok {
			continue
		}
		s.update(i, nv, nok, ts)
		queued = true
	}
	if queued {
		s.signal()
	}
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
		prefix: list.GetPrefix(),
		enc:    list.GetEncoding(),
		once:   list.GetMode() == gpb.SubscriptionList_ONCE,
		wake:   make(chan struct{}, 1),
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
		for i, elems := range sub.elems {
			if v, ok := lookup(view, elems); ok {
				sub.update(i, v, true, ts)
			}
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
		if t.stalled {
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
