// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
)

// +kubebuilder:rbac:groups=comet.datumapis.com,resources=networkelements,verbs=get;list;watch
// +kubebuilder:rbac:groups=comet.datumapis.com,resources=networkelements/status,verbs=get;patch
// +kubebuilder:rbac:groups="",namespace=comet-system,resources=secrets,verbs=get;list;watch

// networkElementReconciler keeps a session to each element at the agent's
// site and reports it. In the element's status it writes only observed and
// the Reachable and IdentityVerified conditions, except that it withdraws
// every condition of the agent from an element that leaves the site.
//
// It does not look at the Ready condition, which can depend on what the agent
// reads over the session.
type networkElementReconciler struct {
	client client.Client
	// secrets reads Secrets from the API server, not from a cache.
	secrets         client.Reader
	sessions        *Sessions
	site, namespace string
}

// Reconcile starts, restarts or stops one element's session, and updates the
// element's status if what it says changed.
func (r *networkElementReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	var element cometv1alpha1.NetworkElement
	if err := r.client.Get(ctx, req.NamespacedName, &element); err != nil {
		if client.IgnoreNotFound(err) == nil {
			r.sessions.stop(req.NamespacedName)
		}

		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	before := element.DeepCopy()
	if !r.holds(&element) {
		// An element that has just left the site. Its new site may have no
		// agent to correct what this one last reported.
		if r.sessions.has(req.NamespacedName) && withdraw(&element) {
			if err := r.patchStatus(ctx, before, &element); err != nil {
				return reconcile.Result{}, err
			}
		}
		r.sessions.stop(req.NamespacedName)

		return reconcile.Result{}, nil
	}

	want, err := loadSettings(ctx, r.secrets, &element)
	if invalid, ok := errors.AsType[*settingsError](err); ok {
		r.sessions.stop(req.NamespacedName)
		setUnreachable(&element, invalid.reason, invalid.message)
	} else if err != nil {
		return reconcile.Result{}, err
	} else {
		report(&element, r.sessions.ensure(req.NamespacedName, want))
	}

	return reconcile.Result{}, r.patchStatus(ctx, before, &element)
}

// patchStatus writes element's status if it differs from before's.
func (r *networkElementReconciler) patchStatus(ctx context.Context, before, element *cometv1alpha1.NetworkElement) error {
	if equality.Semantic.DeepEqual(before.Status, element.Status) {
		return nil
	}

	// A merge patch replaces the whole condition list, and the controller and
	// the Fleet sync write conditions of their own. The lock makes a patch
	// from a stale read fail, and be retried, instead of undoing theirs.
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	if err := r.client.Status().Patch(ctx, element, patch); err != nil {
		return client.IgnoreNotFound(fmt.Errorf("patch status: %w", err))
	}

	return nil
}

// holds reports whether the agent holds this element's session.
func (r *networkElementReconciler) holds(element *cometv1alpha1.NetworkElement) bool {
	return element.Spec.Site == r.site && element.Namespace == r.namespace
}

// referringElements maps a Secret to the elements whose resolved settings
// name it.
func (r *networkElementReconciler) referringElements(ctx context.Context, secret *metav1.PartialObjectMetadata) []reconcile.Request {
	var elements cometv1alpha1.NetworkElementList
	if err := r.client.List(ctx, &elements, client.InNamespace(secret.Namespace)); err != nil {
		log.FromContext(ctx).Error(err, "list elements for a Secret", "secret", secret.Name)

		return nil
	}

	var requests []reconcile.Request
	for i := range elements.Items {
		element := &elements.Items[i]
		if r.holds(element) && refersTo(element.Status.Resolved, secret.Name) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(element)})
		}
	}

	return requests
}

func refersTo(resolved *cometv1alpha1.ResolvedReach, secret string) bool {
	if resolved == nil {
		return false
	}
	if resolved.CredentialsRef != nil && resolved.CredentialsRef.Name == secret {
		return true
	}

	return resolved.GNMI != nil && resolved.GNMI.CABundleRef != nil && resolved.GNMI.CABundleRef.Name == secret
}

