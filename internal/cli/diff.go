// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"
	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
	"go.datum.net/comet/internal/render"
	"go.datum.net/comet/pkg/declaration"
)

// The exit codes of "comet element diff", as diff(1) has them.
const (
	exitDiffers = 1
	exitFailed  = 2
)

// elementReadTimeout bounds each read from the element.
const elementReadTimeout = 30 * time.Second

// compareTimeout bounds the provider's calls of one comparison.
const compareTimeout = time.Minute

// elementCommand is what the commands that work on one named element share.
type elementCommand struct {
	cluster *clusterOptions

	// reader replaces the cluster client, for tests. The namespace is then
	// cluster.namespace.
	reader client.Reader

	// connect replaces Connect, for tests.
	connect func(context.Context, *Config, Target) (*Connection, func(), error)
}

// client returns the client and the namespace the command reads.
func (o *elementCommand) client() (client.Reader, string, error) {
	if o.reader != nil {
		return o.reader, o.cluster.namespace, nil
	}

	return o.cluster.client()
}

func newElementDiffCommand(o *elementCommand) *cobra.Command {
	var serial string
	failed := func(err error) error {
		if err == nil {
			return nil
		}

		// The element and the provider can put any text in an error.
		return &exitError{code: exitFailed, err: errors.New(printable(err.Error()))}
	}

	cmd := &cobra.Command{
		Use:   "diff <element>",
		Short: "Show how an element's config differs from its committed revision",
		Long: `Show how the config an element holds differs from its committed revision.

The committed revision is the one the element's ActivationJournal records.
The element's config under the platform's owned paths is read over gNMI and
compared with what that revision renders to, by the provider binary the
config file names for the platform. Nothing is written to the element or to
the cluster.

One line is printed per leaf that differs, sorted by path:

  + a leaf the revision sets and the element lacks
  - a leaf the element holds and the revision does not
  ~ a leaf the two hold with different values, as "element -> revision"

A value is shown only for a leaf that the revision sets.

The exit status is 0 when nothing differs, with no output, 1 when something
does, and 2 on an error.

The element must report the serial in its spec.serial. --serial names the
serial to expect of an element that has none.`,
		Args: func(cmd *cobra.Command, args []string) error {
			return failed(cobra.ExactArgs(1)(cmd, args))
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			differs, err := o.diff(cmd, args[0], serial)
			if err != nil {
				return failed(err)
			}
			if differs {
				return &exitError{code: exitDiffers}
			}

			return nil
		},
	}
	// The element is reached by name only, so of the flags Target.AddFlags
	// registers only the serial applies.
	cmd.Flags().StringVar(&serial, "serial", "", "Serial the element must report (default: the element's spec.serial)")
	cmd.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return failed(err) })

	return cmd
}

// diff prints how the element differs from its committed revision, and
// reports whether it does. It reads the journal and the revision before it
// starts a provider or opens a gNMI connection.
func (o *elementCommand) diff(cmd *cobra.Command, name, serial string) (bool, error) {
	ctx := cmd.Context()
	cfg, err := ConfigFromCommand(cmd)
	if err != nil {
		return false, err
	}
	reader, namespace, err := o.client()
	if err != nil {
		return false, err
	}
	revision, err := committedRevision(ctx, reader, namespace, name)
	if err != nil {
		return false, err
	}

	connect := o.connect
	if connect == nil {
		connect = Connect
	}
	conn, cleanup, err := connect(ctx, cfg, Target{Element: name, Namespace: namespace, Context: o.cluster.context, Serial: serial, Reader: reader})
	if err != nil {
		return false, err
	}
	defer cleanup()

	difference, err := compareCommitted(ctx, conn, revision)
	if err != nil {
		return false, fmt.Errorf("compare element %s/%s with ConfigRevision %s: %w", namespace, name, revision.Name, err)
	}
	if _, err := io.WriteString(cmd.OutOrStdout(), difference.Text); err != nil {
		return false, err
	}

	return difference.Text != "" || difference.Class != cometv1alpha1.ChangeClassNoChange, nil
}

