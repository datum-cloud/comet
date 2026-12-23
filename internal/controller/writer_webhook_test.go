// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

const (
	specPatch = `{"metadata":{"annotations":{"example.com/note":"changed"}}}`
	// Not paused, which the controller sets on a deployment itself.
	rebindSpec  = `"spec":{"rebind":{"fromDeploymentUID":"uid-4","approvedBy":"operator","approvedAt":"2026-01-01T00:00:00Z"}}`
	rebindPatch = `{` + rebindSpec + `}`
	statusPatch = `{"status":{"conditions":[{"type":"Test","status":"True","reason":"Test","message":"","lastTransitionTime":"2026-01-01T00:00:00Z"}]}}`
	// The one status field of a deployment that the controller writes.
	recordPatch = `{"status":{"driftRestore":{"count":1,"epoch":1,"lastPromotedAt":"2026-01-01T00:00:00Z"}}}`
)

func mergePatch(patch string) client.Patch {
	return client.RawPatch(types.MergePatchType, []byte(patch))
}

func labelPatch(value string) client.Patch {
	return mergePatch(`{"metadata":{"labels":{"` + cometv1alpha1.ManagedByLabel + `":` + value + `}}}`)
}

// everyKind returns a valid object of each kind, with no writer.
func everyKind(t *testing.T, scheme *runtime.Scheme) map[string]*unstructured.Unstructured {
	t.Helper()
	const digest = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	reach := fullReach()
	binding := testBinding("element-1", func(b *cometv1alpha1.NetworkElementBindingSpec) { b.Role = "tor" })
	binding.Spec.Selector = cometv1alpha1.NetworkElementSelector{Name: "element-1"}
	identity := cometv1alpha1.ObjectIdentity{Name: "element-1", UID: "uid-1"}
	typed := map[string]client.Object{
		"NetworkElement":        &cometv1alpha1.NetworkElement{Spec: cometv1alpha1.NetworkElementSpec{Site: "site-a", Serial: "SN0001", FailureDomain: "rack-1", Reach: &reach}},
		"NetworkElementBinding": &binding,
		"Platform":              testPlatform("element-1"),
		"ConfigRevision": &cometv1alpha1.ConfigRevision{
			ObjectMeta: metav1.ObjectMeta{Name: "element-1-" + digest[:10]},
			Spec: cometv1alpha1.ConfigRevisionSpec{
				Target:                     cometv1alpha1.RevisionTarget{Name: "element-1", UID: "uid-1", Serial: "SN0001"},
				Platform:                   cometv1alpha1.RevisionPlatform{Name: "router-os-1", UID: "uid-2", SemanticsVersion: "1.0.0"},
				Configuration:              runtime.RawExtension{Raw: []byte(`{"interfaces":[{"name":"eth0"}]}`)},
				Inputs:                     []cometv1alpha1.RevisionInput{},
				SemanticsDigest:            digest,
				ActivationDependencyDigest: digest,
			},
		},
		// Paused, as the controller would make it, since it has no enrollment.
		"ConfigDeployment": &cometv1alpha1.ConfigDeployment{Spec: cometv1alpha1.ConfigDeploymentSpec{NetworkElementRef: identity, Source: cometv1alpha1.ConfigSourceBaseline, Paused: true}},
		"ActivationJournal": &cometv1alpha1.ActivationJournal{
			Spec: cometv1alpha1.ActivationJournalSpec{NetworkElementRef: identity, DeploymentUID: "uid-3", ClusterID: "cluster-1"},
		},
		"RolloutPolicy": &cometv1alpha1.RolloutPolicy{},
		"ReleaseAuthorization": &cometv1alpha1.ReleaseAuthorization{Spec: cometv1alpha1.ReleaseAuthorizationSpec{
			Type: cometv1alpha1.ReleaseTypeDriftRestore, ReleaseID: "r1", Sequence: 1,
			DeploymentSelector: &cometv1alpha1.DeploymentSelector{Names: []string{"element-1"}},
		}},
		"Enrollment": &cometv1alpha1.Enrollment{Spec: cometv1alpha1.EnrollmentSpec{RolloutPolicyRef: cometv1alpha1.RolloutObjectReference{Name: "default"}}},
	}
	for kind, obj := range testIntent() {
		typed[kind] = obj
	}
	objects := map[string]*unstructured.Unstructured{}
	for kind, obj := range typed {
		content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if err != nil {
			t.Fatal(err)
		}
		u := &unstructured.Unstructured{Object: content}
		gvks, _, err := scheme.ObjectKinds(obj)
		if err != nil || gvks[0].Kind != kind {
			t.Fatalf("%s: object kinds %v, %v", kind, gvks, err)
		}
		u.SetGroupVersionKind(gvks[0])
		u.SetNamespace(testNamespace)
		switch {
		case kind == "BGPInstance":
			// The one name it can have.
			u.SetName("element-1-default")
		case u.GetName() == "":
			u.SetName("element-1")
		}
		// A zero status is not always valid.
		delete(u.Object, "status")
		objects[kind] = u
	}

	return objects
}

