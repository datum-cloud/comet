// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// toApplied moves epoch 1 from Accepted to Applied.
func toApplied(j *cometv1alpha1.ActivationJournal, now metav1.Time) (*cometv1alpha1.ActivationJournal, error) {
	return advanced(j, 1, cometv1alpha1.ActivationStageAccepted, cometv1alpha1.ActivationStageApplied, "", now)
}

// writeThroughFirstFailure runs write on a rig whose first update goes to the
// API server only if stored is set, and then fails with err. It steps the
// clock through the one retry wait, and returns the result of write and the
// number of updates sent.
func writeThroughFirstFailure(t *testing.T, r *epochRig, stored bool, err error) (bool, int) {
	t.Helper()
	var updates int
	r.applier.client = interceptor.NewClient(r.client.(client.WithWatch), interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			updates++
			if updates > 1 {
				return c.Update(ctx, obj, opts...)
			}
			if stored {
				if uerr := c.Update(ctx, obj, opts...); uerr != nil {
					return uerr
				}
			}

			return err
		},
	})
	landed := make(chan bool, 1)
	go func() { landed <- r.applier.write(t.Context(), r.key, "deployment-uid", toApplied) }()
	for !r.clock.HasWaiters() {
		select {
		case ok := <-landed:
			t.Fatalf("write returned %v before its retry wait", ok)
		default:
			time.Sleep(time.Millisecond)
		}
	}
	r.clock.Step(resubscribeMin)

	return <-landed, updates
}

// An update that the API server stored but answered with an error counts as
// landed when the retry finds the journal holding what it wrote, so the
// worker continues instead of leaving the epoch Applied with no worker.
func TestWriteLostResponse(t *testing.T) {
	r := newEpochRig(t)
	r.accept(t, r.deployment(t, 1, "release-1"))
	r.events()

	ok, updates := writeThroughFirstFailure(t, r, true, apierrors.NewTimeoutError("the response was lost", 1))
	if !ok {
		t.Fatal("write = false, want true: the first update was stored")
	}
	if updates != 1 {
		t.Errorf("updates = %d, want 1: the retry must not write again", updates)
	}
	var j cometv1alpha1.ActivationJournal
	if err := r.client.Get(t.Context(), r.key, &j); err != nil {
		t.Fatal(err)
	}
	if got := journalEpoch(&j, 1).Stage; got != cometv1alpha1.ActivationStageApplied {
		t.Errorf("stage = %s, want Applied", got)
	}
	wantEvents(t, r.events(), "Normal EpochApplied")
}

// An update that failed without being stored leaves the journal as it was, and
// the retry writes it.
func TestWriteFailedResponse(t *testing.T) {
	r := newEpochRig(t)
	r.accept(t, r.deployment(t, 1, "release-1"))

	ok, updates := writeThroughFirstFailure(t, r, false, apierrors.NewServiceUnavailable("down"))
	if !ok || updates != 2 {
		t.Fatalf("write = %v after %d updates, want true after 2", ok, updates)
	}
}
