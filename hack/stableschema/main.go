// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

// Command stableschema makes the output of ygot's generator the same on every
// run. It reads the generated Go on stdin and writes it to stdout.
//
// The generator embeds the YANG schema as compressed JSON. The JSON lists the
// augments merged into each node in the order goyang came across the modules,
// which changes from run to run. ygot does not read those lists, or the
// descriptions, at run time, so stableschema takes both out of the schema.
package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
)

func main() {
	if err := run(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "stableschema:", err)
		os.Exit(1)
	}
}

var (
	schemaBytes = regexp.MustCompile(`(?s)ySchema = \[\]byte\{(.*?)\}`)
	hexByte     = regexp.MustCompile(`0x[0-9a-f]{2}`)
)

func run(in io.Reader, out io.Writer) error {
	src, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	loc := schemaBytes.FindSubmatchIndex(src)
	if loc == nil {
		return errors.New("the input has no ySchema")
	}
	var packed []byte
	for _, h := range hexByte.FindAll(src[loc[2]:loc[3]], -1) {
		b, err := strconv.ParseUint(string(h), 0, 8)
		if err != nil {
			return err
		}
		packed = append(packed, byte(b))
	}
	packed, err = strip(packed)
	if err != nil {
		return fmt.Errorf("ySchema: %w", err)
	}

	var b bytes.Buffer
	b.Write(src[:loc[2]])
	for i, c := range packed {
		if i%16 == 0 {
			b.WriteString("\n\t\t")
		}
		fmt.Fprintf(&b, "0x%02x, ", c)
	}
	b.WriteString("\n\t")
	b.Write(src[loc[3]:])
	_, err = out.Write(b.Bytes())
	return err
}

// strip removes the unstable and unused members from a compressed schema.
func strip(packed []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(zr)
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil, err
	}
	stripEntry(root)

	var b bytes.Buffer
	zw, err := gzip.NewWriterLevel(&b, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	// encoding/json writes map keys sorted.
	if err := json.NewEncoder(zw).Encode(root); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// stripEntry strips a schema entry and the entries under it. The keys of Dir
// are YANG node names, so only an entry's own members are matched.
func stripEntry(e map[string]any) {
	delete(e, "Augmented")
	delete(e, "Augments")
	delete(e, "Description")
	children, _ := e["Dir"].(map[string]any)
	for _, c := range children {
		if child, ok := c.(map[string]any); ok {
			stripEntry(child)
		}
	}
}
