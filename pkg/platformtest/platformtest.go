// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package platformtest is the conformance kit every platform provider must
// pass. A provider's repository calls [Run] from a Go test with a client for
// the provider, a directory of fixtures and each platform's never-owned
// paths. Run calls the provider only through the contract in
// go.datum.net/comet/pkg/provider/v1alpha1, so the provider can be served in
// process or be a binary on a Unix socket.
//
// Each check is a named subtest, as listed in [Checks]. README.md documents
// the fixture layout and how the checks read the contract.
//
// The package imports nothing under comet's internal/, so other modules can
// import it.
package platformtest

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/openconfig/gnmi/proto/gnmi"

	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// The name of each check, which is also the name of its subtest.
const (
	// CheckImportCompileParity: importing each valid fixture and compiling
	// the result gives back the fixture's config.
	CheckImportCompileParity = "ImportCompileParity"
	// CheckUncoveredFieldRefusal: Compile refuses every field the coverage
	// leaves out, by name.
	CheckUncoveredFieldRefusal = "UncoveredFieldRefusal"
	// CheckNeverOwnedPathRefusal: Compile refuses config that would render
	// under a never-owned path, and never emits one.
	CheckNeverOwnedPathRefusal = "NeverOwnedPathRefusal"
	// CheckNormalizeIdempotence: normalizing Normalize's output changes
	// nothing.
	CheckNormalizeIdempotence = "NormalizeIdempotence"
	// CheckDeterminism: the same input gives the same bytes.
	CheckDeterminism = "Determinism"
	// CheckSchemaRefusal: an out-of-range value, a missing mandatory leaf and
	// a dangling reference are each refused by path.
	CheckSchemaRefusal = "SchemaRefusal"
	// CheckDeclarationConsistency: Compile refuses only fields the coverage
	// leaves out, emits only declared ownable paths, and every leaf it emits
	// has a change class.
	CheckDeclarationConsistency = "DeclarationConsistency"
	// CheckImportRefusal: Import refuses every element leaf it cannot
	// represent, returning it with its value as a refused leaf, instead of
	// dropping it.
	CheckImportRefusal = "ImportRefusal"
)

// Checks returns the name of every check, in the order [Run] runs them.
func Checks() []string {
	names := make([]string, len(checks))
	for i, c := range checks {
		names[i] = c.name
	}
	return names
}

type check struct {
	name string
	fn   func(t tb, e *env)
}

var checks = []check{
	{CheckImportCompileParity, checkParity},
	{CheckUncoveredFieldRefusal, checkUncovered},
	{CheckNeverOwnedPathRefusal, checkNeverOwned},
	{CheckNormalizeIdempotence, checkIdempotence},
	{CheckDeterminism, checkDeterminism},
	{CheckSchemaRefusal, checkSchema},
	{CheckDeclarationConsistency, checkDeclaration},
	{CheckImportRefusal, checkImportRefusal},
}

// Run runs every check against the provider client calls.
//
// fixtures is a directory with one subdirectory per platform the provider
// declares, named for the platform. neverOwned holds, for each declared
// platform, the paths its Platform lists as never owned. Run fails before
// running any check if the provider's declarations, the fixture directories
// and neverOwned do not name the same platforms, or if a platform has no
// never-owned paths or no OS trains.
//
// Each check runs once per declared platform and OS train, as the subtest
// `<check>/<platform>/<OS train>`, with one subtest per fixture case under
// it.
func Run(t *testing.T, client providerv1alpha1.ProviderClient, fixtures string, neverOwned map[string][]*gnmi.Path) {
	t.Helper()
	run(stdT{t}, client, fixtures, neverOwned)
}

// tb is the part of *testing.T the checks use. The kit's own tests record
// failures through it instead of failing.
type tb interface {
	Helper()
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
	Context() context.Context
	Run(name string, f func(t tb)) bool
}

type stdT struct{ *testing.T }

func (t stdT) Run(name string, f func(t tb)) bool {
	return t.T.Run(name, func(t *testing.T) { f(stdT{t}) })
}

// env is what a check needs for one platform and OS train.
type env struct {
	client     providerv1alpha1.ProviderClient
	decl       *providerv1alpha1.Declaration
	fixtures   *platformFixtures
	neverOwned []*gnmi.Path
	target     *providerv1alpha1.Target
}

func run(t tb, client providerv1alpha1.ProviderClient, fixtures string, neverOwned map[string][]*gnmi.Path) {
	t.Helper()
	resp, err := client.Describe(t.Context(), &providerv1alpha1.DescribeRequest{})
	if err != nil {
		t.Fatalf("Describe: %v", err)
	}
	decls := map[string]*providerv1alpha1.Declaration{}
	for _, d := range resp.GetDeclarations() {
		if d.GetName() == "" {
			t.Fatalf("Describe: a declaration has no platform name")
		}
		if _, dup := decls[d.GetName()]; dup {
			t.Fatalf("Describe: platform %q is declared twice", d.GetName())
		}
		if len(d.GetOsTrains()) == 0 {
			t.Fatalf("Describe: platform %q declares no OS trains", d.GetName())
		}
		decls[d.GetName()] = d
	}
	if len(decls) == 0 {
		t.Fatalf("Describe: no platforms declared")
	}
	names := make([]string, 0, len(decls))
	for n := range decls {
		names = append(names, n)
	}
	slices.Sort(names)

	dirs, err := platformDirs(fixtures)
	if err != nil {
		t.Fatalf("fixtures: %v", err)
	}
	if !slices.Equal(dirs, names) {
		t.Fatalf("fixtures: %s has platform directories %q, but the provider declares %q", fixtures, dirs, names)
	}
	for n := range neverOwned {
		if _, ok := decls[n]; !ok {
			t.Fatalf("never-owned paths are given for %q, which the provider does not declare", n)
		}
	}

	envs := map[string][]*env{}
	for _, n := range names {
		if len(neverOwned[n]) == 0 {
			t.Fatalf("no never-owned paths are given for platform %q", n)
		}
		fx, err := loadPlatform(filepath.Join(fixtures, n))
		if err != nil {
			t.Fatalf("fixtures for %s: %v", n, err)
		}
		for _, train := range decls[n].GetOsTrains() {
			envs[n] = append(envs[n], &env{
				client:     client,
				decl:       decls[n],
				fixtures:   fx,
				neverOwned: neverOwned[n],
				target:     &providerv1alpha1.Target{Platform: n, OsTrain: train},
			})
		}
	}

	for _, c := range checks {
		t.Run(c.name, func(t tb) {
			for _, n := range names {
				t.Run(n, func(t tb) {
					for _, e := range envs[n] {
						t.Run(e.target.GetOsTrain(), func(t tb) { c.fn(t, e) })
					}
				})
			}
		})
	}
}
