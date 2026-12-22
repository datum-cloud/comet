// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// The writer webhook matches every resource and subresource in the group, so
// a kind or subresource added later is refused until writersByKind covers it.
//
// +kubebuilder:webhook:path=/validate-comet-datumapis-com-writer,mutating=false,failurePolicy=fail,sideEffects=None,groups=comet.datumapis.com,resources="*/*",verbs=create;update;delete,versions="*",name=writer.comet.datumapis.com,admissionReviewVersions=v1

// writerWebhookPath serves every kind in the group.
const writerWebhookPath = "/validate-comet-datumapis-com-writer"

// writerValidator refuses a write to a comet object by any identity but the
// one its managed-by label names, or for status, the ones its kind names. It
// also refuses to delete a release that is under way. It makes no API calls.
type writerValidator struct {
	config *Config
}

func (v *writerValidator) Handle(_ context.Context, req admission.Request) admission.Response {
	var before, after unstructured.Unstructured
	for _, o := range []struct {
		raw  []byte
		into *unstructured.Unstructured
	}{{req.OldObject.Raw, &before}, {req.Object.Raw, &after}} {
		if len(o.raw) == 0 {
			continue
		}
		if err := o.into.UnmarshalJSON(o.raw); err != nil {
			return admission.Errored(http.StatusBadRequest, err)
		}
	}
	if err := v.check(&req.AdmissionRequest, &before, &after); err != nil {
		return admission.Denied(err.Error())
	}

	return admission.Allowed("")
}

// check returns why the request is refused, or nil. before is empty on a
// create, and after on a delete.
func (v *writerValidator) check(req *admissionv1.AdmissionRequest, before, after *unstructured.Unstructured) error {
	writers, ok := writersByKind[req.Kind.Kind]
	if !ok {
		return fmt.Errorf("%s has no known writer", req.Kind.Kind)
	}
	if v.finishesDeletion(req, before, after) {
		return nil
	}
	// A delete is allowed elsewhere, so that an owner can remove an object
	// that is in the wrong place.
	if req.Operation != admissionv1.Delete && req.Namespace != v.config.InstallationNamespace {
		return fmt.Errorf("comet objects belong in namespace %s, not %s", v.config.InstallationNamespace, req.Namespace)
	}

	username := req.UserInfo.Username
	switch req.SubResource {
	case "":
	case "status":
		return v.checkStatus(req.Kind.Kind, writers, username, before, after)
	default:
		return fmt.Errorf("%s/%s has no known writer", req.Kind.Kind, req.SubResource)
	}

	stored := before
	if req.Operation == admissionv1.Create {
		stored = after
	}
	owner := stored.GetLabels()[cometv1alpha1.ManagedByLabel]
	if !slices.Contains(writers.object, owner) {
		return fmt.Errorf("label %s is %q, and the writer of a %s is %s",
			cometv1alpha1.ManagedByLabel, owner, req.Kind.Kind, strings.Join(writers.object, " or "))
	}
	if err := v.checkIdentity(owner, username); err != nil {
		return err
	}
	if req.Operation != admissionv1.Delete && req.Kind.Kind == "NetworkElement" && owner == fleetSync {
		if err := v.checkSyncSpec(after); err != nil {
			return err
		}
	}
	if req.Operation == admissionv1.Update {
		if label := after.GetLabels()[cometv1alpha1.ManagedByLabel]; label != owner {
			return fmt.Errorf("label %s cannot change from %q to %q", cometv1alpha1.ManagedByLabel, owner, label)
		}
	}
	if req.Operation == admissionv1.Delete && req.Kind.Kind == "ReleaseAuthorization" {
		return checkReleaseDelete(before)
	}

	return nil
}

// checkReleaseDelete refuses to delete a release that has started and is still
// outstanding. The agent accepts no promotion whose authorization is gone, so a
// release deleted partway could be neither finished nor undone.
func checkReleaseDelete(stored *unstructured.Unstructured) error {
	var release cometv1alpha1.ReleaseAuthorization
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(stored.Object, &release); err != nil {
		return fmt.Errorf("decode release authorization: %w", err)
	}
	if !started(&release) || !release.Outstanding() {
		return nil
	}

	return fmt.Errorf("release authorization %s is %s; it can be deleted once it is Completed, or Failed with recoveryVerified", release.Name, release.Status.Phase)
}

// checkIdentity refuses a username that is not the identity of owner.
func (v *writerValidator) checkIdentity(owner, username string) error {
	identity, ok := v.config.WriterIdentities[owner]
	if !ok {
		return fmt.Errorf("writer %s is not configured", owner)
	}
	if username != identity {
		return fmt.Errorf("%s is not the identity of writer %s", username, owner)
	}

	return nil
}

// checkStatus refuses a status write by an identity the kind does not name.
// The API server keeps the stored spec and labels on such a write.
func (v *writerValidator) checkStatus(kind string, writers kindWriters, username string, before, after *unstructured.Unstructured) error {
	allowed := slices.Clone(writers.status)
	if owner := before.GetLabels()[cometv1alpha1.ManagedByLabel]; slices.Contains(writers.ownStatus, owner) {
		allowed = append(allowed, owner)
	}
	if slices.ContainsFunc(allowed, func(writer string) bool { return v.checkIdentity(writer, username) == nil }) {
		// Every writer has its own username, so the sync is the only writer
		// of a NetworkElement's status that this limit applies to.
		if kind == "NetworkElement" && v.checkIdentity(fleetSync, username) == nil {
			return checkSyncStatus(before, after)
		}
		if kind == "ConfigDeployment" {
			return checkDeploymentStatus(v.checkIdentity(cometController, username) == nil, before, after)
		}

		return nil
	}

	return fmt.Errorf("%s may not write this status; its writers are: %s", username, strings.Join(allowed, ", "))
}

