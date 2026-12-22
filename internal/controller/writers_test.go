// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// designWriters reads the two writer columns of the kind table in
// docs/design.md#api, which the tests take their expectations from.
func designWriters(t *testing.T) map[string]kindWriters {
	t.Helper()
	data, err := os.ReadFile("../../docs/design.md")
	if err != nil {
		t.Fatal(err)
	}
	// | `Kind` | `short` | OpenConfig term | Group | Written by | Status written by |
	row := regexp.MustCompile("(?m)^\\| `([A-Za-z]+)` \\| `[a-z]+` \\|[^|]*\\| (?:Inventory|Intent|Rollout) \\|([^|]*)\\|([^|]*)\\|$")
	writer := regexp.MustCompile("`([a-z-]+)`( \\(own objects\\))?")
	kinds := map[string]kindWriters{}
	for _, m := range row.FindAllStringSubmatch(string(data), -1) {
		var w kindWriters
		for _, o := range writer.FindAllStringSubmatch(m[2], -1) {
			w.object = append(w.object, o[1])
		}
		for _, s := range writer.FindAllStringSubmatch(m[3], -1) {
			if s[2] == "" {
				w.status = append(w.status, s[1])
			} else {
				w.ownStatus = append(w.ownStatus, s[1])
			}
		}
		kinds[m[1]] = w
	}
	if len(kinds) != 19 {
		t.Fatalf("read %d kinds from docs/design.md, want 19", len(kinds))
	}

	return kinds
}

func TestWriterTableMatchesDesign(t *testing.T) {
	design := designWriters(t)
	for kind, want := range design {
		got := writersByKind[kind]
		if !slices.Equal(got.object, want.object) || !slices.Equal(got.status, want.status) || !slices.Equal(got.ownStatus, want.ownStatus) {
			t.Errorf("%s: writersByKind has %+v, docs/design.md has %+v", kind, got, want)
		}
	}
	for kind := range writersByKind {
		if _, ok := design[kind]; !ok {
			t.Errorf("%s is in writersByKind and not in docs/design.md", kind)
		}
	}
}

// TestWriterTableMatchesCRDs checks that every CRD has writers, and has status
// writers exactly when it has a status subresource.
func TestWriterTableMatchesCRDs(t *testing.T) {
	files, err := filepath.Glob("../../config/crd/bases/*.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != len(writersByKind) {
		t.Errorf("found %d CRDs, writersByKind has %d kinds", len(files), len(writersByKind))
	}
	for _, file := range files {
		var crd apiextensionsv1.CustomResourceDefinition
		readYAML(t, file, &crd)
		w, ok := writersByKind[crd.Spec.Names.Kind]
		if !ok {
			t.Errorf("%s has no writers", crd.Spec.Names.Kind)
		}
		for _, version := range crd.Spec.Versions {
			hasStatus := version.Subresources != nil && version.Subresources.Status != nil
			if hasStatus != (len(w.status) > 0) {
				t.Errorf("%s %s: status subresource = %t, status writers = %v", crd.Spec.Names.Kind, version.Name, hasStatus, w.status)
			}
		}
	}
}

