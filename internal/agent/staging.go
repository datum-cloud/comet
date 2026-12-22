// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/grpc"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/internal/render"
	"go.datum.net/comet/pkg/declaration"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// +kubebuilder:rbac:groups=comet.datumapis.com,resources=configdeployments,verbs=get;list;watch
// +kubebuilder:rbac:groups=comet.datumapis.com,resources=configdeployments/status,verbs=get;patch
// +kubebuilder:rbac:groups=comet.datumapis.com,resources=configrevisions,verbs=get

const (
	// maxStagings bounds the elements staged at once, and maxPerProvider
	// those that call one provider. So a provider that hangs leaves room for
	// the elements of others.
	maxStagings    = 64
	maxPerProvider = 16

	// readTimeout bounds reading an element's owned config, and
	// providerTimeout one call to a provider.
	readTimeout     = time.Minute
	providerTimeout = 30 * time.Second

	// maxShownRefusals bounds the refusals named in a condition. The rest are
	// counted.
	maxShownRefusals = 20

	// maxConditionMessage is the schema's bound on a condition's message.
	maxConditionMessage = 32768
)

// stagingReconciler compares the candidate of each ConfigDeployment at the
// agent's site with the element's config, and applies nothing. A deployment
// is named after its element, so one request names both. It writes only
// status.staged, status.observedGeneration and the Staged condition.
//
// status.staged and status.observedGeneration change together, in one patch:
// the generation is always the one that staged was computed for.
type stagingReconciler struct {
	elements networkElementReconciler
	// live reads from the API server, not from a cache.
	live      client.Reader
	providers *providers
	watches   *configWatches
	slots     *slots
	clock     clock.Clock
	// heartbeats may be nil.
	heartbeats *heartbeats

	mu    sync.Mutex
	queue workqueue.TypedRateLimitingInterface[reconcile.Request]
}

func newStagingReconciler(elements networkElementReconciler, live client.Reader, providers *providers, c clock.Clock) *stagingReconciler {
	r := &stagingReconciler{
		elements: elements, live: live, providers: providers, clock: c,
		watches: newConfigWatches(c), slots: newSlots(maxPerProvider),
	}
	r.watches.enqueue = r.enqueue

	return r
}

func (*stagingReconciler) options() controller.Options {
	return controller.Options{
		MaxConcurrentReconciles: maxStagings,
		RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](backoffMin, backoffMax),
	}
}

// source gives the reconciler its own queue, for changes on an element and
// for elements that waited for a provider.
func (r *stagingReconciler) source() source.Source {
	return source.Func(func(_ context.Context, queue workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.queue = queue

		return nil
	})
}

func (r *stagingReconciler) enqueue(key types.NamespacedName, after time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.queue != nil {
		r.queue.AddAfter(reconcile.Request{NamespacedName: key}, after)
	}
}

// staging is the outcome of one attempt to stage a deployment's candidate.
type staging struct {
	outcome
	// decided is whether the attempt has an answer for the deployment's
	// current generation. If so, staged replaces status.staged, or clears it
	// when nil, and status.observedGeneration moves on. If not, both stay.
	decided bool
	staged  *cometv1alpha1.StagedRevision
}

// undecided is an outcome that leaves status.staged as it is.
func undecided(status metav1.ConditionStatus, reason, format string, args ...any) *staging {
	return &staging{outcome: outcome{status, reason, fmt.Sprintf(format, args...)}}
}

// nothingStaged is an outcome that clears status.staged.
func nothingStaged(reason, format string, args ...any) *staging {
	return &staging{outcome: outcome{metav1.ConditionFalse, reason, fmt.Sprintf(format, args...)}, decided: true}
}

