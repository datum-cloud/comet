// Copyright 2026 Datum Cloud, Inc.
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cometv1alpha1 "go.datum.net/comet/api/v1alpha1"
)

// none stands for a value that is not set.
const none = "-"

func newElementShowCommand(o *elementCommand) *cobra.Command {
	return &cobra.Command{
		Use:   "show <element>",
		Short: "Show an element's conditions, revisions and drift",
		Long: `Show what the cluster holds about one network element.

The element section has its current revision and its conditions. The
deployment section has the ConfigDeployment's source, its candidate, active,
recovery and applied revisions, the applied epoch, the staged revision and
its change class, the drift the agent reported and the deployment's
conditions. An element with no ConfigDeployment is shown as not enrolled.
The Galactic sessions section lists each BGP neighbor of the element that
comet-galactic reports on, with the node, the peer state and the fabric
revision at the other end. It is left out when no neighbor has that status.

Only the cluster is read: no provider is started and the element is not
contacted. A value that is not set is shown as "-".`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			reader, namespace, err := o.client()
			if err != nil {
				return err
			}
			key := client.ObjectKey{Namespace: namespace, Name: args[0]}

			element := &cometv1alpha1.NetworkElement{}
			if err := reader.Get(cmd.Context(), key, element); err != nil {
				return elementReadError(err, namespace, args[0])
			}
			// The deployment is named after its element.
			deployment := &cometv1alpha1.ConfigDeployment{}
			err = reader.Get(cmd.Context(), key, deployment)
			switch {
			case apierrors.IsNotFound(err):
				deployment = nil
			case err != nil:
				return fmt.Errorf("read the ConfigDeployment of element %s/%s: %w", namespace, args[0], err)
			}

			neighbors := &cometv1alpha1.BGPNeighborList{}
			if err := reader.List(cmd.Context(), neighbors, client.InNamespace(namespace)); err != nil {
				return fmt.Errorf("list the BGPNeighbors of element %s/%s: %w", namespace, args[0], err)
			}
			sessions := galacticSessions(neighbors.Items, args[0])

			// Each section is written whole and stands alone, so that
			// another can follow the last.
			sections := []func(io.Writer){
				func(w io.Writer) { showElement(w, element) },
				func(w io.Writer) { showDeployment(w, deployment) },
			}
			if len(sessions) > 0 {
				sections = append(sections, func(w io.Writer) { showGalacticSessions(w, sessions) })
			}
			var out bytes.Buffer
			for i, section := range sections {
				if i > 0 {
					out.WriteString("\n")
				}
				section(&out)
			}
			_, err = cmd.OutOrStdout().Write(out.Bytes())

			return err
		},
	}
}

// showElement writes the element section.
func showElement(w io.Writer, e *cometv1alpha1.NetworkElement) {
	_, _ = fmt.Fprintf(w, "Element %s/%s\n", printable(e.Namespace), printable(e.Name))
	current := ""
	if ref := e.Status.CurrentRevisionRef; ref != nil {
		current = ref.Name
	}
	showFields(w, field{"Current revision", current})
	showConditions(w, e.Status.Conditions)
}

