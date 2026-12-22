// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package bundle holds the tests of the comet-kustomize bundle, the manifests
// under config/ that install comet. They render each directory the way Flux
// does and check what the installation promises: who may read Secrets, how
// the components run, what each network policy admits and which images the
// bundle names.
package bundle
