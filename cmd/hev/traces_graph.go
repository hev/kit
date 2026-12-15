package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/hev/kit/internal/tracegraph"
	"github.com/spf13/cobra"
)

func newTracesGraphCmd() *cobra.Command {
	var endpoint, workspace, graph string
	var timeout time.Duration
	cmd := &cobra.Command{Use: "graph", Short: "Opt-in metadata sync and cited, directed Layer paths", Long: `Use an explicitly configured private Layer named graph. No default endpoint,
background sync, transcript upload or relationship inference. Sync reads only an
explicit bounded metadata manifest. Layer owns edges, revisions and traversal.
See docs/traces-graph.md for manifest format, replay and invalidation rules.`}
	cmd.PersistentFlags().StringVar(&endpoint, "endpoint", "", "Explicit private Layer origin (required; loopback HTTP or HTTPS)")
	cmd.PersistentFlags().StringVar(&workspace, "workspace", "", "Graph anchor namespace (required)")
	cmd.PersistentFlags().StringVar(&graph, "graph", "", "Named graph (required)")
	cmd.PersistentFlags().DurationVar(&timeout, "timeout", 10*time.Second, "Deadline for the entire command (maximum 2m)")
	client := func() (*tracegraph.Client, error) {
		if timeout <= 0 || timeout > 2*time.Minute {
			return nil, errors.New("timeout must be greater than zero and at most 2m")
		}
		return tracegraph.New(endpoint, workspace, graph, os.Getenv("HEV_TRACE_GRAPH_KEY"))
	}
	var namespace string
	var limits tracegraph.Limits
	var jsonOut, detail bool
	related := &cobra.Command{Use: "related SESSION", Short: "Read bounded explicit paths; empty paths mean missing proof", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		c, err := client()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
		defer cancel()
		result, err := c.Related(ctx, tracegraph.ID{Namespace: namespace, ID: args[0]}, limits)
		if err != nil {
			return err
		}
		if jsonOut {
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetIndent("", "  ")
			return enc.Encode(result)
		}
		printGraphRelated(cmd.OutOrStdout(), result, detail)
		return nil
	}}
	related.Flags().StringVar(&namespace, "namespace", "traces", "Seed graph member namespace")
	related.Flags().IntVar(&limits.Depth, "depth", 3, "Maximum hops (1..8)")
	related.Flags().IntVar(&limits.Fanout, "fanout", 16, "Candidates per node (1..64)")
	related.Flags().IntVar(&limits.Work, "work", 128, "Logical candidates and source reads (1..4096)")
	related.Flags().IntVar(&limits.Output, "output", 20, "Maximum returned paths (1..256)")
	related.Flags().BoolVar(&detail, "detail", false, "Include complete revisioned provenance and Kit inspection commands")
	related.Flags().BoolVar(&jsonOut, "json", false, "Export actual Layer paths, labels and source citation argv as JSON")
	var manifest string
	var members []string
	var max int
	sync := &cobra.Command{Use: "sync --manifest FILE --members NS,NS", Short: "Sync only explicitly scoped metadata and links from a local manifest", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		c, err := client()
		if err != nil {
			return err
		}
		if strings.TrimSpace(manifest) == "" {
			return errors.New("--manifest is required")
		}
		f, err := os.Open(manifest)
		if err != nil {
			return errors.New("cannot open manifest")
		}
		defer f.Close()
		m, err := tracegraph.ReadManifest(f)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
		defer cancel()
		if err := c.Sync(ctx, m, members, max); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Synced %d metadata records, %d explicit links; applied %d deletions.\n", len(m.Records), len(m.Links), len(m.DeleteLinks)+len(m.DeleteRecords))
		return nil
	}}
	sync.Flags().StringVar(&manifest, "manifest", "", "Explicit local version-1 metadata manifest (required; max 128 KiB)")
	sync.Flags().StringSliceVar(&members, "members", nil, "Explicit immutable member namespace set (required)")
	sync.Flags().IntVar(&max, "max-records", 20, "Per-category record/link/deletion cap (1..100)")
	cmd.AddCommand(related, sync)
	return cmd
}

func printGraphRelated(w io.Writer, result tracegraph.Result, detail bool) {
	fmt.Fprintln(w, result.Notice)
	docs := make(map[tracegraph.Ref]tracegraph.Document, len(result.Documents))
	for _, d := range result.Documents {
		docs[d.Reference] = d
	}
	short := func(s string, n int) string {
		r := []rune(s)
		if len(r) > n {
			return string(r[:n]) + "…"
		}
		return s
	}
	vertex := func(r tracegraph.Ref) string {
		name := docs[r].Record.Label
		if name == "" {
			name = r.ID
		}
		revision := strings.TrimPrefix(r.Revision, "sha256:")
		return fmt.Sprintf("%s [%s/%s @%s]", short(name, 48), r.Namespace, short(r.ID, 12), short(revision, 8))
	}
	for i, p := range result.Paths {
		if len(p.Vertices) == 0 {
			continue
		}
		fmt.Fprintf(w, "%d. %s", i+1, vertex(p.Vertices[0]))
		for _, l := range p.Links {
			fmt.Fprintf(w, " --%s [%s]--> %s", l.Kind, short(l.ID, 12), vertex(l.To))
		}
		fmt.Fprintln(w)
		if detail {
			for _, l := range p.Links {
				fmt.Fprintf(w, "  link: %s\n", l.ID)
				for _, r := range l.Provenance {
					fmt.Fprintf(w, "    provenance: %s/%s @ %s\n", r.Namespace, r.ID, r.Revision)
				}
			}
		}
	}
	fmt.Fprintf(w, "%d bounded paths; %d source documents.\n", len(result.Paths), len(result.Documents))
	if !detail {
		fmt.Fprintln(w, "Use --detail for full provenance and Kit inspection commands; --json exports complete paths.")
		return
	}
	for _, d := range result.Documents {
		fmt.Fprintf(w, "%s/%s: %s\n", d.Reference.Namespace, d.Reference.ID, d.Record.Label)
		for _, citation := range d.Citations {
			b, _ := json.Marshal(citation)
			fmt.Fprintf(w, "  inspect (argv): %s\n", b)
		}
	}
}
