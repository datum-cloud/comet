// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package render

import (
	"fmt"
	"strings"
	"testing"

	gpb "github.com/openconfig/gnmi/proto/gnmi"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
)

// Compare renders the revision for the interfaces the element has: a port
// that intent does not name gets the declared unused-port config, so an
// element that holds exactly that does not differ.
func TestCompare(t *testing.T) {
	const eth1 = "/interfaces/interface[name=eth1]"
	in := input(t, ethernetPort("eth1", `,"mtu":9000`))
	config := &gnmi.OwnedConfig{
		Updates: []*gpb.Update{
			replace(eth1, `{"name":"eth1","config":{"name":"eth1","type":"iana-if-type:ethernetCsmacd","mtu":1500}}`),
		},
		Interfaces: []gnmi.Interface{ethernetInterface("eth1"), ethernetInterface("eth2")},
	}

	rendered, d, err := Compare(t.Context(), &provider{}, in, config, Bounded)
	if err != nil {
		t.Fatal(err)
	}
	if rendered.Digest == "" {
		t.Error("the rendered request has no digest")
	}
	if !strings.Contains(d.Text, "~ "+eth1+"/config/mtu: 1500 -> 9000\n") {
		t.Errorf("diff =\n%swant a line for the MTU of eth1", d.Text)
	}
	if !strings.Contains(d.Text, "/interfaces/interface[name=eth2]/") {
		t.Errorf("diff =\n%swant the unused-port config of eth2, which only the element's interface list names", d.Text)
	}
	if in.Interfaces != nil {
		t.Error("Compare changed the caller's input")
	}

	// The same comparison as Render and then Diff, which is what the agent
	// made before the two were one function.
	in.Interfaces = config.Interfaces
	want := mustDiff(t, &provider{}, in, config.Updates...)
	if d.Text != want.Text || d.Class != want.Class || d.Truncated != want.Truncated || fmt.Sprint(d.Paths) != fmt.Sprint(want.Paths) {
		t.Errorf("Compare = %+v, want what Render and Diff give: %+v", d, want)
	}
}

// A difference of more leaves than a deployment's status holds is cut and
// marked at Bounded, as it always was, and whole at Full.
func TestCompareFull(t *testing.T) {
	const leaves = maxPaths + 200
	in := owning(t, "/a")
	in.Platform.Status.Declaration.ChangeClasses = []cometv1alpha1.PlatformChangeClassRule{{Path: "/a", Class: cometv1alpha1.PlatformChangeClassNonDisruptive}}
	// Each leaf has a long name and a long value, so that the diff text
	// passes its bound too, and one has a path and a value over their own.
	var body strings.Builder
	body.WriteString(`{"` + strings.Repeat("p", maxPathBytes+10) + `":"` + strings.Repeat("v", maxValueBytes+10) + `"`)
	for i := range leaves - 1 {
		fmt.Fprintf(&body, `,"leaf-%04d-%s":"%s"`, i, strings.Repeat("n", 100), strings.Repeat("x", 100))
	}
	body.WriteString("}")
	p := setting(replace("/a", body.String()))
	config := &gnmi.OwnedConfig{}

	_, bounded, err := Compare(t.Context(), p, in, config, Bounded)
	if err != nil {
		t.Fatal(err)
	}
	if !bounded.Truncated || len(bounded.Paths) != maxPaths {
		t.Errorf("bounded: %d paths, truncated %t, want %d and marked", len(bounded.Paths), bounded.Truncated, maxPaths)
	}
	wantBounded(t, bounded)

	_, full, err := Compare(t.Context(), p, in, config, Full)
	if err != nil {
		t.Fatal(err)
	}
	if full.Truncated {
		t.Error("the full difference is marked as cut short")
	}
	if len(full.Paths) != leaves {
		t.Errorf("full: %d paths, want %d", len(full.Paths), leaves)
	}
	lines := strings.Split(strings.TrimSuffix(full.Text, "\n"), "\n")
	if len(lines) != leaves {
		t.Fatalf("full: %d lines, want one per changed leaf, %d", len(lines), leaves)
	}
	for i := range leaves - 1 {
		if want := fmt.Sprintf("+ /a/leaf-%04d-", i); !strings.Contains(full.Text, want) {
			t.Fatalf("the full diff has no line that starts %q", want)
		}
	}
	long := "+ /a/" + strings.Repeat("p", maxPathBytes+10) + `: "` + strings.Repeat("v", maxValueBytes+10) + `"`
	if !strings.Contains(full.Text, long+"\n") {
		t.Error("the full diff cut the long path or the long value")
	}
	if full.Class != bounded.Class {
		t.Errorf("class = %s at Full and %s at Bounded, want the same", full.Class, bounded.Class)
	}
}
