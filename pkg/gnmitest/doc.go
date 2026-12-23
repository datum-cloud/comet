// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package gnmitest is an in-memory fake gNMI target for tests in comet and in
// provider repositories.
//
// Start serves gNMI over a real TLS listener, on 127.0.0.1 unless
// Config.ListenAddress names another address, and holds a JSON
// config tree. It implements Capabilities, Get, Set and Subscribe, reports a
// configurable identity (chassis serial and software version, at the
// OpenConfig platform and system paths), and, when enabled, the gNMI
// commit-confirmed extension driven by a clock the test supplies.
//
// Tests drive failures through the Target: refuse the last operation of a Set,
// drop the connection before or after a Set, stall subscriptions, end them on
// a live connection, change config out of band, delete a subtree reported as
// one delete of its node, report a different serial and drop every
// connection.
// SetRequests and GetRequests record the requests received, so a test can
// assert that none was sent, and Connections counts the open connections.
//
// The tree is schema-less. A keyed path element selects the list entry whose
// key leaves match, names are compared exactly (module prefixes are not
// stripped), and an update merges containers but replaces lists. A replace
// writes config: under the node it replaces, each state container beside a
// config container stays, unless the new value drops its node or brings a
// state of its own; this holds for an out-of-band replace too. A
// commit-confirmed rollback restores the config from before the commit and
// keeps the state as it is, except under a node the commit removed, which
// comes back with its state from before the commit. Paths may
// not contain wildcards. Every value is returned in JSON or JSON_IETF
// encoding.
//
// Get returns the subtree at each path as one value. Subscribe reports
// leaves, as a target does without allow_aggregation: its initial updates and
// every later notification carry one update per added or changed leaf and one
// delete per removed leaf, each under its full path, except for
// Target.DeleteSubtreeOutOfBand. Config.ListKeys names the
// key leaves of lists not keyed by "name".
package gnmitest
