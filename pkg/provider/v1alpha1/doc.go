// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package providerv1alpha1 is the contract between comet and the platform
// providers: the gRPC services that render typed config into device payloads
// for one family of network OS, and read device payloads back. Providers are
// built outside this repository, so this package imports nothing under
// comet's internal/.
//
// provider.proto defines the Provider service and its messages, and
// provider.pb.go and provider_grpc.pb.go are generated from it by
// task generate. The rest of the package is the helpers both sides use:
//
//   - [CanonicalJSON] and [Canonicalize] encode typed config as the
//     canonical JSON that crosses the contract.
//   - [Serve] runs an implementation on a Unix socket, or on TCP with mTLS.
//   - [Dial] and [NewClient] return a [Client] that refuses any payload
//     whose transport it does not know.
//   - [ServerTLSConfig] and [ClientTLSConfig] build the mTLS configs.
//
// docs/provider-contract.md states how this package's version and a
// provider's semantics version change, and what counts as a breaking change.
package providerv1alpha1
