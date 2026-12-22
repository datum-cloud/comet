// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package releasecheck

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func load(t *testing.T) (*GoReleaser, *Workflow) {
	t.Helper()
	g, err := os.ReadFile("../../.goreleaser.yaml")
	if err != nil {
		t.Fatal(err)
	}
	r, err := os.ReadFile("../../.github/workflows/release.yaml")
	if err != nil {
		t.Fatal(err)
	}
	gr, w, err := Parse(g, r)
	if err != nil {
		t.Fatal(err)
	}
	return gr, w
}

// TestReleaseConfigCoversEveryImage fails when the committed configuration
// leaves one of the five images without a build, SBOM, signature or
// provenance attestation.
func TestReleaseConfigCoversEveryImage(t *testing.T) {
	g, w := load(t)
	if problems := Check(g, w); len(problems) > 0 {
		t.Fatalf("release configuration is incomplete:\n%s", strings.Join(problems, "\n"))
	}
}

// TestCheckFailsWhenCoverageIsMissing proves the check catches each gap, for
// each image, so it cannot pass on an empty or unparsed configuration.
func TestCheckFailsWhenCoverageIsMissing(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(g *GoReleaser, w *Workflow, image string)
		want   string
	}{
		{"no build", func(g *GoReleaser, _ *Workflow, image string) {
			g.Builds = slices.DeleteFunc(g.Builds, func(b struct {
				ID     string   `json:"id"`
				Binary string   `json:"binary"`
				GOOS   []string `json:"goos"`
				GOArch []string `json:"goarch"`
			}) bool {
				return b.ID == image
			})
		}, "no build with that id"},
		{"darwin build", func(g *GoReleaser, _ *Workflow, image string) {
			for i := range g.Builds {
				if g.Builds[i].ID == image {
					g.Builds[i].GOOS = append(g.Builds[i].GOOS, "darwin")
				}
			}
		}, "linux amd64 and arm64 only"},
		{"no image", func(g *GoReleaser, _ *Workflow, image string) {
			for i := range g.DockersV2 {
				if slices.Contains(g.DockersV2[i].Images, Registry+image) {
					g.DockersV2[i].Images = nil
				}
			}
		}, "no dockers_v2 entry"},
		{"no sbom", func(g *GoReleaser, _ *Workflow, image string) {
			for i := range g.DockersV2 {
				if slices.Contains(g.DockersV2[i].Images, Registry+image) {
					g.DockersV2[i].SBOM = nil
				}
			}
		}, "sbom: true"},
		{"one platform", func(g *GoReleaser, _ *Workflow, image string) {
			for i := range g.DockersV2 {
				if slices.Contains(g.DockersV2[i].Images, Registry+image) {
					g.DockersV2[i].Platforms = []string{"linux/amd64"}
				}
			}
		}, "linux/arm64"},
		{"no signing", func(g *GoReleaser, _ *Workflow, _ string) {
			g.DockerSigns = nil
		}, "docker_signs"},
		{"signing skips the image", func(g *GoReleaser, _ *Workflow, image string) {
			for i := range g.DockerSigns {
				g.DockerSigns[i].IDs = []string{"some-other-image"}
			}
		}, "docker_signs"},
		{"signing not by digest", func(g *GoReleaser, _ *Workflow, _ string) {
			for i := range g.DockerSigns {
				g.DockerSigns[i].Args = []string{"sign", "--yes", "${artifact}"}
			}
		}, "docker_signs"},
		{"no provenance", func(_ *GoReleaser, w *Workflow, image string) {
			rel := w.Jobs["release"]
			rel.Steps = slices.DeleteFunc(rel.Steps, func(s struct {
				Uses string            `json:"uses"`
				With map[string]string `json:"with"`
			}) bool {
				return s.With["subject-name"] == Registry+image
			})
			w.Jobs["release"] = rel
		}, "attest-build-provenance"},
		{"no packages permission", func(_ *GoReleaser, w *Workflow, _ string) {
			delete(w.Jobs["release"].Permissions, "packages")
		}, "packages: write"},
	}
	for _, tc := range cases {
		for _, image := range Images {
			t.Run(tc.name+"/"+image, func(t *testing.T) {
				g, w := load(t)
				tc.mutate(g, w, image)
				problems := strings.Join(Check(g, w), "\n")
				if !strings.Contains(problems, tc.want) {
					t.Fatalf("want a problem containing %q, got:\n%s", tc.want, problems)
				}
			})
		}
	}
}

func TestParseRefusesBadYAML(t *testing.T) {
	if _, _, err := Parse([]byte("builds: [\n"), nil); err == nil {
		t.Fatal("want an error for malformed .goreleaser.yaml")
	}
}
