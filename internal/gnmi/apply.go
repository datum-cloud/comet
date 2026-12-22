// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ErrNoAnswer is wrapped by Set's error when the element did not answer: the
// connection broke, or the call ran out of time. The element may or may not
// have applied the request.
var ErrNoAnswer = errors.New("no answer from the element")

// Set sends one SetRequest. Its error names the gRPC code only, because the
// element wrote the message.
func (s *Session) Set(ctx context.Context, req *gpb.SetRequest) error {
	_, err := s.client.Set(ctx, req)
	if err == nil {
		return nil
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.Canceled, codes.DeadlineExceeded:
		return fmt.Errorf("%w: %w", ErrNoAnswer, s.rpcError("Set", err))
	}
	if s.Err() != nil || ctx.Err() != nil {
		return fmt.Errorf("%w: %w", ErrNoAnswer, s.rpcError("Set", err))
	}

	return s.rpcError("Set", err)
}

// Leaf is a value that a subscription reported, at its full path. Value is nil
// when the element deleted the leaf.
type Leaf struct {
	Path  *gpb.Path
	Value *gpb.TypedValue
}

// WatchLeaves subscribes ON_CHANGE to paths, which name no wildcard, and
// returns when the subscription ends. It calls update for every leaf the
// element reports, its current values first, and synced once, after those.
func (s *Session) WatchLeaves(ctx context.Context, paths []*gpb.Path, synced func(), update func(Leaf)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	list := &gpb.SubscriptionList{Mode: gpb.SubscriptionList_STREAM, Encoding: s.enc}
	for _, p := range paths {
		list.Subscription = append(list.Subscription, &gpb.Subscription{Path: p, Mode: gpb.SubscriptionMode_ON_CHANGE})
	}
	stream, err := s.client.Subscribe(ctx)
	if err != nil {
		return s.rpcError("Subscribe", err)
	}
	// After a failed Send, Recv has the reason.
	if err := stream.Send(&gpb.SubscribeRequest{Request: &gpb.SubscribeRequest_Subscribe{Subscribe: list}}); err != nil && !errors.Is(err, io.EOF) {
		return s.rpcError("Subscribe", err)
	}

	inSync := false
	for {
		resp, err := stream.Recv()
		if err != nil {
			return s.watchError(err, inSync)
		}
		switch r := resp.GetResponse().(type) {
		case *gpb.SubscribeResponse_SyncResponse:
			if !inSync {
				inSync = true
				synced()
			}
		case *gpb.SubscribeResponse_Update:
			n := r.Update
			full := func(p *gpb.Path) *gpb.Path {
				return &gpb.Path{
					Origin: cmp.Or(p.GetOrigin(), n.GetPrefix().GetOrigin()),
					Elem:   slices.Concat(n.GetPrefix().GetElem(), p.GetElem()),
				}
			}
			for _, p := range n.GetDelete() {
				update(Leaf{Path: full(p)})
			}
			for _, u := range n.GetUpdate() {
				update(Leaf{Path: full(u.GetPath()), Value: u.GetVal()})
			}
		}
	}
}
