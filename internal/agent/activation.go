// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/internal/manager"
	"go.datum.net/comet/internal/render"
)

// +kubebuilder:rbac:groups=comet.datumapis.com,resources=activationjournals,verbs=get;list;watch;create;update
// +kubebuilder:rbac:groups=comet.datumapis.com,resources=releaseauthorizations,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,resourceNames=kube-system,verbs=get

// maxActivations bounds the deployments checked at once.
const maxActivations = 16

// clusterNamespace is the namespace whose UID identifies the cluster, as in
// Galactic.
const clusterNamespace = "kube-system"

// Applier applies an epoch that the agent has accepted. Apply is called once
// per epoch, after the journal records the epoch as Accepted, and must not
// block the reconcile: the Set and the stabilization window run on its own.
// An epoch whose Accepted entry is in the journal is never passed to it
// again, also after a restart.
//
// Applying reports whether this agent is still sending the epoch's Set or
// judging its health. An epoch the journal holds as Accepted that no Applier
// is applying was left by an agent that stopped before its Set finished, if
// the epoch was Accepted when this agent first read the journal, or this
// agent accepted it. An epoch another agent accepted since is that agent's
// until acceptedDeadline. The element may or may not hold the change, so
// the agent journals it as ApplyFailed and never sends it again. The
// agent's own Applier then recovers it (see recoverer).
//
// An agent without an Applier still creates and binds each element's journal
// while its deployment is at epoch zero, so a deployment promoted before the
// agent can apply needs no adoption. It accepts no epoch and reports
// ActivationNotSupported.
type Applier interface {
	Apply(ctx context.Context, a *Activation) error
	Applying(deployment types.NamespacedName, epoch int64) bool
}

// Activation is an accepted epoch and what it was checked with.
type Activation struct {
	// Deployment is the deployment as it was when the epoch was accepted.
	Deployment *cometv1alpha1.ConfigDeployment
	// Journal is the journal as written with the epoch Accepted.
	Journal  *cometv1alpha1.ActivationJournal
	Revision *cometv1alpha1.ConfigRevision
	Platform *cometv1alpha1.Platform
	// Rendered is the request the agent rendered, whose digest is the
	// promoted one.
	Rendered *render.Rendered
	// Session is the verified session the checks ran on.
	Session *gnmi.Session

	// input is what Rendered was rendered from, for the diffs that judge
	// health.
	input render.Input
}

// activationConfig is what the activation reconciler takes from setup.
type activationConfig struct {
	// applier is nil while the agent cannot apply.
	applier Applier
	// apply, when set, makes setup build the agent's own applier with it,
	// in place of applier.
	apply *applyConfig
	// accepting runs right before the Accepted write. Tests hold it to make
	// two agents race.
	accepting func(types.NamespacedName)
	// accepted runs right after the Accepted write and before Apply. Tests
	// hold it to open the window in which another agent reads the epoch
	// Accepted with no worker on it.
	accepted func(types.NamespacedName)
	// between runs between the two passes. Tests change objects there.
	between func(types.NamespacedName)
	// clock, when set, replaces the reconciler's clock. Tests fake it to pass
	// the deadline of an epoch another agent accepted.
	clock clock.Clock

	// committed watches the health of committed epochs. Setup builds it with
	// the agent's own applier; without one nothing commits, and Ready is
	// Programmed.
	committed *committedWatches

	// heartbeatClock runs and dates the heartbeats. Nil means the
	// reconciler's clock. Tests pass a fake one.
	heartbeatClock clock.Clock
	// version is the agent's build, which the heartbeats report.
	version string
	// registry gets the agent's metrics on the leader. Nil means a registry
	// of the agent's own that nothing serves, so tests can run several
	// agents in one process.
	registry prometheus.Registerer
}

// activationReconciler accepts each deployment's active epoch at the agent's
// site, or records why not, and hands an accepted one to the Applier. It
// writes the ActivationJournal, and in the deployment's status the journal's
// fields and the Accepted and RecoveryConflict conditions.
//
// It checks a promotion twice, on reads from the API server: before it reads
// the element, renders and checks out-of-band management, and again before
// it writes Accepted. The write is an update of the journal it read, so two
// agents never both accept one epoch.
type activationReconciler struct {
	elements  networkElementReconciler
	live      client.Reader
	providers *providers
	clock     clock.Clock
	config    activationConfig
	// check is checkOutOfBand, except in tests.
	check func(context.Context, managedElement, []string) (outcome, error)
	// reporter and heartbeats may be nil.
	reporter   *epochReporter
	heartbeats *heartbeats

	mu      sync.Mutex
	cluster string
	// baselines are the last comparisons of each element with its committed
	// revision. They are not kept across a restart: the next session is
	// compared again.
	baselines map[types.NamespacedName]*baseline
	// known are the Accepted epochs of each journal that the agent may
	// record as ApplyFailed once no worker of its own holds them.
	known map[types.NamespacedName]*knownEpochs

	// watches are staging's subscriptions to each element's owned config,
	// whose changes the drift comparison follows. Nil compares no drift.
	watches *configWatches
	// events records when drift starts and clears. It may be nil.
	events events.EventRecorder
	// drifts are the last drift comparisons of each element. Like baselines,
	// they are not kept across a restart.
	drifts map[types.NamespacedName]*driftState
	// driftQueue is the reconciler's queue, for a change of owned config.
	driftQueue workqueue.TypedRateLimitingInterface[reconcile.Request]
}