// Reconcile stages one deployment's candidate, or records why it cannot.
func (r *stagingReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	key := req.NamespacedName
	var deployment cometv1alpha1.ConfigDeployment
	if err := r.elements.client.Get(ctx, key, &deployment); err != nil {
		if client.IgnoreNotFound(err) == nil {
			r.watches.stop(key)
		}

		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	var element cometv1alpha1.NetworkElement
	if err := r.elements.client.Get(ctx, key, &element); client.IgnoreNotFound(err) != nil {
		return reconcile.Result{}, err
	} else if err != nil || !r.elements.holds(&element) {
		// The agent at the element's site, if any, reports on it.
		r.watches.stop(key)

		return reconcile.Result{}, nil
	}

	// The subscription is kept under every source, also while nothing can be
	// staged, so that staging can start at once.
	st, opened, open := r.elements.sessions.verified(key)
	platform, err := r.platform(ctx, &element)
	if err != nil {
		return reconcile.Result{}, err
	}
	var watch *configWatch
	if open && platform != nil {
		owned, never, err := ownedPaths(platform)
		if err != nil {
			return reconcile.Result{}, err
		}
		if watch = r.watches.ensure(key, st.session, platform.UID, owned, never); watch == nil {
			return reconcile.Result{}, nil // The agent is stopping.
		}
	} else {
		r.watches.stop(key)
	}

	if blocked := notStageable(&deployment, &element, platform, open, watch); blocked != nil {
		return reconcile.Result{}, r.report(ctx, &deployment, blocked)
	}
	if blocked, err := r.oldSession(ctx, &element, &opened); err != nil {
		return reconcile.Result{}, err
	} else if blocked != nil {
		return reconcile.Result{}, r.report(ctx, &deployment, blocked)
	}
	provider, ok := r.providers.live(platform)
	if !ok {
		// The provider's next answer queues the element.
		return reconcile.Result{}, r.report(ctx, &deployment, undecided(metav1.ConditionUnknown, cometv1alpha1.DeploymentReasonProviderUnavailable,
			"the agent has no connection to provider %s of Platform %s that serves semantics version %s: check that the provider runs; the agent keeps trying to connect",
			platform.Spec.Provider, platform.Name, platform.Spec.SemanticsVersion))
	}
	if r.slots.full(platform.Spec.Provider, key) {
		// Reading the element now would be for nothing. The next one done
		// with the provider queues it.
		return reconcile.Result{}, nil
	}
	revision, blocked, err := r.candidate(ctx, &deployment, &element, platform)
	if blocked != nil {
		return reconcile.Result{}, errors.Join(err, r.report(ctx, &deployment, blocked))
	} else if err != nil {
		return reconcile.Result{}, err
	}

	seen := watch.begin()
	config, result, err := r.read(ctx, st, platform, element.Name)
	if err == nil {
		// A slow element holds no slot, so it does not keep the provider from
		// the others.
		if !r.slots.acquire(platform.Spec.Provider, key) {
			return reconcile.Result{}, nil
		}
		func() {
			defer func() {
				for _, waiting := range r.slots.release(platform.Spec.Provider) {
					r.enqueue(waiting, 0)
				}
			}()
			result, err = r.compare(ctx, st, bounded{provider}, revision, platform, config)
		}()
	}
	if st.session.Err() != nil {
		// Sessions queues the element again.
		return reconcile.Result{}, nil
	}
	if err == nil {
		// The element can have moved to another address meanwhile, or no
		// longer be ready, and the deployment does not change with it.
		var latest cometv1alpha1.NetworkElement
		if err := r.live.Get(ctx, key, &latest); err != nil {
			return reconcile.Result{}, client.IgnoreNotFound(err)
		}
		if latest.UID != element.UID || !r.elements.holds(&latest) || resolvedPlatform(&latest) != platform.Name {
			// The change queues the element.
			return reconcile.Result{}, nil
		}
		blocked, err := r.oldSession(ctx, &latest, &opened)
		if err != nil {
			return reconcile.Result{}, err
		}
		if blocked == nil {
			blocked = notReady(&latest)
		}
		if blocked != nil {
			result = blocked
		}
	}

	// From here to the patch nothing slow may happen. First the element must
	// be as it was read, then the deployment as it was staged for.
	var next reconcile.Result
	if unchanged, wait := watch.settle(seen); !unchanged && err == nil {
		result = undecided(metav1.ConditionUnknown, cometv1alpha1.DeploymentReasonConfigChanging,
			"the config of element %s changed while the agent compared it with ConfigRevision %s: the agent compares again, less often while the changes go on", element.Name, revision.Name)
		next.RequeueAfter = wait
	}
	var current cometv1alpha1.ConfigDeployment
	if getErr := r.live.Get(ctx, key, &current); getErr != nil {
		return reconcile.Result{}, errors.Join(err, client.IgnoreNotFound(getErr))
	}
	if current.UID != deployment.UID || current.Generation != deployment.Generation {
		// The change queues the element.
		return reconcile.Result{}, nil
	}
	if reportErr := r.report(ctx, &current, result); err != nil || reportErr != nil {
		return reconcile.Result{}, errors.Join(err, reportErr)
	}

	return next, nil
}

// oldSession returns why nothing can be staged on a session that was opened
// with other settings than the element has now, or nil. Such a session can
// lead to another element.
func (r *stagingReconciler) oldSession(ctx context.Context, element *cometv1alpha1.NetworkElement, opened *settings) (*staging, error) {
	current, err := r.elements.current(ctx, element, opened)
	if err != nil || current {
		return nil, err
	}

	return undecided(metav1.ConditionUnknown, cometv1alpha1.DeploymentReasonNoSession,
		"the agent has no session yet that was opened with the current settings of element %s: staging starts once it does; see the Reachable condition of the NetworkElement", element.Name), nil
}

// platform returns the element's effective platform, or nil when it has none.
func (r *stagingReconciler) platform(ctx context.Context, element *cometv1alpha1.NetworkElement) (*cometv1alpha1.Platform, error) {
	name := resolvedPlatform(element)
	if name == "" {
		return nil, nil
	}
	var platform cometv1alpha1.Platform
	if err := r.elements.client.Get(ctx, types.NamespacedName{Namespace: element.Namespace, Name: name}, &platform); err != nil {
		return nil, client.IgnoreNotFound(err)
	}

	return &platform, nil
}

func ownedPaths(platform *cometv1alpha1.Platform) (owned, never []*gpb.Path, err error) {
	for _, list := range []struct {
		from []string
		to   *[]*gpb.Path
	}{{platform.Spec.OwnedPaths, &owned}, {platform.Spec.NeverOwnedPaths, &never}} {
		for _, s := range list.from {
			p, err := declaration.ParsePath(s)
			if err != nil {
				return nil, nil, fmt.Errorf("platform %s: %w", platform.Name, err)
			}
			*list.to = append(*list.to, p)
		}
	}

	return owned, never, nil
}

// notStageable returns why nothing can be staged for a deployment, or nil.
func notStageable(deployment *cometv1alpha1.ConfigDeployment, element *cometv1alpha1.NetworkElement, platform *cometv1alpha1.Platform, open bool, watch *configWatch) *staging {
	switch {
	case deployment.Spec.Source != cometv1alpha1.ConfigSourceShadow && deployment.Spec.Source != cometv1alpha1.ConfigSourceManaged:
		return nothingStaged(cometv1alpha1.DeploymentReasonBaselineSource,
			"spec.source is Baseline, under which nothing is staged: move the element's Enrollment to Shadow to stage its candidate")
	case deployment.Spec.Paused:
		return undecided(metav1.ConditionFalse, cometv1alpha1.DeploymentReasonPaused,
			"spec.paused is true, so nothing is staged: unpause the element's Enrollment to stage its candidate")
	case deployment.Spec.CandidateRevisionRef == nil:
		return nothingStaged(cometv1alpha1.DeploymentReasonNoCandidate,
			"spec.candidateRevisionRef is not set: the controller sets it once the element's intent resolves into a ConfigRevision")
	case deployment.Spec.NetworkElementRef.UID != string(element.UID):
		return undecided(metav1.ConditionFalse, cometv1alpha1.DeploymentReasonElementNotReady,
			"spec.networkElementRef names an earlier NetworkElement %s, which was deleted: delete this ConfigDeployment, and the controller creates one for the current element", element.Name)
	case !open:
		return undecided(metav1.ConditionUnknown, cometv1alpha1.DeploymentReasonNoSession,
			"the agent holds no verified session to element %s: see the Reachable and IdentityVerified conditions of the NetworkElement", element.Name)
	case platform == nil:
		return undecided(metav1.ConditionFalse, cometv1alpha1.DeploymentReasonPlatformNotSupported,
			"element %s has no Platform that exists: set platformRef on the NetworkElement or its binding to one that does", element.Name)
	}
	if blocked := notReady(element); blocked != nil {
		return blocked
	}
	if d := platform.Status.Declaration; d == nil || d.SemanticsVersion != platform.Spec.SemanticsVersion {
		return undecided(metav1.ConditionFalse, cometv1alpha1.DeploymentReasonPlatformNotSupported,
			"Platform %s has no published declaration of semantics version %s: check that its provider %s runs that version", platform.Name, platform.Spec.SemanticsVersion, platform.Spec.Provider)
	}
	if synced, err := watch.state(); err != nil {
		return undecided(metav1.ConditionUnknown, cometv1alpha1.DeploymentReasonSubscriptionFailed,
			"the agent cannot follow config changes on element %s: %v: nothing is staged without the subscription, because a change would go unseen. The agent retries. "+
				"If this persists, check that the element's software supports ON_CHANGE for the owned paths of Platform %s", element.Name, err, platform.Name)
	} else if !synced {
		return undecided(metav1.ConditionUnknown, cometv1alpha1.DeploymentReasonSubscriptionPending,
			"the agent is waiting for element %s to confirm the subscription to its owned config: staging starts once it does", element.Name)
	}

	return nil
}

// notReady returns which condition of an element keeps its candidate from
// being staged, or nil.
func notReady(element *cometv1alpha1.NetworkElement) *staging {
	for _, needed := range []struct{ condition, reason string }{
		{cometv1alpha1.NetworkElementReady, cometv1alpha1.DeploymentReasonElementNotReady},
		{cometv1alpha1.NetworkElementPlatformSupported, cometv1alpha1.DeploymentReasonPlatformNotSupported},
	} {
		c := meta.FindStatusCondition(element.Status.Conditions, needed.condition)
		switch {
		case c == nil || c.ObservedGeneration != element.Generation:
			return undecided(metav1.ConditionFalse, needed.reason,
				"the %s condition of NetworkElement %s does not cover its current spec yet: staging starts once it does and is True", needed.condition, element.Name)
		case c.Status != metav1.ConditionTrue:
			return undecided(metav1.ConditionFalse, needed.reason,
				"the %s condition of NetworkElement %s is %s (%s: %.1024s): staging starts once it is True", needed.condition, element.Name, c.Status, c.Reason, c.Message)
		}
	}

	return nil
}

// candidate returns the deployment's candidate, or why it cannot be staged.
func (r *stagingReconciler) candidate(ctx context.Context, deployment *cometv1alpha1.ConfigDeployment, element *cometv1alpha1.NetworkElement, platform *cometv1alpha1.Platform) (*cometv1alpha1.ConfigRevision, *staging, error) {
	name := deployment.Spec.CandidateRevisionRef.Name
	var revision cometv1alpha1.ConfigRevision
	err := r.live.Get(ctx, types.NamespacedName{Namespace: deployment.Namespace, Name: name}, &revision)
	if client.IgnoreNotFound(err) != nil {
		return nil, nil, fmt.Errorf("get the candidate revision: %w", err)
	}
	if err != nil {
		// Cleanup can delete a revision just before it becomes the candidate
		// again. The controller then creates it anew.
		return nil, undecided(metav1.ConditionUnknown, cometv1alpha1.DeploymentReasonRevisionNotFound,
			"the candidate ConfigRevision %s does not exist: the controller creates it again from the element's intent, and the agent retries", name), fmt.Errorf("candidate revision %s does not exist", name)
	}

	mismatch := func(what, has, wants string) *staging {
		return nothingStaged(cometv1alpha1.DeploymentReasonRevisionMismatch,
			"the candidate ConfigRevision %s was made for %s %.128q, and element %s now has %.128q: the controller makes a new candidate from the element's intent", name, what, has, element.Name, wants)
	}
	for _, pair := range []struct{ what, has, wants string }{
		{"element", revision.Spec.Target.Name, element.Name},
		{"element UID", revision.Spec.Target.UID, string(element.UID)},
		{"serial", revision.Spec.Target.Serial, element.Spec.Serial},
		{"Platform", revision.Spec.Platform.Name, platform.Name},
		{"Platform UID", revision.Spec.Platform.UID, string(platform.UID)},
		{"semantics version", revision.Spec.Platform.SemanticsVersion, platform.Spec.SemanticsVersion},
	} {
		if pair.has != pair.wants {
			return nil, mismatch(pair.what, pair.has, pair.wants), nil
		}
	}

	return &revision, nil, nil
}

// read reads the element's owned config. An error is worth another try, and
// comes with the outcome to report meanwhile.
func (*stagingReconciler) read(ctx context.Context, st state, platform *cometv1alpha1.Platform, element string) (*gnmi.OwnedConfig, *staging, error) {
	owned, never, err := ownedPaths(platform)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	config, err := st.session.ReadOwned(ctx, owned, never)
	if err != nil {
		return nil, undecided(metav1.ConditionUnknown, cometv1alpha1.DeploymentReasonReadFailed,
			"the agent could not read the owned config of element %s: %v: the agent retries", element, err), fmt.Errorf("read the owned config of %s: %w", element, err)
	}

	return config, nil, nil
}

// compare renders the revision and compares it with the element's config. An
// error is as read's.
func (*stagingReconciler) compare(ctx context.Context, st state, provider providerv1alpha1.ProviderClient, revision *cometv1alpha1.ConfigRevision, platform *cometv1alpha1.Platform, config *gnmi.OwnedConfig) (*staging, error) {
	details, err := declarationDetails(platform.Status.Declaration)
	if err != nil {
		return nil, err
	}

	in := render.Input{
		Revision: revision, Platform: platform, UnusedPort: details.GetUnusedPort(),
		OSTrain: st.identity.OSVersion, Interfaces: config.Interfaces,
	}
	var difference *render.Difference
	rendered, err := render.Render(ctx, provider, in)
	if err == nil {
		difference, err = render.Diff(ctx, provider, in, rendered, config.Updates)
	}
	if refused, ok := errors.AsType[*render.RefusedError](err); ok {
		for i, reason := range refused.Reasons {
			// One can name an interface, which is the element's own text.
			refused.Reasons[i] = st.session.RedactAll(reason)
		}

		return refusal(refused, revision, platform), nil
	}
	if err != nil {
		return undecided(metav1.ConditionUnknown, cometv1alpha1.DeploymentReasonProviderUnavailable,
			"a call to provider %s of Platform %s failed: %v: the agent retries", platform.Spec.Provider, platform.Name, err), fmt.Errorf("stage %s: %w", revision.Name, err)
	}

	return &staging{
		outcome: outcome{metav1.ConditionTrue, cometv1alpha1.DeploymentReasonStaged,
			fmt.Sprintf("the agent compared ConfigRevision %s with element %s: the change is %s", revision.Name, revision.Spec.Target.Name, difference.Class)},
		decided: true,
		staged: &cometv1alpha1.StagedRevision{
			Revision:       revision.Name,
			Digest:         revision.Spec.ActivationDependencyDigest,
			RenderedDigest: rendered.Digest,
			Class:          difference.Class,
			Paths:          difference.Paths,
			Diff:           difference.Text,
			DiffTruncated:  difference.Truncated,
		},
	}, nil
}

// refusal names the first reasons a candidate was refused for, one per line,
// and counts the rest.
func refusal(refused *render.RefusedError, revision *cometv1alpha1.ConfigRevision, platform *cometv1alpha1.Platform) *staging {
	reason := cometv1alpha1.DeploymentReasonRequestRefused
	who := "the agent refuses to stage it"
	fix := "Change the intent, the element or the Platform as each line says; a path that the provider should not have rendered is a fault of provider " + platform.Spec.Provider + "."
	if refused.ByProvider {
		reason = cometv1alpha1.DeploymentReasonCompileRefused
		who = fmt.Sprintf("provider %s of Platform %s refuses it", platform.Spec.Provider, platform.Name)
		fix = "Change the named fields in the element's intent, and the controller makes a new candidate."
	}
	lines := refused.Reasons
	if n := len(lines) - maxShownRefusals; n > 0 {
		lines = append(slices.Clone(lines[:maxShownRefusals]), fmt.Sprintf("and %d more", n))
	}

	return nothingStaged(reason, "ConfigRevision %s cannot be staged, because %s:\n- %s\n%s", revision.Name, who, strings.Join(lines, "\n- "), fix)
}

// report writes an outcome to the deployment's status, if that changes it.
func (r *stagingReconciler) report(ctx context.Context, deployment *cometv1alpha1.ConfigDeployment, s *staging) error {
	if s == nil {
		return nil
	}
	before := deployment.DeepCopy()
	if s.decided {
		same := deployment.Status.ObservedGeneration == deployment.Generation && sameStaged(deployment.Status.Staged, s.staged)
		if !same {
			deployment.Status.Staged = s.staged
			if s.staged != nil {
				s.staged.ValidatedAt = metav1.NewTime(r.clock.Now())
			}
		}
		deployment.Status.ObservedGeneration = deployment.Generation
	}
	meta.SetStatusCondition(&deployment.Status.Conditions, metav1.Condition{
		Type:               cometv1alpha1.DeploymentConditionStaged,
		Status:             s.status,
		Reason:             s.reason,
		Message:            fmt.Sprintf("%.*s", maxConditionMessage, s.message),
		ObservedGeneration: deployment.Generation,
	})
	r.heartbeats.stamp(&before.Status, &deployment.Status)
	if equality.Semantic.DeepEqual(before.Status, deployment.Status) {
		return nil
	}

	// The lock makes a patch for an earlier spec fail. Without it, the patch
	// could pair the result with a generation it was not computed for.
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	if err := r.elements.client.Status().Patch(ctx, deployment, patch); err != nil {
		return client.IgnoreNotFound(fmt.Errorf("patch status: %w", err))
	}
	r.heartbeats.reported(client.ObjectKeyFromObject(deployment), &deployment.Status)

	return nil
}

// sameStaged compares two results but for their time.
func sameStaged(a, b *cometv1alpha1.StagedRevision) bool {
	if a == nil || b == nil {
		return a == b
	}
	a = a.DeepCopy()
	a.ValidatedAt = b.ValidatedAt

	return equality.Semantic.DeepEqual(a, b)
}

// providerElements maps a provider to the agent's elements whose platform it
// serves.
func (r *networkElementReconciler) providerElements(ctx context.Context, provider string) []reconcile.Request {
	var platforms cometv1alpha1.PlatformList
	if err := r.client.List(ctx, &platforms, client.InNamespace(r.namespace)); err != nil {
		log.FromContext(ctx).Error(err, "list platforms for a provider", "provider", provider)

		return nil
	}
	var requests []reconcile.Request
	for i := range platforms.Items {
		if platforms.Items[i].Spec.Provider == provider {
			requests = append(requests, r.platformElements(ctx, &platforms.Items[i])...)
		}
	}

	return requests
}

// elementChanged lets through the changes of an element that staging depends
// on. Its other conditions and what the agent observed change more often.
func elementChanged() predicate.Predicate {
	relevant := func(obj client.Object) []any {
		element, ok := obj.(*cometv1alpha1.NetworkElement)
		if !ok {
			return nil
		}

		return []any{
			element.UID, element.Generation, element.Status.ObservedGeneration, element.Status.Resolved,
			meta.FindStatusCondition(element.Status.Conditions, cometv1alpha1.NetworkElementReady),
			meta.FindStatusCondition(element.Status.Conditions, cometv1alpha1.NetworkElementPlatformSupported),
		}
	}

	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		return !equality.Semantic.DeepEqual(relevant(e.ObjectOld), relevant(e.ObjectNew))
	}}
}