// showDeployment writes the deployment section. d is nil for an element with
// no ConfigDeployment.
func showDeployment(w io.Writer, d *cometv1alpha1.ConfigDeployment) {
	_, _ = fmt.Fprintln(w, "Deployment")
	if d == nil {
		_, _ = fmt.Fprintln(w, "  Not enrolled: the element has no ConfigDeployment.")

		return
	}

	recovery := ""
	if d.Spec.Recovery != nil {
		recovery = refName(d.Spec.Recovery.TargetRevisionRef)
	}
	staged, class := "", ""
	if s := d.Status.Staged; s != nil {
		staged, class = s.Revision, string(s.Class)
	}
	epoch := ""
	if d.Status.AppliedRevision != "" || d.Status.AppliedEpoch != 0 {
		epoch = strconv.FormatInt(d.Status.AppliedEpoch, 10)
	}
	detected := ""
	if d.Status.Drift != nil {
		detected = d.Status.Drift.DetectedAt.UTC().Format(time.RFC3339)
	}
	showFields(w,
		field{"Source", string(d.Spec.Source)},
		field{"Candidate revision", refName(d.Spec.CandidateRevisionRef)},
		field{"Active revision", refName(d.Spec.ActiveRevisionRef)},
		field{"Recovery revision", recovery},
		field{"Applied revision", d.Status.AppliedRevision},
		field{"Applied epoch", epoch},
		field{"Staged revision", staged},
		field{"Staged class", class},
		field{"Drift detected", detected},
	)
	if drift := d.Status.Drift; drift != nil {
		_, _ = fmt.Fprintln(w, "  Drift paths:")
		for _, path := range drift.Paths {
			_, _ = fmt.Fprintf(w, "    %s\n", printable(path))
		}
		if len(drift.Paths) == 0 {
			_, _ = fmt.Fprintf(w, "    %s\n", none)
		}
		if drift.DiffTruncated {
			_, _ = fmt.Fprintln(w, "    (the report was cut short: run \"comet element diff\" for every leaf)")
		}
	}
	showConditions(w, d.Status.Conditions)
}

// galacticSessions returns the element's neighbors that carry a Galactic
// status, by name. The status marks a neighbor comet-galactic manages, so a
// neighbor whose fields are all empty is still listed.
func galacticSessions(neighbors []cometv1alpha1.BGPNeighbor, element string) []cometv1alpha1.BGPNeighbor {
	var sessions []cometv1alpha1.BGPNeighbor
	for _, n := range neighbors {
		if n.Spec.NetworkElementRef.Name == element && n.Status.Galactic != nil {
			sessions = append(sessions, n)
		}
	}
	slices.SortFunc(sessions, func(a, b cometv1alpha1.BGPNeighbor) int { return cmp.Compare(a.Name, b.Name) })

	return sessions
}

// showGalacticSessions writes the Galactic sessions section, one line per
// neighbor in sessions, which all carry a Galactic status.
func showGalacticSessions(w io.Writer, sessions []cometv1alpha1.BGPNeighbor) {
	_, _ = fmt.Fprintln(w, "Galactic sessions")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "  NEIGHBOR\tNODE\tPEER STATE\tFABRIC REVISION")
	for _, n := range sessions {
		g := n.Status.Galactic
		_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", orNone(n.Name), orNone(g.Node), orNone(g.PeerState), orNone(g.FabricRevision))
	}
	_ = tw.Flush()
}

func refName(ref *cometv1alpha1.RolloutObjectReference) string {
	if ref == nil {
		return ""
	}

	return ref.Name
}

// field is one named value of a section.
type field struct {
	name, value string
}

// showFields writes the fields with their values in one column.
func showFields(w io.Writer, fields ...field) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, f := range fields {
		_, _ = fmt.Fprintf(tw, "  %s:\t%s\n", f.name, orNone(f.value))
	}
	_ = tw.Flush()
}

// showConditions writes the conditions as a table, sorted by type.
func showConditions(w io.Writer, conditions []metav1.Condition) {
	if len(conditions) == 0 {
		_, _ = fmt.Fprintf(w, "  Conditions: %s\n", none)

		return
	}
	conditions = slices.Clone(conditions)
	slices.SortFunc(conditions, func(a, b metav1.Condition) int { return cmp.Compare(a.Type, b.Type) })

	_, _ = fmt.Fprintln(w, "  Conditions:")
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "    TYPE\tSTATUS\tREASON\tMESSAGE")
	for _, c := range conditions {
		_, _ = fmt.Fprintf(tw, "    %s\t%s\t%s\t%s\n", orNone(c.Type), orNone(string(c.Status)), orNone(c.Reason), orNone(c.Message))
	}
	_ = tw.Flush()
}

func orNone(value string) string {
	if value == "" {
		return none
	}

	return printable(value)
}

// printable replaces what does not print, a line break and a tab included,
// so that text from the cluster cannot move the cursor or break a column.
func printable(text string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return unicode.ReplacementChar
		}

		return r
	}, text)
}