// knownEpochs are the Accepted epochs of one journal that no other live agent
// can be applying: those Accepted when this agent first read the journal,
// and those it accepted itself. The reconciler runs on the leader only, and
// an agent stops once it loses the lease, so an epoch Accepted at the first
// read was left by an agent that has stopped. Another agent can still write
// Accepted after that, during a change of leader, and its epoch waits for
// acceptedDeadline.
type knownEpochs struct {
	journal types.UID
	epochs  map[int64]bool
}

func newActivationReconciler(elements networkElementReconciler, live client.Reader, providers *providers, c clock.Clock, config activationConfig) *activationReconciler {
	if config.clock != nil {
		c = config.clock
	}

	return &activationReconciler{elements: elements, live: live, providers: providers, clock: c, config: config, check: checkOutOfBand}
}

func (*activationReconciler) options() controller.Options {
	return controller.Options{
		MaxConcurrentReconciles: maxActivations,
		RateLimiter:             workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](backoffMin, backoffMax),
	}
}

// promotion is what an active epoch was checked with.
type promotion struct {
	deployment    *cometv1alpha1.ConfigDeployment
	element       *cometv1alpha1.NetworkElement
	journal       *cometv1alpha1.ActivationJournal
	revision      *cometv1alpha1.ConfigRevision
	platform      *cometv1alpha1.Platform
	authorization *cometv1alpha1.ReleaseAuthorization
	st            state
	opened        settings
	input         render.Input
}

// unfinished records as ApplyFailed every epoch of the journal still Accepted
// with no worker of this agent on it, once no other agent can be applying it:
// an agent stopped after accepting it and before its Set finished. The
// element may hold the change, so it is never sent again, and recovery
// decides. That holds for an epoch the deployment has moved past too, which
// would otherwise never get an outcome. It returns the journal to write, or
// nil if no epoch is left so, and how long until the first epoch another
// agent accepted passes acceptedDeadline, or 0 for none.
func (r *activationReconciler) unfinished(key types.NamespacedName, d *cometv1alpha1.ConfigDeployment, journal *cometv1alpha1.ActivationJournal, element string) (*cometv1alpha1.ActivationJournal, []int64, time.Duration, error) {
	if journal == nil {
		return nil, nil, 0, nil
	}
	known := r.knownAccepted(key, journal)
	now := r.clock.Now()
	next := journal
	var epochs []int64
	var wait time.Duration
	for _, e := range journal.Spec.Epochs {
		if e.Stage != cometv1alpha1.ActivationStageAccepted || r.config.applier.Applying(key, e.Epoch) {
			continue
		}
		if deadline := acceptedDeadline(&e, d, journal.Spec.DeploymentUID); !known[e.Epoch] && now.Before(deadline) {
			// Another agent accepted it while this one ran, and can still be
			// sending its Set.
			if left := deadline.Sub(now); wait == 0 || left < wait {
				wait = left
			}

			continue
		}
		var err error
		next, err = applyFailed(next, e.Epoch, fmt.Sprintf(
			"the agent stopped after it accepted epoch %d and before its Set to element %s finished, so the element may or may not hold it: the agent never sends it again, and recovery compares the element with the revision",
			e.Epoch, element), metav1.NewTime(r.clock.Now()))
		if err != nil {
			return nil, nil, 0, fmt.Errorf("record epoch %d as ApplyFailed: %w", e.Epoch, err)
		}
		epochs = append(epochs, e.Epoch)
	}
	if len(epochs) == 0 {
		return nil, nil, wait, nil
	}

	return next, epochs, wait, nil
}

// knownAccepted returns the journal's Accepted epochs that no other live
// agent can be applying, after recording them at the agent's first read of
// the journal. It forgets an epoch once it is no longer Accepted.
func (r *activationReconciler) knownAccepted(key types.NamespacedName, journal *cometv1alpha1.ActivationJournal) map[int64]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.known == nil {
		r.known = map[types.NamespacedName]*knownEpochs{}
	}
	k := r.known[key]
	first := k == nil || k.journal != journal.UID
	out := map[int64]bool{}
	for _, e := range journal.Spec.Epochs {
		if e.Stage == cometv1alpha1.ActivationStageAccepted && (first || k.epochs[e.Epoch]) {
			out[e.Epoch] = true
		}
	}
	r.known[key] = &knownEpochs{journal: journal.UID, epochs: out}

	return maps.Clone(out)
}

// acceptedOwn records that this agent accepted the journal's epoch.
func (r *activationReconciler) acceptedOwn(key types.NamespacedName, journal types.UID, epoch int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.known == nil {
		r.known = map[types.NamespacedName]*knownEpochs{}
	}
	k := r.known[key]
	if k == nil || k.journal != journal {
		k = &knownEpochs{journal: journal, epochs: map[int64]bool{}}
		r.known[key] = k
	}
	k.epochs[epoch] = true
}

// forget drops what the agent knows of the deployment's journal, and its
// last drift comparison.
func (r *activationReconciler) forget(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.known, key)
	delete(r.drifts, key)
}

// maxApplyTimeout is the longest apply timeout the activation settings allow.
const maxApplyTimeout = 900 * time.Second

