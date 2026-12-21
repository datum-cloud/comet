// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package render

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"go.datum.net/comet/pkg/declaration"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// digestedOperation is one operation as the digest reads it.
type digestedOperation struct {
	Op       string          `json:"op"`
	Path     string          `json:"path"`
	Encoding string          `json:"encoding,omitempty"`
	Value    json.RawMessage `json:"value,omitempty"`
}

// digest is the rendered digest: the SHA-256, in hex, of the operations as
// canonical JSON. The operations must be sorted by path. It does not hash the
// request's protobuf encoding, which can change between library versions.
// A change to the form invalidates every digest that is in a promotion.
func digest(operations []operation) (string, error) {
	form := struct {
		Operations []digestedOperation `json:"operations"`
	}{Operations: make([]digestedOperation, 0, len(operations))}
	for _, op := range operations {
		d := digestedOperation{Op: "delete", Path: declaration.FormatPath(op.path)}
		if op.value != nil {
			d.Op, d.Value, d.Encoding = "replace", op.value, "JSON"
			if op.ietf {
				d.Encoding = "JSON_IETF"
			}
		}
		form.Operations = append(form.Operations, d)
	}
	raw, err := providerv1alpha1.CanonicalJSON(form)
	if err != nil {
		return "", fmt.Errorf("digest the rendered request: %w", err)
	}
	sum := sha256.Sum256(raw)

	return hex.EncodeToString(sum[:]), nil
}
