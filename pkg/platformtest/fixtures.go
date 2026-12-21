// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package platformtest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openconfig/gnmi/proto/gnmi"

	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// The fixture directories under a platform's directory. README.md documents
// the layout.
const (
	dirValid             = "valid"
	dirNormalize         = "normalize"
	dirUncovered         = "uncovered"
	dirNeverOwned        = "never-owned"
	dirImportRefusal     = "import-refusal"
	dirSchema            = "schema"
	fileParameters       = "parameters.json"
	schemaOutOfRange     = "out-of-range"
	schemaMissingLeaf    = "missing-mandatory"
	schemaDanglingRef    = "dangling-reference"
	maxFixtureFileLength = 4 << 20
)

var schemaKinds = []string{schemaOutOfRange, schemaMissingLeaf, schemaDanglingRef}

// platformFixtures is everything under one platform's fixture directory.
type platformFixtures struct {
	dir           string
	parameters    []byte
	valid         []elementCase
	normalize     []elementCase
	uncovered     []resourceCase
	neverOwned    []resourceCase
	importRefusal []importRefusalCase
	// schema holds the cases for each of schemaKinds.
	schema map[string][]schemaCase
}

// elementCase is element config: one notification of JSON_IETF updates.
type elementCase struct {
	name    string
	payload *providerv1alpha1.Payload
}

type resourceCase struct {
	name      string
	resources []*providerv1alpha1.Resource
}

type schemaCase struct {
	name      string
	resources []*providerv1alpha1.Resource
	refused   []*gnmi.Path
}

// importRefusalCase is element config and the paths Import must refuse in
// it.
type importRefusalCase struct {
	name    string
	payload *providerv1alpha1.Payload
	refused []*gnmi.Path
}

// importRefusalFile is an import-refusal fixture file.
type importRefusalFile struct {
	Config  []elementUpdate `json:"config"`
	Refused []string        `json:"refused"`
}

// elementUpdate is one entry of an element fixture file.
type elementUpdate struct {
	Path  string          `json:"path"`
	Value json.RawMessage `json:"value"`
}

// schemaFile is a schema fixture file.
type schemaFile struct {
	Resources []json.RawMessage `json:"resources"`
	Refused   []string          `json:"refused"`
}

func loadPlatform(dir string) (*platformFixtures, error) {
	pf := &platformFixtures{dir: dir, schema: map[string][]schemaCase{}}
	if raw, err := readFile(filepath.Join(dir, fileParameters)); err == nil {
		if pf.parameters, err = providerv1alpha1.Canonicalize(raw); err != nil {
			return nil, fmt.Errorf("%s: %w", fileParameters, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var err error
	if pf.valid, err = loadCases(filepath.Join(dir, dirValid), loadElement); err != nil {
		return nil, err
	}
	if pf.normalize, err = loadCases(filepath.Join(dir, dirNormalize), loadElement); err != nil {
		return nil, err
	}
	if pf.uncovered, err = loadCases(filepath.Join(dir, dirUncovered), loadResourceCase); err != nil {
		return nil, err
	}
	if pf.neverOwned, err = loadCases(filepath.Join(dir, dirNeverOwned), loadResourceCase); err != nil {
		return nil, err
	}
	if pf.importRefusal, err = loadCases(filepath.Join(dir, dirImportRefusal), loadImportRefusal); err != nil {
		return nil, err
	}
	for _, kind := range schemaKinds {
		if pf.schema[kind], err = loadCases(filepath.Join(dir, dirSchema, kind), loadSchema); err != nil {
			return nil, err
		}
	}
	return pf, nil
}

// loadCases loads every *.json file in dir, in name order. A missing
// directory has no cases.
func loadCases[T any](dir string, load func(name string, raw []byte) (T, error)) ([]T, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cases []T
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		raw, err := readFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, err
		}
		c, err := load(strings.TrimSuffix(e.Name(), ".json"), raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.Join(dir, e.Name()), err)
		}
		cases = append(cases, c)
	}
	return cases, nil
}

func readFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxFixtureFileLength {
		return nil, fmt.Errorf("%s: not a regular file of at most %d bytes", path, maxFixtureFileLength)
	}
	return os.ReadFile(path) //nolint:gosec // G304: the fixture directory is the caller's test data.
}

