// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package galactic

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	galacticv1alpha1 "go.datum.net/galactic/api/network/v1alpha1"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// Galactic's kinds are read, never written. The module writes and deletes the
// two kinds it owns in the installation namespace only; RBAC cannot tell a
// writer's objects apart, so remove deletes only those with the module's
// label. It takes a lease there, and reports with events about any object, so
// it also creates events in the namespaces of Galactic's topologies.
//
// +kubebuilder:rbac:groups=galactic.datumapis.com,resources=fabrictopologies;fabricendpoints;bgprouters;bgppeerprofiles;bgppolicies;bgppeers;fabricrouterdeployments,verbs=get;list;watch
// +kubebuilder:rbac:groups=comet.datumapis.com,resources=networkelements;bgpneighbors;bgppeergroups,verbs=get;list;watch
// +kubebuilder:rbac:groups=comet.datumapis.com,namespace=comet-system,resources=bgpneighbors;bgppeergroups,verbs=create;update;delete
// +kubebuilder:rbac:groups=comet.datumapis.com,namespace=comet-system,resources=bgpneighbors/status,verbs=patch
// +kubebuilder:rbac:groups="";events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=coordination.k8s.io,namespace=comet-system,resources=leases,verbs=get;create;update

// Condition types and reasons the module reports on a BGPNeighbor, and the
// reasons of its events.
const (
	// ConditionElementFound is true while the NetworkElement that the
	// neighbor's endpoint record names exists in the installation namespace.
	ConditionElementFound = "ElementFound"

	ReasonElementFound    = "ElementFound"
	ReasonElementNotFound = "ElementNotFound"

	// ReasonPeerProfileNotFound is the event reason for a relationship that
	// names a BGPPeerProfile the namespace does not hold. Like the next two
	// reasons, it means Galactic holds the topology, and so does comet-galactic.
	ReasonPeerProfileNotFound = "PeerProfileNotFound"

	// ReasonPolicyNotFound is the event reason for a relationship that names a
	// BGPPolicy the namespace does not hold.
	ReasonPolicyNotFound = "PolicyNotFound"

	// ReasonTooManySessions is the event reason for a topology that would give
	// a router more sessions than its maxSessionsPerRouter.
	ReasonTooManySessions = "TooManySessions"

	// ReasonNotOwned is the event reason for an object that the module would
	// write, and another writer owns.
	ReasonNotOwned = "NotOwned"

	// ReasonDuplicateObject is the event reason for a topology whose neighbor
	// or peer group has the name of one that another topology generates with
	// other content. The first topology keeps the name.
	ReasonDuplicateObject = "DuplicateObject"

	// ReasonInvalidTopology is the event reason for a topology with a selector
	// that does not parse.
	ReasonInvalidTopology = "InvalidTopology"
)

const action = "Generate"

// fieldManager is the manager that owns the status fields the module applies
// to a BGPNeighbor, so that comet-controller's conditions stay its own.
const fieldManager = "comet-galactic"

// Config is what comet-galactic needs to know about the installation.
type Config struct {
	// InstallationNamespace is the namespace that holds comet's objects, where
	// the module writes and looks up network elements.
	InstallationNamespace string
}

// BindFlags adds the flags that set c, with their defaults.
func (c *Config) BindFlags(fs *flag.FlagSet) {
	fs.StringVar(&c.InstallationNamespace, "installation-namespace", "comet-system",
		"The namespace that holds comet's objects, where comet-galactic writes its BGPNeighbors and BGPPeerGroups.")
}

// Setup registers Galactic's kinds with mgr's scheme and the reconciler that
// writes the element side of the fabric's sessions. It is the only place that
// adds Galactic to a manager.
func Setup(mgr ctrl.Manager, cfg *Config) error {
	if cfg.InstallationNamespace == "" {
		return errors.New("the installation namespace is empty")
	}
	if err := galacticv1alpha1.AddToScheme(mgr.GetScheme()); err != nil {
		return fmt.Errorf("add Galactic kinds to scheme: %w", err)
	}
	r := &reconciler{
		client: mgr.GetClient(), live: mgr.GetAPIReader(), events: mgr.GetEventRecorder("comet-galactic"),
		namespace: cfg.InstallationNamespace,
	}

	return r.setup(mgr)
}

