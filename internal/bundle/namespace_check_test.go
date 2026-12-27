// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package bundle

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestNamespaceCheck(t *testing.T) {
	const (
		central     = "resources: [CONFIG/fleet-sync, extra.yaml]\n"
		combined    = "resources: [CONFIG/examples/overlay, CONFIG/fleet-sync, CONFIG/monitoring/fleet-sync, extra.yaml]\ncomponents: [CONFIG/fleet-sync-site, CONFIG/galactic]\n"
		site        = "resources: [CONFIG/examples/overlay, extra.yaml]\ncomponents: [CONFIG/fleet-sync-site]\n"
		secret      = "apiVersion: v1\nkind: Secret\nmetadata:\n  name: comet-inventory-fleet-credentials\n  namespace: NAMESPACE\n"
		external    = "apiVersion: external-secrets.io/v1\nkind: ExternalSecret\nmetadata:\n  name: delivery\n  namespace: NAMESPACE\nspec:\n  target:\n    name: comet-inventory-fleet-credentials\n"
		unrelated   = "apiVersion: v1\nkind: Secret\nmetadata:\n  name: element\n  namespace: NAMESPACE\n"
		generator   = "secretGenerator:\n- name: comet-inventory-fleet-credentials\n  namespace: NAMESPACE\n  literals: [fleet.kubeconfig=x]\n"
		wrongSecret = "Secret comet-inventory-fleet-credentials"
	)
	for name, tc := range map[string]struct {
		overlay, extra, namespace string
		want                      string
	}{
		"central, Secret right":                {central, secret, centralNamespace, ""},
		"central, Secret wrong":                {central, secret, namespace, wrongSecret},
		"combined, Secret right":               {combined, secret, centralNamespace, ""},
		"combined, Secret wrong":               {combined, secret, namespace, wrongSecret},
		"central, generated Secret right":      {central + generator, unrelated, centralNamespace, ""},
		"central, generated Secret wrong":      {central + generator, unrelated, namespace, wrongSecret + "-"},
		"combined, ExternalSecret right":       {combined, external, centralNamespace, ""},
		"combined, ExternalSecret wrong":       {combined, external, namespace, "ExternalSecret delivery"},
		"combined, another Secret in the core": {combined, unrelated, namespace, ""},
		"central, namespace override":          {central + "namespace: " + namespace + "\n", secret, centralNamespace, "Deployment comet-inventory-fleet"},
		"site only":                            {site, unrelated, namespace, "no object of the central Fleet sync"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			abs, err := filepath.Abs(configDir)
			if err != nil {
				t.Fatal(err)
			}
			rel, err := filepath.Rel(dir, abs)
			if err != nil {
				t.Fatal(err)
			}
			fill := strings.NewReplacer("CONFIG", rel, "NAMESPACE", tc.namespace)
			for file, text := range map[string]string{
				"kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n" + tc.overlay,
				"extra.yaml":         tc.extra,
			} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(fill.Replace(text)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			out, err := runNamespaceCheck(t, buildText(t, name, dir))
			if tc.want == "" {
				if err != nil || !strings.HasPrefix(out, "ok: ") {
					t.Errorf("the check refuses a correct render: %v\n%s", err, out)
				}
				return
			}
			if err == nil || !strings.Contains(out, tc.want) {
				t.Errorf("err = %v, output %q, want a failure that names %q", err, out, tc.want)
			}
		})
	}
	if out, err := runNamespaceCheck(t, ""); err == nil {
		t.Errorf("the check accepts an empty render: %s", out)
	}
}

func TestNamespaceCheckCoversEveryCentralObject(t *testing.T) {
	for _, dir := range []string{"fleet-sync", "monitoring/fleet-sync"} {
		text := buildText(t, dir, filepath.Join(configDir, dir))
		for _, u := range render(t, dir) {
			if u.GetKind() == "Namespace" {
				continue
			}
			for _, doc := range strings.Split(text, "\n---\n") {
				if !strings.Contains(doc, "kind: "+u.GetKind()+"\nmetadata:") {
					continue
				}
				moved := strings.Replace(doc, "\n  namespace: "+centralNamespace, "\n  namespace: "+namespace, 1)
				out, err := runNamespaceCheck(t, moved)
				if err == nil || !strings.Contains(out, u.GetKind()+" "+u.GetName()) {
					t.Errorf("config/%s: %s %s in %s passes the check: %s", dir, u.GetKind(), u.GetName(), namespace, out)
				}
			}
		}
	}
}

func runNamespaceCheck(t *testing.T, input string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "bash", filepath.Join(configDir, "fleet-sync", "check-namespace.sh"))
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	return string(out), err
}
