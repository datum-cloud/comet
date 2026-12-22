// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package inventoryfleet

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"gopkg.in/yaml.v3"
)

// Options are the sync's command-line flags.
type Options struct {
	// FleetKubeconfig is the kubeconfig for Fleet's API server. Empty means
	// the manager's own configuration, which is not what a deployment wants.
	FleetKubeconfig string

	// FleetNamespace is the namespace of Fleet that holds the inventory.
	FleetNamespace string

	// ClustersFile lists the site clusters.
	ClustersFile string

	// PlatformsFile is the platform lookup table.
	PlatformsFile string

	// InstallationNamespace is the namespace of comet's objects in every site
	// cluster.
	InstallationNamespace string

	// ProbeInterval is how often the sync checks that Fleet answers.
	ProbeInterval time.Duration
}

// BindFlags adds the flags that set o, with their defaults.
func (o *Options) BindFlags(fs *flag.FlagSet) {
	fs.StringVar(&o.FleetKubeconfig, "fleet-kubeconfig", "", "The kubeconfig file for Fleet's API server. Required.")
	fs.StringVar(&o.FleetNamespace, "fleet-namespace", "", "The Fleet namespace that holds the inventory. Required.")
	fs.StringVar(&o.ClustersFile, "clusters-file", "",
		"The file that lists the site clusters, each with its comet site, its Fleet Site and its kubeconfig file. Required.")
	fs.StringVar(&o.PlatformsFile, "platforms-file", "",
		"The file that maps each Fleet DeviceType name to a comet Platform name. Required.")
	fs.StringVar(&o.InstallationNamespace, "installation-namespace", "comet-system",
		"The namespace that holds comet's objects in every site cluster.")
	fs.DurationVar(&o.ProbeInterval, "fleet-probe-interval", defaultProbeInterval,
		"How often to check that Fleet answers. While it does not, the sync writes nothing.")
}

const defaultProbeInterval = 10 * time.Second

// ClusterEntry is one site cluster the sync writes to.
type ClusterEntry struct {
	// Site is the comet site the cluster serves.
	Site string `yaml:"site"`

	// FleetSite is the name of the Fleet Site whose facilities the cluster's
	// site holds.
	FleetSite string `yaml:"fleetSite"`

	// Kubeconfig is the file that holds the sync's credential for the
	// cluster. A relative path is relative to the clusters file.
	Kubeconfig string `yaml:"kubeconfig"`
}

// Settings are the sync's validated configuration.
type Settings struct {
	Options

	// Clusters are the site clusters, in file order.
	Clusters []ClusterEntry

	// Platforms maps a DeviceType name to a Platform name.
	Platforms map[string]string
}

// Mapping returns the configuration MapDevice runs on.
func (s *Settings) Mapping() Config {
	c := Config{Platforms: s.Platforms}
	for _, cluster := range s.Clusters {
		c.Sites = append(c.Sites, SiteMapping{Name: cluster.Site, FleetSite: cluster.FleetSite})
	}

	return c
}