// acceptedDeadline is a time by which an agent that accepted the epoch has
// either moved it on from Accepted or stopped: two apply timeouts, and the
// lease duration for the API calls around the Set and the time a leader that
// lost the lease can still act, after the epoch was recorded. While the epoch
// is Accepted the agent reads the peers already Established and then sends
// the Set, and the apply timeout bounds each (seed and set in apply.go). The
// deployment holds the epoch's settings while it is at the epoch. Otherwise
// the longest apply timeout the settings allow is used.
//
// The recorded time is from the other agent's clock, and the lease duration
// also covers ordinary skew between the two. An agent whose journal writes
// fail for longer while it still holds the lease can be past the deadline
// with its Set sent. Then this agent records the epoch ApplyFailed, the
// other agent's write of the Set's outcome fails on the stage, and recovery
// compares the element with the revision before it sends anything.
func acceptedDeadline(entry *cometv1alpha1.JournalEpoch, d *cometv1alpha1.ConfigDeployment, uid string) time.Time {
	timeout := maxApplyTimeout
	if d != nil && string(d.UID) == uid && d.Spec.ActivationEpoch == entry.Epoch && d.Spec.Activation != nil {
		timeout = seconds(d.Spec.Activation.ApplyTimeoutSeconds)
	}

	// The recorded time keeps whole seconds only.
	return entry.UpdatedAt.Add(2*timeout + manager.LeaseDuration + time.Second)
}

// requeueAt is what a reconcile returns once it has run: its own result or
// error, else the failed comparison with the committed revision, of the
// session or for drift, which backs off, else a requeue at the deadline of an
// epoch another agent accepted, or after the wait of a drift comparison that
// the element's config changed under. The error and the deadline never meet,
// because that epoch is pending and neither comparison is made while one is.
func requeueAt(result reconcile.Result, err, baselineErr error, deadline time.Duration) (reconcile.Result, error) {
	if err != nil || !result.IsZero() {
		return result, err
	}
	if baselineErr != nil {
		return result, baselineErr
	}

	return reconcile.Result{RequeueAfter: deadline}, nil
}

