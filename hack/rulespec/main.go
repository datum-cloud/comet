// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command rulespec writes the rule groups of a PrometheusRule as a plain
// Prometheus rule file, which promtool reads. It takes the PrometheusRule's
// path as its only argument and writes to stdout.
package main

import (
	"errors"
	"fmt"
	"os"

	"sigs.k8s.io/yaml"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: rulespec <PrometheusRule file>")
		os.Exit(2)
	}
	out, err := extract(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "rulespec:", err)
		os.Exit(1)
	}
	fmt.Print(string(out))
}

func extract(path string) ([]byte, error) {
	data, err := os.ReadFile(path) //nolint:gosec // The path is the task's own argument.
	if err != nil {
		return nil, err
	}
	var rule struct {
		Kind string `json:"kind"`
		Spec struct {
			Groups []any `json:"groups"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(data, &rule); err != nil {
		return nil, err
	}
	if rule.Kind != "PrometheusRule" {
		return nil, fmt.Errorf("%s is a %q, want a PrometheusRule", path, rule.Kind)
	}
	if len(rule.Spec.Groups) == 0 {
		return nil, errors.New(path + " has no rule groups")
	}
	return yaml.Marshal(rule.Spec)
}