// reconciler writes every session's element side. It computes the whole
// fabric on each pass, because a session's name and settings depend on
// records across topologies, and because the result is small: one object per
// session of each element.
type reconciler struct {
	client client.Client

	// live reads an object the module is about to write, past the cache, so
	// that it never creates an object twice.
	live      client.Reader
	events    events.EventRecorder
	namespace string
}

// request is the one request every change maps to.
var request = reconcile.Request{NamespacedName: types.NamespacedName{Name: "fabric"}}

func (r *reconciler) setup(mgr ctrl.Manager) error {
	all := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{request}
	})
	// A status update changes nothing the module reads, and Galactic's
	// controllers write status often.
	spec := builder.WithPredicates(inputChanged)

	return ctrl.NewControllerManagedBy(mgr).
		Named("galactic").
		Watches(&galacticv1alpha1.FabricTopology{}, all, spec).
		Watches(&galacticv1alpha1.FabricEndpoint{}, all, spec).
		Watches(&galacticv1alpha1.BGPRouter{}, all, spec).
		Watches(&galacticv1alpha1.BGPPeerProfile{}, all, spec).
		Watches(&galacticv1alpha1.BGPPolicy{}, all, spec).
		// The node side is reported from status, so a change of the session
		// state or of the applied revision matters as well.
		Watches(&galacticv1alpha1.BGPPeer{}, all, builder.WithPredicates(predicate.Or(inputChanged, sessionStateChanged))).
		Watches(&galacticv1alpha1.FabricRouterDeployment{}, all, builder.WithPredicates(predicate.Or(inputChanged, deploymentReported))).
		Watches(&cometv1alpha1.NetworkElement{}, all, spec).
		Watches(&cometv1alpha1.BGPNeighbor{}, all, spec).
		Watches(&cometv1alpha1.BGPPeerGroup{}, all, spec).
		Complete(r)
}

// inputChanged passes every event but an update that changes only status.
var inputChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, after := e.ObjectOld, e.ObjectNew

		return before.GetGeneration() != after.GetGeneration() ||
			!maps.Equal(before.GetLabels(), after.GetLabels()) ||
			!maps.Equal(before.GetAnnotations(), after.GetAnnotations()) ||
			!before.GetDeletionTimestamp().Equal(after.GetDeletionTimestamp())
	},
}

// sessionStateChanged passes an update that changes a peer's session state.
var sessionStateChanged = predicate.Funcs{
	CreateFunc: func(event.CreateEvent) bool { return false },
	DeleteFunc: func(event.DeleteEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok1 := e.ObjectOld.(*galacticv1alpha1.BGPPeer)
		after, ok2 := e.ObjectNew.(*galacticv1alpha1.BGPPeer)

		return ok1 && ok2 && before.Status.SessionState != after.Status.SessionState
	},
}

// deploymentReported passes an update that changes the revision a deployment
// reports as applied.
var deploymentReported = predicate.Funcs{
	CreateFunc: func(event.CreateEvent) bool { return false },
	DeleteFunc: func(event.DeleteEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, ok1 := e.ObjectOld.(*galacticv1alpha1.FabricRouterDeployment)
		after, ok2 := e.ObjectNew.(*galacticv1alpha1.FabricRouterDeployment)

		return ok1 && ok2 && before.Status.AppliedRevision != after.Status.AppliedRevision
	},
}