// Reconcile accepts one deployment's active epoch, or records why it does not.
func (r *activationReconciler) Reconcile(ctx context.Context, req reconcile.Request) (result reconcile.Result, err error) {
	key := req.NamespacedName
	// A comparison with the committed revision that failed is tried again
	// with backoff, once the rest of the reconcile has run: it never holds up
	// an epoch.
	var baselineErr error
	// An epoch another agent accepted is queued again at its deadline.
	var deadline time.Duration
	defer func() { result, err = requeueAt(result, err, baselineErr, deadline) }()
	var d cometv1alpha1.ConfigDeployment
	if err := r.elements.client.Get(ctx, key, &d); err != nil {
		if apierrors.IsNotFound(err) {
			r.unwatch(key)
			r.forget(key)
			r.heartbeats.forget(key)
		}

		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	var element cometv1alpha1.NetworkElement
	if err := r.elements.client.Get(ctx, key, &element); client.IgnoreNotFound(err) != nil {
		return reconcile.Result{}, err
	} else if err != nil || !r.elements.holds(&element) {
		r.unwatch(key)
		r.forget(key)
		r.heartbeats.forget(key)

		return reconcile.Result{}, nil
	}
	// The journal is bound first, also by an agent that cannot apply, so a
	// deployment promoted later has one. Binding reads and writes only the
	// API server, never the element.
	journal, conflict, err := r.bind(ctx, &d)
	if err != nil {
		if conflict != nil {
			// Adoption could not compare yet, and says why.
			err = errors.Join(err, r.report(ctx, &d, journal, conflict, conflict))
		}

		return reconcile.Result{}, err
	}
	if r.config.applier == nil {
		return reconcile.Result{}, r.report(ctx, &d, journal, waiting(cometv1alpha1.DeploymentReasonActivationNotSupported,
			"this agent cannot apply a revision yet, so it accepts no epoch of deployment %s", d.Name), conflict)
	}
	if conflict != nil {
		r.unwatch(key)
		cluster, err := r.clusterID(ctx)
		if err != nil {
			return reconcile.Result{}, err
		}
		if rebindWaits(&d, journal, cluster) {
			// The rebind waits for the old deployment's epoch, so its
			// recovery goes ahead.
			if _, deadline, err = r.settlePending(ctx, key, &d, journal, element.Name); err != nil {
				return reconcile.Result{}, err
			}
		}

		// Without a journal there is no binding to report.
		return reconcile.Result{}, r.report(ctx, &d, journal, conflict, conflict)
	}
	journal, deadline, err = r.settlePending(ctx, key, &d, journal, element.Name)
	if err != nil || journal == nil {
		return reconcile.Result{}, err
	}
	if _, ok := r.config.applier.(recoverer); ok {
		if baselineErr = r.compareBaseline(ctx, &d, journal); baselineErr != nil {
			log.FromContext(ctx).Info("could not compare the element with its committed revision", "error", baselineErr)
		} else if deadline == 0 {
			// After the session's own comparison, which decides Degraded, and
			// never while an epoch waits for its deadline.
			if deadline, baselineErr = r.compareDrift(ctx, &d, journal); baselineErr != nil {
				log.FromContext(ctx).Info("could not compare the element with its committed revision for drift", "error", baselineErr)
			}
		}
	}
	// Before the next epoch is accepted, so its window alone judges it.
	if err := r.watchCommitted(ctx, &d, &element, journal); err != nil {
		return reconcile.Result{}, err
	}
	entry, v := journalVerdict(journal, &d)
	if entry != nil {
		return reconcile.Result{}, r.report(ctx, &d, journal, nil, nil)
	}
	if v != nil {
		return reconcile.Result{}, r.decline(ctx, &d, journal, v)
	}

	p := &promotion{deployment: &d, element: &element, journal: journal}
	first, err := r.checkLive(ctx, p)
	if err != nil {
		return reconcile.Result{}, errors.Join(err, r.decline(ctx, &d, journal, first))
	}
	var rendered *render.Rendered
	byElement := first == nil
	if byElement {
		rendered, first, err = r.checkElement(ctx, p)
		if p.st.session != nil && p.st.session.Err() != nil {
			// Sessions queues the element again.
			return reconcile.Result{}, nil
		}
		if err != nil {
			return reconcile.Result{}, errors.Join(err, r.decline(ctx, &d, journal, first))
		}
	}
	if first != nil && !first.final {
		return reconcile.Result{}, r.decline(ctx, &d, journal, first)
	}

	// Everything read from the API server can have changed meanwhile. A
	// final verdict is recorded, like an acceptance, only if the second pass
	// agrees with it.
	if r.config.between != nil {
		r.config.between(key)
	}
	again := &promotion{element: &element, journal: journal}
	if changed, err := r.unchanged(ctx, p, again); err != nil || changed {
		// The change queues the deployment.
		return reconcile.Result{}, err
	}
	second, err := r.checkLive(ctx, again)
	if err != nil || second != nil {
		return reconcile.Result{}, errors.Join(err, r.decline(ctx, again.deployment, journal, second))
	}
	if first != nil {
		if !byElement {
			// The first pass refused what the second pass permits, so a
			// change it did not see, such as to the authorization, queues the
			// deployment.
			return reconcile.Result{}, nil
		}

		return reconcile.Result{}, r.decline(ctx, again.deployment, journal, first)
	}

	// unchanged checked that the session is the one the first pass ran on.
	again.st, again.input = p.st, p.input

	return r.accept(ctx, again, rendered)
}

// bind returns the element's journal bound to the deployment, after creating
// or rebinding it if it may. It returns nil and a verdict for a journal the
// agent may not create, and the journal and a verdict for one bound elsewhere.
func (r *activationReconciler) bind(ctx context.Context, d *cometv1alpha1.ConfigDeployment) (*cometv1alpha1.ActivationJournal, *verdict, error) {
	cluster, err := r.clusterID(ctx)
	if err != nil {
		return nil, nil, err
	}
	var j cometv1alpha1.ActivationJournal
	err = r.live.Get(ctx, client.ObjectKeyFromObject(d), &j)
	if client.IgnoreNotFound(err) != nil {
		return nil, nil, fmt.Errorf("get the activation journal: %w", err)
	}
	if err != nil {
		if _, ok := r.config.applier.(recoverer); ok && d.Spec.ActivationEpoch != 0 {
			// An empty journal would accept a spent epoch again: adoption
			// raises its high-water mark to the active epoch.
			return r.adopt(ctx, d, cluster)
		}
		if d.Spec.ActivationEpoch != 0 {
			// An empty journal would accept a spent epoch again.
			return nil, waiting(cometv1alpha1.DeploymentReasonJournalMissing,
				"element %s has no ActivationJournal, and deployment %s is at epoch %d: the agent accepts no epoch until the element is adopted, which compares it with the revision it should run",
				d.Name, d.Name, d.Spec.ActivationEpoch), nil
		}
		created := newJournal(d, cluster)
		if err := r.elements.client.Create(ctx, created); err != nil {
			// Another agent can have created it. The next attempt reads it.
			return nil, nil, fmt.Errorf("create the activation journal: %w", err)
		}

		return created, nil, nil
	}

	switch {
	case j.Spec.ClusterID != cluster:
		return &j, conflicted("ActivationJournal %s is bound to cluster %s, and this is cluster %s: the agent accepts no epoch of deployment %s. Delete the journal only if the element runs no revision from that cluster",
			j.Name, j.Spec.ClusterID, cluster, d.Name), nil
	case j.Spec.DeploymentUID == string(d.UID):
		return &j, nil, nil
	case d.Spec.Rebind == nil || d.Spec.Rebind.FromDeploymentUID != j.Spec.DeploymentUID:
		return &j, conflicted("ActivationJournal %s is bound to deployment UID %s, and deployment %s has UID %s: set rebind.fromDeploymentUID to %s in the element's Enrollment once the old deployment is gone for good",
			j.Name, j.Spec.DeploymentUID, d.Name, d.UID, j.Spec.DeploymentUID), nil
	}
	if e := pendingEpoch(&j); e != nil {
		return &j, conflicted("ActivationJournal %s is bound to deployment UID %s, whose epoch %d is pending (%s): the agent rebinds it to deployment %s once that epoch has an outcome",
			j.Name, j.Spec.DeploymentUID, e.Epoch, e.Stage, d.Name), nil
	}
	next := rebound(&j, d)
	if err := r.elements.client.Update(ctx, next); err != nil {
		return nil, nil, fmt.Errorf("rebind the activation journal: %w", err)
	}

	return next, nil, nil
}

func conflicted(format string, args ...any) *verdict {
	return waiting(cometv1alpha1.DeploymentReasonRecoveryConflict, format, args...)
}

// clusterID returns the UID of the cluster's kube-system namespace, which
// never changes.
func (r *activationReconciler) clusterID(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cluster != "" {
		return r.cluster, nil
	}
	var ns corev1.Namespace
	if err := r.live.Get(ctx, types.NamespacedName{Name: clusterNamespace}, &ns); err != nil {
		return "", fmt.Errorf("get the cluster ID: %w", err)
	}
	r.cluster = string(ns.UID)

	return r.cluster, nil
}

// checkLive checks the promotion against the authorization and the revision,
// read from the API server. It fills in p.
func (r *activationReconciler) checkLive(ctx context.Context, p *promotion) (*verdict, error) {
	d := p.deployment
	var authorization cometv1alpha1.ReleaseAuthorization
	err := r.live.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: d.Spec.AuthorizationRef.Name}, &authorization)
	if client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("get the authorization: %w", err)
	}
	p.authorization = &authorization
	if err != nil {
		p.authorization = nil
	}
	if v := checkAuthorization(d, p.authorization, p.journal); v != nil {
		return v, nil
	}

	if d.Spec.NetworkElementRef.UID != string(p.element.UID) {
		return waiting(cometv1alpha1.DeploymentReasonElementNotReady,
			"deployment %s names an earlier NetworkElement %s, which was deleted: the agent accepts no epoch of it", d.Name, p.element.Name), nil
	}
	p.platform = &cometv1alpha1.Platform{}
	name := resolvedPlatform(p.element)
	err = r.live.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: name}, p.platform)
	if client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("get the platform: %w", err)
	}
	if name == "" || err != nil {
		return waiting(cometv1alpha1.DeploymentReasonPlatformNotSupported,
			"element %s has no Platform that exists: set platformRef on the NetworkElement or its binding to one that does", p.element.Name), nil
	}

	name = d.Spec.ActiveRevisionRef.Name
	p.revision = &cometv1alpha1.ConfigRevision{}
	err = r.live.Get(ctx, types.NamespacedName{Namespace: d.Namespace, Name: name}, p.revision)
	if client.IgnoreNotFound(err) != nil {
		return nil, fmt.Errorf("get the active revision: %w", err)
	}
	if err != nil {
		return waiting(cometv1alpha1.DeploymentReasonRevisionNotFound,
			"the active ConfigRevision %s of deployment %s does not exist: the controller creates it again from the element's intent, and the agent retries", name, d.Name), nil
	}

	if v := checkRevision(d, p.revision, p.element, p.platform); v != nil {
		return v, nil
	}

	return checkReturn(d, p.authorization, p.revision)
}