// wantRefused checks that the writer webhook refuses the write c makes, with
// this message. It sends the write as a dry run first, and for real only if
// that is refused. So a write that is wrongly allowed fails here and stores
// nothing, such as an object that no writer can delete and every later cleanup
// waits for.
func wantRefused(t *testing.T, what string, c client.Client, write func(client.Client) error, message string) {
	t.Helper()
	for _, c := range []client.Client{client.NewDryRunClient(c), c} {
		err := write(c)
		if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), `admission webhook "writer.comet.datumapis.com" denied the request: `) || !strings.Contains(err.Error(), message) {
			t.Errorf("%s: %v, want a refusal by the writer webhook with %q", what, err, message)

			return
		}
	}
}

func wantAllowed(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Errorf("%s: %v, want it allowed", what, err)
	}
}

// stored returns the object as it is stored, without what the controller's
// own status writes change.
func (e *controllerEnv) stored(t *testing.T, obj client.Object) map[string]any {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(obj.GetObjectKind().GroupVersionKind())
	if err := e.Client.Get(t.Context(), client.ObjectKeyFromObject(obj), u); err != nil {
		t.Fatal(err)
	}
	if conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions"); slices.ContainsFunc(conditions, func(c any) bool {
		m, ok := c.(map[string]any)

		return ok && m["type"] == "Test"
	}) {
		t.Error("the refused status is stored")
	}
	delete(u.Object, "status")
	u.SetResourceVersion("")
	u.SetManagedFields(nil)

	return u.Object
}

// TestWriterWebhook sends real requests, so it also covers what the unit tests
// of the rules cannot: that the API server calls the webhook for each of them.
func TestWriterWebhook(t *testing.T) {
	env := startController(t)
	t.Run("every kind", func(t *testing.T) { testWriters(t, env) })
	t.Run("spec and status", func(t *testing.T) { testSpecAndStatus(t, env) })
	t.Run("fleet-sync limits", func(t *testing.T) { testSyncLimits(t, env) })
	t.Run("release under way", func(t *testing.T) { testReleaseDelete(t, env) })
	t.Run("another namespace", func(t *testing.T) { testOtherNamespace(t, env) })
	// Last, because it deletes the installation namespace.
	t.Run("Kubernetes controllers", func(t *testing.T) { testKubernetesControllers(t, env) })
}

