// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utiljson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/gnmi"
	"go.datum.net/comet/pkg/declaration"
	providerv1alpha1 "go.datum.net/comet/pkg/provider/v1alpha1"
)

// ImportProvider is the one provider call [Import] makes. The client that
// [Connect] returns is one.
type ImportProvider interface {
	Import(ctx context.Context, in *providerv1alpha1.ImportRequest, opts ...grpc.CallOption) (*providerv1alpha1.ImportResponse, error)
}

// ImportSource is what [Import] reads from: the session, provider and
// Platform of a [Connection], and how to name what it reads.
type ImportSource struct {
	// Session is the gNMI session to the element.
	Session *gnmi.Session

	// Provider serves the Platform.
	Provider ImportProvider

	// Platform is the element's Platform. Its owned and never-owned paths
	// bound what is read.
	Platform *cometv1alpha1.Platform

	// Element is the NetworkElement's name. The provider starts object
	// names with it and names it in each object.
	Element string

	// Namespace is the element's namespace, which every object gets.
	Namespace string
}

// ImportResult is what an element's owned config imports to.
type ImportResult struct {
	// Objects are the typed objects, ordered by kind and then name. Each has
	// the namespace, the label that names the deployment repo as its writer,
	// and no status. It is empty when there is a refusal.
	Objects []*unstructured.Unstructured

	// Refusals are the leaves the provider cannot represent as typed config,
	// ordered by path. With any, nothing may be written for the element: the
	// objects would lose those leaves on the first release.
	Refusals []ImportRefusal
}

// ImportRefusal is one leaf the provider refused.
type ImportRefusal struct {
	// Path is the leaf's gNMI path, or the typed field when the provider
	// names one instead.
	Path string

	// Reason is the provider's reason.
	Reason string
}