func decodeStrict(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func loadElement(name string, raw []byte) (elementCase, error) {
	var updates []elementUpdate
	if err := decodeStrict(raw, &updates); err != nil {
		return elementCase{}, err
	}
	p, err := elementPayload(updates)
	if err != nil {
		return elementCase{}, err
	}
	return elementCase{name: name, payload: p}, nil
}

// elementPayload turns element updates into one notification of JSON_IETF
// updates.
func elementPayload(updates []elementUpdate) (*providerv1alpha1.Payload, error) {
	if len(updates) == 0 {
		return nil, errors.New("no updates")
	}
	n := &gnmi.Notification{}
	for i, u := range updates {
		p, err := ParsePath(u.Path)
		if err != nil {
			return nil, fmt.Errorf("update %d: %w", i, err)
		}
		if len(u.Value) == 0 {
			return nil, fmt.Errorf("update %d: no value", i)
		}
		v, err := providerv1alpha1.Canonicalize(u.Value)
		if err != nil {
			return nil, fmt.Errorf("update %d: %w", i, err)
		}
		n.Update = append(n.Update, &gnmi.Update{Path: p, Val: &gnmi.TypedValue{Value: &gnmi.TypedValue_JsonIetfVal{JsonIetfVal: v}}})
	}
	return gnmiPayload(&providerv1alpha1.GNMIPayload{Notifications: []*gnmi.Notification{n}}), nil
}

func loadImportRefusal(name string, raw []byte) (importRefusalCase, error) {
	var f importRefusalFile
	if err := decodeStrict(raw, &f); err != nil {
		return importRefusalCase{}, err
	}
	p, err := elementPayload(f.Config)
	if err != nil {
		return importRefusalCase{}, fmt.Errorf("config: %w", err)
	}
	if len(f.Refused) == 0 {
		return importRefusalCase{}, errors.New("refused lists no paths")
	}
	c := importRefusalCase{name: name, payload: p}
	for _, s := range f.Refused {
		rp, err := ParsePath(s)
		if err != nil {
			return importRefusalCase{}, err
		}
		c.refused = append(c.refused, rp)
	}
	return c, nil
}

func loadResourceCase(name string, raw []byte) (resourceCase, error) {
	var objs []json.RawMessage
	if err := decodeStrict(raw, &objs); err != nil {
		return resourceCase{}, err
	}
	res, err := resources(objs)
	if err != nil {
		return resourceCase{}, err
	}
	return resourceCase{name: name, resources: res}, nil
}

func loadSchema(name string, raw []byte) (schemaCase, error) {
	var f schemaFile
	if err := decodeStrict(raw, &f); err != nil {
		return schemaCase{}, err
	}
	res, err := resources(f.Resources)
	if err != nil {
		return schemaCase{}, err
	}
	if len(f.Refused) == 0 {
		return schemaCase{}, errors.New("refused lists no paths")
	}
	c := schemaCase{name: name, resources: res}
	for _, s := range f.Refused {
		p, err := ParsePath(s)
		if err != nil {
			return schemaCase{}, err
		}
		c.refused = append(c.refused, p)
	}
	return c, nil
}

// objectHeader is the part of a typed object the kit reads.
type objectHeader struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name string `json:"name"`
	} `json:"metadata"`
}

// resources turns whole typed objects into contract resources.
func resources(objs []json.RawMessage) ([]*providerv1alpha1.Resource, error) {
	if len(objs) == 0 {
		return nil, errors.New("no resources")
	}
	out := make([]*providerv1alpha1.Resource, 0, len(objs))
	for i, obj := range objs {
		var h objectHeader
		if err := json.Unmarshal(obj, &h); err != nil {
			return nil, fmt.Errorf("resource %d: %w", i, err)
		}
		if h.APIVersion == "" || h.Kind == "" || h.Metadata.Name == "" {
			return nil, fmt.Errorf("resource %d: apiVersion, kind and metadata.name are required", i)
		}
		canon, err := providerv1alpha1.Canonicalize(obj)
		if err != nil {
			return nil, fmt.Errorf("resource %d: %w", i, err)
		}
		out = append(out, &providerv1alpha1.Resource{ApiVersion: h.APIVersion, Kind: h.Kind, Name: h.Metadata.Name, Json: canon})
	}
	return out, nil
}

func gnmiPayload(body *providerv1alpha1.GNMIPayload) *providerv1alpha1.Payload {
	return &providerv1alpha1.Payload{
		Transport: providerv1alpha1.TransportGNMI,
		Body:      &providerv1alpha1.Payload_Gnmi{Gnmi: body},
	}
}

// platformDirs lists the platform directories under dir.
func platformDirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	return names, nil
}