// checkElement checks out-of-band management on the live session, renders
// the active revision for the element as it is, and matches the promoted
// rendered digest. The check ran once for the session already, but
// management can have moved in band without ending it.
func (r *activationReconciler) checkElement(ctx context.Context, p *promotion) (*render.Rendered, *verdict, error) {
	d, element, platform := p.deployment, p.element, p.platform
	st, opened, open := r.elements.sessions.verified(client.ObjectKeyFromObject(element))
	p.st, p.opened = st, opened
	if !open {
		p.st.session = nil

		return nil, waiting(cometv1alpha1.DeploymentReasonNoSession,
			"the agent holds no verified session to element %s: see the Reachable and IdentityVerified conditions of the NetworkElement", element.Name), nil
	}
	if current, err := r.elements.current(ctx, element, &opened); err != nil || !current {
		return nil, noCurrentSession(element), err
	}
	if supported := platformSupported(platform, st.identity.OSVersion, st.session.Redact); supported.status != metav1.ConditionTrue {
		return nil, waiting(cometv1alpha1.DeploymentReasonPlatformNotSupported,
			"element %s cannot be rendered on Platform %s: %s", element.Name, platform.Name, supported.message), nil
	}
	provider, ok := r.providers.live(platform)
	if !ok {
		return nil, waiting(cometv1alpha1.DeploymentReasonProviderUnavailable,
			"the agent has no connection to provider %s of Platform %s that serves semantics version %s: the agent keeps trying to connect",
			platform.Spec.Provider, platform.Name, platform.Spec.SemanticsVersion), nil
	}
	details, err := declarationDetails(platform.Status.Declaration)
	if err != nil {
		return nil, nil, err
	}
	owned, never, err := ownedPaths(platform)
	if err != nil {
		return nil, nil, err
	}

	// Before the render: an element that moved in band waits, and its
	// changed config never counts as a final digest mismatch.
	result, err := runCheck(ctx, r.clock, r.check, st.session, platform.Spec.NeverOwnedPaths)
	if err != nil {
		return nil, waiting(cometv1alpha1.DeploymentReasonReadFailed,
			"the agent could not read the interfaces of element %s to check that it is managed out of band: the agent retries", element.Name), fmt.Errorf("check %s: %w", element.Name, err)
	}
	if result.status != metav1.ConditionTrue {
		return nil, waiting(cometv1alpha1.DeploymentReasonInBandManagement,
			"element %s is not managed out of band: %s: the agent accepts epoch %d once it is", element.Name, result.message, d.Spec.ActivationEpoch), nil
	}

	readCtx, cancel := context.WithTimeout(ctx, readTimeout)
	config, err := st.session.ReadOwned(readCtx, owned, never)
	cancel()
	if err != nil {
		// The error can hold the element's own text.
		return nil, waiting(cometv1alpha1.DeploymentReasonReadFailed,
			"the agent could not read the owned config of element %s: the agent retries", element.Name), fmt.Errorf("read the owned config of %s: %w", element.Name, err)
	}
	p.input = render.Input{
		Revision: p.revision, Platform: platform, UnusedPort: details.GetUnusedPort(),
		OSTrain: st.identity.OSVersion, Interfaces: config.Interfaces,
	}
	rendered, err := render.Render(ctx, bounded{provider}, p.input)
	if refused, ok := errors.AsType[*render.RefusedError](err); ok {
		reason := cometv1alpha1.DeploymentReasonRequestRefused
		if refused.ByProvider {
			reason = cometv1alpha1.DeploymentReasonCompileRefused
		}
		lines := refused.Reasons
		if n := len(lines) - maxShownRefusals; n > 0 {
			lines = append(slices.Clone(lines[:maxShownRefusals]), fmt.Sprintf("and %d more", n))
		}
		for i := range lines {
			lines[i] = st.session.RedactAll(lines[i])
		}

		return nil, waiting(reason, "ConfigRevision %s cannot be rendered for element %s as it is now:\n- %s\nThe agent accepts epoch %d once it can",
			p.revision.Name, element.Name, strings.Join(lines, "\n- "), d.Spec.ActivationEpoch), nil
	}
	if err != nil {
		return nil, waiting(cometv1alpha1.DeploymentReasonProviderUnavailable,
			"a call to provider %s of Platform %s failed: the agent retries", platform.Spec.Provider, platform.Name), fmt.Errorf("render %s: %w", p.revision.Name, err)
	}
	if rendered.Digest != d.Spec.RenderedDigest {
		return nil, refusedFor(cometv1alpha1.DeploymentReasonDigestMismatch,
			"epoch %d of deployment %s promotes rendered digest %s, and ConfigRevision %s renders for element %s as %s now: the agent never applies it. A new release promotes the revision as it renders now",
			d.Spec.ActivationEpoch, d.Name, d.Spec.RenderedDigest, p.revision.Name, element.Name, rendered.Digest), nil
	}

	return rendered, nil, nil
}