// testWriters writes an object of every kind as each of the five writers and
// as a ServiceAccount that is none, and compares what the API server allows
// with the design's table.
func testWriters(t *testing.T, env *controllerEnv) {
	design := designWriters(t)
	objects := everyKind(t, env.Scheme)
	if len(objects) != len(design) {
		t.Errorf("%d test objects for %d kinds", len(objects), len(design))
	}
	names := slices.Concat(requiredWriters, optionalWriters, []string{stranger})
	for kind, writers := range design {
		t.Run(kind, func(t *testing.T) {
			obj, ok := objects[kind]
			if !ok {
				t.Fatal("no test object")
			}
			newFixture(t, env)

			for _, name := range names {
				for _, label := range slices.Concat(requiredWriters, optionalWriters, []string{""}) {
					try := obj.DeepCopy()
					if label != "" {
						setOwner(try, label)
					}
					what := "create by " + name + " labeled " + label
					if name == label && slices.Contains(writers.object, name) {
						wantAllowed(t, what, env.clients[name].Create(t.Context(), try, client.DryRunAll))
					} else {
						wantRefused(t, what, env.clients[name], func(c client.Client) error {
							return c.Create(t.Context(), try)
						}, "")
					}
				}
			}
			if err := env.Client.Get(t.Context(), client.ObjectKeyFromObject(obj), obj.DeepCopy()); !apierrors.IsNotFound(err) {
				t.Errorf("get after the refused creates = %v, want not found", err)
			}

			if kind == "ConfigRevision" {
				// The controller deletes a revision that nothing names.
				user := objects["ConfigDeployment"].DeepCopy()
				setWriter(user, cometController)
				user.Object["spec"] = map[string]any{
					"networkElementRef":    map[string]any{"name": "element-1", "uid": "uid-1"},
					"source":               "Shadow",
					"activationEpoch":      int64(0),
					"candidateRevisionRef": map[string]any{"name": obj.GetName()},
				}
				if err := env.clients[cometController].Create(t.Context(), user); err != nil {
					t.Fatal(err)
				}
			}
			for _, owner := range writers.object {
				live := obj.DeepCopy()
				setOwner(live, owner)
				wantAllowed(t, "create by "+owner, env.clients[owner].Create(t.Context(), live))
				before := env.stored(t, live)
				writesStatus := func(name string) bool {
					return slices.Contains(writers.status, name) || name == owner && slices.Contains(writers.ownStatus, name)
				}

				for _, name := range names {
					c := env.clients[name]
					if name != owner {
						wantRefused(t, "update by "+name, c, func(c client.Client) error {
							return c.Patch(t.Context(), live.DeepCopy(), mergePatch(specPatch))
						}, "is not the identity of writer "+owner)
						wantRefused(t, "relabel by "+name, c, func(c client.Client) error {
							return c.Patch(t.Context(), live.DeepCopy(), labelPatch(`"`+name+`"`))
						}, "is not the identity of writer "+owner)
						wantRefused(t, "delete by "+name, c, func(c client.Client) error {
							return c.Delete(t.Context(), live.DeepCopy())
						}, "is not the identity of writer "+owner)
					} else {
						for _, value := range []string{`"` + stranger + `"`, `"` + cometGalactic + `x"`, `"` + otherThan(owner) + `"`, "null"} {
							wantRefused(t, "relabel to "+value+" by the owner", c, func(c client.Client) error {
								return c.Patch(t.Context(), live.DeepCopy(), labelPatch(value))
							}, "cannot change")
						}
					}
					if len(writers.status) > 0 && !writesStatus(name) {
						wantRefused(t, "status by "+name, c, func(c client.Client) error {
							return c.Status().Patch(t.Context(), live.DeepCopy(), mergePatch(statusPatch))
						}, "may not write this status")
					}
				}
				if after := env.stored(t, live); !reflect.DeepEqual(before, after) {
					t.Errorf("the refused writes changed the object from %v to %v", before, after)
				}

				for _, name := range names {
					if writesStatus(name) {
						if name == fleetSync {
							wantAllowed(t, "status by "+name, writeSyncStatus(t, env.clients[name], live, "2026-01-01T00:00:00Z"))

							continue
						}
						if kind == "ConfigDeployment" && name == cometController {
							// testSpecAndStatus has what each of the two writers may change.
							wantAllowed(t, "status by "+name, env.clients[name].Status().Patch(t.Context(), live.DeepCopy(), mergePatch(recordPatch)))

							continue
						}
						wantAllowed(t, "status by "+name, env.clients[name].Status().Patch(t.Context(), live.DeepCopy(), mergePatch(statusPatch)))
					}
				}
				wantAllowed(t, "update by "+owner, env.clients[owner].Patch(t.Context(), live.DeepCopy(), mergePatch(specPatch)))
				wantAllowed(t, "delete by "+owner, env.clients[owner].Delete(t.Context(), live.DeepCopy()))
				if err := env.Client.Get(t.Context(), client.ObjectKeyFromObject(live), live); !apierrors.IsNotFound(err) {
					t.Errorf("get after the owner's delete = %v, want not found", err)
				}
			}
		})
	}
}

