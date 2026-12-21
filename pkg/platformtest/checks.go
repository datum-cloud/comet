// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package platformtest

import (
	"bytes"
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/openconfig/gnmi/proto/gnmi"
	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"

	"go.datum.net/comet/pkg/declaration"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// determinismCalls is how many times the determinism check repeats each call.
// A provider that ranges over a Go map with three or more entries gives the
// same order every time with a chance far below one in a billion.
const determinismCalls = 32

func (e *env) compile(t tb, resources []*providerv1alpha1.Resource) *providerv1alpha1.CompileResponse {
	t.Helper()
	resp, err := e.client.Compile(t.Context(), &providerv1alpha1.CompileRequest{
		Target:     e.target,
		Resources:  resources,
		Parameters: e.fixtures.parameters,
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return resp
}

func (e *env) importConfig(t tb, p *providerv1alpha1.Payload) *providerv1alpha1.ImportResponse {
	t.Helper()
	resp, err := e.client.Import(t.Context(), &providerv1alpha1.ImportRequest{Target: e.target, Payload: p})
	if err != nil {
		t.Fatalf("Import: %v", err)
	}
	return resp
}

func (e *env) normalize(t tb, p *providerv1alpha1.Payload) *providerv1alpha1.Payload {
	t.Helper()
	resp, err := e.client.Normalize(t.Context(), &providerv1alpha1.NormalizeRequest{Target: e.target, Payload: p})
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if resp.GetPayload() == nil {
		t.Fatalf("Normalize returned no payload")
	}
	return resp.GetPayload()
}

// importValid imports a valid fixture, which must import with nothing
// refused.
func (e *env) importValid(t tb, c elementCase) []*providerv1alpha1.Resource {
	t.Helper()
	resp := e.importConfig(t, c.payload)
	if len(resp.GetRefusals()) > 0 || len(resp.GetRefusedLeaves().GetGnmi().GetNotifications()) > 0 {
		t.Fatalf("Import refused part of valid fixture %s: %s", c.name, refusalsString(resp.GetRefusals()))
	}
	if len(resp.GetResources()) == 0 {
		t.Fatalf("Import returned no resources for valid fixture %s", c.name)
	}
	return resp.GetResources()
}

func requireCases[T any](t tb, cases []T, dir string) {
	t.Helper()
	if len(cases) == 0 {
		t.Fatalf("no fixture cases in %s", dir)
	}
}

// checkParity imports each valid fixture, compiles the result and checks
// that the compiled config normalizes to the same as the fixture, and
// imports back to the same resources.
func checkParity(t tb, e *env) {
	requireCases(t, e.fixtures.valid, dirValid)
	for _, c := range e.fixtures.valid {
		t.Run(c.name, func(t tb) {
			res := e.importValid(t, c)
			comp := e.compile(t, res)
			if len(comp.GetRefusals()) > 0 || comp.GetPayload() == nil {
				t.Fatalf("Compile refused the resources Import returned: %s", refusalsString(comp.GetRefusals()))
			}
			compiled := asConfig(comp.GetPayload())
			want := e.normalize(t, withoutTimestamps(c.payload))
			got := e.normalize(t, compiled)
			if !proto.Equal(want, got) {
				t.Errorf("compiled config differs from the fixture after Normalize\nfixture:\n%s\ncompiled:\n%s", text(want), text(got))
			}
			back := e.importConfig(t, compiled).GetResources()
			if a, b := resourcesString(res), resourcesString(back); a != b {
				t.Errorf("importing the compiled config gives different resources\nfrom the fixture:\n%s\nfrom the compiled config:\n%s", a, b)
			}
		})
	}
}

// checkUncovered checks that every field an uncovered case sets outside the
// coverage is refused by name, or by the name of a field above it, and that
// nothing is rendered.
func checkUncovered(t tb, e *env) {
	requireCases(t, e.fixtures.uncovered, dirUncovered)
	for _, c := range e.fixtures.uncovered {
		t.Run(c.name, func(t tb) {
			fields, err := uncoveredFields(e.decl.GetCoverage(), c.resources)
			if err != nil {
				t.Fatalf("%v", err)
			}
			if len(fields) == 0 {
				t.Fatalf("fixture sets no field outside the declared coverage")
			}
			resp := e.compile(t, c.resources)
			if resp.GetPayload() != nil {
				t.Errorf("Compile rendered a payload for resources with uncovered fields")
			}
			for _, f := range fields {
				if !refusedByName(f, resp.GetRefusals(), c.resources) {
					t.Errorf("uncovered field %s is not refused by name; refusals: %s", f, refusalsString(resp.GetRefusals()))
				}
			}
		})
	}
}

func refusedByName(f field, refusals []*providerv1alpha1.Refusal, resources []*providerv1alpha1.Resource) bool {
	for _, r := range refusals {
		if r.GetField() == "" {
			continue
		}
		got, ok := refusedField(r.GetField(), resources)
		if ok && got.res == f.res && declaration.Within(f.path, got.path) {
			return true
		}
	}
	return false
}

// checkNeverOwned checks that each never-owned case is refused with nothing
// rendered, and that no valid case's compiled config touches a never-owned
// path.
func checkNeverOwned(t tb, e *env) {
	requireCases(t, e.fixtures.neverOwned, dirNeverOwned)
	for _, c := range e.fixtures.neverOwned {
		t.Run(c.name, func(t tb) {
			resp := e.compile(t, c.resources)
			if len(resp.GetRefusals()) == 0 {
				t.Errorf("Compile did not refuse config under a never-owned path")
			}
			// Every refusal must be by a path that touches a never-owned
			// path. A refusal by field, or by any other path, means the case
			// was refused for another reason, so it would pass without the
			// provider guarding never-owned paths.
			for _, r := range resp.GetRefusals() {
				switch {
				case r.GetPath() == nil:
					where := "a field of a resource in the request"
					if _, ok := refusedField(r.GetField(), c.resources); !ok {
						where = "no resource in the request"
					}
					t.Errorf("refusal by field %q (%s), which names %s: config under a never-owned path must be refused by a path at, under or above it", r.GetField(), r.GetReason(), where)
				case !slices.ContainsFunc(e.neverOwned, func(n *gnmi.Path) bool { return declaration.Overlaps(r.GetPath(), n) }):
					t.Errorf("refusal of %s (%s) is not at, under or above a never-owned path", declaration.FormatPath(r.GetPath()), r.GetReason())
				}
			}
			if resp.GetPayload() != nil {
				t.Errorf("Compile rendered a payload for config under a never-owned path, touching %q", e.touched(resp.GetPayload()))
			}
		})
	}
	for _, c := range e.fixtures.valid {
		t.Run(dirValid+"/"+c.name, func(t tb) {
			resp := e.compile(t, e.importValid(t, c))
			if touched := e.touched(resp.GetPayload()); len(touched) > 0 {
				t.Errorf("Compile emitted paths that touch never-owned paths: %q", touched)
			}
		})
	}
}

// touched lists the paths p emits that are at, under or above a never-owned
// path.
func (e *env) touched(p *providerv1alpha1.Payload) []string {
	var out []string
	for _, u := range emitted(p) {
		for _, n := range e.neverOwned {
			if declaration.Overlaps(u.path, n) {
				out = append(out, declaration.FormatPath(u.path))
				break
			}
		}
	}
	return out
}

// checkIdempotence checks that Normalize leaves its own output unchanged.
func checkIdempotence(t tb, e *env) {
	requireCases(t, e.fixtures.valid, dirValid)
	cases := make([]elementCase, 0, len(e.fixtures.valid)+len(e.fixtures.normalize))
	for _, c := range e.fixtures.valid {
		cases = append(cases, elementCase{name: dirValid + "/" + c.name, payload: c.payload})
	}
	for _, c := range e.fixtures.normalize {
		cases = append(cases, elementCase{name: dirNormalize + "/" + c.name, payload: c.payload})
	}
	for _, c := range cases {
		t.Run(c.name, func(t tb) {
			once := e.normalize(t, withoutTimestamps(c.payload))
			twice := e.normalize(t, once)
			if !proto.Equal(once, twice) {
				t.Errorf("Normalize is not idempotent\nonce:\n%s\ntwice:\n%s", text(once), text(twice))
			}
		})
	}
}

// checkDeterminism repeats each call with the same input and checks that
// every response has the same bytes.
func checkDeterminism(t tb, e *env) {
	requireCases(t, e.fixtures.valid, dirValid)
	t.Run("Describe", func(t tb) {
		same(t, "Describe", func() (proto.Message, error) {
			return e.client.Describe(t.Context(), &providerv1alpha1.DescribeRequest{})
		})
	})
	for _, c := range e.fixtures.valid {
		t.Run(c.name, func(t tb) {
			res := e.importValid(t, c)
			same(t, "Import", func() (proto.Message, error) {
				return e.client.Import(t.Context(), &providerv1alpha1.ImportRequest{Target: e.target, Payload: c.payload})
			})
			same(t, "Compile", func() (proto.Message, error) {
				return e.client.Compile(t.Context(), &providerv1alpha1.CompileRequest{Target: e.target, Resources: res, Parameters: e.fixtures.parameters})
			})
			same(t, "Normalize", func() (proto.Message, error) {
				return e.client.Normalize(t.Context(), &providerv1alpha1.NormalizeRequest{Target: e.target, Payload: c.payload})
			})
		})
	}
	// Refusals must come out in the same order too.
	refused := slices.Concat(prefixed(dirUncovered, e.fixtures.uncovered), prefixed(dirNeverOwned, e.fixtures.neverOwned))
	for _, kind := range schemaKinds {
		for _, c := range e.fixtures.schema[kind] {
			refused = append(refused, resourceCase{name: dirSchema + "/" + kind + "/" + c.name, resources: c.resources})
		}
	}
	for _, c := range refused {
		t.Run(c.name, func(t tb) {
			same(t, "Compile", func() (proto.Message, error) {
				return e.client.Compile(t.Context(), &providerv1alpha1.CompileRequest{Target: e.target, Resources: c.resources, Parameters: e.fixtures.parameters})
			})
		})
	}
}

func prefixed(dir string, cases []resourceCase) []resourceCase {
	out := make([]resourceCase, len(cases))
	for i, c := range cases {
		out[i] = resourceCase{name: dir + "/" + c.name, resources: c.resources}
	}
	return out
}

func same(t tb, rpc string, call func() (proto.Message, error)) {
	t.Helper()
	var first []byte
	for i := range determinismCalls {
		resp, err := call()
		if err != nil {
			t.Fatalf("%s call %d: %v", rpc, i+1, err)
		}
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(resp)
		if err != nil {
			t.Fatalf("%s call %d: marshal: %v", rpc, i+1, err)
		}
		if i == 0 {
			first = b
			continue
		}
		if !bytes.Equal(first, b) {
			t.Errorf("%s call %d returned different bytes from call 1 for the same input", rpc, i+1)
			return
		}
	}
}

// checkSchema checks that each schema case is refused, with every path the
// fixture lists refused by path and nothing rendered.
func checkSchema(t tb, e *env) {
	for _, kind := range schemaKinds {
		t.Run(kind, func(t tb) {
			cases := e.fixtures.schema[kind]
			requireCases(t, cases, dirSchema+"/"+kind)
			for _, c := range cases {
				t.Run(c.name, func(t tb) {
					resp := e.compile(t, c.resources)
					if resp.GetPayload() != nil {
						t.Errorf("Compile rendered a payload for config its schema refuses")
					}
					for _, want := range c.refused {
						if !refusedByPath(want, resp.GetRefusals()) {
							t.Errorf("%s is not refused by path; refusals: %s", declaration.FormatPath(want), refusalsString(resp.GetRefusals()))
						}
					}
				})
			}
		})
	}
}

func refusedByPath(want *gnmi.Path, refusals []*providerv1alpha1.Refusal) bool {
	for _, r := range refusals {
		if r.GetPath() != nil && declaration.SamePath(r.GetPath(), want) {
			return true
		}
	}
	return false
}

// checkDeclaration checks Compile against the declaration: valid cases
// compile with nothing refused, every emitted path is at or under a declared
// ownable path, every emitted leaf has a change class, every coverage entry
// is set by some valid case, and an uncovered case's refusals by name each
// name a field the request sets outside the coverage.
func checkDeclaration(t tb, e *env) {
	requireCases(t, e.fixtures.valid, dirValid)
	if !slices.Contains(e.decl.GetTransports(), providerv1alpha1.TransportGNMI) {
		t.Errorf("declared transports %q do not include %q", e.decl.GetTransports(), providerv1alpha1.TransportGNMI)
	}
	// set holds every spec field, by kind, that the valid cases import to.
	set := map[string][]string{}
	imported := 0
	for _, c := range e.fixtures.valid {
		t.Run(dirValid+"/"+c.name, func(t tb) {
			res := e.importValid(t, c)
			for _, r := range res {
				fields, err := declaration.SpecFields(r.GetJson())
				if err != nil {
					t.Fatalf("%v", err)
				}
				set[r.GetKind()] = append(set[r.GetKind()], fields...)
			}
			imported++
			resp := e.compile(t, res)
			if len(resp.GetRefusals()) > 0 {
				t.Errorf("Compile refused resources of a valid fixture: %s", refusalsString(resp.GetRefusals()))
			}
			for _, msg := range e.declarationErrors(resp.GetPayload()) {
				t.Errorf("%s", msg)
			}
		})
	}
	// Every declared coverage entry must be exercised by a valid case, or a
	// provider could declare a field covered and drop it with no check
	// failing. Skipped when a valid case failed to import, which its own
	// subtest reports.
	if imported == len(e.fixtures.valid) {
		t.Run("coverage", func(t tb) {
			for _, entry := range e.decl.GetCoverage() {
				kind, path, ok := strings.Cut(entry, ".")
				if ok && isElementRef(path) {
					continue // Never rendered, so the entry has no effect.
				}
				if !ok || !slices.ContainsFunc(set[kind], func(f string) bool { return declaration.Within(f, path) }) {
					t.Errorf("declared coverage entry %q is set by no valid fixture", entry)
				}
			}
		})
	}
	for _, c := range e.fixtures.uncovered {
		t.Run(dirUncovered+"/"+c.name, func(t tb) {
			resp := e.compile(t, c.resources)
			for _, r := range resp.GetRefusals() {
				if r.GetField() == "" {
					t.Errorf("refusal of %s by path (%s) in a case that only sets uncovered fields", declaration.FormatPath(r.GetPath()), r.GetReason())
					continue
				}
				if msg := e.badFieldRefusal(r.GetField(), c.resources); msg != "" {
					t.Errorf("%s", msg)
				}
			}
		})
	}
}

// checkImportRefusal imports each import-refusal case and checks every leaf
// of its config at or under a refused path. Each must come back in the
// refused leaves with its value, be refused by a path at or above it with a
// reason, and be in none of the typed resources Import returns, which the
// kit sees by compiling them. A provider that drops such a leaf instead
// would let a later replace over its owned subtree erase it on the element.
func checkImportRefusal(t tb, e *env) {
	requireCases(t, e.fixtures.importRefusal, dirImportRefusal)
	for _, c := range e.fixtures.importRefusal {
		t.Run(c.name, func(t tb) {
			want, err := configLeavesUnder(c.payload, c.refused)
			if err != nil {
				t.Fatalf("%v", err)
			}
			resp := e.importConfig(t, c.payload)
			got, valueless, err := refusedLeaves(resp.GetRefusedLeaves())
			if err != nil {
				t.Fatalf("refused leaves: %v", err)
			}
			for _, p := range valueless {
				t.Errorf("refused leaf %s comes back without its value", declaration.FormatPath(p))
			}
			var compiled []*gnmi.Path
			if len(resp.GetResources()) > 0 {
				comp := e.compile(t, resp.GetResources())
				if comp.GetPayload() == nil {
					t.Errorf("Compile refused the resources Import returned: %s", refusalsString(comp.GetRefusals()))
				}
				if compiled, err = emittedLeaves(comp.GetPayload()); err != nil {
					t.Fatalf("compiled payload: %v", err)
				}
			}
			for _, l := range want {
				if !slices.ContainsFunc(got, func(g *gnmi.Path) bool { return declaration.SamePath(g, l) }) {
					t.Errorf("leaf %s is not in the refused leaves", declaration.FormatPath(l))
				}
				if !refusedAtOrAbove(l, resp.GetRefusals()) {
					t.Errorf("leaf %s has no refusal with a reason by a path at or above it; refusals: %s", declaration.FormatPath(l), refusalsString(resp.GetRefusals()))
				}
				if slices.ContainsFunc(compiled, func(p *gnmi.Path) bool { return declaration.Under(p, l) }) {
					t.Errorf("leaf %s is in the typed resources Import returned: compiling them emits it", declaration.FormatPath(l))
				}
			}
		})
	}
}

// configLeavesUnder lists the leaves of element config at or under any of
// paths. Each path must name at least one leaf.
func configLeavesUnder(p *providerv1alpha1.Payload, paths []*gnmi.Path) ([]*gnmi.Path, error) {
	var all []*gnmi.Path
	for _, n := range p.GetGnmi().GetNotifications() {
		for _, u := range n.GetUpdate() {
			l, err := leaves(join(n.GetPrefix(), u.GetPath()), u.GetVal())
			if err != nil {
				return nil, err
			}
			all = append(all, l...)
		}
	}
	var out []*gnmi.Path
	for _, want := range paths {
		var found bool
		for _, l := range all {
			if declaration.Under(l, want) {
				out = append(out, l)
				found = true
			}
		}
		if !found {
			return nil, fmt.Errorf("refused path %s names no leaf of the fixture's config", declaration.FormatPath(want))
		}
	}
	return out, nil
}

// refusedLeaves lists the leaves of Import's refused leaves, and the path of
// each refused update that carries no value.
func refusedLeaves(p *providerv1alpha1.Payload) (got, valueless []*gnmi.Path, err error) {
	for _, n := range p.GetGnmi().GetNotifications() {
		for _, u := range n.GetUpdate() {
			full := join(n.GetPrefix(), u.GetPath())
			if u.GetVal() == nil {
				valueless = append(valueless, full)
				continue
			}
			l, err := leaves(full, u.GetVal())
			if err != nil {
				return nil, nil, err
			}
			got = append(got, l...)
		}
	}
	return got, valueless, nil
}

// emittedLeaves lists every leaf a compiled payload writes.
func emittedLeaves(p *providerv1alpha1.Payload) ([]*gnmi.Path, error) {
	var out []*gnmi.Path
	for _, u := range emitted(p) {
		if u.val == nil {
			continue
		}
		l, err := leaves(u.path, u.val)
		if err != nil {
			return nil, err
		}
		out = append(out, l...)
	}
	return out, nil
}

// refusedAtOrAbove reports whether a refusal with a reason names a path at
// or above leaf.
func refusedAtOrAbove(leaf *gnmi.Path, refusals []*providerv1alpha1.Refusal) bool {
	for _, r := range refusals {
		if r.GetPath() != nil && r.GetReason() != "" && declaration.Under(leaf, r.GetPath()) {
			return true
		}
	}
	return false
}

// declarationErrors lists every emitted path outside the ownable paths and
// every emitted leaf with no change class.
func (e *env) declarationErrors(p *providerv1alpha1.Payload) []string {
	var msgs []string
	seen := map[string]bool{}
	add := func(msg string) {
		if !seen[msg] {
			seen[msg] = true
			msgs = append(msgs, msg)
		}
	}
	rules := make([]*gnmi.Path, 0, len(e.decl.GetChangeClasses()))
	for _, r := range e.decl.GetChangeClasses() {
		rules = append(rules, r.GetPath())
	}
	for _, u := range emitted(p) {
		if !underAny(u.path, e.decl.GetOwnablePaths()) {
			add(fmt.Sprintf("emitted path %s is under no declared ownable path", declaration.FormatPath(u.path)))
		}
		leafPaths := []*gnmi.Path{u.path}
		if u.val != nil {
			var err error
			if leafPaths, err = leaves(u.path, u.val); err != nil {
				add(err.Error())
				continue
			}
		}
		for _, l := range leafPaths {
			if !underAny(l, rules) {
				add(fmt.Sprintf("emitted leaf %s matches no change-class pattern", declaration.FormatPath(l)))
			}
		}
	}
	slices.Sort(msgs)
	return msgs
}

// badFieldRefusal explains why a refusal by name in an uncovered case is
// wrong, or returns "" when it names a field the request sets outside the
// coverage.
func (e *env) badFieldRefusal(name string, resources []*providerv1alpha1.Resource) string {
	f, ok := refusedField(name, resources)
	if !ok {
		return fmt.Sprintf("refusal %q names no resource in the request", name)
	}
	// Every intent object names its element, so a provider that refuses the
	// reference on a kind it covers would refuse every object of that kind.
	// On a kind it does not cover, every field is refused anyway.
	if isElementRef(f.path) {
		if coversKind(e.decl.GetCoverage(), f.res.GetKind()) {
			return fmt.Sprintf("refusal %q names the reference to the network element, which is not part of coverage", name)
		}
		return ""
	}
	if declaration.Covered(e.decl.GetCoverage(), f.res.GetKind(), f.path) {
		return fmt.Sprintf("refusal %q names a field the declared coverage includes", name)
	}
	set, err := declaration.SpecFields(f.res.GetJson())
	if err != nil {
		return err.Error()
	}
	// A refusal of an ancestor refuses every field under it, so each field
	// the resource sets under it must be outside the coverage.
	var under int
	for _, s := range set {
		if !declaration.Within(s, f.path) {
			continue
		}
		if declaration.Covered(e.decl.GetCoverage(), f.res.GetKind(), s) {
			return fmt.Sprintf("refusal %q also refuses %s.%s, which the declared coverage includes", name, f.res.GetKind(), s)
		}
		under++
	}
	if under == 0 {
		return fmt.Sprintf("refusal %q names a field the resource does not set", name)
	}
	return ""
}

func underAny(p *gnmi.Path, patterns []*gnmi.Path) bool {
	for _, pat := range patterns {
		if declaration.Under(p, pat) {
			return true
		}
	}
	return false
}

// emittedUpdate is one path a compiled payload writes or deletes, as an
// absolute path. val is nil for a delete.
type emittedUpdate struct {
	path *gnmi.Path
	val  *gnmi.TypedValue
}

func emitted(p *providerv1alpha1.Payload) []emittedUpdate {
	sr := p.GetGnmi().GetSetRequest()
	var out []emittedUpdate
	for _, d := range sr.GetDelete() {
		out = append(out, emittedUpdate{path: join(sr.GetPrefix(), d)})
	}
	for _, u := range slices.Concat(sr.GetReplace(), sr.GetUpdate(), sr.GetUnionReplace()) {
		out = append(out, emittedUpdate{path: join(sr.GetPrefix(), u.GetPath()), val: u.GetVal()})
	}
	return out
}

// asConfig turns a compiled payload into element config, as Import and
// Normalize take it: one notification holding the SetRequest's replaces and
// updates.
func asConfig(p *providerv1alpha1.Payload) *providerv1alpha1.Payload {
	sr := p.GetGnmi().GetSetRequest()
	n := &gnmi.Notification{Prefix: sr.GetPrefix()}
	for _, u := range slices.Concat(sr.GetReplace(), sr.GetUpdate(), sr.GetUnionReplace()) {
		n.Update = append(n.Update, proto.CloneOf(u))
	}
	return gnmiPayload(&providerv1alpha1.GNMIPayload{Notifications: []*gnmi.Notification{n}})
}

func withoutTimestamps(p *providerv1alpha1.Payload) *providerv1alpha1.Payload {
	out := proto.CloneOf(p)
	for _, n := range out.GetGnmi().GetNotifications() {
		n.Timestamp = 0
	}
	return out
}

func text(m proto.Message) string {
	return prototext.MarshalOptions{Multiline: true}.Format(m)
}

func refusalsString(refusals []*providerv1alpha1.Refusal) string {
	if len(refusals) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(refusals))
	for _, r := range refusals {
		target := r.GetField()
		if r.GetPath() != nil {
			target = declaration.FormatPath(r.GetPath())
		}
		parts = append(parts, fmt.Sprintf("%s (%s)", target, r.GetReason()))
	}
	return strings.Join(parts, ", ")
}

// resourcesString writes resources in a stable order, one per line, so two
// lists can be compared as strings.
func resourcesString(res []*providerv1alpha1.Resource) string {
	sorted := slices.Clone(res)
	slices.SortFunc(sorted, func(a, b *providerv1alpha1.Resource) int {
		return cmp.Or(cmp.Compare(a.GetKind(), b.GetKind()), cmp.Compare(a.GetName(), b.GetName()), cmp.Compare(a.GetApiVersion(), b.GetApiVersion()))
	})
	var b strings.Builder
	for _, r := range sorted {
		fmt.Fprintf(&b, "%s %s/%s %s\n", r.GetApiVersion(), r.GetKind(), r.GetName(), r.GetJson())
	}
	return b.String()
}