func noCurrentSession(element *cometv1alpha1.NetworkElement) *verdict {
	return waiting(cometv1alpha1.DeploymentReasonNoSession,
		"the agent has no session yet that was opened with the current settings of element %s: see the Reachable condition of the NetworkElement", element.Name)
}

// unchanged reads the deployment, the element and the platform again from
// the API server into again. It reports changed when one is not as p checked
// it, or the session is not the one the checks ran on. The first pass can
// have stopped before it read the platform or the session; then only what it
// read is compared.
func (r *activationReconciler) unchanged(ctx context.Context, p, again *promotion) (changed bool, err error) {
	key := client.ObjectKeyFromObject(p.deployment)
	var d cometv1alpha1.ConfigDeployment
	if err := r.live.Get(ctx, key, &d); err != nil {
		return true, client.IgnoreNotFound(err)
	}
	if d.UID != p.deployment.UID || d.Generation != p.deployment.Generation {
		return true, nil
	}
	var element cometv1alpha1.NetworkElement
	if err := r.live.Get(ctx, key, &element); err != nil {
		return true, client.IgnoreNotFound(err)
	}
	if element.UID != p.element.UID || element.Generation != p.element.Generation || !r.elements.holds(&element) ||
		!equality.Semantic.DeepEqual(element.Status.Resolved, p.element.Status.Resolved) {
		return true, nil
	}
	if p.platform != nil {
		var platform cometv1alpha1.Platform
		if err := r.live.Get(ctx, client.ObjectKeyFromObject(p.platform), &platform); err != nil {
			return true, client.IgnoreNotFound(err)
		}
		if platform.UID != p.platform.UID || platform.ResourceVersion != p.platform.ResourceVersion {
			return true, nil
		}
	}
	if p.st.session != nil {
		if current, err := r.elements.current(ctx, &element, &p.opened); err != nil || !current {
			return true, err
		}
		if session, ok := r.elements.sessions.Get(key); !ok || session != p.st.session {
			return true, nil
		}
	}
	again.deployment, again.element = &d, &element

	return false, nil
}

// accept records the epoch as Accepted and hands it to the Applier. The
// update fails if another agent wrote the journal since it was read.
func (r *activationReconciler) accept(ctx context.Context, p *promotion, rendered *render.Rendered) (reconcile.Result, error) {
	key := client.ObjectKeyFromObject(p.deployment)
	if r.config.accepting != nil {
		r.config.accepting(key)
	}
	next := accepted(p.journal, p.deployment, rendered.Digest, metav1.NewTime(r.clock.Now()))
	if err := r.elements.client.Update(ctx, next); err != nil {
		if apierrors.IsConflict(err) {
			// The other writer's update queues the deployment, and the next
			// attempt reads what it recorded.
			return reconcile.Result{}, nil
		}
		// The write may have landed. If it did, the epoch is this agent's,
		// and no worker holds it.
		r.acceptedOwn(key, next.UID, p.deployment.Spec.ActivationEpoch)

		return reconcile.Result{}, fmt.Errorf("record epoch %d as Accepted: %w", p.deployment.Spec.ActivationEpoch, err)
	}
	r.acceptedOwn(key, next.UID, p.deployment.Spec.ActivationEpoch)
	r.reporter.written(key, p.journal, next, "")
	if r.config.accepted != nil {
		r.config.accepted(key)
	}
	log.FromContext(ctx).Info("accepted an epoch", "epoch", p.deployment.Spec.ActivationEpoch, "revision", p.revision.Name)

	input := p.input
	input.Revision, input.Platform = p.revision, p.platform
	// The Applier's worker reads the deployment on its own goroutine while
	// the report below writes this one, so it gets a copy.
	err := r.config.applier.Apply(ctx, &Activation{
		Deployment: p.deployment.DeepCopy(), Journal: next, Revision: p.revision, Platform: p.platform, Rendered: rendered, Session: p.st.session,
		input: input,
	})

	return reconcile.Result{}, errors.Join(err, r.report(ctx, p.deployment, next, nil, nil))
}