// TestWriterWebhookMatchesTheGroup checks the generated manifest.
func TestWriterWebhookMatchesTheGroup(t *testing.T) {
	var config admissionregistrationv1.ValidatingWebhookConfiguration
	readYAML(t, "../../config/webhook/manifests.yaml", &config)
	i := slices.IndexFunc(config.Webhooks, func(w admissionregistrationv1.ValidatingWebhook) bool {
		return w.Name == "writer.comet.datumapis.com"
	})
	if i < 0 {
		t.Fatal("the writer webhook is not in config/webhook")
	}
	w := config.Webhooks[i]
	if w.FailurePolicy == nil || *w.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy = %v, want Fail", w.FailurePolicy)
	}
	if w.NamespaceSelector != nil || w.ObjectSelector != nil || len(w.MatchConditions) > 0 {
		t.Error("the webhook skips some objects")
	}
	if w.ClientConfig.Service == nil || w.ClientConfig.Service.Path == nil || *w.ClientConfig.Service.Path != writerWebhookPath {
		t.Errorf("service = %+v, want path %s", w.ClientConfig.Service, writerWebhookPath)
	}
	if len(w.Rules) != 1 {
		t.Fatalf("%d rules, want 1", len(w.Rules))
	}
	r := w.Rules[0]
	operations := []admissionregistrationv1.OperationType{"CREATE", "UPDATE", "DELETE"}
	if !slices.Equal(r.APIGroups, []string{cometv1alpha1.GroupVersion.Group}) || !slices.Equal(r.APIVersions, []string{"*"}) ||
		!slices.Equal(r.Resources, []string{"*/*"}) || !slices.Equal(r.Operations, operations) {
		t.Errorf("rule = %+v, want every resource and subresource of the group on create, update and delete", r)
	}
}

func readYAML(t *testing.T, file string, into any) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict(data, into); err != nil {
		t.Fatalf("%s: %v", file, err)
	}
}

// review is one admission request on an object with these labels.
type review struct {
	kind, subresource string
	namespace         string
	operation         admissionv1.Operation
	username          string

	// before and after are the managed-by labels, where "" is none.
	before, after string
}

func (r review) check(config *Config) error {
	object := func(label string) *unstructured.Unstructured {
		o := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"site": testSite}}}
		if label != "" {
			o.SetLabels(map[string]string{cometv1alpha1.ManagedByLabel: label})
		}

		return o
	}
	req := &admissionv1.AdmissionRequest{
		Kind:        metav1.GroupVersionKind(cometv1alpha1.GroupVersion.WithKind(r.kind)),
		SubResource: r.subresource,
		Namespace:   r.namespace,
		Operation:   r.operation,
		UserInfo:    authenticationv1.UserInfo{Username: r.username},
	}

	return (&writerValidator{config: config}).check(req, object(r.before), object(r.after))
}

// TestWriterRules checks every combination of kind, operation, label and
// identity against the design's table.
func TestWriterRules(t *testing.T) {
	config := testConfig()
	names := slices.Concat(requiredWriters, optionalWriters)
	labels := slices.Concat(names, []string{"", "someone-else"})
	for kind, writers := range designWriters(t) {
		for _, name := range slices.Concat(names, []string{stranger}) {
			for _, label := range labels {
				owns := name == label && slices.Contains(writers.object, name)
				expect := func(r review, want bool) {
					r.kind, r.namespace, r.username = kind, testNamespace, testUsername(name)
					if err := r.check(config); (err == nil) != want {
						t.Errorf("%+v: %v, want allowed = %t", r, err, want)
					}
				}
				expect(review{operation: admissionv1.Create, after: label}, owns)
				expect(review{operation: admissionv1.Delete, before: label}, owns)
				for _, after := range labels {
					expect(review{operation: admissionv1.Update, before: label, after: after}, owns && after == label)
				}
				expect(review{operation: admissionv1.Update, subresource: "status", before: label, after: label},
					slices.Contains(writers.status, name) || name == label && slices.Contains(writers.ownStatus, name))
				expect(review{operation: admissionv1.Update, subresource: "scale", before: label, after: label}, false)
			}
		}
	}
}