func otherThan(writer string) string {
	if writer == deploymentRepo {
		return cometController
	}

	return deploymentRepo
}

// testSpecAndStatus changes the spec itself of the two kinds
// that split one element's enrollment between writers.
func testSpecAndStatus(t *testing.T, env *controllerEnv) {
	objects := everyKind(t, env.Scheme)
	for kind, writer := range map[string]struct{ spec, status string }{
		"ConfigDeployment": {spec: cometController, status: cometAgent},
		"Enrollment":       {spec: deploymentRepo, status: cometController},
	} {
		t.Run(kind, func(t *testing.T) {
			newFixture(t, env)
			obj := objects[kind]
			setWriter(obj, writer.spec)
			if err := env.clients[writer.spec].Create(t.Context(), obj); err != nil {
				t.Fatal(err)
			}
			wantRefused(t, "spec by the status writer", env.clients[writer.status], func(c client.Client) error {
				return c.Patch(t.Context(), obj.DeepCopy(), mergePatch(rebindPatch))
			}, "")
			wantRefused(t, "status by the spec writer", env.clients[writer.spec], func(c client.Client) error {
				return c.Status().Patch(t.Context(), obj.DeepCopy(), mergePatch(statusPatch))
			}, "")
			if kind == "ConfigDeployment" {
				// The controller writes its record of drift restores, and
				// nothing else in the status. The agent writes the rest.
				wantRefused(t, "the drift restore record by the agent", env.clients[writer.status], func(c client.Client) error {
					return c.Status().Patch(t.Context(), obj.DeepCopy(), mergePatch(recordPatch))
				}, "only the comet-controller writer may change status.driftRestore")
				both := strings.TrimSuffix(recordPatch, "}}") + `,"appliedEpoch":1}}`
				wantRefused(t, "the record and another field by the controller", env.clients[writer.spec], func(c client.Client) error {
					return c.Status().Patch(t.Context(), obj.DeepCopy(), mergePatch(both))
				}, "may change only status.driftRestore")
				stored := obj.DeepCopy()
				wantAllowed(t, "the drift restore record by the controller", env.clients[writer.spec].Status().Patch(t.Context(), stored, mergePatch(recordPatch)))
				if count, _, _ := unstructured.NestedInt64(stored.Object, "status", "driftRestore", "count"); count != 1 {
					t.Errorf("the controller's record is not stored: %v", stored.Object["status"])
				}
			}
			// A status write that also names the spec and the label leaves both.
			both := `{"metadata":{"labels":null},` + rebindSpec + `,` + strings.TrimPrefix(statusPatch, "{")
			got := obj.DeepCopy()
			wantAllowed(t, "status by the status writer", env.clients[writer.status].Status().Patch(t.Context(), got, mergePatch(both)))
			if rebind, set, _ := unstructured.NestedMap(got.Object, "spec", "rebind"); set || got.GetLabels()[cometv1alpha1.ManagedByLabel] != writer.spec {
				t.Errorf("a status write left rebind = %v and labels %v", rebind, got.GetLabels())
			}
			wantAllowed(t, "spec by the spec writer", env.clients[writer.spec].Patch(t.Context(), got, mergePatch(rebindPatch)))
			if _, set, _ := unstructured.NestedMap(got.Object, "spec", "rebind"); !set {
				t.Error("the spec writer's change is not stored")
			}
		})
	}
}