// decline reports a verdict, after recording a final one in the journal. The
// record and the raised high-water mark come first, so the epoch is never
// reported as refused for good while the journal could still accept it.
func (r *activationReconciler) decline(ctx context.Context, d *cometv1alpha1.ConfigDeployment, j *cometv1alpha1.ActivationJournal, v *verdict) error {
	if v == nil {
		return nil
	}
	if v.final && !v.recorded {
		next := refused(j, d, v, metav1.NewTime(r.clock.Now()))
		if err := r.elements.client.Update(ctx, next); err != nil {
			return fmt.Errorf("record epoch %d as refused: %w", d.Spec.ActivationEpoch, err)
		}
		r.reporter.written(client.ObjectKeyFromObject(d), j, next, authorizationName(d.Spec.AuthorizationRef))
		j = next
		v.message = next.Spec.Refused.Detail
	}

	return r.report(ctx, d, j, v, nil)
}

// maxReportAttempts bounds the status patches of one report. Staging writes
// the same status, so a patch can lose the lock to it.
const maxReportAttempts = 5

// report writes the journal's fields and the conditions to the deployment's
// status, if that changes it. declined is nil when the journal holds the
// active epoch, and conflict when the journal is bound to this deployment.
//
// The patch is locked, so it never pairs a verdict with a spec it was not
// decided for. When it loses the lock, report reads the deployment again and
// retries only while its spec is the one decided for.
func (r *activationReconciler) report(ctx context.Context, d *cometv1alpha1.ConfigDeployment, j *cometv1alpha1.ActivationJournal, declined, conflict *verdict) error {
	for attempt := 1; ; attempt++ {
		err := r.patchReport(ctx, d, j, declined, conflict)
		if !apierrors.IsConflict(err) || attempt == maxReportAttempts {
			return err
		}
		var latest cometv1alpha1.ConfigDeployment
		if err := r.live.Get(ctx, client.ObjectKeyFromObject(d), &latest); err != nil {
			return client.IgnoreNotFound(err)
		}
		if latest.UID != d.UID || latest.Generation != d.Generation {
			// The change queues the deployment.
			return nil
		}
		d = &latest
	}
}

func (r *activationReconciler) patchReport(ctx context.Context, d *cometv1alpha1.ConfigDeployment, j *cometv1alpha1.ActivationJournal, declined, conflict *verdict) error {
	before := d.DeepCopy()
	reportJournal(&d.Status, d, j)

	acceptance := outcome{metav1.ConditionTrue, cometv1alpha1.DeploymentReasonAccepted, ""}
	if declined != nil {
		acceptance = declined.outcome
	} else if entry := journalEpoch(j, d.Spec.ActivationEpoch); entry != nil {
		acceptance.message = fmt.Sprintf("the agent accepted epoch %d of deployment %s, ConfigRevision %s, and journaled it as %s", entry.Epoch, d.Name, entry.Revision, entry.Stage)
	}
	recovery := outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonJournalBound,
		fmt.Sprintf("the element's ActivationJournal is bound to deployment %s in this cluster", d.Name)}
	if conflict != nil {
		recovery = outcome{metav1.ConditionTrue, conflict.reason, conflict.message}
	}
	conditions := map[string]outcome{
		cometv1alpha1.DeploymentConditionAccepted:         acceptance,
		cometv1alpha1.DeploymentConditionRecoveryConflict: recovery,
	}
	applying := func(epoch int64) bool {
		return r.config.applier != nil && r.config.applier.Applying(client.ObjectKeyFromObject(d), epoch)
	}
	if o, ok := programmed(d, j, applying); ok && declined == nil {
		conditions[cometv1alpha1.DeploymentConditionProgrammed] = o
		conditions[cometv1alpha1.DeploymentConditionReady] = o
		// Reconcile ensures the watch before every report of a committed
		// epoch. Without one, Ready stays Programmed.
		if o.reason == cometv1alpha1.DeploymentReasonCommitted && r.config.committed != nil {
			if health, ok := r.config.committed.health(client.ObjectKeyFromObject(d), d.UID, d.Spec.ActivationEpoch); ok {
				conditions[cometv1alpha1.DeploymentConditionReady] = health
			}
		}
	}
	d.Status.EffectiveSource = effectiveSource(d, j, applying)
	if o := r.reportDrift(d, j); o != nil {
		conditions[cometv1alpha1.DeploymentConditionDrifted] = *o
	}
	if o, known := r.degraded(d, j); known && o == nil {
		meta.RemoveStatusCondition(&d.Status.Conditions, cometv1alpha1.DeploymentConditionDegraded)
	} else if known {
		conditions[cometv1alpha1.DeploymentConditionDegraded] = *o
	}
	for conditionType, o := range conditions {
		if conditionType == cometv1alpha1.DeploymentConditionRecoveryConflict && j == nil {
			continue
		}
		meta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{
			Type: conditionType, Status: o.status, Reason: o.reason,
			Message:            fmt.Sprintf("%.*s", maxConditionMessage, o.message),
			ObservedGeneration: d.Generation,
		})
	}
	r.heartbeats.stamp(&before.Status, &d.Status)
	if equality.Semantic.DeepEqual(before.Status, d.Status) {
		r.heartbeats.reported(client.ObjectKeyFromObject(d), &d.Status)

		return nil
	}

	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	if err := r.elements.client.Status().Patch(ctx, d, patch); err != nil {
		return client.IgnoreNotFound(fmt.Errorf("patch status: %w", err))
	}
	r.heartbeats.reported(client.ObjectKeyFromObject(d), &d.Status)
	r.driftEvents(before, d)

	return nil
}