func TestWriterRulesOutsideTheTable(t *testing.T) {
	withoutFleet := testConfig()
	delete(withoutFleet.WriterIdentities, fleetSync)
	owner := review{
		kind: "NetworkElement", namespace: testNamespace, username: testUsername(fleetSync),
		operation: admissionv1.Update, before: fleetSync, after: fleetSync,
	}
	with := func(mutate func(*review)) review {
		r := owner
		mutate(&r)

		return r
	}
	for name, tc := range map[string]struct {
		config *Config
		review review
		want   string
	}{
		"the owner": {testConfig(), owner, ""},
		"an unknown kind": {
			testConfig(), with(func(r *review) { r.kind = "ConfigFragment" }), "ConfigFragment has no known writer",
		},
		"a writer that is not configured": {withoutFleet, owner, "writer fleet-sync is not configured"},
		"status by a writer that is not configured": {
			withoutFleet, with(func(r *review) { r.subresource = "status" }), "may not write this status",
		},
		"a user with no name, for a writer that is not configured": {
			withoutFleet, with(func(r *review) { r.username = "" }), "writer fleet-sync is not configured",
		},
		"a create in another namespace": {
			testConfig(), with(func(r *review) { r.operation, r.namespace = admissionv1.Create, "other" }), "belong in namespace comet-system, not other",
		},
		"an update in another namespace": {
			testConfig(), with(func(r *review) { r.namespace = "other" }), "belong in namespace",
		},
		"a status write in another namespace": {
			testConfig(), with(func(r *review) { r.namespace, r.subresource = "other", "status" }), "belong in namespace",
		},
		"the owner's delete in another namespace": {
			testConfig(), with(func(r *review) { r.operation, r.namespace = admissionv1.Delete, "other" }), "",
		},
		"a subresource delete by the namespace controller": {
			testConfig(), with(func(r *review) {
				r.operation, r.subresource, r.username = admissionv1.Delete, "status", testConfig().NamespaceController
			}), "may not write this status",
		},
		"another writer's delete in another namespace": {
			testConfig(), with(func(r *review) {
				r.operation, r.namespace, r.username = admissionv1.Delete, "other", testUsername(deploymentRepo)
			}), "is not the identity of writer fleet-sync",
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := tc.review.check(tc.config)
			if tc.want == "" {
				if err != nil {
					t.Errorf("refused: %v", err)
				}

				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want one with %q", err, tc.want)
			}
		})
	}
}

// TestSetupChecksTheConfig needs no manager, because the check comes first.
func TestSetupChecksTheConfig(t *testing.T) {
	if err := Setup(nil, &Config{}); err == nil || !strings.Contains(err.Error(), "writer comet-agent has no identity") {
		t.Errorf("error = %v, want the missing writers", err)
	}
}

func TestConfigFlags(t *testing.T) {
	identity := func(value, username string) string { return "--writer-identity=" + value + "=" + username }
	required := []string{
		identity(deploymentRepo, "system:serviceaccount:flux-system:apply"),
		identity(cometController, "system:serviceaccount:comet-system:comet-controller"),
		identity(cometAgent, "system:serviceaccount:comet-system:comet-agent"),
	}
	site := "--site=site-a"
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"the required writers": {required, ""},
		"a username with an equals sign": {
			append(slices.Clone(required), identity(fleetSync, "CN=fleet-sync"), site), "",
		},
		"the sync's identity and a site": {
			append(slices.Clone(required), identity(fleetSync, "system:serviceaccount:comet-system:fleet-sync"), site), "",
		},
		"a site without the sync": {append(slices.Clone(required), site), ""},
		"the sync's identity and no site": {
			append(slices.Clone(required), identity(fleetSync, "system:serviceaccount:comet-system:fleet-sync")), "writer fleet-sync is set and --site is not",
		},
		"one user for both Kubernetes controllers": {
			append(slices.Clone(required), "--namespace-controller-username=system:kube-controller-manager", "--garbage-collector-username=system:kube-controller-manager"), "",
		},
		"no writers":              {nil, "writer deployment-repo has no identity\nwriter comet-controller has no identity\nwriter comet-agent has no identity"},
		"no username":             {append(slices.Clone(required), "--writer-identity=fleet-sync"), "want value=username"},
		"an empty username":       {append(slices.Clone(required), identity(fleetSync, ""), site), `writer fleet-sync: username "" is empty`},
		"a padded username":       {append(slices.Clone(required), identity(fleetSync, " sync"), site), "has space around it"},
		"an unknown writer":       {append(slices.Clone(required), identity("someone", "x")), `unknown writer "someone"`},
		"a writer set twice":      {append(slices.Clone(required), identity(cometAgent, "x")), "writer comet-agent is set twice"},
		"a malformed account":     {append(slices.Clone(required), identity(fleetSync, "system:serviceaccount:sync"), site), "is not system:serviceaccount:<namespace>:<name>"},
		"a username used twice":   {append(slices.Clone(required), identity(fleetSync, "system:serviceaccount:comet-system:comet-agent"), site), "is also writer comet-agent"},
		"a Kubernetes identity":   {append(slices.Clone(required), identity(fleetSync, "system:serviceaccount:kube-system:generic-garbage-collector"), site), "is also the garbage collector"},
		"no namespace":            {append(slices.Clone(required), "--installation-namespace="), "the installation namespace is empty"},
		"no namespace controller": {append(slices.Clone(required), "--namespace-controller-username="), `the namespace controller: username "" is empty`},
		"no stuck threshold":      {append(slices.Clone(required), "--stuck-target-after=0s"), "--stuck-target-after 0s is not positive"},
	} {
		t.Run(name, func(t *testing.T) {
			var config Config
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			config.BindFlags(fs)
			err := fs.Parse(tc.args)
			if err == nil {
				err = config.validate()
			}
			if tc.want == "" {
				if err != nil {
					t.Errorf("refused: %v", err)
				}

				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want one with %q", err, tc.want)
			}
		})
	}
	var config Config
	config.BindFlags(flag.NewFlagSet("test", flag.ContinueOnError))
	if config.InstallationNamespace != "comet-system" {
		t.Errorf("the installation namespace defaults to %q, want comet-system", config.InstallationNamespace)
	}
	if config.StuckTargetAfter != 10*time.Minute {
		t.Errorf("the stuck target threshold defaults to %s, want 10m", config.StuckTargetAfter)
	}
}

