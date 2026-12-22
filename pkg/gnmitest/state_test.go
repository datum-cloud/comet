// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package gnmitest

import (
	"testing"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/openconfig/gnmi/proto/gnmi_ext"
)

// stateConfig holds operational state beside config, in a list entry, in a
// nested list entry and in a list keyed by another leaf than name.
const stateConfig = `{
  "interfaces": {"interface": [
    {"name": "eth1", "config": {"name": "eth1", "description": "a"}, "state": {"oper-status": "UP"},
     "subinterfaces": {"subinterface": [
       {"index": 0, "config": {"index": 0}, "state": {"oper-status": "UP"}}
     ]}}
  ]},
  "bgp": {"neighbors": {"neighbor": [
    {"neighbor-address": "192.0.2.1", "config": {"neighbor-address": "192.0.2.1"}, "state": {"session-state": "ESTABLISHED"}},
    {"neighbor-address": "192.0.2.2", "config": {"neighbor-address": "192.0.2.2"}, "state": {"session-state": "ACTIVE"}}
  ]}}
}`

func replace(path, value string) *gpb.SetRequest {
	return &gpb.SetRequest{Replace: []*gpb.Update{{Path: MustParsePath(path), Val: jsonVal(value)}}}
}

// A replace writes config, so the state beside it stays, at every level of
// the node it replaces.
func TestReplaceKeepsState(t *testing.T) {
	f := start(t, Config{InitialConfig: []byte(stateConfig)})
	if _, err := f.client.Set(ctx(t), replace("/interfaces/interface[name=eth1]",
		`{"name": "eth1", "config": {"name": "eth1", "description": "b"}, "subinterfaces": {"subinterface": [{"index": 0, "config": {"index": 0}}]}}`)); err != nil {
		t.Fatal(err)
	}
	if got := getString(t, f, "/interfaces/interface[name=eth1]/config/description"); got != "b" {
		t.Errorf("description = %q, want b", got)
	}
	for _, path := range []string{
		"/interfaces/interface[name=eth1]/state/oper-status",
		"/interfaces/interface[name=eth1]/subinterfaces/subinterface[index=0]/state/oper-status",
	} {
		if got := getString(t, f, path); got != "UP" {
			t.Errorf("%s = %q, want UP", path, got)
		}
	}
}

// A list entry that carries a leaf beside its keys still matches the entry it
// replaces, and keeps its state.
func TestReplaceMatchesEntryWithMoreLeaves(t *testing.T) {
	f := start(t, Config{InitialConfig: []byte(stateConfig)})
	if _, err := f.client.Set(ctx(t), replace("/interfaces/interface[name=eth1]/subinterfaces",
		`{"subinterface": [{"index": 0, "description": "extra", "config": {"index": 0}}]}`)); err != nil {
		t.Fatal(err)
	}
	if got := getString(t, f, "/interfaces/interface[name=eth1]/subinterfaces/subinterface[index=0]/state/oper-status"); got != "UP" {
		t.Errorf("subinterface oper-status = %q, want UP", got)
	}
}

// A replace that brings state of its own, as an out-of-band change may, sets
// it.
func TestReplaceSetsStateItBrings(t *testing.T) {
	f := start(t, Config{InitialConfig: []byte(stateConfig)})
	if err := f.target.ChangeOutOfBand(replace("/interfaces/interface[name=eth1]",
		`{"name": "eth1", "config": {"name": "eth1", "description": "a"}, "state": {"oper-status": "DOWN"}}`)); err != nil {
		t.Fatal(err)
	}
	if got := getString(t, f, "/interfaces/interface[name=eth1]/state/oper-status"); got != "DOWN" {
		t.Errorf("oper-status = %q, want DOWN", got)
	}
}