// writeSyncStatus sets the InventorySynced condition and inventorySyncedTime as
// the Fleet sync does, keeping every other condition. A merge patch replaces
// the whole conditions list, so the sync reads and updates instead.
func writeSyncStatus(t *testing.T, c client.Client, obj *unstructured.Unstructured, at string) error {
	t.Helper()

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(obj.GroupVersionKind())
		if err := c.Get(t.Context(), client.ObjectKeyFromObject(obj), u); err != nil {
			return err
		}
		conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
		conditions = slices.DeleteFunc(conditions, func(c any) bool {
			m, ok := c.(map[string]any)

			return ok && m["type"] == cometv1alpha1.NetworkElementInventorySynced
		})
		conditions = append(conditions, map[string]any{
			"type": cometv1alpha1.NetworkElementInventorySynced, "status": "True", "reason": "Synced",
			"message": "", "lastTransitionTime": at,
		})
		if err := unstructured.SetNestedSlice(u.Object, conditions, "status", "conditions"); err != nil {
			return err
		}
		if err := unstructured.SetNestedField(u.Object, at, "status", "inventorySyncedTime"); err != nil {
			return err
		}

		return c.Status().Update(t.Context(), u)
	})
}

// testSyncLimits writes as the Fleet sync's identity, which may set only its
// own elements of the cluster's site, without reach, and change only the
// InventorySynced condition, inventorySyncedTime and networkPorts of their
// status.
func testSyncLimits(t *testing.T, env *controllerEnv) {
	newFixture(t, env)
	sync := env.clients[fleetSync]
	objects := everyKind(t, env.Scheme)
	element := objects["NetworkElement"]
	setOwner(element, fleetSync)
	if _, set, _ := unstructured.NestedMap(element.Object, "spec", "reach"); set {
		t.Fatal("the sync's element has reach")
	}
	stored := func() map[string]any { return env.stored(t, element) }
	notFound := func(what string, obj *unstructured.Unstructured) {
		t.Helper()
		if err := env.Client.Get(t.Context(), client.ObjectKeyFromObject(obj), obj.DeepCopy()); !apierrors.IsNotFound(err) {
			t.Errorf("%s: get = %v, want not found", what, err)
		}
	}

	withReach := element.DeepCopy()
	reach := fullReach()
	reachObject, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&reach)
	if err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedMap(withReach.Object, reachObject, "spec", "reach"); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, "create with a credentials reference", sync, func(c client.Client) error {
		return c.Create(t.Context(), withReach.DeepCopy())
	}, "may not set spec.reach")
	notFound("create with reach", element)

	otherSite := element.DeepCopy()
	otherSite.SetName("element-2")
	if err := unstructured.SetNestedField(otherSite.Object, "site-b", "spec", "site"); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, "create for another site", sync, func(c client.Client) error {
		return c.Create(t.Context(), otherSite.DeepCopy())
	}, `may write only site "`+testSite+`"`)
	notFound("create for another site", otherSite)

	neighbor := objects["BGPNeighbor"].DeepCopy()
	setWriter(neighbor, fleetSync)
	wantRefused(t, "create a BGP neighbor", sync, func(c client.Client) error {
		return c.Create(t.Context(), neighbor.DeepCopy())
	}, "the writer of a BGPNeighbor is")
	notFound("create a BGP neighbor", neighbor)

	// Its own element, for the cluster's site, with no reach.
	live := element.DeepCopy()
	wantAllowed(t, "create its own element", sync.Create(t.Context(), live))
	wantAllowed(t, "update its own element", sync.Patch(t.Context(), live.DeepCopy(),
		mergePatch(`{"spec":{"serial":"SN0002","failureDomain":"rack-2"}}`)))
	before := stored()

	for what, patch := range map[string]string{
		"reach added":        `{"spec":{"reach":{"credentialsRef":{"name":"element-credentials"}}}}`,
		"another site named": `{"spec":{"site":"site-b"}}`,
	} {
		wantRefused(t, what, sync, func(c client.Client) error {
			return c.Patch(t.Context(), live.DeepCopy(), mergePatch(patch))
		}, "")
	}
	for what, patch := range map[string]string{
		"the ready condition": `{"status":{"conditions":[{"type":"Ready","status":"True","reason":"Test","message":"","lastTransitionTime":"2026-01-01T00:00:00Z"}]}}`,
		"the resolved reach":  `{"status":{"resolved":{"role":"tor"}}}`,
		"the sync's fields and the ready condition": `{"status":{"inventorySyncedTime":"2026-01-02T00:00:00Z","conditions":[` +
			`{"type":"InventorySynced","status":"True","reason":"Synced","message":"","lastTransitionTime":"2026-01-01T00:00:00Z"},` +
			`{"type":"Ready","status":"True","reason":"Test","message":"","lastTransitionTime":"2026-01-01T00:00:00Z"}]}}`,
	} {
		wantRefused(t, "status write that changes "+what, sync, func(c client.Client) error {
			return c.Status().Patch(t.Context(), live.DeepCopy(), mergePatch(patch))
		}, "may change only the InventorySynced condition")
	}
	if after := stored(); !reflect.DeepEqual(before, after) {
		t.Errorf("the refused writes changed the element from %v to %v", before, after)
	}
	wantAllowed(t, "status write of the sync's fields", writeSyncStatus(t, sync, live, "2026-01-01T00:00:00Z"))
	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(live.GroupVersionKind())
	if err := env.Client.Get(t.Context(), client.ObjectKeyFromObject(live), got); err != nil {
		t.Fatal(err)
	}
	if _, set, _ := unstructured.NestedString(got.Object, "status", "inventorySyncedTime"); !set {
		t.Error("the sync's status write is not stored")
	}
	wantAllowed(t, "a status write that sets the port list", sync.Status().Patch(t.Context(), live.DeepCopy(),
		mergePatch(`{"status":{"networkPorts":["Ethernet1","Ethernet2"]}}`)))
	if err := env.Client.Get(t.Context(), client.ObjectKeyFromObject(live), got); err != nil {
		t.Fatal(err)
	}
	if ports, _, _ := unstructured.NestedStringSlice(got.Object, "status", "networkPorts"); !slices.Equal(ports, []string{"Ethernet1", "Ethernet2"}) {
		t.Errorf("stored ports = %v", ports)
	}
	wantAllowed(t, "a second status write of the sync's fields", writeSyncStatus(t, sync, live, "2026-01-02T00:00:00Z"))
}

