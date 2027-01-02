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
	var origins tracegraph.Origins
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
	var overlayFile string
	var overlayMembers []string
	var overlayMax int
	related := &cobra.Command{Use: "related SESSION", Short: "Read bounded explicit paths; empty paths mean missing proof", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if err := origins.Validate(); err != nil {
			return err
		}
		var overlay tracegraph.Manifest
		if overlayFile != "" {
			f, err := os.Open(overlayFile)
			if err != nil {
				return errors.New("cannot open citation overlay")
			}
			overlay, err = tracegraph.ReadManifest(f)
			f.Close()
			if err != nil {
				return err
			}
			// Validate the local scope and reject graph fields before any request.
			if err := tracegraph.ValidateCitationOverlay(overlay, overlayMembers, overlayMax); err != nil {
				return err
			}
		} else if cmd.Flags().Changed("overlay-members") || cmd.Flags().Changed("overlay-max-records") {
			return errors.New("overlay options require --citation-overlay")
		}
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
		if err := result.AddSourceLinks(origins); err != nil {
			return err
		}
		if overlayFile != "" {
			if err := result.ApplyCitationOverlay(overlay, overlayMembers, overlayMax, origins); err != nil {
				return err
			}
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
	related.Flags().StringVar(&origins.Dashboard, "dashboard-origin", "", "Explicit trusted dashboard origin for original-session transcript links (optional)")
	related.Flags().StringVar(&origins.Board, "board-origin", "", "Explicit trusted board origin for separate thread links (optional)")
	related.Flags().StringVar(&overlayFile, "citation-overlay", "", "Opt-in records-only local refresh output; revision-matched navigation, no sync")
	related.Flags().StringSliceVar(&overlayMembers, "overlay-members", nil, "Explicit allowed overlay namespaces (required with --citation-overlay)")
	related.Flags().IntVar(&overlayMax, "overlay-max-records", 20, "Local citation overlay record cap (1..100; max 128 KiB)")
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
	var refreshManifest, sources string
	var refreshMembers []string
	var refreshMax int
	refresh := &cobra.Command{Use: "refresh --manifest FILE --sources FILE --members NS,NS", Short: "Print refreshed metadata from selected local Kit result/history files; no sync", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		if strings.TrimSpace(refreshManifest) == "" || strings.TrimSpace(sources) == "" {
			return errors.New("--manifest and --sources are required")
		}
		f, err := os.Open(refreshManifest)
		if err != nil {
			return errors.New("cannot open manifest")
		}
		defer f.Close()
		m, err := tracegraph.ReadManifest(f)
		if err != nil {
			return err
		}
		m, err = tracegraph.Refresh(m, sources, refreshMembers, refreshMax)
		if err != nil {
			return err
		}
		b, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			return err
		}
		if len(b) > tracegraph.MaxManifestBytes {
			return errors.New("refreshed manifest exceeds 128 KiB; narrow the scope")
		}
		_, err = fmt.Fprintln(cmd.OutOrStdout(), string(b))
		return err
	}}
	refresh.Flags().StringVar(&refreshManifest, "manifest", "", "Existing explicitly scoped version-1 manifest (required)")
	refresh.Flags().StringVar(&sources, "sources", "", "Explicit local result/history source map (required; no directory scan)")
	refresh.Flags().StringSliceVar(&refreshMembers, "members", nil, "Explicit member namespaces (required)")
	refresh.Flags().IntVar(&refreshMax, "max-records", 20, "Per-category record/link/deletion and source cap (1..100)")
	cmd.AddCommand(related, sync, refresh)
	return cmd
}

func printGraphRelated(w io.Writer, result tracegraph.Result, detail bool) {
	fmt.Fprintln(w, result.Notice)
	docs := make(map[tracegraph.Ref]tracegraph.Document, len(result.Documents))
	for _, d := range result.Documents {
		if d.NavigationNotice != "" {
			fmt.Fprintf(w, "%s/%s · %s\n", d.Reference.Namespace, d.Reference.ID, d.NavigationNotice)
		}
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
	}
	for _, d := range result.Documents {
		if !detail {
			for _, source := range d.SourceLinks {
				if source.URL != "" {
					fmt.Fprintf(w, "%s/%s · %s: %s\n", d.Reference.Namespace, d.Reference.ID, source.Label, source.URL)
				}
			}
			continue
		}
		fmt.Fprintf(w, "%s/%s: %s\n", d.Reference.Namespace, d.Reference.ID, d.Record.Label)
		for _, source := range d.SourceLinks {
			b, _ := json.Marshal(source.Argv)
			fmt.Fprintf(w, "  %s (argv): %s\n", source.Label, b)
			if source.URL != "" {
				fmt.Fprintf(w, "    %s\n", source.URL)
			}
		}
		if len(d.SourceLinks) > 0 {
			continue
		}
		for _, citation := range d.Citations {
			b, _ := json.Marshal(citation)
			fmt.Fprintf(w, "  inspect (argv): %s\n", b)
		}
	}
}
