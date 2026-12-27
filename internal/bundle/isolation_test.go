// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package bundle

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
)

const (
	agentName          = "comet-agent"
	centralCredentials = "comet-inventory-fleet-credentials"
)

type account struct{ namespace, name string }

func agentAccounts(t *testing.T, b rendered) []account {
	t.Helper()
	var out []account
	for _, d := range all[appsv1.Deployment](t, b, "Deployment") {
		if d.Spec.Template.Labels["app.kubernetes.io/component"] == "agent" {
			out = append(out, account{d.Namespace, d.Spec.Template.Spec.ServiceAccountName})
		}
	}
	return out
}

func mountedSecrets(spec corev1.PodSpec) []string {
	var out []string
	for _, v := range spec.Volumes {
		if v.Secret != nil {
			out = append(out, v.Secret.SecretName)
		}
		if v.Projected != nil {
			for _, s := range v.Projected.Sources {
				if s.Secret != nil {
					out = append(out, s.Secret.Name)
				}
			}
		}
	}
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		for _, e := range c.EnvFrom {
			if e.SecretRef != nil {
				out = append(out, e.SecretRef.Name)
			}
		}
		for _, e := range c.Env {
			if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
				out = append(out, e.ValueFrom.SecretKeyRef.Name)
			}
		}
	}
	return out
}

func matchesAccount(s rbacv1.Subject, a account) bool {
	switch s.Kind {
	case rbacv1.ServiceAccountKind:
		return s.Namespace == a.namespace && s.Name == a.name
	case rbacv1.UserKind:
		return s.Name == "*" || s.Name == "system:serviceaccount:"+a.namespace+":"+a.name
	case rbacv1.GroupKind:
		return slices.Contains([]string{"*", "system:authenticated", "system:serviceaccounts", "system:serviceaccounts:" + a.namespace}, s.Name)
	}
	return false
}

func rulesFor(t *testing.T, b rendered, a account, target string) (out []rbacv1.PolicyRule, aggregated []string) {
	t.Helper()
	add := func(ref rbacv1.RoleRef, roleNamespace string) {
		if ref.Kind == "ClusterRole" {
			role := get[rbacv1.ClusterRole](t, b, "ClusterRole", ref.Name)
			if role.AggregationRule != nil {
				aggregated = append(aggregated, role.Name)
			}
			out = append(out, role.Rules...)
			return
		}
		for _, r := range all[rbacv1.Role](t, b, "Role") {
			if r.Namespace == roleNamespace && r.Name == ref.Name {
				out = append(out, r.Rules...)
				return
			}
		}
		t.Fatalf("no Role %s/%s in the rendered layout", roleNamespace, ref.Name)
	}
	bound := func(subjects []rbacv1.Subject) bool {
		return slices.ContainsFunc(subjects, func(s rbacv1.Subject) bool { return matchesAccount(s, a) })
	}
	for _, crb := range all[rbacv1.ClusterRoleBinding](t, b, "ClusterRoleBinding") {
		if bound(crb.Subjects) {
			add(crb.RoleRef, "")
		}
	}
	for _, rb := range all[rbacv1.RoleBinding](t, b, "RoleBinding") {
		if rb.Namespace == target && bound(rb.Subjects) {
			add(rb.RoleRef, rb.Namespace)
		}
	}
	return out, aggregated
}

