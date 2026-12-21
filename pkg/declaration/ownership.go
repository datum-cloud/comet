// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package declaration

import "github.com/openconfig/gnmi/proto/gnmi"

// NeverOwnedConflict reports whether a platform cannot own path owned while
// it must never touch path never. Each owned path is replaced whole, so the
// two conflict when they can name a common node, unless never picks out list
// entries the owned path leaves to a `*` key. Those entries are left out and
// the rest are still owned:
//
//   - Owned /interfaces/interface[name=*] and never-owned
//     /interfaces/interface[name=mgmt0] do not conflict.
//   - Never-owned /interfaces/interface[name=mgmt0]/config conflicts with
//     that owned path, because replacing the entry would erase it.
//   - Owned /interfaces/interface names the whole list, not its entries, so
//     it conflicts with every never-owned entry.
func NeverOwnedConflict(owned, never *gnmi.Path) bool {
	return Overlaps(owned, never) && !excludesEntries(owned, never)
}

// excludesEntries reports whether never picks out whole entries that owned
// reaches through a `*` key. Never must be no deeper than owned, and owned
// must give every key never gives: without one, owned names a list as a
// whole, and replacing that would erase the entry.
func excludesEntries(owned, never *gnmi.Path) bool {
	if len(never.GetElem()) > len(owned.GetElem()) {
		return false
	}
	excludes := false
	for i, elem := range never.GetElem() {
		for k, v := range elem.GetKey() {
			ownedValue, ok := owned.GetElem()[i].GetKey()[k]
			if !ok {
				return false
			}
			if ownedValue == "*" && v != "*" {
				excludes = true
			}
		}
	}
	return excludes
}