// programmed is what the Programmed and Ready conditions say about the active
// epoch, from its journal entry. It reports false while the journal, bound to
// the deployment, holds no such entry. Ready is the same, except for a
// committed epoch whose health committed.go watches: a Recovered or Degraded
// epoch reports its stage whatever that watch says. applying reports whether
// a worker of this agent holds an epoch.
func programmed(d *cometv1alpha1.ConfigDeployment, j *cometv1alpha1.ActivationJournal, applying func(int64) bool) (outcome, bool) {
	if j == nil || j.Spec.DeploymentUID != string(d.UID) {
		return outcome{}, false
	}
	entry := journalEpoch(j, d.Spec.ActivationEpoch)
	if entry == nil {
		return outcome{}, false
	}
	switch {
	case entry.Stage == cometv1alpha1.ActivationStageCommitted:
		return outcome{metav1.ConditionTrue, cometv1alpha1.DeploymentReasonCommitted,
			fmt.Sprintf("element %s runs ConfigRevision %s, committed at epoch %d after its health held", d.Name, entry.Revision, entry.Epoch)}, true
	case entry.Stage == cometv1alpha1.ActivationStageRecovered && entry.NotSent:
		return outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonRecovered,
			fmt.Sprintf("epoch %d, ConfigRevision %s, failed before the agent sent it, so element %s still runs what it ran before: %s",
				entry.Epoch, entry.Revision, d.Name, entry.Detail)}, true
	case entry.Stage == cometv1alpha1.ActivationStageRecovered:
		return outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonRecovered,
			fmt.Sprintf("epoch %d, ConfigRevision %s, failed, and a read confirmed that element %s is back on ConfigRevision %s, its recovery target. The epoch failed because: %s",
				entry.Epoch, entry.Revision, d.Name, entry.RecoveryTarget, entry.Detail)}, true
	case entry.Stage == cometv1alpha1.ActivationStageDegraded:
		return outcome{metav1.ConditionFalse, degradedReason(entry.Detail),
			fmt.Sprintf("epoch %d, ConfigRevision %s, failed, and element %s is on no confirmed revision: %s", entry.Epoch, entry.Revision, d.Name, entry.Detail)}, true
	case entry.Stage == cometv1alpha1.ActivationStageApplyFailed:
		return outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonFailedEpoch,
			fmt.Sprintf("epoch %d failed to apply: %s", entry.Epoch, entry.Detail)}, true
	case entry.Stage == cometv1alpha1.ActivationStageApplied && entry.Detail != "":
		return outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonHealthCheckFailed,
			fmt.Sprintf("epoch %d was applied and its health check failed in the stabilization window: %s. The agent did not commit it, and recovery takes it over", entry.Epoch, entry.Detail)}, true
	case entry.Stage == cometv1alpha1.ActivationStageApplied && !applying(entry.Epoch):
		return outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonApplying,
			fmt.Sprintf("epoch %d, ConfigRevision %s, was applied, and the agent stopped before it finished judging its health, so it was not committed: recovery takes it over", entry.Epoch, entry.Revision)}, true
	case entry.Stage == cometv1alpha1.ActivationStageAccepted || entry.Stage == cometv1alpha1.ActivationStageApplied:
		return outcome{metav1.ConditionFalse, cometv1alpha1.DeploymentReasonApplying,
			fmt.Sprintf("the agent is applying epoch %d, ConfigRevision %s, and commits it once its health holds", entry.Epoch, entry.Revision)}, true
	}

	return outcome{}, false
}

// authorizedDeployments maps an authorization to the deployments it names,
// and to those whose active epoch names it.
func (r *activationReconciler) authorizedDeployments(ctx context.Context, obj client.Object) []reconcile.Request {
	var requests []reconcile.Request
	if authorization, ok := obj.(*cometv1alpha1.ReleaseAuthorization); ok {
		for _, target := range authorization.Spec.Deployments {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: target.Deployment}})
		}
	}
	var deployments cometv1alpha1.ConfigDeploymentList
	if err := r.elements.client.List(ctx, &deployments, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "list deployments for an authorization", "authorization", obj.GetName())

		return requests
	}
	for i := range deployments.Items {
		if ref := deployments.Items[i].Spec.AuthorizationRef; ref != nil && ref.Name == obj.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&deployments.Items[i])})
		}
	}

	return requests
}
