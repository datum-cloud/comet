// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/pkg/declaration"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// +kubebuilder:rbac:groups=comet.datumapis.com,resources=platforms,verbs=get;list;watch
// +kubebuilder:rbac:groups=comet.datumapis.com,resources=platforms/status,verbs=get;patch

// maxDeclarationBytes bounds the JSON of a published declaration. etcd refuses
// a request over 1.5 MiB, and the API server stores each coverage and
// ownablePaths entry a second time, in the object's managed fields.
const maxDeclarationBytes = 512 << 10

// platformReconciler publishes the declaration each Platform names. Its
// requests name a provider, not a Platform. It writes only
// status.declaration.
//
// The agents of several sites can write the same Platform, each from its own
// connection to the provider. So it does not act on a change of status: two
// agents that saw different versions of a provider during its rollout would
// go on undoing each other's writes. Each writes when it has a new answer,
// and the last answer of all is the new version's.
type platformReconciler struct {
	client    client.Client
	providers *providers
	namespace string
	clock     clock.PassiveClock
}

// Reconcile publishes one provider's declarations to the platforms that name
// it, or stops calling a provider that none names.
func (r *platformReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	provider := req.Name
	var list cometv1alpha1.PlatformList
	if err := r.client.List(ctx, &list, client.InNamespace(r.namespace)); err != nil {
		return reconcile.Result{}, fmt.Errorf("list platforms: %w", err)
	}
	platforms := slices.DeleteFunc(list.Items, func(p cometv1alpha1.Platform) bool { return p.Spec.Provider != provider })
	if len(platforms) == 0 {
		r.providers.stop(provider)

		return reconcile.Result{}, nil
	}

	declarations, described, err := r.providers.ensure(provider)
	if err == nil && !described {
		// The provider has not answered yet. What an earlier agent published
		// stays: a provider that is down has not taken it back.
		return reconcile.Result{}, nil
	}
	var errs []error
	for i := range platforms {
		platform := &platforms[i]
		var published *cometv1alpha1.PlatformDeclaration
		reason := err
		if reason == nil {
			published, reason = publishable(platform, declarations)
		}
		if reason != nil {
			log.FromContext(ctx).Info("declaration not published", "platform", platform.Name, "provider", provider, "reason", reason.Error())
		}
		errs = append(errs, r.publish(ctx, platform, published))
	}

	return reconcile.Result{}, errors.Join(errs...)
}

// publish sets the platform's declaration, or removes it when published is
// nil. A declaration equal to the one in place keeps its time.
func (r *platformReconciler) publish(ctx context.Context, platform *cometv1alpha1.Platform, published *cometv1alpha1.PlatformDeclaration) error {
	if sameDeclaration(platform.Status.Declaration, published) {
		return nil
	}
	before := platform.DeepCopy()
	if published != nil {
		published.PublishedTime = &metav1.Time{Time: r.clock.Now()}
	}
	platform.Status.Declaration = published
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	if err := r.client.Status().Patch(ctx, platform, patch); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("patch the declaration of platform %s: %w", platform.Name, err)
	}

	return nil
}

func sameDeclaration(a, b *cometv1alpha1.PlatformDeclaration) bool {
	if a == nil || b == nil {
		return a == b
	}
	a, b = a.DeepCopy(), b.DeepCopy()
	for _, d := range []*cometv1alpha1.PlatformDeclaration{a, b} {
		d.PublishedTime = nil
		if d.Details == nil {
			continue
		}
		// The API server does not keep the order of an object's members.
		if raw, err := providerv1alpha1.Canonicalize(d.Details.Raw); err == nil {
			d.Details.Raw = raw
		}
	}

	return equality.Semantic.DeepEqual(a, b)
}

// platformProvider maps a platform to the provider it names.
func (r *platformReconciler) platformProvider(_ context.Context, platform *cometv1alpha1.Platform) []reconcile.Request {
	if platform.Namespace != r.namespace {
		return nil
	}

	return []reconcile.Request{providerRequest(platform.Spec.Provider)}
}