// Import reads the config under the Platform's owned paths and has the
// provider turn it into typed objects, for the OS version the element
// reports. It filters nothing: every resource the provider returns is an
// object, and every refusal is returned.
func Import(ctx context.Context, src ImportSource) (*ImportResult, error) {
	platform := src.Platform
	owned, never, err := platformPaths(platform)
	if err != nil {
		return nil, err
	}
	if len(owned) == 0 {
		return nil, fmt.Errorf("platform %s owns no paths, so there is nothing to import", platform.Name)
	}

	identity, err := src.Session.Identity(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the OS version of element %s: %w", src.Element, err)
	}
	if identity.OSVersion == "" {
		return nil, fmt.Errorf("element %s reports no OS version, so the provider cannot be asked to read its config", src.Element)
	}
	config, err := src.Session.ReadOwned(ctx, owned, never)
	if err != nil {
		return nil, fmt.Errorf("read the owned config of element %s: %w", src.Element, err)
	}

	resp, err := src.Provider.Import(ctx, &providerv1alpha1.ImportRequest{
		Target: &providerv1alpha1.Target{Platform: platform.Spec.ProviderPlatform, OsTrain: identity.OSVersion},
		Payload: &providerv1alpha1.Payload{
			Transport: providerv1alpha1.TransportGNMI,
			Body: &providerv1alpha1.Payload_Gnmi{Gnmi: &providerv1alpha1.GNMIPayload{
				Notifications: []*gpb.Notification{{Prefix: &gpb.Path{Target: src.Element}, Update: config.Updates}},
			}},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("import the config of element %s: %w", src.Element, err)
	}

	result := &ImportResult{}
	for _, r := range resp.GetRefusals() {
		path := r.GetField()
		if p := r.GetPath(); p != nil {
			path = declaration.FormatPath(p)
		}
		result.Refusals = append(result.Refusals, ImportRefusal{Path: path, Reason: r.GetReason()})
	}
	if len(result.Refusals) > 0 {
		slices.SortFunc(result.Refusals, func(a, b ImportRefusal) int {
			return cmp.Or(strings.Compare(a.Path, b.Path), strings.Compare(a.Reason, b.Reason))
		})

		return result, nil
	}

	seen := map[string]bool{}
	for _, res := range resp.GetResources() {
		obj, err := importedObject(res, src.Namespace)
		if err != nil {
			return nil, err
		}
		id := obj.GetAPIVersion() + "/" + obj.GetKind() + "/" + obj.GetName()
		if seen[id] {
			return nil, fmt.Errorf("the provider returned %s %s twice", obj.GetKind(), obj.GetName())
		}
		seen[id] = true
		result.Objects = append(result.Objects, obj)
	}
	slices.SortFunc(result.Objects, func(a, b *unstructured.Unstructured) int {
		return cmp.Or(
			strings.Compare(a.GetKind(), b.GetKind()),
			strings.Compare(a.GetName(), b.GetName()),
			strings.Compare(a.GetAPIVersion(), b.GetAPIVersion()),
		)
	})

	return result, nil
}

// platformPaths parses the Platform's owned and never-owned paths.
func platformPaths(platform *cometv1alpha1.Platform) (owned, never []*gpb.Path, err error) {
	parse := func(field string, paths []string) []*gpb.Path {
		out := make([]*gpb.Path, 0, len(paths))
		for _, s := range paths {
			p, parseErr := declaration.ParsePath(s)
			if parseErr != nil {
				err = errors.Join(err, fmt.Errorf("platform %s: %s %q: %w", platform.Name, field, s, parseErr))

				continue
			}
			out = append(out, p)
		}

		return out
	}
	owned = parse("spec.ownedPaths", platform.Spec.OwnedPaths)
	never = parse("spec.neverOwnedPaths", platform.Spec.NeverOwnedPaths)
	if err != nil {
		return nil, nil, err
	}

	return owned, never, nil
}

// kindPattern is what an imported kind must look like. The kind is part of a
// file name.
var kindPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)

// importedObject turns a provider resource into the object to commit. The
// resource's own API version, kind and name win over what its JSON says.
func importedObject(res *providerv1alpha1.Resource, namespace string) (*unstructured.Unstructured, error) {
	what := escapeControls(fmt.Sprintf("%s %q", res.GetKind(), res.GetName()))
	if res.GetApiVersion() == "" || !kindPattern.MatchString(res.GetKind()) {
		return nil, fmt.Errorf("the provider returned %s with API version %q, which is not an object", what, escapeControls(res.GetApiVersion()))
	}
	if problems := validation.IsDNS1123Subdomain(res.GetName()); len(problems) > 0 {
		return nil, fmt.Errorf("the provider returned %s, whose name is not an object name: %s", what, strings.Join(problems, "; "))
	}

	obj := &unstructured.Unstructured{}
	if err := utiljson.Unmarshal(res.GetJson(), &obj.Object); err != nil {
		return nil, fmt.Errorf("the provider returned %s as JSON that cannot be read: %w", what, err)
	}
	if obj.Object == nil {
		return nil, fmt.Errorf("the provider returned %s with no content", what)
	}
	// Of the provider's metadata only labels and annotations are kept: a
	// UID, a resource version or an owner reference has no place in a file
	// for the deployment repo.
	labels, annotations := obj.GetLabels(), obj.GetAnnotations()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[cometv1alpha1.ManagedByLabel] = cometv1alpha1.ManagedByDeploymentRepo
	delete(obj.Object, "metadata")
	delete(obj.Object, "status")
	obj.SetAPIVersion(res.GetApiVersion())
	obj.SetKind(res.GetKind())
	obj.SetName(res.GetName())
	obj.SetNamespace(namespace)
	obj.SetLabels(labels)
	if len(annotations) > 0 {
		obj.SetAnnotations(annotations)
	}

	return obj, nil
}

// maxImportFileName is the longest file name writeFile can write: a file name
// holds 255 bytes on the file systems comet runs on, and the temporary file
// beside it has up to 16 bytes more. A longer name is refused before any file
// is written, not after some were.
const maxImportFileName = 255 - 16

// importedFile is one object as YAML and the name of its file.
type importedFile struct {
	name string
	yaml []byte
}

// importedFiles encodes the objects in order, one YAML document each, in the
// file <kind in lower case>-<name>.yaml.
func importedFiles(objects []*unstructured.Unstructured) ([]importedFile, error) {
	files := make([]importedFile, 0, len(objects))
	names := map[string]string{}
	for _, obj := range objects {
		doc, err := yaml.Marshal(obj.Object)
		if err != nil {
			return nil, fmt.Errorf("encode %s %s: %w", obj.GetKind(), obj.GetName(), err)
		}
		name := strings.ToLower(obj.GetKind()) + "-" + obj.GetName() + ".yaml"
		id := obj.GetAPIVersion() + " " + obj.GetKind() + " " + obj.GetName()
		if len(name) > maxImportFileName {
			return nil, fmt.Errorf("the file name of %s is %d bytes long, and at most %d can be written", id, len(name), maxImportFileName)
		}
		if other, ok := names[name]; ok {
			return nil, fmt.Errorf("%s and %s would both be written to %s", other, id, name)
		}
		names[name] = id
		files = append(files, importedFile{name: name, yaml: doc})
	}

	return files, nil
}

// importStream joins the files into one multi-document YAML stream.
func importStream(files []importedFile) []byte {
	var b bytes.Buffer
	for _, f := range files {
		b.WriteString("---\n")
		b.Write(f.yaml)
	}

	return b.Bytes()
}

// emitImport writes the objects as one file each into dir, which it creates
// if needed, or as one stream on stdout when dir is empty. Every object is
// encoded before anything is written. A file of the same name is replaced;
// any other file stays as it is. Each file is replaced whole, but a write that
// fails part way leaves the files before it new and the rest as they were.
func emitImport(objects []*unstructured.Unstructured, dir string, stdout io.Writer) error {
	files, err := importedFiles(objects)
	if err != nil {
		return err
	}
	if dir == "" {
		_, err := stdout.Write(importStream(files))

		return err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	for _, f := range files {
		if err := writeFile(filepath.Join(dir, f.name), f.yaml); err != nil {
			return err
		}
	}

	return nil
}

// unprintable reports whether r is a control character, a format character
// such as a bidirectional override, or a line or paragraph separator.
func unprintable(r rune) bool {
	return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
}

// escapeControls replaces each control and format character in s, which can
// be text that an element sent, so it cannot move the cursor, reorder or hide
// a line of the operator's terminal.
func escapeControls(s string) string {
	if strings.IndexFunc(s, unprintable) < 0 {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if unprintable(r) {
			_, _ = fmt.Fprintf(&b, "\\u%04x", r)

			continue
		}
		b.WriteRune(r)
	}

	return b.String()
}

func newElementImportCommand(cluster *clusterOptions) *cobra.Command {
	var (
		target    Target
		outputDir string
	)

	cmd := &cobra.Command{
		Use:   "import <element>",
		Short: "Write an element's owned config as typed objects",
		Long: `Read the config an element holds under its platform's owned paths over
gNMI, and write it as typed objects in YAML, ready to commit to the
deployment repo.

The platform's provider runs on this machine and turns the config into
objects: one for each definition, whether or not anything refers to it, and
one for each port whose config is not the unused-port config. Each object has
the element's namespace and the label that names the deployment repo as its
writer.

A leaf that the provider cannot represent is refused. The command then prints
each refused path and its reason on standard error, exits with status 1 and
writes nothing, because objects without those leaves would remove them from
the element on the first release.

With --output-dir each object goes to the file <kind>-<name>.yaml in that
directory, and a file with that name is replaced. Without it the objects are
one stream on standard output. Two imports of the same config write the same
bytes.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			target.Element = args[0]
			target.Namespace = cluster.namespace
			target.Context = cluster.context
			if target.offCluster() && target.Namespace == "" {
				return errors.New("--namespace is required with --address: the objects are written for that namespace")
			}

			cfg, err := ConfigFromCommand(cmd)
			if err != nil {
				return err
			}
			conn, cleanup, err := Connect(cmd.Context(), cfg, target)
			if err != nil {
				return err
			}
			defer cleanup()

			namespace := target.Namespace
			if conn.Element != nil {
				namespace = conn.Element.Namespace
			}
			result, err := Import(cmd.Context(), ImportSource{
				Session:   conn.Session,
				Provider:  conn.Provider,
				Platform:  conn.Platform,
				Element:   target.Element,
				Namespace: namespace,
			})
			if err != nil {
				return err
			}
			if n := len(result.Refusals); n > 0 {
				for _, r := range result.Refusals {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s\n", escapeControls(r.Path), escapeControls(r.Reason))
				}

				return fmt.Errorf("the provider of platform %s cannot represent %d of the leaves that element %s holds; nothing written", conn.Platform.Name, n, target.Element)
			}

			if len(result.Objects) == 0 {
				// Not an error: an element can hold only unused ports. But
				// owned paths that name nothing the element has look the same.
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "element %s holds no config to import under the owned paths of platform %s; nothing written\n", target.Element, conn.Platform.Name)

				return nil
			}

			return emitImport(result.Objects, outputDir, cmd.OutOrStdout())
		},
	}
	target.AddFlags(cmd.Flags())
	cmd.Flags().StringVarP(&outputDir, "output-dir", "o", "", "directory to write one file per object into (default: one stream on standard output)")

	return cmd
}