// Reconcile writes the neighbors and peer groups that the fabric's topologies
// want, and reports on them. It then removes what no session wants, node side
// first (see remove).
func (r *reconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	in, err := r.read(ctx)
	if err != nil {
		return reconcile.Result{}, err
	}

	nodes, err := r.readNodes(ctx)
	if err != nil {
		return reconcile.Result{}, err
	}

	var sessions []*session
	incomplete := map[string]bool{}
	for _, namespace := range slices.Sorted(maps.Keys(in)) {
		p := planNamespace(in[namespace])
		r.report(&p)
		if len(p.events) > 0 {
			incomplete[namespace] = true
		}
		sessions = append(sessions, p.sessions...)
	}

	// Two topologies can generate the same object. The first keeps it.
	var errs []error
	// A duplicate with other content is reported to the topology that lost.
	keptGroups, keptNeighbors, duplicates := dedupe(sessions)
	r.report(&plan{events: duplicates})
	groups, neighbors := map[string]bool{}, map[string]bool{}
	for _, s := range keptGroups {
		groups[s.group.Name] = true
		errs = append(errs, r.writeGroup(ctx, s.group))
	}
	for _, s := range keptNeighbors {
		neighbors[s.neighbor.Name] = true
		errs = append(errs, r.writeNeighbor(ctx, s, nodes))
	}

	// A held or invalid topology yields no sessions though its pairings go on,
	// so what the plans of its namespace want is incomplete and remove keeps
	// the neighbors of that namespace. The other namespaces are not affected.
	errs = append(errs, r.remove(ctx, neighbors, groups, incomplete))
	// A neighbor that no session wants any more, or that a held topology left
	// as it was, still has a node side that Galactic keeps configuring.
	errs = append(errs, r.reportUnpaired(ctx, neighbors, nodes))

	return reconcile.Result{}, errors.Join(errs...)
}

// read lists Galactic's objects of every namespace that holds a topology.
func (r *reconciler) read(ctx context.Context) (map[string]*namespaceInput, error) {
	var topologies galacticv1alpha1.FabricTopologyList
	if err := r.client.List(ctx, &topologies); err != nil {
		return nil, fmt.Errorf("list topologies: %w", err)
	}
	in := map[string]*namespaceInput{}
	for i := range topologies.Items {
		t := topologies.Items[i]
		if !t.DeletionTimestamp.IsZero() {
			continue
		}
		if in[t.Namespace] == nil {
			in[t.Namespace] = &namespaceInput{
				routers:  map[string]*galacticv1alpha1.BGPRouter{},
				profiles: map[string]*galacticv1alpha1.BGPPeerProfile{},
				policies: map[string]bool{},
			}
		}
		in[t.Namespace].topologies = append(in[t.Namespace].topologies, t)
	}
	if len(in) == 0 {
		return in, nil
	}

	var routers galacticv1alpha1.BGPRouterList
	if err := r.client.List(ctx, &routers); err != nil {
		return nil, fmt.Errorf("list routers: %w", err)
	}
	for i := range routers.Items {
		if n := in[routers.Items[i].Namespace]; n != nil {
			n.routers[routers.Items[i].Name] = &routers.Items[i]
		}
	}
	var endpoints galacticv1alpha1.FabricEndpointList
	if err := r.client.List(ctx, &endpoints); err != nil {
		return nil, fmt.Errorf("list endpoints: %w", err)
	}
	for i := range endpoints.Items {
		if n := in[endpoints.Items[i].Namespace]; n != nil && endpoints.Items[i].DeletionTimestamp.IsZero() {
			n.endpoints = append(n.endpoints, endpoints.Items[i])
		}
	}
	var profiles galacticv1alpha1.BGPPeerProfileList
	if err := r.client.List(ctx, &profiles); err != nil {
		return nil, fmt.Errorf("list peer profiles: %w", err)
	}
	for i := range profiles.Items {
		if n := in[profiles.Items[i].Namespace]; n != nil {
			n.profiles[profiles.Items[i].Name] = &profiles.Items[i]
		}
	}

	var policies galacticv1alpha1.BGPPolicyList
	if err := r.client.List(ctx, &policies); err != nil {
		return nil, fmt.Errorf("list policies: %w", err)
	}
	for i := range policies.Items {
		if n := in[policies.Items[i].Namespace]; n != nil {
			n.policies[policies.Items[i].Name] = true
		}
	}
	var peers galacticv1alpha1.BGPPeerList
	if err := r.client.List(ctx, &peers); err != nil {
		return nil, fmt.Errorf("list peers: %w", err)
	}
	for i := range peers.Items {
		if n := in[peers.Items[i].Namespace]; n != nil {
			n.peers = append(n.peers, peers.Items[i])
		}
	}

	return in, nil
}