// testReleaseDelete deletes a started release, which stays Started because the
// agent stages nothing. TestCheckReleaseDelete covers the other phases.
func testReleaseDelete(t *testing.T, env *controllerEnv) {
	f := newFixture(t, env)
	f.platform(t, "router-os-1")
	f.declare(t, "router-os-1", intentCoverage())
	f.policy(t)
	f.member(t, "element-1")
	f.report(t, "element-1", func(d *cometv1alpha1.ConfigDeployment) { d.Status.Staged = nil })
	r := f.authorize(t, f.releaseOf(t, "release-1", 1, "element-1"))
	f.waitRelease(t, r, cometv1alpha1.ReleasePhaseStarted, cometv1alpha1.ReleaseReasonWaitingForStaging)
	remove := func(c client.Client) error { return c.Delete(t.Context(), r.DeepCopy()) }
	wantRefused(t, "delete by the owner", env.clients[deploymentRepo], remove, "is Started; it can be deleted once")
	wantRefused(t, "delete by another writer", env.clients[cometController], remove, "is not the identity of writer "+deploymentRepo)
	wantAllowed(t, "delete by the namespace controller", remove(env.namespaceController))
}

func testOtherNamespace(t *testing.T, env *controllerEnv) {
	obj := testNeighbor("default")
	setWriter(obj, deploymentRepo)
	wantRefused(t, "create", env.clients[deploymentRepo], func(c client.Client) error {
		return c.Create(t.Context(), obj)
	}, "comet objects belong in namespace comet-system, not default")
	if err := env.Client.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
		t.Errorf("get after a refused create = %v, want not found", err)
	}
}

