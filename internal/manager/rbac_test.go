// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package manager

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
)

// role is a generated Role or ClusterRole. A ClusterRole has no namespace.
type role struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"metadata"`
	Rules []rbacv1.PolicyRule `json:"rules"`
}

var root = filepath.Join("..", "..")

// readRoles reads the roles `task generate` wrote to a file in config/rbac.
// It fails unless each is called name and has rules, so that a test on what a
// role does not grant cannot pass because the file is missing or empty.
func readRoles(t *testing.T, file, name string) []role {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "config", "rbac", file))
	if err != nil {
		t.Fatal(err)
	}
	roles, err := parseRoles(data, name)
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}

	return roles
}

func parseRoles(data []byte, name string) ([]role, error) {
	var roles []role
	decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		var r role
		err := decoder.Decode(&r)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if r.Kind == "" && len(r.Rules) == 0 {
			continue // an empty document
		}
		if (r.Kind != "ClusterRole" && r.Kind != "Role") || r.Metadata.Name != name || len(r.Rules) == 0 {
			return nil, errors.New("want only roles called " + name + ", each with rules")
		}
		roles = append(roles, r)
	}
	if len(roles) == 0 {
		return nil, errors.New("no roles")
	}

	return roles, nil
}

func grantsSecrets(rule rbacv1.PolicyRule) bool {
	group := slices.Contains(rule.APIGroups, "") || slices.Contains(rule.APIGroups, "*")

	return group && slices.ContainsFunc(rule.Resources, func(r string) bool {
		return r == "*" || r == "secrets" || strings.HasPrefix(r, "secrets/")
	})
}

func TestControllerRoleHasNoSecrets(t *testing.T) {
	for _, r := range readRoles(t, "role.yaml", "comet-controller") {
		for _, rule := range r.Rules {
			if grantsSecrets(rule) {
				t.Errorf("%s %s grants access to Secrets: %+v", r.Kind, r.Metadata.Name, rule)
			}
		}
	}
}

// The agent's journal is bound to a deployment's UID, so the controller creates
// and changes deployments but must not delete one.
func TestControllerRoleNeverDeletesDeployments(t *testing.T) {
	var verbs []string
	for _, r := range readRoles(t, "role.yaml", "comet-controller") {
		for _, rule := range r.Rules {
			if slices.Contains(rule.Resources, "configdeployments") || slices.Contains(rule.Resources, "*") {
				verbs = append(verbs, rule.Verbs...)
			}
		}
	}
	slices.Sort(verbs)
	if want := []string{"create", "get", "list", "patch", "watch"}; !slices.Equal(verbs, want) {
		t.Errorf("the controller may %v deployments, want %v", verbs, want)
	}
}

// Releases are written by the deployment repo; the controller only reports on
// them. It takes a lease, because it does not start without leader election.
func TestControllerRoleForReleases(t *testing.T) {
	for resource, want := range map[string][]string{
		"leases":                       {"create", "get", "update"},
		"releaseauthorizations":        {"get", "list", "watch"},
		"releaseauthorizations/status": {"get", "patch"},
		"rolloutpolicies":              {"get", "list", "watch"},
	} {
		var verbs []string
		for _, r := range readRoles(t, "role.yaml", "comet-controller") {
			for _, rule := range r.Rules {
				if slices.Contains(rule.Resources, resource) || slices.Contains(rule.Resources, "*") {
					verbs = append(verbs, rule.Verbs...)
				}
			}
		}
		slices.Sort(verbs)
		if !slices.Equal(verbs, want) {
			t.Errorf("the controller may %v %s, want %v", verbs, resource, want)
		}
	}
}

// The agent reads Secrets, in the installation's namespace only.
func TestAgentRoleReadsSecretsInOneNamespace(t *testing.T) {
	found := false
	for _, r := range readRoles(t, "agent_role.yaml", "comet-agent") {
		for _, rule := range r.Rules {
			if !grantsSecrets(rule) {
				continue
			}
			found = true
			if r.Kind != "Role" || r.Metadata.Namespace != "comet-system" {
				t.Errorf("%s in namespace %q grants access to Secrets, want a Role in comet-system", r.Kind, r.Metadata.Namespace)
			}
			for _, verb := range rule.Verbs {
				if !slices.Contains([]string{"get", "list", "watch"}, verb) {
					t.Errorf("the agent may %s Secrets, want read access only", verb)
				}
			}
		}
	}
	if !found {
		t.Error("the agent's role does not grant access to Secrets")
	}
}

func TestParseRolesRefusesNoRules(t *testing.T) {
	for name, data := range map[string]string{
		"empty":        "",
		"only markers": "---\n---\n",
		"no rules":     "kind: ClusterRole\nmetadata: {name: comet-controller}\n",
		"another name": "kind: ClusterRole\nmetadata: {name: comet}\nrules: [{verbs: [get]}]\n",
	} {
		t.Run(name, func(t *testing.T) {
			if roles, err := parseRoles([]byte(data), "comet-controller"); err == nil {
				t.Errorf("roles = %+v, want an error", roles)
			}
		})
	}
}

// `task generate` reads RBAC markers under three packages. One anywhere else
// would be dropped without a word.
func TestRBACMarkerPlacement(t *testing.T) {
	marker := "+kubebuilder:" + "rbac:"
	found := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != root && (strings.HasPrefix(name, ".") || name == "bin") {
				return filepath.SkipDir
			}

			return nil
		}
		if filepath.Ext(path) != ".go" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil || !bytes.Contains(data, []byte(marker)) {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		for _, dir := range []string{"internal/controller", "internal/agent", "internal/galactic"} {
			if strings.HasPrefix(filepath.ToSlash(rel), dir+"/") {
				found[dir] = true

				return nil
			}
		}
		t.Errorf("%s has an RBAC marker that no role is generated from", rel)

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 3 {
		t.Errorf("RBAC markers found under %v, want all three component packages", found)
	}
}
