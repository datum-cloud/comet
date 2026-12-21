// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"strings"
	"testing"
)

// generated returns Go code that embeds the schema as ygot's generator does.
func generated(t *testing.T, schema string) string {
	t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	if _, err := io.WriteString(zw, schema); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	var src strings.Builder
	src.WriteString("var (\n\tySchema = []byte{\n")
	for _, c := range b.Bytes() {
		fmt.Fprintf(&src, "0x%02x, ", c)
	}
	src.WriteString("\n\t}\n)\n")
	return src.String()
}

func TestRun(t *testing.T) {
	// A node may have the name of a member that is taken out.
	const schema = `{"Name":"device","Dir":{"Description":{"Name":"Description","Description":"text","Augmented":[%s]}}}`
	var out [2]bytes.Buffer
	for i, order := range []string{`{"Name":"a"},{"Name":"b"}`, `{"Name":"b"},{"Name":"a"}`} {
		if err := run(strings.NewReader(generated(t, fmt.Sprintf(schema, order))), &out[i]); err != nil {
			t.Fatal(err)
		}
	}
	if out[0].String() != out[1].String() {
		t.Error("the order of the augments changes the output")
	}
	var want bytes.Buffer
	if err := run(strings.NewReader(generated(t, `{"Dir":{"Description":{"Name":"Description"}},"Name":"device"}`)), &want); err != nil {
		t.Fatal(err)
	}
	if out[0].String() != want.String() {
		t.Error("the output is not the schema without its augments and descriptions")
	}
	if err := run(strings.NewReader("package x"), io.Discard); err == nil {
		t.Error("input with no schema gave no error")
	}
}