// report writes a session's state to the element's status.
func report(element *cometv1alpha1.NetworkElement, st state) {
	if st.phase == phaseVerified || st.phase == phaseRefused {
		element.Status.Observed = &cometv1alpha1.ObservedElement{
			Model:       st.identity.Model,
			Serial:      st.identity.Serial,
			OSVersion:   st.identity.OSVersion,
			GNMIVersion: st.gnmiVersion,
			Encodings:   st.encodings,
		}
	}

	switch st.phase {
	case phaseConnecting:
		// Keep the outcome of an earlier attempt until there is a new one,
		// unless it claims a session that this agent does not hold.
		if !meta.IsStatusConditionFalse(element.Status.Conditions, cometv1alpha1.NetworkElementReachable) {
			setUnreachable(element, cometv1alpha1.ReasonConnecting, "the agent is opening a session")
		}
	case phaseVerified:
		setCondition(element, cometv1alpha1.NetworkElementReachable, metav1.ConditionTrue,
			cometv1alpha1.ReasonConnected, "the agent holds a gNMI session to the element")
		setCondition(element, cometv1alpha1.NetworkElementIdentityVerified, metav1.ConditionTrue,
			cometv1alpha1.ReasonSerialMatches, "the element reports the serial in its spec")
	case phaseRefused:
		reason, message := cometv1alpha1.ReasonSerialMismatch, "the element reports a serial other than spec.serial"
		switch {
		case element.Spec.Serial == "":
			reason, message = cometv1alpha1.ReasonSerialMissing, "the element has no spec.serial to verify against"
		case st.identity.Serial == "":
			reason, message = cometv1alpha1.ReasonSerialMissing, "the element does not report exactly one chassis with a serial"
		}
		setCondition(element, cometv1alpha1.NetworkElementReachable, metav1.ConditionFalse,
			cometv1alpha1.ReasonIdentityRefused, "the agent closed the session because the element's identity is not verified")
		setCondition(element, cometv1alpha1.NetworkElementIdentityVerified, metav1.ConditionFalse, reason, message)
	case phaseFailed:
		reason := cometv1alpha1.ReasonConnectionFailed
		if errors.Is(st.err, gnmi.ErrTLS) {
			reason = cometv1alpha1.ReasonTLSRefused
		} else if errors.Is(st.err, gnmi.ErrRPC) {
			reason = cometv1alpha1.ReasonGNMIFailed
		}
		// Dial gives each address it tried a line of its own.
		setUnreachable(element, reason, strings.ReplaceAll(st.err.Error(), "\n", "; "))
	case phaseLost:
		setUnreachable(element, cometv1alpha1.ReasonConnectionLost, "the connection ended and the agent is opening another")
	}
}

// setUnreachable records that there is no session, and so none to verify the
// element's identity on.
func setUnreachable(element *cometv1alpha1.NetworkElement, reason, message string) {
	setCondition(element, cometv1alpha1.NetworkElementReachable, metav1.ConditionFalse, reason, message)
	setCondition(element, cometv1alpha1.NetworkElementIdentityVerified, metav1.ConditionUnknown,
		cometv1alpha1.ReasonNoSession, "the agent holds no session to verify the element's identity on")
}

// withdraw records that this agent no longer connects to the element, and
// reports whether it did. It leaves a condition of the current generation
// alone: the agent at the element's new site has written it.
func withdraw(element *cometv1alpha1.NetworkElement) bool {
	reachable := meta.FindStatusCondition(element.Status.Conditions, cometv1alpha1.NetworkElementReachable)
	if reachable == nil || reachable.ObservedGeneration >= element.Generation {
		return false
	}
	for _, conditionType := range []string{
		cometv1alpha1.NetworkElementReachable, cometv1alpha1.NetworkElementIdentityVerified,
		cometv1alpha1.NetworkElementOutOfBandManagement, cometv1alpha1.NetworkElementPlatformSupported,
	} {
		setCondition(element, conditionType, metav1.ConditionUnknown,
			cometv1alpha1.ReasonNoSession, "the element left the site of the agent that connected to it")
	}

	return true
}

func setCondition(element *cometv1alpha1.NetworkElement, conditionType string, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&element.Status.Conditions, metav1.Condition{
		Type:               conditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: element.Generation,
	})
}
