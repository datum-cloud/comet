// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
)

const (
	// maxChecks bounds the elements checked at once.
	maxChecks = 16

	// checkTimeout bounds one check, so a hung element holds one of the
	// maxChecks places for no longer.
	checkTimeout = 30 * time.Second
)

var errCheckTimeout = errors.New("the check timed out")

// checkReconciler checks each element at the agent's site before it can leave
// Baseline: whether it is managed out of band, and whether its platform's
// provider declares its OS train. It writes only the OutOfBandManagement and
// PlatformSupported conditions.
//
// An element's answer about its management address stands for one session: a
// change of address ends the session, and the next one is checked anew.
type checkReconciler struct {
	elements networkElementReconciler
	clock    clock.Clock
	// check is checkOutOfBand, except in tests.
	check func(context.Context, managedElement, []string) (outcome, error)

	mu      sync.Mutex
	checked map[types.NamespacedName]checked
}

// checked is the outcome of a check that read the element, and what it is for.
type checked struct {
	session *gnmi.Session
	// platform holds the never-owned paths, which cannot change.
	platform types.UID
	outcome  outcome
}

func newCheckReconciler(elements networkElementReconciler, c clock.Clock) *checkReconciler {
	return &checkReconciler{elements: elements, clock: c, check: checkOutOfBand, checked: map[types.NamespacedName]checked{}}
}

func (r *checkReconciler) options() controller.Options {
	return controller.Options{MaxConcurrentReconciles: maxChecks}
}

// Reconcile runs the checks one element needs and updates its conditions if
// that changed them.
func (r *checkReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	var element cometv1alpha1.NetworkElement
	if err := r.elements.client.Get(ctx, req.NamespacedName, &element); client.IgnoreNotFound(err) != nil {
		return reconcile.Result{}, err
	} else if err != nil || !r.elements.holds(&element) {
		// The session's reconciler withdraws the conditions of an element
		// that left the site.
		r.forget(req.NamespacedName)

		return reconcile.Result{}, nil
	}

	before := element.DeepCopy()
	st, opened, open := r.elements.sessions.verified(req.NamespacedName)
	if !open {
		r.forget(req.NamespacedName)
		setBoth(&element, cometv1alpha1.ReasonNoSession, "the agent holds no session to the element")

		return reconcile.Result{}, r.elements.patchStatus(ctx, before, &element)
	}
	// What an earlier session tells must not count for the element's current
	// settings. A change to the element after this fails the status patch.
	if current, err := r.elements.current(ctx, &element, &opened); err != nil {
		return reconcile.Result{}, err
	} else if !current {
		setPending(&element)

		return reconcile.Result{}, r.elements.patchStatus(ctx, before, &element)
	}
	platform, reason, message, err := r.platform(ctx, &element)
	if err != nil {
		return reconcile.Result{}, err
	}
	if platform == nil {
		setBoth(&element, reason, message)

		return reconcile.Result{}, r.elements.patchStatus(ctx, before, &element)
	}

	supported := platformSupported(platform, st.identity.OSVersion, st.session.Redact)
	set(&element, cometv1alpha1.NetworkElementPlatformSupported, supported)
	result, ok := r.lookup(req.NamespacedName, st.session, platform.UID)
	if !ok {
		// The element must not count as checked on an earlier session's word
		// while this check runs.
		if meta.IsStatusConditionTrue(element.Status.Conditions, cometv1alpha1.NetworkElementOutOfBandManagement) {
			set(&element, cometv1alpha1.NetworkElementOutOfBandManagement,
				outcome{metav1.ConditionUnknown, cometv1alpha1.ReasonCheckPending, "the agent is reading the element's interfaces"})
		}
		if err := r.elements.patchStatus(ctx, before, &element); err != nil {
			return reconcile.Result{}, err
		}
		before = element.DeepCopy()

		result, err = r.run(ctx, st.session, platform.Spec.NeverOwnedPaths)
		if st.session.Err() != nil {
			// Sessions queues the element again.
			return reconcile.Result{}, nil
		}
		if err == nil {
			r.remember(req.NamespacedName, checked{session: st.session, platform: platform.UID, outcome: result})
		} else {
			result = outcome{metav1.ConditionUnknown, cometv1alpha1.ReasonGNMIFailed, err.Error()}
		}
		// A Secret can change during the check, which the patch does not notice.
		if current, currentErr := r.elements.current(ctx, &element, &opened); currentErr != nil {
			return reconcile.Result{}, currentErr
		} else if !current {
			setPending(&element)

			return reconcile.Result{}, r.elements.patchStatus(ctx, before, &element)
		}
	}
	set(&element, cometv1alpha1.NetworkElementOutOfBandManagement, result)

	// A failed read is retried with the queue's backoff.
	return reconcile.Result{}, errors.Join(err, r.elements.patchStatus(ctx, before, &element))
}

// current reports whether opened are the settings the element has now. They
// can change without a new generation, through a binding or a Secret, and
// status.resolved can be behind a new one.
func (r *networkElementReconciler) current(ctx context.Context, element *cometv1alpha1.NetworkElement, opened *settings) (bool, error) {
	if element.Status.ObservedGeneration != element.Generation {
		return false, nil
	}
	want, err := loadSettings(ctx, r.secrets, element)
	if _, invalid := errors.AsType[*settingsError](err); invalid {
		// The session's reconciler closes the session.
		return false, nil
	}
	if err != nil {
		return false, err
	}

	return opened.equal(want), nil
}