// committedRevision returns the revision that the element's journal records
// as committed. It fails when the element does not exist, when nothing is
// committed for it, and when the revision is gone or is no longer the one
// that was committed.
func committedRevision(ctx context.Context, reader client.Reader, namespace, name string) (*cometv1alpha1.ConfigRevision, error) {
	key := client.ObjectKey{Namespace: namespace, Name: name}
	element := &cometv1alpha1.NetworkElement{}
	if err := reader.Get(ctx, key, element); err != nil {
		return nil, elementReadError(err, namespace, name)
	}

	// The journal is named after its element.
	journal := &cometv1alpha1.ActivationJournal{}
	err := reader.Get(ctx, key, journal)
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("nothing is committed for element %s/%s: it has no ActivationJournal, so there is no revision to compare it with", namespace, name)
	}
	if err != nil {
		return nil, fmt.Errorf("read the ActivationJournal of element %s/%s: %w", namespace, name, err)
	}
	committed := journal.Spec.Committed
	if committed == nil {
		return nil, fmt.Errorf("nothing is committed for element %s/%s: its ActivationJournal records no commit, so there is no revision to compare it with", namespace, name)
	}
	if want := journal.Spec.NetworkElementRef.UID; want != "" && want != string(element.UID) {
		return nil, fmt.Errorf("element %s/%s was replaced: its ActivationJournal was made for UID %s, and the element now has UID %s", namespace, name, want, element.UID)
	}

	revision := &cometv1alpha1.ConfigRevision{}
	err = reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: committed.Revision}, revision)
	if apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("ConfigRevision %s, committed at epoch %d, does not exist, so element %s/%s cannot be compared with it", committed.Revision, committed.Epoch, namespace, name)
	}
	if err != nil {
		return nil, fmt.Errorf("read ConfigRevision %s: %w", committed.Revision, err)
	}
	if revision.Spec.ActivationDependencyDigest != committed.ActivationDependencyDigest {
		return nil, fmt.Errorf("ConfigRevision %s has digest %s, and epoch %d committed digest %s", committed.Revision, revision.Spec.ActivationDependencyDigest, committed.Epoch, committed.ActivationDependencyDigest)
	}

	return revision, nil
}

// elementReadError says that the element could not be read, by name.
func elementReadError(err error, namespace, name string) error {
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("network element %q not found in namespace %q", name, namespace)
	}

	return fmt.Errorf("read network element %s/%s: %w", namespace, name, err)
}

// compareCommitted reads the element's owned config over conn and compares
// it with revision, as the agent does when it looks for drift, but with
// every changed leaf.
func compareCommitted(ctx context.Context, conn *Connection, revision *cometv1alpha1.ConfigRevision) (*render.Difference, error) {
	platform := conn.Platform
	if platform.Status.Declaration == nil {
		// The comparison classes each change by the published
		// declaration. The class is not printed, so a platform without one
		// is compared all the same.
		platform = platform.DeepCopy()
		platform.Status.Declaration = &cometv1alpha1.PlatformDeclaration{}
	}
	owned, never, err := platformPaths(platform)
	if err != nil {
		return nil, err
	}

	readCtx, cancel := context.WithTimeout(ctx, elementReadTimeout)
	identity, err := conn.Session.Identity(readCtx)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("read the element's OS version: %w", err)
	}
	readCtx, cancel = context.WithTimeout(ctx, elementReadTimeout)
	config, err := conn.Session.ReadOwned(readCtx, owned, never)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("read the owned config: %w", err)
	}

	compareCtx, cancel := context.WithTimeout(ctx, compareTimeout)
	defer cancel()
	_, difference, err := render.Compare(compareCtx, conn.Provider, render.Input{
		Revision:   revision,
		Platform:   platform,
		UnusedPort: conn.Declaration.GetUnusedPort(),
		OSTrain:    identity.OSVersion,
	}, config, render.Full)
	if refused, ok := errors.AsType[*render.RefusedError](err); ok {
		return nil, fmt.Errorf("the revision cannot be rendered for the element as it is now: %w", refused)
	}
	if err != nil {
		return nil, err
	}

	return difference, nil
}

// platformPaths parses the platform's owned and never-owned paths.
func platformPaths(platform *cometv1alpha1.Platform) (owned, never []*gpb.Path, err error) {
	for _, list := range []struct {
		from []string
		to   *[]*gpb.Path
	}{{platform.Spec.OwnedPaths, &owned}, {platform.Spec.NeverOwnedPaths, &never}} {
		for _, s := range list.from {
			p, err := declaration.ParsePath(s)
			if err != nil {
				return nil, nil, fmt.Errorf("platform %s: %w", platform.Name, err)
			}
			*list.to = append(*list.to, p)
		}
	}

	return owned, never, nil
}
