// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package inventoryfleet

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

// options returns flags that name valid files in a new directory, with the
// clusters file and the platforms file as given.
func options(t *testing.T, clusters, platforms string) Options {
	t.Helper()
	dir := t.TempDir()
	write(t, dir, "site-a.kubeconfig", "")
	write(t, dir, "site-b.kubeconfig", "")

	return Options{
		FleetKubeconfig:       write(t, dir, "fleet.kubeconfig", ""),
		FleetNamespace:        "inventory",
		ClustersFile:          write(t, dir, "clusters.yaml", clusters),
		PlatformsFile:         write(t, dir, "platforms.yaml", platforms),
		InstallationNamespace: "comet-system",
		ProbeInterval:         defaultProbeInterval,
	}
}

const (
	goodClusters = `clusters:
- site: site-a
  fleetSite: fleet-a
  kubeconfig: site-a.kubeconfig
- site: site-b
  fleetSite: fleet-b
  kubeconfig: site-b.kubeconfig
`
	goodPlatforms = `platforms:
  switch-model: router-os
`
)

func TestLoadAcceptsACompleteConfiguration(t *testing.T) {
	o := options(t, goodClusters, goodPlatforms)
	got, err := o.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Clusters) != 2 || got.Clusters[1].Site != "site-b" || got.Clusters[1].FleetSite != "fleet-b" {
		t.Errorf("clusters = %+v", got.Clusters)
	}
	if want := filepath.Join(filepath.Dir(o.ClustersFile), "site-a.kubeconfig"); got.Clusters[0].Kubeconfig != want {
		t.Errorf("kubeconfig = %q, want it relative to the clusters file: %q", got.Clusters[0].Kubeconfig, want)
	}
	if got.Platforms["switch-model"] != "router-os" {
		t.Errorf("platforms = %v", got.Platforms)
	}
	mapping := got.Mapping()
	if len(mapping.Sites) != 2 || mapping.Sites[0] != (SiteMapping{Name: "site-a", FleetSite: "fleet-a"}) {
		t.Errorf("mapping sites = %+v", mapping.Sites)
	}
}

// The sync refuses to start on a configuration that is incomplete or names a
// site twice.
func TestLoadRefusesAnIncompleteConfiguration(t *testing.T) {
	for name, tc := range map[string]struct {
		clusters  string
		platforms string
		change    func(*Options)
		want      string
	}{
		"duplicate site": {
			clusters: `clusters:
- {site: site-a, fleetSite: fleet-a, kubeconfig: site-a.kubeconfig}
- {site: site-a, fleetSite: fleet-b, kubeconfig: site-b.kubeconfig}
`,
			want: `site "site-a" is already entry 1`,
		},
		"duplicate Fleet site": {
			clusters: `clusters:
- {site: site-a, fleetSite: fleet-a, kubeconfig: site-a.kubeconfig}
- {site: site-b, fleetSite: fleet-a, kubeconfig: site-b.kubeconfig}
`,
			want: `Fleet site "fleet-a" is already entry 1`,
		},
		"missing credential file": {
			clusters: `clusters:
- {site: site-a, fleetSite: fleet-a, kubeconfig: absent.kubeconfig}
`,
			want: "(site site-a): kubeconfig: cannot use",
		},
		"credential is a directory": {
			clusters: `clusters:
- {site: site-a, fleetSite: fleet-a, kubeconfig: .}
`,
			want: "is not a regular file",
		},
		"no credential named": {
			clusters: `clusters:
- {site: site-a, fleetSite: fleet-a}
`,
			want: "kubeconfig is empty",
		},
		"no Fleet site": {
			clusters: `clusters:
- {site: site-a, kubeconfig: site-a.kubeconfig}
`,
			want: "fleetSite is empty",
		},
		"no site": {
			clusters: `clusters:
- {fleetSite: fleet-a, kubeconfig: site-a.kubeconfig}
`,
			want: "site is empty",
		},
		"no clusters":       {clusters: "clusters: []\n", want: "lists no cluster"},
		"unknown key":       {clusters: "clusters: []\nextra: 1\n", want: "field extra not found"},
		"empty platform":    {platforms: "platforms:\n  switch-model: \"\"\n", want: "needs both a device type and a platform"},
		"unknown platforms": {platforms: "platform:\n  a: b\n", want: "field platform not found"},
		"no Fleet connection": {
			change: func(o *Options) { o.FleetKubeconfig = "" },
			want:   "--fleet-kubeconfig is required",
		},
		"Fleet kubeconfig absent": {
			change: func(o *Options) { o.FleetKubeconfig = filepath.Join(t.TempDir(), "absent") },
			want:   "--fleet-kubeconfig: cannot use",
		},
		"no Fleet namespace": {
			change: func(o *Options) { o.FleetNamespace = "" },
			want:   "--fleet-namespace is required",
		},
		"no clusters file": {
			change: func(o *Options) { o.ClustersFile = "" },
			want:   "--clusters-file is required",
		},
		"no platforms file": {
			change: func(o *Options) { o.PlatformsFile = "" },
			want:   "--platforms-file is required",
		},
		"platforms file absent": {
			change: func(o *Options) { o.PlatformsFile = filepath.Join(t.TempDir(), "absent") },
			want:   "platforms file: cannot use",
		},
	} {
		t.Run(name, func(t *testing.T) {
			clusters, platforms := tc.clusters, tc.platforms
			if clusters == "" {
				clusters = goodClusters
			}
			if platforms == "" {
				platforms = goodPlatforms
			}
			o := options(t, clusters, platforms)
			if tc.change != nil {
				tc.change(&o)
			}
			got, err := o.Load()
			if err == nil {
				t.Fatalf("Load = %+v, want an error containing %q", got, tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to contain %q", err, tc.want)
			}
		})
	}
}

// Every problem is reported at once.
func TestLoadReportsEveryProblem(t *testing.T) {
	o := options(t, `clusters:
- {site: site-a, fleetSite: fleet-a, kubeconfig: absent.kubeconfig}
- {site: site-a, fleetSite: fleet-b, kubeconfig: site-b.kubeconfig}
`, goodPlatforms)
	o.FleetNamespace = ""
	_, err := o.Load()
	if err == nil {
		t.Fatal("Load succeeded")
	}
	for _, want := range []string{"--fleet-namespace is required", "kubeconfig: cannot use", `site "site-a" is already entry 1`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to contain %q", err, want)
		}
	}
}
