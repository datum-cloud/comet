// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package controller

import (
	"context"
	"maps"
	"slices"
	"testing"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/testenv"
)

const (
	// testNamespace is the installation namespace.
	testNamespace = "comet-system"

	// testSite is the site the cluster serves.
	testSite = "site-a"

	// stranger is a ServiceAccount that is no writer.
	stranger = "stranger"
)

// testConfig names each writer's identity as the ServiceAccount of the same
// name in testNamespace.
func testConfig() *Config {
	c := &Config{
		InstallationNamespace: testNamespace,
		Site:                  testSite,
		WriterIdentities:      map[string]string{},
		NamespaceController:   "system:serviceaccount:kube-system:namespace-controller",
		GarbageCollector:      "system:serviceaccount:kube-system:generic-garbage-collector",
		// Short, so that the envtest cases see a target stuck.
		StuckTargetAfter: testStuckTargetAfter,
	}
	for _, writer := range slices.Concat(requiredWriters, optionalWriters) {
		c.WriterIdentities[writer] = testUsername(writer)
	}

	return c
}

func testUsername(name string) string {
	return "system:serviceaccount:" + testNamespace + ":" + name
}

// identities are clients that authenticate as each writer, and as stranger.
type identities struct {
	configs map[string]*rest.Config
	clients map[string]client.Client

	// namespaceController impersonates the Kubernetes controller, which envtest
	// does not run.
	namespaceController client.Client
}

// impersonate returns a client that acts as another user.
func impersonate(t *testing.T, env *testenv.Env, username string) client.Client {
	t.Helper()
	cfg := rest.CopyConfig(env.Config)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: username, Groups: []string{"system:serviceaccounts", "system:authenticated"}}

	return newClient(t, env, cfg)
}

// newIdentities creates testNamespace and a ServiceAccount per identity. RBAC
// allows each of them everything, so only admission can refuse a write.
func newIdentities(t *testing.T, env *testenv.Env) *identities {
	t.Helper()
	create := func(obj client.Object) {
		if err := env.Client.Create(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
	}
	create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}})
	create(&rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "test-identities"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "Group", Name: "system:serviceaccounts"}},
	})
	ids := &identities{
		configs: map[string]*rest.Config{}, clients: map[string]client.Client{},
		namespaceController: impersonate(t, env, testConfig().NamespaceController),
	}
	for _, name := range slices.Concat(requiredWriters, optionalWriters, []string{stranger}) {
		account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: testNamespace, Name: name}}
		create(account)
		token := &authenticationv1.TokenRequest{}
		if err := env.Client.SubResource("token").Create(t.Context(), account, token); err != nil {
			t.Fatal(err)
		}
		cfg := rest.AnonymousClientConfig(env.Config)
		cfg.BearerToken = token.Status.Token
		cfg.QPS = -1
		ids.configs[name] = cfg
		ids.clients[name] = newClient(t, env, cfg)
	}

	return ids
}

func newClient(t *testing.T, env *testenv.Env, cfg *rest.Config) client.Client {
	t.Helper()
	c, err := client.New(cfg, client.Options{Scheme: env.Scheme})
	if err != nil {
		t.Fatal(err)
	}

	return c
}

// deleteAll deletes every comet object in testNamespace, each as its writer. It
// removes finalizers first, since a failed test can leave one that nothing else
// would remove.
func (ids *identities) deleteAll(ctx context.Context) error {
	for _, kind := range slices.Sorted(maps.Keys(writersByKind)) {
		for _, writer := range writersByKind[kind].object {
			c := ids.clients[writer]
			namespace, labels := client.InNamespace(testNamespace), client.MatchingLabels{cometv1alpha1.ManagedByLabel: writer}
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(cometv1alpha1.GroupVersion.WithKind(kind + "List"))
			if err := c.List(ctx, list, namespace, labels); err != nil {
				return err
			}
			for i := range list.Items {
				if len(list.Items[i].GetFinalizers()) == 0 {
					continue
				}
				if err := c.Patch(ctx, &list.Items[i], mergePatch(`{"metadata":{"finalizers":null}}`)); err != nil {
					return err
				}
			}
			obj := &unstructured.Unstructured{}
			obj.SetGroupVersionKind(cometv1alpha1.GroupVersion.WithKind(kind))
			if kind == "ReleaseAuthorization" {
				// Its writer may not delete one that is under way.
				c = ids.namespaceController
			}
			if err := c.DeleteAllOf(ctx, obj, namespace, labels); err != nil {
				return err
			}
		}
	}

	return nil
}

// authoringClient labels every object it creates as the deployment repo's,
// unless the object names another writer.
type authoringClient struct{ client.Client }

func (c authoringClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	setWriter(obj, deploymentRepo)

	return c.Client.Create(ctx, obj, opts...)
}

// setOwner labels obj as writer's, and removes the reach that the Fleet sync
// may not set.
func setOwner(obj *unstructured.Unstructured, writer string) {
	setWriter(obj, writer)
	if writer == fleetSync && obj.GetKind() == "NetworkElement" {
		unstructured.RemoveNestedField(obj.Object, "spec", "reach")
	}
}

// setWriter labels obj as writer's, unless it has a writer.
func setWriter(obj client.Object, writer string) {
	labels := maps.Clone(obj.GetLabels())
	if labels == nil {
		labels = map[string]string{}
	}
	if _, ok := labels[cometv1alpha1.ManagedByLabel]; !ok {
		labels[cometv1alpha1.ManagedByLabel] = writer
	}
	obj.SetLabels(labels)
}