// Load reads and checks the configuration the options name. It returns every
// problem it finds, so that an operator fixes them in one pass.
func (o *Options) Load() (*Settings, error) {
	var errs []error
	if o.FleetKubeconfig == "" {
		errs = append(errs, errors.New("--fleet-kubeconfig is required"))
	} else if err := checkFile(o.FleetKubeconfig); err != nil {
		errs = append(errs, fmt.Errorf("--fleet-kubeconfig: %w", err))
	}
	if o.FleetNamespace == "" {
		errs = append(errs, errors.New("--fleet-namespace is required"))
	}
	if o.InstallationNamespace == "" {
		errs = append(errs, errors.New("--installation-namespace is empty"))
	}
	if o.ProbeInterval <= 0 {
		errs = append(errs, fmt.Errorf("--fleet-probe-interval %s is not positive", o.ProbeInterval))
	}

	settings := &Settings{Options: *o}
	if o.ClustersFile == "" {
		errs = append(errs, errors.New("--clusters-file is required"))
	} else {
		clusters, err := LoadClusters(o.ClustersFile)
		settings.Clusters = clusters
		errs = append(errs, err)
	}
	if o.PlatformsFile == "" {
		errs = append(errs, errors.New("--platforms-file is required"))
	} else {
		platforms, err := LoadPlatforms(o.PlatformsFile)
		settings.Platforms = platforms
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return settings, nil
}

type clustersFile struct {
	Clusters []ClusterEntry `yaml:"clusters"`
}

// LoadClusters reads a clusters file and checks it: at least one cluster,
// every field set, no site or Fleet Site twice, and each kubeconfig an
// existing file. Relative kubeconfig paths become relative to the working
// directory, by joining them to the file's directory.
func LoadClusters(path string) ([]ClusterEntry, error) {
	var file clustersFile
	if err := readYAML(path, &file); err != nil {
		return nil, fmt.Errorf("clusters file: %w", err)
	}
	if len(file.Clusters) == 0 {
		return nil, fmt.Errorf("clusters file %s lists no cluster", path)
	}

	var errs []error
	sites, fleetSites := map[string]int{}, map[string]int{}
	for i := range file.Clusters {
		entry := &file.Clusters[i]
		at := fmt.Sprintf("clusters file %s, entry %d", path, i+1)
		switch {
		case entry.Site == "":
			errs = append(errs, fmt.Errorf("%s: site is empty", at))
		case len(entry.Site) > maxFailureDomain:
			errs = append(errs, fmt.Errorf("%s: site %q is longer than %d characters", at, entry.Site, maxFailureDomain))
		default:
			at = fmt.Sprintf("%s (site %s)", at, entry.Site)
			if first, ok := sites[entry.Site]; ok {
				errs = append(errs, fmt.Errorf("%s: site %q is already entry %d", at, entry.Site, first))
			}
			sites[entry.Site] = i + 1
		}
		if entry.FleetSite == "" {
			errs = append(errs, fmt.Errorf("%s: fleetSite is empty", at))
		} else {
			if first, ok := fleetSites[entry.FleetSite]; ok {
				errs = append(errs, fmt.Errorf("%s: Fleet site %q is already entry %d, and a device would map to two sites", at, entry.FleetSite, first))
			}
			fleetSites[entry.FleetSite] = i + 1
		}
		if entry.Kubeconfig == "" {
			errs = append(errs, fmt.Errorf("%s: kubeconfig is empty", at))

			continue
		}
		if !filepath.IsAbs(entry.Kubeconfig) {
			entry.Kubeconfig = filepath.Join(filepath.Dir(path), entry.Kubeconfig)
		}
		if err := checkFile(entry.Kubeconfig); err != nil {
			errs = append(errs, fmt.Errorf("%s: kubeconfig: %w", at, err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return file.Clusters, nil
}

type platformsFile struct {
	Platforms map[string]string `yaml:"platforms"`
}

// LoadPlatforms reads a platform lookup table: a map from DeviceType name to
// Platform name, under the key platforms.
func LoadPlatforms(path string) (map[string]string, error) {
	var file platformsFile
	if err := readYAML(path, &file); err != nil {
		return nil, fmt.Errorf("platforms file: %w", err)
	}
	var errs []error
	for deviceType, platform := range file.Platforms {
		if deviceType == "" || platform == "" {
			errs = append(errs, fmt.Errorf("platforms file %s: entry %q: %q needs both a device type and a platform", path, deviceType, platform))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	return file.Platforms, nil
}

// readYAML reads a regular file of at most maxConfigFile bytes into out and
// refuses unknown keys.
func readYAML(path string, out any) error {
	if err := checkFile(path); err != nil {
		return err
	}
	f, err := os.Open(path) //nolint:gosec // the operator names the path
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxConfigFile+1))
	if err != nil {
		return fmt.Errorf("read %s: %w", path, err)
	}
	if len(data) > maxConfigFile {
		return fmt.Errorf("%s is larger than %d bytes", path, maxConfigFile)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("parse %s: %w", path, err)
	}

	return nil
}

// maxConfigFile bounds a configuration file.
const maxConfigFile = 1 << 20

// checkFile fails unless path is an existing regular file.
func checkFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("cannot use %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}

	return nil
}