func TestCheckSyncStatus(t *testing.T) {
	element := func(status map[string]any) *unstructured.Unstructured {
		o := &unstructured.Unstructured{Object: map[string]any{}}
		if status != nil {
			o.Object["status"] = status
		}

		return o
	}
	synced := map[string]any{
		"inventorySyncedTime": "2026-01-01T00:00:00Z",
		"conditions":          []any{map[string]any{"type": "InventorySynced", "status": "True"}},
	}
	ready := map[string]any{"type": "Ready", "status": "True"}
	for name, tc := range map[string]struct {
		before, after map[string]any
		refused       bool
	}{
		"the sync's fields on an element with no status": {nil, synced, false},
		"the sync's fields changed": {
			synced, map[string]any{"inventorySyncedTime": "2026-01-02T00:00:00Z", "conditions": []any{map[string]any{"type": "InventorySynced", "status": "False"}}}, false,
		},
		"the port list set": {nil, map[string]any{"networkPorts": []any{"Ethernet1", "Ethernet2"}}, false},
		"the port list set with the sync's other fields": {
			nil, map[string]any{"networkPorts": []any{"Ethernet1"}, "inventorySyncedTime": "2026-01-01T00:00:00Z", "conditions": synced["conditions"]}, false,
		},
		"the port list removed":                       {map[string]any{"networkPorts": []any{"Ethernet1"}}, nil, false},
		"the port list set with another status field": {nil, map[string]any{"networkPorts": []any{"Ethernet1"}, "observedGeneration": int64(2)}, true},
		"nothing changed":                             {nil, nil, false},
		"the sync's fields removed":                   {synced, nil, false},
		"another condition added": {
			synced, map[string]any{"inventorySyncedTime": "2026-01-01T00:00:00Z", "conditions": []any{synced["conditions"].([]any)[0], ready}}, true,
		},
		"another status field set": {nil, map[string]any{"observedGeneration": int64(2)}, true},
	} {
		t.Run(name, func(t *testing.T) {
			err := checkSyncStatus(element(tc.before), element(tc.after))
			if (err != nil) != tc.refused {
				t.Errorf("error = %v, want refused = %t", err, tc.refused)
			}
		})
	}
}