// report emits the events about what a plan could not generate.
func (r *reconciler) report(p *plan) {
	for _, e := range p.events {
		r.events.Eventf(e.topology, nil, corev1.EventTypeWarning, e.reason, action, "%s", e.note)
	}
}

// owned is true for an object that comet-galactic wrote.
func owned(o client.Object) bool {
	return o.GetLabels()[cometv1alpha1.ManagedByLabel] == cometv1alpha1.ManagedByCometGalactic
}

// reportNotOwned says that the module left an object alone.
func (r *reconciler) reportNotOwned(o client.Object, kind string) {
	r.events.Eventf(o, nil, corev1.EventTypeWarning, ReasonNotOwned, action,
		"comet-galactic would write this %s for a Galactic session, but its %s label is %q, not %q, so it left the object unchanged; rename or remove the object",
		kind, cometv1alpha1.ManagedByLabel, o.GetLabels()[cometv1alpha1.ManagedByLabel], cometv1alpha1.ManagedByCometGalactic)
}

func (r *reconciler) writeGroup(ctx context.Context, want *cometv1alpha1.BGPPeerGroup) error {
	want.Namespace = r.namespace
	want.Labels = map[string]string{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByCometGalactic}
	var have cometv1alpha1.BGPPeerGroup
	err := r.live.Get(ctx, client.ObjectKeyFromObject(want), &have)
	switch {
	case apierrors.IsNotFound(err):
		return wrap("create peer group "+want.Name, r.client.Create(ctx, want))
	case err != nil:
		return wrap("get peer group "+want.Name, err)
	case !owned(&have):
		r.reportNotOwned(&have, "BGPPeerGroup")

		return nil
	case equality.Semantic.DeepEqual(have.Spec, want.Spec):
		return nil
	}
	have.Spec = want.Spec

	return wrap("update peer group "+want.Name, r.client.Update(ctx, &have))
}

// writeNeighbor writes a session's neighbor and reports whether its element
// exists.
func (r *reconciler) writeNeighbor(ctx context.Context, s *session, nodes *nodeData) error {
	want := s.neighbor
	want.Namespace = r.namespace
	want.Labels = map[string]string{cometv1alpha1.ManagedByLabel: cometv1alpha1.ManagedByCometGalactic}
	want.Annotations = map[string]string{AnnotationNodeSide: s.nodeSide}
	var have cometv1alpha1.BGPNeighbor
	err := r.live.Get(ctx, client.ObjectKeyFromObject(want), &have)
	switch {
	case apierrors.IsNotFound(err):
		if err := r.client.Create(ctx, want); err != nil {
			return wrap("create neighbor "+want.Name, err)
		}
		have = *want
	case err != nil:
		return wrap("get neighbor "+want.Name, err)
	case !owned(&have):
		r.reportNotOwned(&have, "BGPNeighbor")

		return nil
	case !equality.Semantic.DeepEqual(have.Spec, want.Spec) || have.Annotations[AnnotationNodeSide] != s.nodeSide:
		have.Spec = want.Spec
		if have.Annotations == nil {
			have.Annotations = map[string]string{}
		}
		have.Annotations[AnnotationNodeSide] = s.nodeSide
		if err := r.client.Update(ctx, &have); err != nil {
			return wrap("update neighbor "+want.Name, err)
		}
	}

	return r.reportElement(ctx, &have, s, nodes)
}