// checkDeploymentStatus splits a ConfigDeployment's status between its two
// writers: the controller may change only status.driftRestore, its record of
// the drift restores it promoted, and the agent everything else.
func checkDeploymentStatus(controller bool, before, after *unstructured.Unstructured) error {
	record := func(o *unstructured.Unstructured) any {
		value, _, _ := unstructured.NestedFieldNoCopy(o.Object, "status", "driftRestore")

		return value
	}
	rest := func(o *unstructured.Unstructured) map[string]any {
		status, _, _ := unstructured.NestedMap(o.Object, "status")
		if status == nil {
			status = map[string]any{}
		}
		delete(status, "driftRestore")

		return status
	}
	switch {
	case controller && !reflect.DeepEqual(rest(before), rest(after)):
		return errors.New("the comet-controller writer may change only status.driftRestore")
	case !controller && !reflect.DeepEqual(record(before), record(after)):
		return errors.New("only the comet-controller writer may change status.driftRestore")
	}

	return nil
}

// checkSyncSpec refuses a NetworkElement written by the Fleet sync that sets
// spec.reach or names a site other than the one this cluster serves. Every
// other spec field is the sync's own.
func (v *writerValidator) checkSyncSpec(element *unstructured.Unstructured) error {
	if _, set, _ := unstructured.NestedFieldNoCopy(element.Object, "spec", "reach"); set {
		return errors.New("the fleet-sync writer may not set spec.reach")
	}
	if site, _, _ := unstructured.NestedString(element.Object, "spec", "site"); site != v.config.Site {
		return fmt.Errorf("spec.site is %q, and the fleet-sync writer may write only site %q", site, v.config.Site)
	}

	return nil
}

// checkSyncStatus refuses a status write by the Fleet sync that changes
// anything but the InventorySynced condition, status.inventorySyncedTime and
// status.networkPorts.
func checkSyncStatus(before, after *unstructured.Unstructured) error {
	if !reflect.DeepEqual(withoutSyncStatus(before), withoutSyncStatus(after)) {
		return fmt.Errorf("the fleet-sync writer may change only the %s condition, status.inventorySyncedTime and status.networkPorts",
			cometv1alpha1.NetworkElementInventorySynced)
	}

	return nil
}

// withoutSyncStatus returns the object's status without what the Fleet sync
// owns, with an empty list or map the same as an absent one.
func withoutSyncStatus(o *unstructured.Unstructured) map[string]any {
	status, _, _ := unstructured.NestedMap(o.Object, "status")
	if status == nil {
		status = map[string]any{}
	}
	delete(status, "inventorySyncedTime")
	delete(status, "networkPorts")
	conditions, _, _ := unstructured.NestedSlice(status, "conditions")
	conditions = slices.DeleteFunc(conditions, func(c any) bool {
		m, ok := c.(map[string]any)

		return ok && m["type"] == cometv1alpha1.NetworkElementInventorySynced
	})
	if len(conditions) == 0 {
		delete(status, "conditions")
	} else {
		status["conditions"] = conditions
	}

	return status
}

// finishesDeletion reports whether the request is one of the two that
// Kubernetes makes to finish a deletion, and that no writer can make for it:
// emptying a namespace that is being deleted, and ending a foreground or
// orphan delete.
func (v *writerValidator) finishesDeletion(req *admissionv1.AdmissionRequest, before, after *unstructured.Unstructured) bool {
	if req.SubResource != "" {
		return false
	}
	switch username := req.UserInfo.Username; req.Operation {
	case admissionv1.Delete:
		return username == v.config.NamespaceController
	case admissionv1.Update:
		return username == v.config.GarbageCollector && onlyRemovesDeletionFinalizers(before, after)
	default:
		return false
	}
}

// onlyRemovesDeletionFinalizers reports whether after is before, an object
// being deleted, without one or both of the garbage collector's finalizers.
func onlyRemovesDeletionFinalizers(before, after *unstructured.Unstructured) bool {
	if before.GetDeletionTimestamp() == nil {
		return false
	}
	var kept []string
	for _, f := range before.GetFinalizers() {
		removable := f == metav1.FinalizerDeleteDependents || f == metav1.FinalizerOrphanDependents
		if !removable || slices.Contains(after.GetFinalizers(), f) {
			kept = append(kept, f)
		}
	}
	if len(kept) == len(before.GetFinalizers()) || !slices.Equal(kept, after.GetFinalizers()) {
		return false
	}

	// The API server records the write itself in managedFields.
	rest := func(o *unstructured.Unstructured) map[string]any {
		o = o.DeepCopy()
		o.SetFinalizers(nil)
		o.SetManagedFields(nil)

		return o.Object
	}

	return reflect.DeepEqual(rest(before), rest(after))
}