// testKubernetesControllers checks that the namespace controller and the
// garbage collector may finish a deletion, and may write nothing else. envtest
// runs neither, so the test impersonates them.
func testKubernetesControllers(t *testing.T, env *controllerEnv) {
	namespaceController, garbageCollector := env.namespaceController, impersonate(t, env.Env, testConfig().GarbageCollector)
	const (
		hold            = `{"metadata":{"finalizers":["example.com/hold"]}}`
		holdAndDelete   = `{"metadata":{"finalizers":["example.com/hold","foregroundDeletion"]}}`
		noFinalizers    = `{"metadata":{"finalizers":null}}`
		foreground      = metav1.DeletePropagationForeground
		orphan          = metav1.DeletePropagationOrphan
		notTheIdentity  = "is not the identity of writer deployment-repo"
		finalizerAndTag = `{"metadata":{"finalizers":["example.com/hold"],"annotations":{"example.com/note":"changed"}}}`
	)
	owner := env.clients[deploymentRepo]
	newVLAN := func(t *testing.T) *cometv1alpha1.VLAN {
		t.Helper()
		f := newFixture(t, env)
		v := &cometv1alpha1.VLAN{
			ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: "vlan-10"},
			Spec:       cometv1alpha1.VLANSpec{NetworkElementRef: cometv1alpha1.NetworkElementRef{Name: "element-1"}, VLANID: 10},
		}
		if err := f.Create(t.Context(), v); err != nil {
			t.Fatal(err)
		}

		return v
	}
	gone := func(t *testing.T, v *cometv1alpha1.VLAN) {
		t.Helper()
		if err := env.Client.Get(t.Context(), client.ObjectKeyFromObject(v), v.DeepCopy()); !apierrors.IsNotFound(err) {
			t.Errorf("get = %v, want not found", err)
		}
	}
	otherWrites := func(t *testing.T, c client.Client, v *cometv1alpha1.VLAN) {
		t.Helper()
		created := v.DeepCopy()
		created.ObjectMeta = metav1.ObjectMeta{Namespace: v.Namespace, Name: "vlan-11", Labels: v.Labels}
		wantRefused(t, "create", c, func(c client.Client) error {
			return c.Create(t.Context(), created)
		}, notTheIdentity)
		wantRefused(t, "update", c, func(c client.Client) error {
			return c.Patch(t.Context(), v.DeepCopy(), mergePatch(specPatch))
		}, notTheIdentity)
		wantRefused(t, "relabel", c, func(c client.Client) error {
			return c.Patch(t.Context(), v.DeepCopy(), labelPatch("null"))
		}, notTheIdentity)
		wantRefused(t, "status", c, func(c client.Client) error {
			return c.Status().Patch(t.Context(), v.DeepCopy(), mergePatch(statusPatch))
		}, "may not write this status")
	}

	t.Run("namespace controller", func(t *testing.T) {
		v := newVLAN(t)
		otherWrites(t, namespaceController, v)
		wantRefused(t, "adding a finalizer", namespaceController, func(c client.Client) error {
			return c.Patch(t.Context(), v.DeepCopy(), mergePatch(hold))
		}, notTheIdentity)
		wantAllowed(t, "delete", namespaceController.DeleteAllOf(t.Context(), &cometv1alpha1.VLAN{}, client.InNamespace(testNamespace)))
		gone(t, v)
	})
	t.Run("namespace controller, finalizers", func(t *testing.T) {
		v := newVLAN(t)
		wantAllowed(t, "delete by the owner", owner.Delete(t.Context(), v.DeepCopy(), client.PropagationPolicy(foreground)))
		wantRefused(t, "removing the finalizer", namespaceController, func(c client.Client) error {
			return c.Patch(t.Context(), v.DeepCopy(), mergePatch(noFinalizers))
		}, notTheIdentity)
		wantAllowed(t, "removing the finalizer by the owner", owner.Patch(t.Context(), v.DeepCopy(), mergePatch(noFinalizers)))
	})
	t.Run("garbage collector, object in use", func(t *testing.T) {
		v := newVLAN(t)
		otherWrites(t, garbageCollector, v)
		wantRefused(t, "adding a finalizer", garbageCollector, func(c client.Client) error {
			return c.Patch(t.Context(), v.DeepCopy(), mergePatch(hold))
		}, notTheIdentity)
		wantRefused(t, "delete", garbageCollector, func(c client.Client) error {
			return c.Delete(t.Context(), v.DeepCopy())
		}, notTheIdentity)
		// The finalizer alone does not make the object one being deleted.
		wantAllowed(t, "finalizers by the owner", owner.Patch(t.Context(), v.DeepCopy(), mergePatch(holdAndDelete)))
		wantRefused(t, "removing its finalizer", garbageCollector, func(c client.Client) error {
			return c.Patch(t.Context(), v.DeepCopy(), mergePatch(hold))
		}, notTheIdentity)
		wantAllowed(t, "no finalizers by the owner", owner.Patch(t.Context(), v.DeepCopy(), mergePatch(noFinalizers)))
	})
	for _, policy := range []metav1.DeletionPropagation{foreground, orphan} {
		t.Run("garbage collector, "+string(policy)+" delete", func(t *testing.T) {
			v := newVLAN(t)
			wantAllowed(t, "delete by the owner", owner.Delete(t.Context(), v.DeepCopy(), client.PropagationPolicy(policy)))
			otherWrites(t, garbageCollector, v)
			wantRefused(t, "removing the finalizer by another writer", env.clients[cometAgent], func(c client.Client) error {
				return c.Patch(t.Context(), v.DeepCopy(), mergePatch(noFinalizers))
			}, notTheIdentity)
			wantAllowed(t, "removing the finalizer", garbageCollector.Patch(t.Context(), v.DeepCopy(), mergePatch(noFinalizers)))
			gone(t, v)
		})
	}
	t.Run("garbage collector, another finalizer", func(t *testing.T) {
		v := newVLAN(t)
		wantAllowed(t, "finalizers by the owner", owner.Patch(t.Context(), v.DeepCopy(), mergePatch(hold)))
		wantAllowed(t, "delete by the owner", owner.Delete(t.Context(), v.DeepCopy(), client.PropagationPolicy(foreground)))
		wantRefused(t, "removing every finalizer", garbageCollector, func(c client.Client) error {
			return c.Patch(t.Context(), v.DeepCopy(), mergePatch(noFinalizers))
		}, notTheIdentity)
		wantRefused(t, "changing more than finalizers", garbageCollector, func(c client.Client) error {
			return c.Patch(t.Context(), v.DeepCopy(), mergePatch(finalizerAndTag))
		}, notTheIdentity)
		wantAllowed(t, "removing its own finalizer", garbageCollector.Patch(t.Context(), v.DeepCopy(), mergePatch(hold)))
		wantRefused(t, "removing the last finalizer", garbageCollector, func(c client.Client) error {
			return c.Patch(t.Context(), v.DeepCopy(), mergePatch(noFinalizers))
		}, notTheIdentity)
		wantAllowed(t, "removing the last finalizer by the owner", owner.Patch(t.Context(), v.DeepCopy(), mergePatch(noFinalizers)))
		gone(t, v)
	})
	t.Run("namespace deletion", func(t *testing.T) {
		v := newVLAN(t)
		// The API server refuses creates in the namespace from here on, so this
		// is the last case.
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}}
		wantAllowed(t, "delete the namespace", env.Client.Delete(t.Context(), ns))
		wantAllowed(t, "empty the namespace", namespaceController.DeleteAllOf(t.Context(), &cometv1alpha1.VLAN{}, client.InNamespace(testNamespace)))
		gone(t, v)
	})
}