func exposes(r rbacv1.PolicyRule, secret string) string {
	in := func(have []string, want ...string) bool {
		return slices.Contains(have, "*") || slices.ContainsFunc(want, func(w string) bool { return slices.Contains(have, w) })
	}
	core := in(r.APIGroups, "")
	named := len(r.ResourceNames) == 0 || slices.Contains(r.ResourceNames, secret)
	switch {
	case core && in(r.Resources, "secrets") && in(r.Verbs, "get", "list", "watch") && named:
		return "reads the Secret"
	case core && in(r.Resources, "pods", "replicationcontrollers", "podtemplates") && in(r.Verbs, "create", "update", "patch"),
		in(r.APIGroups, "apps", "batch") && in(r.Resources, "deployments", "statefulsets", "daemonsets", "replicasets", "jobs", "cronjobs") && in(r.Verbs, "create", "update", "patch"):
		return "runs pods that can mount the Secret"
	case core && in(r.Resources, "pods/exec", "pods/attach", "pods/portforward", "pods/proxy", "pods/ephemeralcontainers", "nodes/proxy"):
		return "enters pods that mount the Secret"
	case core && in(r.Resources, "serviceaccounts/token") && in(r.Verbs, "create"):
		return "issues tokens for other accounts"
	case core && in(r.Resources, "users", "groups", "serviceaccounts") && in(r.Verbs, "impersonate"):
		return "impersonates other accounts"
	case in(r.APIGroups, "rbac.authorization.k8s.io") && in(r.Verbs, "create", "update", "patch", "bind", "escalate"):
		return "changes its own access"
	}
	return ""
}

func agentAccess(t *testing.T, b rendered) []string {
	t.Helper()
	var holders []appsv1.Deployment
	for _, d := range all[appsv1.Deployment](t, b, "Deployment") {
		if slices.Contains(mountedSecrets(d.Spec.Template.Spec), centralCredentials) {
			holders = append(holders, d)
		}
	}
	if len(holders) == 0 {
		t.Fatalf("no Deployment mounts %s", centralCredentials)
	}
	agents := agentAccounts(t, b)
	if len(agents) == 0 {
		t.Fatal("the layout has no agent")
	}
	var found []string
	for _, holder := range holders {
		for _, a := range agents {
			if holder.Spec.Template.Labels["app.kubernetes.io/component"] == "agent" {
				found = append(found, "the agent mounts the Secret")
			}
			if (account{holder.Namespace, holder.Spec.Template.Spec.ServiceAccountName}) == a {
				found = append(found, "the agent and "+holder.Name+" share a service account")
			}
			rules, aggregated := rulesFor(t, b, a, holder.Namespace)
			for _, name := range aggregated {
				found = append(found, a.namespace+"/"+a.name+" is bound to the aggregated ClusterRole "+name+", whose rules the render does not show")
			}
			for _, r := range rules {
				if how := exposes(r, centralCredentials); how != "" {
					found = append(found, a.namespace+"/"+a.name+" in "+holder.Namespace+": "+how)
				}
			}
		}
	}
	return found
}

func TestAgentCannotReachTheCentralCredentials(t *testing.T) {
	for name, layout := range map[string]struct {
		components []string
		resources  []string
	}{
		"central and site":                 {components: []string{"fleet-sync-site"}},
		"central beside a plain core":      {},
		"central and site with Galactic":   {components: []string{"galactic", "fleet-sync-site"}},
		"central and site with monitoring": {components: []string{"fleet-sync-site"}, resources: []string{"monitoring", "monitoring/fleet-sync"}},
	} {
		t.Run(name, func(t *testing.T) {
			b := append(renderWith(t, layout.components...), render(t, "fleet-sync")...)
			for _, dir := range layout.resources {
				b = append(b, render(t, dir)...)
			}
			for _, found := range agentAccess(t, b) {
				t.Error(found)
			}
		})
	}
}

func TestCentralPartHasItsOwnNamespace(t *testing.T) {
	for _, dir := range []string{"fleet-sync", "monitoring/fleet-sync"} {
		for _, u := range render(t, dir) {
			if u.GetKind() == "Namespace" {
				if u.GetName() != centralNamespace {
					t.Errorf("config/%s creates the namespace %s, want %s", dir, u.GetName(), centralNamespace)
				}
				continue
			}
			if u.GetNamespace() != centralNamespace {
				t.Errorf("config/%s renders %s %s in %q, want %s", dir, u.GetKind(), u.GetName(), u.GetNamespace(), centralNamespace)
			}
		}
	}
	get[corev1.Namespace](t, render(t, "fleet-sync"), "Namespace", centralNamespace)
	for _, components := range [][]string{nil, {"fleet-sync-site"}, {"galactic", "fleet-sync-site"}} {
		for _, u := range renderWith(t, components...) {
			if u.GetNamespace() == centralNamespace || u.GetName() == centralNamespace {
				t.Errorf("the core with %v renders %s %s in %s", components, u.GetKind(), u.GetName(), centralNamespace)
			}
		}
	}
}

