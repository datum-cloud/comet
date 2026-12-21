// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package gnmi holds a gNMI session to one network element over mutual TLS.
// The agent uses it, and the CLI will.
//
// A Session is one connection. gRPC would replace a lost connection by
// itself, and the new one could reach a different element, so a Session ends
// when its connection does and the caller opens another.
package gnmi