// declarationChanged lets through a change of a platform's declaration. Its
// spec cannot change.
func declarationChanged() predicate.Predicate {
	return predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok := e.ObjectOld.(*cometv1alpha1.Platform)
		after, isPlatform := e.ObjectNew.(*cometv1alpha1.Platform)

		return !ok || !isPlatform || before.UID != after.UID || !sameDeclaration(before.Status.Declaration, after.Status.Declaration)
	}}
}

// bounded limits the time of each call that staging makes to a provider.
type bounded struct {
	providerv1alpha1.ProviderClient
}

func (b bounded) Compile(ctx context.Context, req *providerv1alpha1.CompileRequest, opts ...grpc.CallOption) (*providerv1alpha1.CompileResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, providerTimeout)
	defer cancel()

	return b.ProviderClient.Compile(ctx, req, opts...)
}

func (b bounded) Normalize(ctx context.Context, req *providerv1alpha1.NormalizeRequest, opts ...grpc.CallOption) (*providerv1alpha1.NormalizeResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, providerTimeout)
	defer cancel()

	return b.ProviderClient.Normalize(ctx, req, opts...)
}

// slots limits how many elements use one provider at once. One that finds no
// slot is queued when a slot comes free, and holds no worker until then.
type slots struct {
	limit int

	mu     sync.Mutex
	used   map[string]int
	parked map[string][]types.NamespacedName
}

func newSlots(limit int) *slots {
	return &slots{limit: limit, used: map[string]int{}, parked: map[string][]types.NamespacedName{}}
}

// full reports whether the provider has no slot left. If so, the element is
// queued when one comes free.
func (s *slots) full(provider string, key types.NamespacedName) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.park(provider, key)
}

func (s *slots) acquire(provider string, key types.NamespacedName) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.park(provider, key) {
		return false
	}
	s.used[provider]++

	return true
}

// park is full for a caller that holds mu.
func (s *slots) park(provider string, key types.NamespacedName) bool {
	if s.used[provider] < s.limit {
		return false
	}
	if !slices.Contains(s.parked[provider], key) {
		s.parked[provider] = append(s.parked[provider], key)
	}

	return true
}

// release gives a slot back, and returns the elements that wait for one, the
// longest first. It returns them all, because the first may not need a slot
// any more, and the others would then wait for nothing.
func (s *slots) release(provider string) []types.NamespacedName {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used[provider]--; s.used[provider] == 0 {
		delete(s.used, provider)
	}
	waiting := s.parked[provider]
	delete(s.parked, provider)

	return waiting
}
