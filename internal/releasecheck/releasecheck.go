// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package releasecheck checks that the release configuration covers every
// operator image with a build, an SBOM, a signature and a provenance
// attestation. The signature and the attestation run only in the release
// workflow, where a pull request cannot exercise them, so this check reads the
// configuration instead.
package releasecheck

import (
	"fmt"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

// Images are the operator binaries published as ghcr.io/datum-cloud/<name>.
var Images = []string{
	"comet-controller",
	"comet-agent",
	"comet-galactic",
	"comet-inventory-fleet",
	"comet-provider-reference",
}

// Registry is the prefix of every image name.
const Registry = "ghcr.io/datum-cloud/"

// GoReleaser is the part of .goreleaser.yaml the check reads.
type GoReleaser struct {
	Builds []struct {
		ID     string   `json:"id"`
		Binary string   `json:"binary"`
		GOOS   []string `json:"goos"`
		GOArch []string `json:"goarch"`
	} `json:"builds"`
	DockersV2 []struct {
		ID        string   `json:"id"`
		IDs       []string `json:"ids"`
		Images    []string `json:"images"`
		Platforms []string `json:"platforms"`
		SBOM      any      `json:"sbom"`
	} `json:"dockers_v2"`
	DockerSigns []struct {
		Cmd       string   `json:"cmd"`
		IDs       []string `json:"ids"`
		Artifacts string   `json:"artifacts"`
		Args      []string `json:"args"`
	} `json:"docker_signs"`
}

// Workflow is the part of release.yaml the check reads.
type Workflow struct {
	Jobs map[string]struct {
		Permissions map[string]string `json:"permissions"`
		Steps       []struct {
			Uses string            `json:"uses"`
			With map[string]string `json:"with"`
		} `json:"steps"`
	} `json:"jobs"`
}

// Parse reads the two files.
func Parse(goreleaser, release []byte) (*GoReleaser, *Workflow, error) {
	var g GoReleaser
	if err := yaml.Unmarshal(goreleaser, &g); err != nil {
		return nil, nil, fmt.Errorf("parsing .goreleaser.yaml: %w", err)
	}
	var w Workflow
	if err := yaml.Unmarshal(release, &w); err != nil {
		return nil, nil, fmt.Errorf("parsing release.yaml: %w", err)
	}
	return &g, &w, nil
}

// Check returns one problem for each way an image lacks coverage.
func Check(g *GoReleaser, w *Workflow) []string {
	var problems []string
	for _, name := range Images {
		image := Registry + name
		problems = append(problems, checkBuild(g, name)...)

		id, ok := imageID(g, image)
		if !ok {
			problems = append(problems, name+": no dockers_v2 entry publishes "+image)
			continue
		}
		problems = append(problems, checkImage(g, name, id)...)
		if !attested(w, image) {
			problems = append(problems, name+": release.yaml has no attest-build-provenance step for "+image)
		}
	}
	rel, ok := w.Jobs["release"]
	if !ok {
		return append(problems, "release.yaml has no release job")
	}
	for _, perm := range []string{"packages", "id-token", "attestations"} {
		if rel.Permissions[perm] != "write" {
			problems = append(problems, "release job lacks "+perm+": write")
		}
	}
	return problems
}

func checkBuild(g *GoReleaser, name string) []string {
	for _, b := range g.Builds {
		if b.ID != name {
			continue
		}
		if b.Binary != name || !slices.Equal(b.GOOS, []string{"linux"}) ||
			!slices.Contains(b.GOArch, "amd64") || !slices.Contains(b.GOArch, "arm64") {
			return []string{name + ": build must produce binary " + name + " for linux amd64 and arm64 only"}
		}
		return nil
	}
	return []string{name + ": no build with that id"}
}

// imageID returns the id of the dockers_v2 entry that publishes image.
func imageID(g *GoReleaser, image string) (string, bool) {
	for _, d := range g.DockersV2 {
		if slices.Contains(d.Images, image) {
			return d.ID, true
		}
	}
	return "", false
}

func checkImage(g *GoReleaser, name, id string) []string {
	var problems []string
	for _, d := range g.DockersV2 {
		if d.ID != id {
			continue
		}
		if !slices.Equal(d.IDs, []string{name}) {
			problems = append(problems, name+": dockers_v2 entry must take only the build "+name)
		}
		if d.SBOM != true {
			problems = append(problems, name+": dockers_v2 entry does not set sbom: true")
		}
		if !slices.Contains(d.Platforms, "linux/amd64") || !slices.Contains(d.Platforms, "linux/arm64") {
			problems = append(problems, name+": dockers_v2 entry must list linux/amd64 and linux/arm64")
		}
	}
	if !signed(g, id) {
		problems = append(problems, name+": no cosign docker_signs entry signs the image by digest")
	}
	return problems
}

// signed reports whether a docker_signs entry covers the dockers_v2 entry id
// with cosign, by digest.
func signed(g *GoReleaser, id string) bool {
	for _, s := range g.DockerSigns {
		covers := len(s.IDs) == 0 || slices.Contains(s.IDs, id)
		kind := s.Artifacts == "manifests" || s.Artifacts == "images" || s.Artifacts == "all"
		byDigest := slices.Contains(s.Args, "${artifact}@${digest}")
		if s.Cmd == "cosign" && covers && kind && byDigest {
			return true
		}
	}
	return false
}

// attested reports whether the release job attests the provenance of image.
func attested(w *Workflow, image string) bool {
	for _, step := range w.Jobs["release"].Steps {
		if strings.HasPrefix(step.Uses, "actions/attest-build-provenance@") &&
			step.With["subject-name"] == image && step.With["subject-digest"] != "" {
			return true
		}
	}
	return false
}