// A replace that drops a list entry drops the entry's state with it. An entry
// it keeps keeps its own state, not another entry's.
func TestReplaceDropsStateOfRemovedEntry(t *testing.T) {
	f := start(t, Config{InitialConfig: []byte(stateConfig)})
	if _, err := f.client.Set(ctx(t), replace("/bgp/neighbors",
		`{"neighbor": [{"neighbor-address": "192.0.2.2", "config": {"neighbor-address": "192.0.2.2", "description": "kept"}}]}`)); err != nil {
		t.Fatal(err)
	}
	wantTree(t, f, `{
  "interfaces": {"interface": [
    {"name": "eth1", "config": {"name": "eth1", "description": "a"}, "state": {"oper-status": "UP"},
     "subinterfaces": {"subinterface": [
       {"index": 0, "config": {"index": 0}, "state": {"oper-status": "UP"}}
     ]}}
  ]},
  "bgp": {"neighbors": {"neighbor": [
    {"neighbor-address": "192.0.2.2", "config": {"neighbor-address": "192.0.2.2", "description": "kept"}, "state": {"session-state": "ACTIVE"}}
  ]}}
}`)
}

// A delete removes the node with its state.
func TestDeleteRemovesState(t *testing.T) {
	f := start(t, Config{InitialConfig: []byte(stateConfig)})
	if _, err := f.client.Set(ctx(t), &gpb.SetRequest{Delete: []*gpb.Path{MustParsePath("/interfaces/interface[name=eth1]")}}); err != nil {
		t.Fatal(err)
	}
	wantTree(t, f, `{
  "interfaces": {"interface": []},
  "bgp": {"neighbors": {"neighbor": [
    {"neighbor-address": "192.0.2.1", "config": {"neighbor-address": "192.0.2.1"}, "state": {"session-state": "ESTABLISHED"}},
    {"neighbor-address": "192.0.2.2", "config": {"neighbor-address": "192.0.2.2"}, "state": {"session-state": "ACTIVE"}}
  ]}}
}`)
}

// A commit-confirmed rollback, cancelled or lapsed, restores the config from
// before the commit and keeps the state as it is now.
func TestRollbackKeepsCurrentState(t *testing.T) {
	for name, rollback := range map[string]func(*testing.T, *fixture){
		"cancel": func(t *testing.T, f *fixture) {
			cancel := &gnmi_ext.Commit{Id: "c1", Action: &gnmi_ext.Commit_Cancel{Cancel: &gnmi_ext.CommitCancel{}}}
			if _, err := f.client.Set(ctx(t), withCommit(&gpb.SetRequest{}, cancel)); err != nil {
				t.Fatal(err)
			}
		},
		"lapse": func(t *testing.T, f *fixture) {
			f.clock.Step(2 * time.Minute)
			for deadline := time.Now().Add(5 * time.Second); f.target.CommitPending(); time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the commit never lapsed")
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := start(t, Config{InitialConfig: []byte(stateConfig), CommitConfirmed: true})
			if _, err := f.client.Set(ctx(t), withCommit(replace("/interfaces/interface[name=eth1]",
				`{"name": "eth1", "config": {"name": "eth1", "description": "b"}}`), commitReq("c1"))); err != nil {
				t.Fatal(err)
			}
			if err := f.target.ChangeOutOfBand(update("/interfaces/interface[name=eth1]/state/oper-status", `"DOWN"`)); err != nil {
				t.Fatal(err)
			}
			rollback(t, f)
			if got := getString(t, f, "/interfaces/interface[name=eth1]/config/description"); got != "a" {
				t.Errorf("description = %q, want a", got)
			}
			if got := getString(t, f, "/interfaces/interface[name=eth1]/state/oper-status"); got != "DOWN" {
				t.Errorf("oper-status = %q, want DOWN, as it is now", got)
			}
			// The commit removed the subinterface, so its state went with it,
			// and the rollback brings it back with its state from before.
			if got := getString(t, f, "/interfaces/interface[name=eth1]/subinterfaces/subinterface[index=0]/state/oper-status"); got != "UP" {
				t.Errorf("subinterface oper-status = %q, want UP", got)
			}
		})
	}
}