// declared returns the declaration that platform names, or why there is none.
func declared(platform *cometv1alpha1.Platform, declarations []*providerv1alpha1.Declaration) (*providerv1alpha1.Declaration, error) {
	var named []*providerv1alpha1.Declaration
	for _, d := range declarations {
		if d.GetName() == platform.Spec.ProviderPlatform {
			named = append(named, d)
		}
	}
	switch {
	case len(named) == 0:
		return nil, fmt.Errorf("the provider does not declare platform %q", platform.Spec.ProviderPlatform)
	case len(named) > 1:
		return nil, fmt.Errorf("the provider declares platform %q more than once", platform.Spec.ProviderPlatform)
	case named[0].GetSemanticsVersion() != platform.Spec.SemanticsVersion:
		return nil, fmt.Errorf("the provider reports semantics version %.64q, and the platform pins %q",
			named[0].GetSemanticsVersion(), platform.Spec.SemanticsVersion)
	}

	return named[0], nil
}

// publishable returns the declaration that platform names, in the form it is
// published, or why there is none.
func publishable(platform *cometv1alpha1.Platform, declarations []*providerv1alpha1.Declaration) (*cometv1alpha1.PlatformDeclaration, error) {
	named, err := declared(platform, declarations)
	if err != nil {
		return nil, err
	}
	published, err := convertDeclaration(named)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(published)
	if err != nil {
		return nil, fmt.Errorf("encode the declaration: %w", err)
	}
	if len(raw) > maxDeclarationBytes {
		return nil, fmt.Errorf("the declaration takes %d bytes, over the limit of %d", len(raw), maxDeclarationBytes)
	}

	return published, nil
}

// convertDeclaration types the fields that comet's API types, and keeps the
// rest in Details.
func convertDeclaration(d *providerv1alpha1.Declaration) (*cometv1alpha1.PlatformDeclaration, error) {
	out := &cometv1alpha1.PlatformDeclaration{
		SemanticsVersion: d.GetSemanticsVersion(),
		Coverage:         unique(d.GetCoverage()),
	}
	paths := make([]string, 0, len(d.GetOwnablePaths()))
	for _, p := range d.GetOwnablePaths() {
		paths = append(paths, declaration.FormatPath(p))
	}
	out.OwnablePaths = unique(paths)
	for _, rule := range d.GetChangeClasses() {
		out.ChangeClasses = append(out.ChangeClasses, cometv1alpha1.PlatformChangeClassRule{
			Path:  declaration.FormatPath(rule.GetPath()),
			Class: changeClass(rule.GetClass()),
		})
	}

	rest := proto.CloneOf(d)
	rest.Name, rest.SemanticsVersion = "", ""
	rest.Coverage, rest.OwnablePaths, rest.ChangeClasses = nil, nil, nil
	raw, err := protojson.Marshal(rest)
	if err != nil {
		return nil, fmt.Errorf("encode the declaration's details: %w", err)
	}
	// protojson varies its spacing on purpose.
	raw, err = providerv1alpha1.Canonicalize(raw)
	if err != nil {
		return nil, fmt.Errorf("encode the declaration's details: %w", err)
	}
	out.Details = &apiextensionsv1.JSON{Raw: raw}

	return out, nil
}

// declarationDetails reads the part of a published declaration that comet's
// API does not type, such as the health table and the unused-port config.
func declarationDetails(published *cometv1alpha1.PlatformDeclaration) (*providerv1alpha1.Declaration, error) {
	out := &providerv1alpha1.Declaration{}
	if published.Details == nil {
		return out, nil
	}
	// A newer agent can have published fields that this one does not know.
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(published.Details.Raw, out); err != nil {
		return nil, fmt.Errorf("decode the declaration's details: %w", err)
	}

	return out, nil
}

func changeClass(c providerv1alpha1.ChangeClass) cometv1alpha1.PlatformChangeClass {
	switch c.FailSafe() {
	case providerv1alpha1.ChangeClass_CHANGE_CLASS_NO_CHANGE:
		return cometv1alpha1.PlatformChangeClassNoChange
	case providerv1alpha1.ChangeClass_CHANGE_CLASS_NON_DISRUPTIVE:
		return cometv1alpha1.PlatformChangeClassNonDisruptive
	case providerv1alpha1.ChangeClass_CHANGE_CLASS_SESSION_RESET:
		return cometv1alpha1.PlatformChangeClassSessionReset
	case providerv1alpha1.ChangeClass_CHANGE_CLASS_INTERFACE_FLAP:
		return cometv1alpha1.PlatformChangeClassInterfaceFlap
	default:
		return cometv1alpha1.PlatformChangeClassDisruptive
	}
}

// unique drops repeated values, which the API server refuses in a set.
func unique(values []string) []string {
	seen := make(map[string]bool, len(values))
	var out []string
	for _, v := range values {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}

	return out
}