func TestExposes(t *testing.T) {
	rule := func(group, resource, verb string, names ...string) rbacv1.PolicyRule {
		return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: []string{resource}, Verbs: []string{verb}, ResourceNames: names}
	}
	for name, tc := range map[string]struct {
		rule rbacv1.PolicyRule
		want bool
	}{
		"get":                  {rule("", "secrets", "get"), true},
		"list":                 {rule("", "secrets", "list"), true},
		"watch":                {rule("", "secrets", "watch"), true},
		"wildcards":            {rule("*", "*", "*"), true},
		"named":                {rule("", "secrets", "get", centralCredentials), true},
		"another name":         {rule("", "secrets", "get", "element"), false},
		"create a pod":         {rule("", "pods", "create"), true},
		"patch a Deployment":   {rule("apps", "deployments", "patch"), true},
		"create a Job":         {rule("batch", "jobs", "create"), true},
		"exec":                 {rule("", "pods/exec", "create"), true},
		"request a token":      {rule("", "serviceaccounts/token", "create"), true},
		"impersonate":          {rule("", "serviceaccounts", "impersonate"), true},
		"bind a role":          {rule("rbac.authorization.k8s.io", "rolebindings", "create"), true},
		"take a lease":         {rule("coordination.k8s.io", "leases", "update"), false},
		"read pods":            {rule("", "pods", "list"), false},
		"read comet's objects": {rule("comet.datumapis.com", "networkelements", "list"), false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := exposes(tc.rule, centralCredentials); (got != "") != tc.want {
				t.Errorf("exposes = %q, want a finding = %t", got, tc.want)
			}
		})
	}
}

func TestAgentAccessFollowsEveryBinding(t *testing.T) {
	const wide = `
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: wide}
rules:
- {apiGroups: [""], resources: [secrets], verbs: [list]}
`
	for name, extra := range map[string]string{
		"a RoleBinding in the central namespace": wide + `---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: wide, namespace: ` + centralNamespace + `}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: wide}
subjects:
- {kind: ServiceAccount, name: ` + agentName + `, namespace: ` + namespace + `}
`,
		"a ClusterRoleBinding to the namespace's accounts": wide + `---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: wide}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: wide}
subjects:
- {apiGroup: rbac.authorization.k8s.io, kind: Group, name: "system:serviceaccounts:` + namespace + `"}
`,
		"a binding to an aggregated ClusterRole": `
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: aggregated}
aggregationRule:
  clusterRoleSelectors:
  - matchLabels: {example.com/aggregate: "true"}
rules: []
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: aggregated}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: aggregated}
subjects:
- {kind: ServiceAccount, name: ` + agentName + `, namespace: ` + namespace + `}
`,
	} {
		t.Run(name, func(t *testing.T) {
			b := append(renderWith(t, "fleet-sync-site"), render(t, "fleet-sync")...)
			b = append(b, decode(t, name, strings.TrimSpace(extra))...)
			if len(agentAccess(t, b)) == 0 {
				t.Error("the added binding is not reported")
			}
		})
	}
}

func TestANamespaceOverrideJoinsTheCentralPartToTheAgent(t *testing.T) {
	for _, tc := range []struct {
		override string
		joined   bool
	}{{"", false}, {namespace, true}} {
		t.Run("override "+tc.override, func(t *testing.T) {
			central := renderOverlay(t, "fleet-sync", tc.override)
			found := agentAccess(t, append(renderWith(t, "fleet-sync-site"), central...))
			if joined := len(found) != 0; joined != tc.joined {
				t.Errorf("findings = %v, want any = %t", found, tc.joined)
			}
		})
	}
}

func renderOverlay(t *testing.T, resource, override string) rendered {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join(configDir, resource))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	rel, err := filepath.Rel(dir, abs)
	if err != nil {
		t.Fatal(err)
	}
	text := "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n- " + rel + "\n"
	if override != "" {
		text += "namespace: " + override + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "kustomization.yaml"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return build(t, resource+" in "+override, dir)
}
