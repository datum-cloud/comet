// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package openconfig holds the Go bindings of the reference platform's YANG
// schema. `task generate-openconfig` writes schema.go with ygot from two
// sources:
//
//   - the models in https://github.com/openconfig/public at the commit in
//     Taskfile.yml and in schema.go's header, under the Apache License 2.0.
//     LICENSE beside this file is that repository's license, and COPYRIGHT
//     is what its files state about their copyright. LICENSE-IETF is the
//     license of the IETF code in them.
//   - ../yang/comet-reference-deviations.yang, comet's own module, which
//     removes the nodes the platform does not support and narrows some
//     values.
//
// So schema.go is a modified form of the OpenConfig models: it is a subset of
// them, as Go code and a compressed schema.
package openconfig