// reportElement sets the neighbor's ElementFound condition, and emits an event
// when the element goes missing.
func (r *reconciler) reportElement(ctx context.Context, n *cometv1alpha1.BGPNeighbor, s *session, nodes *nodeData) error {
	element := n.Spec.NetworkElementRef.Name
	var found cometv1alpha1.NetworkElement
	err := r.client.Get(ctx, types.NamespacedName{Namespace: r.namespace, Name: element}, &found)
	if err != nil && !apierrors.IsNotFound(err) {
		return wrap("get network element "+element, err)
	}

	condition := metav1.Condition{
		Type: ConditionElementFound, Status: metav1.ConditionTrue, Reason: ReasonElementFound,
		Message:            fmt.Sprintf("NetworkElement %q exists", element),
		ObservedGeneration: n.Generation,
	}
	if err != nil {
		condition.Status, condition.Reason = metav1.ConditionFalse, ReasonElementNotFound
		condition.Message = fmt.Sprintf("NetworkElement %q does not exist in namespace %q; create it, or correct the %s annotation of FabricEndpoint %q",
			element, r.namespace, ElementAnnotation, s.endpoint)
	}
	was := meta.FindStatusCondition(n.Status.Conditions, ConditionElementFound)
	// A session that is wanted again is not waiting for the node side. The
	// apply below cannot remove a condition another manager wrote.
	if err := r.clearWaiting(ctx, n); err != nil {
		return err
	}
	// Applying the condition as it stands keeps its transition time, and a
	// reconcile that changes nothing writes nothing.
	conditions := []metav1.Condition{}
	if was != nil {
		conditions = append(conditions, *was)
	}
	meta.SetStatusCondition(&conditions, condition)
	galactic := nodes.statusOf(n)
	if was != nil && equality.Semantic.DeepEqual(*was, conditions[0]) && n.Status.ObservedGeneration == n.Generation &&
		equality.Semantic.DeepEqual(n.Status.Galactic, galactic) {
		return nil
	}
	if err := r.applyStatus(ctx, n, conditions, n.Generation, galactic); err != nil {
		return client.IgnoreNotFound(wrap("apply status of neighbor "+n.Name, err))
	}
	if condition.Status == metav1.ConditionFalse &&
		(was == nil || was.Status != metav1.ConditionFalse) {
		r.events.Eventf(n, nil, corev1.EventTypeWarning, ReasonElementNotFound, action, "%s", condition.Message)
	}

	return nil
}

// clearWaiting removes the AwaitingNodeSide condition from a neighbor that a
// session wants again.
func (r *reconciler) clearWaiting(ctx context.Context, n *cometv1alpha1.BGPNeighbor) error {
	if meta.FindStatusCondition(n.Status.Conditions, ConditionAwaitingNodeSide) == nil {
		return nil
	}
	before := n.DeepCopy()
	meta.RemoveStatusCondition(&n.Status.Conditions, ConditionAwaitingNodeSide)
	// The controller writes conditions in the same list, and a merge patch
	// replaces it, so a patch from a stale read must fail.
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})

	return client.IgnoreNotFound(wrap("patch status of neighbor "+n.Name, r.client.Status().Patch(ctx, n, patch)))
}

// applyStatus applies the fields of a neighbor's status that the module owns:
// the given conditions, the observed generation (when not zero) and the node
// side. It is a server-side apply under the module's own field manager, so the
// conditions that comet-controller writes in the same list stay as they are,
// and a field the module stops reporting is removed. A caller that must keep a
// field passes it again.
func (r *reconciler) applyStatus(ctx context.Context, n *cometv1alpha1.BGPNeighbor, conditions []metav1.Condition, observedGeneration int64, galactic *cometv1alpha1.BGPNeighborGalacticStatus) error {
	status := map[string]any{}
	if observedGeneration != 0 {
		status["observedGeneration"] = observedGeneration
	}
	if len(conditions) > 0 {
		list := make([]any, 0, len(conditions))
		for i := range conditions {
			c, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&conditions[i])
			if err != nil {
				return err
			}
			list = append(list, c)
		}
		status["conditions"] = list
	}
	if galactic != nil {
		g, err := runtime.DefaultUnstructuredConverter.ToUnstructured(galactic)
		if err != nil {
			return err
		}
		status["galactic"] = g
	}
	apply := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": cometv1alpha1.GroupVersion.String(),
		"kind":       "BGPNeighbor",
		"metadata":   map[string]any{"name": n.Name, "namespace": n.Namespace},
		"status":     status,
	}}

	return r.client.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(apply), client.FieldOwner(fieldManager), client.ForceOwnership)
}

func wrap(what string, err error) error {
	if err == nil {
		return nil
	}

	return fmt.Errorf("%s: %w", what, err)
}