// run calls the check with a time limit.
func (r *checkReconciler) run(ctx context.Context, session *gnmi.Session, neverOwnedPaths []string) (outcome, error) {
	return runCheck(ctx, r.clock, r.check, session, neverOwnedPaths)
}

// runCheck calls check with a time limit on clk.
func runCheck(ctx context.Context, clk clock.Clock, check func(context.Context, managedElement, []string) (outcome, error),
	session *gnmi.Session, neverOwnedPaths []string) (outcome, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := clk.NewTimer(checkTimeout)
	defer timer.Stop()
	go func() {
		select {
		case <-timer.C():
			cancel(errCheckTimeout)
		case <-ctx.Done():
		}
	}()

	result, err := check(ctx, session, neverOwnedPaths)
	if err != nil && errors.Is(context.Cause(ctx), errCheckTimeout) {
		return outcome{}, fmt.Errorf("%w after %s", errCheckTimeout, checkTimeout)
	}

	return result, err
}

func (r *checkReconciler) lookup(key types.NamespacedName, session *gnmi.Session, platform types.UID) (outcome, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.checked[key]

	return c.outcome, ok && c.session == session && c.platform == platform
}

func (r *checkReconciler) remember(key types.NamespacedName, c checked) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checked[key] = c
}

func (r *checkReconciler) forget(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.checked, key)
}

// platform returns the element's effective platform, or why there is none.
func (r *checkReconciler) platform(ctx context.Context, element *cometv1alpha1.NetworkElement) (platform *cometv1alpha1.Platform, reason, message string, err error) {
	name := resolvedPlatform(element)
	if name == "" {
		return nil, cometv1alpha1.ReasonPlatformUnresolved, "the element has no resolved platform", nil
	}
	platform = &cometv1alpha1.Platform{}
	err = r.elements.client.Get(ctx, types.NamespacedName{Namespace: element.Namespace, Name: name}, platform)
	if client.IgnoreNotFound(err) != nil {
		return nil, "", "", fmt.Errorf("get platform: %w", err)
	}
	if err != nil {
		return nil, cometv1alpha1.ReasonPlatformNotFound, fmt.Sprintf("platform %q does not exist", name), nil
	}

	return platform, "", "", nil
}

func resolvedPlatform(element *cometv1alpha1.NetworkElement) string {
	if element.Status.Resolved == nil || element.Status.Resolved.PlatformRef == nil {
		return ""
	}

	return element.Status.Resolved.PlatformRef.Name
}

// platformElements maps a platform to the agent's elements that use it.
func (r *networkElementReconciler) platformElements(ctx context.Context, platform client.Object) []reconcile.Request {
	var elements cometv1alpha1.NetworkElementList
	if err := r.client.List(ctx, &elements, client.InNamespace(platform.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "list elements for a platform", "platform", platform.GetName())

		return nil
	}

	var requests []reconcile.Request
	for i := range elements.Items {
		if element := &elements.Items[i]; r.holds(element) && resolvedPlatform(element) == platform.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(element)})
		}
	}

	return requests
}

// platformSupported compares the OS version the element reports with the OS
// trains of the platform's declaration. redact prepares the version for a
// message.
func platformSupported(platform *cometv1alpha1.Platform, osVersion string, redact func(string) string) outcome {
	published := platform.Status.Declaration
	if published == nil {
		return outcome{metav1.ConditionUnknown, cometv1alpha1.ReasonDeclarationMissing,
			fmt.Sprintf("platform %q has no published declaration", platform.Name)}
	}
	if published.SemanticsVersion != platform.Spec.SemanticsVersion {
		return outcome{metav1.ConditionUnknown, cometv1alpha1.ReasonSemanticsVersionMismatch,
			fmt.Sprintf("platform %q has a declaration of another semantics version", platform.Name)}
	}
	details, err := declarationDetails(published)
	if err != nil {
		return outcome{metav1.ConditionUnknown, cometv1alpha1.ReasonDeclarationMissing,
			fmt.Sprintf("the published declaration of platform %q cannot be read", platform.Name)}
	}
	switch {
	case osVersion == "":
		return outcome{metav1.ConditionFalse, cometv1alpha1.ReasonOSTrainNotDeclared, "the element reports no OS version"}
	case !slices.Contains(details.GetOsTrains(), osVersion):
		return outcome{metav1.ConditionFalse, cometv1alpha1.ReasonOSTrainNotDeclared,
			fmt.Sprintf("the element runs OS version %q, which the provider of platform %q does not declare", redact(osVersion), platform.Name)}
	}

	return outcome{metav1.ConditionTrue, cometv1alpha1.ReasonOSTrainDeclared,
		fmt.Sprintf("the provider of platform %q declares OS version %q", platform.Name, redact(osVersion))}
}

func set(element *cometv1alpha1.NetworkElement, conditionType string, o outcome) {
	setCondition(element, conditionType, o.status, o.reason, o.message)
}

// setPending records that both checks wait for a session with the element's
// current settings.
func setPending(element *cometv1alpha1.NetworkElement) {
	setBoth(element, cometv1alpha1.ReasonCheckPending, "the agent has no session yet that was opened with the element's current settings")
}

// setBoth records why neither check can run.
func setBoth(element *cometv1alpha1.NetworkElement, reason, message string) {
	for _, conditionType := range []string{cometv1alpha1.NetworkElementOutOfBandManagement, cometv1alpha1.NetworkElementPlatformSupported} {
		set(element, conditionType, outcome{metav1.ConditionUnknown, reason, message})
	}
}
