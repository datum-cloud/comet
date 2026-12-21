// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/openconfig/gnmi/proto/gnmi"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/pkg/declaration"
)

// Every webhook fails closed. A Platform that should have been refused cannot
// be edited, and nothing later checks its never-owned paths in the
// controller. Intent written while the controller is down would go unresolved
// anyway.
//
// +kubebuilder:webhookconfiguration:mutating=false,name=comet
// +kubebuilder:webhook:path=/validate-comet-datumapis-com-v1alpha1-platform,mutating=false,failurePolicy=fail,sideEffects=None,groups=comet.datumapis.com,resources=platforms,verbs=create,versions=v1alpha1,name=platform.comet.datumapis.com,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-comet-datumapis-com-v1alpha1-intent,mutating=false,failurePolicy=fail,sideEffects=None,groups=comet.datumapis.com,resources=interfaces;vlans;bgpinstances;bgpneighbors;bgppeergroups;policydefinitions;prefixsets;communitysets;bgpnetworks;staticroutes,verbs=create;update,versions=v1alpha1,name=intent.comet.datumapis.com,admissionReviewVersions=v1

// intentWebhookPath serves every intent kind.
const intentWebhookPath = "/validate-comet-datumapis-com-v1alpha1-intent"

// setupWebhooks registers the webhooks, and a readiness check that holds
// traffic back until they are served.
func setupWebhooks(mgr ctrl.Manager, cfg *Config) error {
	if err := ctrl.NewWebhookManagedBy(mgr, &cometv1alpha1.Platform{}).WithValidator(platformValidator{}).Complete(); err != nil {
		return fmt.Errorf("platform webhook: %w", err)
	}
	server := mgr.GetWebhookServer()
	server.Register(intentWebhookPath, &webhook.Admission{Handler: &intentValidator{
		client:  mgr.GetClient(),
		scheme:  mgr.GetScheme(),
		decoder: admission.NewDecoder(mgr.GetScheme()),
	}})
	server.Register(writerWebhookPath, &webhook.Admission{Handler: &writerValidator{config: cfg}})
	if err := mgr.AddReadyzCheck("webhook", server.StartedChecker()); err != nil {
		return fmt.Errorf("add webhook ready check: %w", err)
	}

	return nil
}

// platformValidator refuses a Platform whose paths do not parse, or whose
// owned paths conflict with its never-owned ones. It cannot check the
// declaration, which is in status and is published after the create.
type platformValidator struct{}

func (platformValidator) ValidateCreate(_ context.Context, platform *cometv1alpha1.Platform) (admission.Warnings, error) {
	return nil, checkPlatformPaths(&platform.Spec)
}

// ValidateUpdate allows every update, since the schema makes spec immutable.
func (platformValidator) ValidateUpdate(context.Context, *cometv1alpha1.Platform, *cometv1alpha1.Platform) (admission.Warnings, error) {
	return nil, nil
}

func (platformValidator) ValidateDelete(context.Context, *cometv1alpha1.Platform) (admission.Warnings, error) {
	return nil, nil
}

// checkPlatformPaths names every path that does not parse, or else the first
// never-owned path each owned path conflicts with.
func checkPlatformPaths(spec *cometv1alpha1.PlatformSpec) error {
	var problems []string
	parse := func(field string, paths []string) []*gnmi.Path {
		out := make([]*gnmi.Path, len(paths))
		for i, s := range paths {
			p, err := declaration.ParsePath(s)
			if err != nil {
				problems = append(problems, fmt.Sprintf("spec.%s[%d]: %v", field, i, err))
			}
			out[i] = p
		}

		return out
	}
	owned := parse("ownedPaths", spec.OwnedPaths)
	never := parse("neverOwnedPaths", spec.NeverOwnedPaths)
	if len(problems) == 0 {
		for i, o := range owned {
			if n := slices.IndexFunc(never, func(n *gnmi.Path) bool { return declaration.NeverOwnedConflict(o, n) }); n >= 0 {
				problems = append(problems, fmt.Sprintf("spec.ownedPaths[%d]: %s conflicts with never-owned path %s", i, spec.OwnedPaths[i], spec.NeverOwnedPaths[n]))
			}
		}
	}
	if len(problems) == 0 {
		return nil
	}

	return errors.New(joinCapped(problems))
}

// intentValidator refuses an intent object that sets a field its element's
// platform does not cover. It admits one whose element or platform does not
// exist or is not ready; the Covered condition reports on it later.
type intentValidator struct {
	client  client.Reader
	scheme  *runtime.Scheme
	decoder admission.Decoder
}

func (v *intentValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	gvk := schema.GroupVersionKind(req.Kind)
	obj, err := newIntent(v.scheme, gvk)
	if err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if err := v.decoder.DecodeRaw(req.Object, obj); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if req.Operation == admissionv1.Update {
		old, err := newIntent(v.scheme, gvk)
		if err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
		if err := v.decoder.DecodeRaw(req.OldObject, old); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
		same, err := sameSpec(old, obj)
		if err != nil {
			return admission.Errored(http.StatusInternalServerError, err)
		}
		if same {
			return admission.Allowed("")
		}
	}

	result, err := checkCoverage(ctx, v.client, gvk.Kind, obj)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	if result.elementReady && result.condition.Status == metav1.ConditionFalse {
		return admission.Denied(result.condition.Message)
	}

	return admission.Allowed("")
}

// sameSpec reports whether a and b, of one kind, have equal specs.
func sameSpec(a, b cometv1alpha1.IntentObject) (bool, error) {
	specA, err := specJSON(a)
	if err != nil {
		return false, err
	}
	specB, err := specJSON(b)
	if err != nil {
		return false, err
	}

	return bytes.Equal(specA, specB), nil
}

// specJSON is obj's spec as JSON.
func specJSON(obj cometv1alpha1.IntentObject) ([]byte, error) {
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("encode spec: %w", err)
	}
	var body struct {
		Spec json.RawMessage `json:"spec"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("decode spec: %w", err)
	}

	return body.Spec, nil
}
