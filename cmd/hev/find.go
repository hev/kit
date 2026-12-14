package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/hev/kit/internal/harness"
	"github.com/hev/kit/internal/layerenv"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hev/kit/internal/archive"
	"github.com/hev/kit/internal/daemon"
	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/grep"
	"github.com/hev/kit/internal/index"
	"github.com/hev/kit/internal/layer"
	"github.com/hev/kit/internal/redact"
	"github.com/hev/kit/internal/trace"
	"github.com/spf13/cobra"
)

func layerKey() (string, error) { return daemon.LayerKey() }

// client is the Layer client for commands that only exist on Layer. With no
// key it fails with errNeedsKey rather than falling back to files.
func client(namespace string) (*layer.Client, error) {
	t, err := openTarget(namespace, os.Stderr)
	if err != nil {
		return nil, err
	}
	if t.Files != nil {
		return nil, errNeedsKey
	}
	return t.Layer, nil
}

func envOr(k, def string) string {
	if v := layerenv.Get(k); v != "" {
		return v
	}
	return def
}

var (
	queryNamespace string
	queryTopK      int
	queryPlan      string
	queryWorkdir   string
	queryHost      string
	queryHarness   string
	querySince     string
	queryJSON      bool
	queryAlso      []string
	queryRegex     bool
)

// queryHit is the --json shape: the full chunk text plus the coordinates an
// agent needs to open the turn with hev traces show.
type queryHit struct {
	Path      string `json:"path,omitempty"`
	Project   string `json:"project,omitempty"`
	Host      string `json:"host,omitempty"`
	VersionID string `json:"version_id,omitempty"`
	SessionID string `json:"session_id"`
	TurnUUID  string `json:"turn_uuid"`
	TS        string `json:"ts"`
	Harness   string `json:"harness"`
	Role      string `json:"role"`
	BlockType string `json:"block_type"`
	ToolName  string `json:"tool_name,omitempty"`
	Sidechain bool   `json:"is_sidechain,omitempty"`
	Workdir   string `json:"workdir,omitempty"`
	Plan      string `json:"plan,omitempty"`
	PR        string `json:"pr,omitempty"`
	Text      string `json:"text"`
	// Snippet is the text around the first match, on the file archive.
	Snippet string `json:"snippet,omitempty"`
}

func queryHitOf(h layer.Hit) queryHit {
	return queryHit{SessionID: h.SessionID, TurnUUID: h.TurnUUID, TS: h.TS, Harness: h.Harness,
		Role: h.Role, BlockType: h.BlockType, ToolName: h.ToolName, Sidechain: h.Sidechain,
		Path: h.Path, Project: h.Project, Host: h.Host, VersionID: h.VersionID, Workdir: h.Workdir, Plan: h.Plan, PR: h.PR, Text: h.Text}
}

var queryOrder, queryContext string

// queryFilter ANDs every scoping flag that was set. Chunk ts is RFC 3339 UTC,
// so a string Gte is a time bound.
func queryFilter(now time.Time) (any, error) {
	var clauses []any
	if queryOrder != "" {
		clauses = append(clauses, []any{"order", "Eq", queryOrder})
	}
	if queryPlan != "" {
		clauses = append(clauses, []any{"plan", "Eq", queryPlan})
	}
	if queryWorkdir != "" {
		clauses = append(clauses, []any{"workdir", "Eq", queryWorkdir})
	}
	if queryHarness != "" {
		clauses = append(clauses, []any{"harness", "Eq", queryHarness})
	}
	if querySince != "" {
		d, err := parseSinceDuration(querySince)
		if err != nil {
			return nil, err
		}
		clauses = append(clauses, []any{"ts", "Gte", now.Add(-d).UTC().Format(time.RFC3339)})
	}
	switch len(clauses) {
	case 0:
		return nil, nil
	case 1:
		return clauses[0], nil
	default:
		return []any{"And", clauses}, nil
	}
}

var queryCmd = &cobra.Command{
	Use: "query <query>",

	Short: "Search your traces (grep in files; semantic + full-text on hev layer)",
	Long: `Search the trace archive.

When signed in to Kit, --order NAME limits every phrasing to that exact
dispatch order before ranking. Combine it with --harness and --since.
Kit rounds --since up to 7, 30 or 90 days, then all time. Results include
one best passage per session. --plan, --workdir, --context and --regex
are unavailable. --namespace selects Layer and cannot be combined with
--order while signed in.

With no hev layer key (Starter Kit) the archive is files on this machine and
search is grep: a chunk matches when it contains every word of the query
(case-insensitive; "the", "why" and other stopwords are dropped, simple
plurals fold), and hits rank by how many distinct words they contain, then
newest first. Nothing is matched by meaning, so use the words you expect in
the text: an error string, a flag, a file name. ripgrep runs the search when
rg is on PATH; otherwise kit reads the files itself. --regex takes the query
as one Go regular expression instead (prefix (?i) to ignore case).

With a hev layer key retrieval is hybrid and runs entirely in the store: the
query is embedded server-side for the semantic leg, BM25 scores the same text
for the lexical leg, and the two are fused by reciprocal rank.

--also adds another phrasing of the same question (up to eight in all). On
hev layer each rides as an extra leg and the store fuses them; on files a
chunk that matches any phrasing is a hit (OR), ranked by the distinct words it
contains across all of them. Mix a natural-language phrasing with the literal
tokens you expect.

On files and Layer, --order, --context, --plan, --workdir, --harness and
--since are ANDed. --context takes a dispatch context bundle digest (from
hev dispatch show) and keeps chunks from the worker sessions given it.
--json prints full chunk text with the session and turn ids, for agents and
scripts; open a hit's context with hev traces show --json <session-id>.

  hev traces search "why did the hev layer preflight fail"
  hev traces search "why did the preflight fail" --also "HEVLAYER_API_KEY 401"
  hev traces search --regex '(?i)exit (status|code) 13[0-9]'
  hev traces search --order explain-project "architecture"
  hev traces search --plan scoped-key-leak "what did the worker try"
  hev traces search --since 7d --harness codex --json "flaky deploy"`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if queryHost != "" {
			return fmt.Errorf("--host is not supported yet: chunk rows do not record the capturing machine")
		}
		if len(queryAlso)+1 > layer.MaxPhrasings {
			return fmt.Errorf("1–%d phrasings per query, got %d", layer.MaxPhrasings, len(queryAlso)+1)
		}
		queryOrder = ""
		if cmd.Flags().Changed("order") {
			names, err := cmd.Flags().GetStringArray("order")
			if err != nil || len(names) != 1 || names[0] == "" {
				return fmt.Errorf("--order requires exactly one dispatch order name")
			}
			queryOrder = names[0]
		}
		tag, err := dispatchTagFlag(cmd)
		if err != nil {
			return err
		}
		k := kitSignedIn()
		if k != nil && tag != "" {
			return fmt.Errorf("--tag is unavailable for signed-in Kit search")
		}
		if k != nil && queryOrder != "" && cmd.Flags().Changed("namespace") {
			return fmt.Errorf("--namespace cannot be combined with --order when signed in to Kit")
		}
		if k != nil && queryNamespace == "" {
			if (cmd.Flags().Changed("since") && strings.TrimSpace(querySince) == "") ||
				(cmd.Flags().Changed("harness") && strings.TrimSpace(queryHarness) == "") {
				return fmt.Errorf("--since and --harness require non-empty values when supplied")
			}
			for _, name := range []string{"plan", "workdir", "context", "host"} {
				if cmd.Flags().Changed(name) {
					return fmt.Errorf("--%s is unavailable when signed in to Kit", name)
				}
			}
			return runKitSearch(cmd.Context(), cmd.OutOrStdout(), kitClient(k), append([]string{strings.Join(args, " ")}, queryAlso...), queryTopK, queryJSON)
		}
		filter, err := queryFilter(time.Now())
		if err != nil {
			return err
		}
		if tag != "" {
			filter = layer.And(filter, []any{"dispatch_tag", "Eq", tag})
		}
		cl, err := traces(queryNamespace)
		if err != nil {
			return err
		}
		if len(queryAlso)+1 > layer.MaxPhrasings {
			return fmt.Errorf("1–%d phrasings per query, got %d", layer.MaxPhrasings, len(queryAlso)+1)
		}
		lexical := isLexical(cl)
		regex, _ := cl.(archive.RegexSearcher)
		if queryRegex && regex == nil {
			return fmt.Errorf("--regex searches the file archive; hev layer search is semantic and full-text (drop --regex)")
		}
		if queryRegex && len(queryAlso) > 0 {
			return fmt.Errorf("--regex takes one expression; put alternatives in it with |")
		}
		var q *grep.Query
		if lexical {
			fmt.Fprintln(os.Stderr, "search is grep (no hev layer key): a hit contains every word of a phrasing, not its meaning; add --also phrasings with the exact words you expect")
			if queryRegex {
				q, err = grep.CompileRegex(strings.Join(args, " "))
			} else {
				q, err = grep.Compile(append([]string{strings.Join(args, " ")}, queryAlso...))
			}
			if err != nil {
				return err
			}
		}
		if queryContext != "" {
			// Chunks carry no context digest; scope them through the session
			// rows that do.
			list := cl.ListSessionRows
			if ix, ok := cl.(interface {
				ListSessionIndexRows(int, any) ([]trace.SessionRow, error)
			}); ok {
				// Layer can fetch just the identity columns.
				list = ix.ListSessionIndexRows
			}
			rows, err := list(-1, []any{"context_digest", "Eq", queryContext})
			if err != nil {
				return err
			}
			if len(rows) == 0 {
				fmt.Println("nothing found: no indexed session was given context " + queryContext)
				return nil
			}
			filter = contextChunkFilter(filter, rows)
		}
		var hits []layer.Hit
		if queryRegex {
			hits, err = regex.SearchRegex(strings.Join(args, " "), queryTopK, filter)
		} else {
			hits, err = cl.SearchPhrasings(append([]string{strings.Join(args, " ")}, queryAlso...), queryTopK, filter)
		}
		if err != nil {
			return err
		}
		for _, h := range hits {
			if tag != "" && h.DispatchTag != tag {
				return fmt.Errorf("trace archive did not honor --tag")
			}
		}
		// The fused set can hold up to one top_k per leg; --top is the
		// caller's budget.
		if queryTopK > 0 && len(hits) > queryTopK {
			hits = hits[:queryTopK]
		}
		if queryJSON {
			out := make([]queryHit, len(hits))
			for i, h := range hits {
				out[i] = queryHitOf(h)
				if q != nil {
					out[i].Snippet = q.Snippet(h.Text, 240)
				}
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			return enc.Encode(out)
		}
		if len(hits) == 0 {
			fmt.Println("nothing found")
			return nil
		}
		bold, dim, reset := "\033[1m", "\033[2m", "\033[0m"
		if !isTerminal(os.Stdout) || os.Getenv("NO_COLOR") != "" {
			bold, dim, reset = "", "", ""
		}
		for _, h := range hits {
			when := h.TS
			if t, err := time.Parse(time.RFC3339, h.TS); err == nil {
				when = t.Local().Format("2006-01-02 15:04")
			}
			head := fmt.Sprintf("%s  %s  %s/%s", when, h.Harness, h.Role, h.BlockType)
			if h.ToolName != "" {
				head += "  " + h.ToolName
			}
			if h.Plan != "" {
				head += "  plan=" + h.Plan
			}
			if h.Workdir != "" {
				head += "  " + h.Workdir
			}
			fmt.Printf("\n%s%s%s\n", bold, head, reset)
			if q != nil {
				fmt.Printf("  %s\n", q.Snippet(h.Text, 400))
			} else {
				fmt.Printf("  %s\n", oneParagraph(h.Text, 400))
			}
			if h.Path != "" {
				fmt.Printf("  path=%s  project=%s  host=%s\n", h.Path, h.Project, h.Host)
			} else {
				fmt.Printf("  %ssession %s  turn %s%s\n", dim, h.SessionID, h.TurnUUID, reset)
			}
		}
		return nil
	},
}

func oneParagraph(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len([]rune(s)) <= max {
		return s
	}
	return string([]rune(s)[:max]) + "…"
}

var (
	indexNamespace string
	indexTiers     []string
	indexLimit     int
	indexForce     bool
	indexDryRun    bool
	indexReadSide  bool
	indexAllowLoss bool
	indexWorkers   int
	indexRoot      string
	indexSummarize bool
)

var indexCmd = &cobra.Command{
	Use:   "index",
	Short: "Index local agent transcripts into the trace archive",
	Long: `Read agent session transcripts and upsert them as searchable chunks.

Units whose size and mtime have not moved are skipped, so re-running is cheap.
Chunk ids are content-addressed, so re-running is also safe: a chunk that has
already landed upserts over itself rather than duplicating.

Tiers rank blocks by value per byte. text and tool_use are indexed by default;
tool_result is most of the bytes and the least of what anyone searches for, so
it is opt-in.

  hev index                          text + tool_use
  hev index --tier all               everything
  hev index --limit 20 --dry-run     see what it would do`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if indexWorkers < 1 || indexWorkers > 8 || (indexWorkers > 1 && (!indexReadSide || indexSummarize)) {
			return fmt.Errorf("--workers must be 1–8; values above 1 require --read-side without --summarize")
		}
		if indexSummarize && indexDryRun {
			return fmt.Errorf("--summarize and --dry-run cannot be used together")
		}
		w, err := currentWorkspace()
		if err != nil {
			return err
		}
		claudeRoot := indexRoot
		if claudeRoot == "" {
			claudeRoot = trace.DefaultClaudeRoot()
		}

		var tiers []trace.Tier
		for _, t := range indexTiers {
			switch strings.ToLower(t) {
			case "all":
				tiers = append(tiers, trace.TierText, trace.TierToolUse, trace.TierToolResult)
			case "text":
				tiers = append(tiers, trace.TierText)
			case "tool_use":
				tiers = append(tiers, trace.TierToolUse)
			case "tool_result":
				tiers = append(tiers, trace.TierToolResult)
			default:
				return fmt.Errorf("unknown tier %q (text, tool_use, tool_result, all)", t)
			}
		}

		cl, images, err := tracesWithImages(indexNamespace)
		if err != nil && !indexDryRun {
			return err
		}
		if err != nil {
			cl = nil
		}
		st := index.LoadState()
		cfg, err := daemon.LoadConfig()
		if err != nil {
			return err
		}
		piRoot := cfg.PiSessionsDir
		sources := trace.Sources(map[string]string{harness.Claude: claudeRoot, harness.Pi: piRoot, harness.OpenCode: cfg.OpenCodeDataDir, harness.Agy: cfg.AgyDataDir})
		if w.IsolatedStorage() {
			if indexRoot != "" {
				return fmt.Errorf("workspace boundary: configure the workspace's Claude profile instead of passing --root")
			}
			sources = trace.WorkspaceSources(w)
			st = index.LoadStateAt(filepath.Join(w.Root(), "index-state.json"))
		}
		rep := &index.Report{}
		existingSummaries := map[string]string{}
		existingSessions := map[string]bool{}
		if indexSummarize {
			// Before any title is generated: a store or gateway that takes no
			// patches would throw them all away.
			if err := cl.SummariesServed(); err != nil {
				return err
			}
			rows, err := cl.ListSessionRows(-1, nil)
			if err != nil {
				return fmt.Errorf("list sessions before summarizing: %w", err)
			}
			for _, row := range rows {
				existingSessions[row.SessionID] = true
				if summary := strings.TrimSpace(row.Summary); summary != "" {
					existingSummaries[row.SessionID] = summary
				}
			}
		}
		found := false
		for _, src := range sources {
			if _, err := os.Stat(sourceRoot(src)); err != nil {
				if indexRoot != "" && sourceRoot(src) == claudeRoot {
					return fmt.Errorf("no transcripts at %s", claudeRoot)
				}
				// A missing source root can still own archived secrets. Run
				// upgrade cleanup before skipping ordinary ingestion.
				if !indexDryRun {
					missing, err := index.Run(src, cl, st, index.Options{MigrateArchive: true, AllowSourceLoss: indexAllowLoss})
					if err != nil {
						return err
					}
					if len(missing.RemovedMissingSessions) > 0 {
						fmt.Fprintf(os.Stderr, "archive upgrade removed sessions with missing sources: %s\n", strings.Join(missing.RemovedMissingSessions, ", "))
					}
				}
				continue
			}
			found = true
			fmt.Fprintf(os.Stderr, "indexing %s\n", src.Describe())
			var one *index.Report
			if indexSummarize {
				one, err = index.Summarize(src, cl, 200, nil, existingSessions, func(session trace.SessionRow) (string, error) {
					if summary := existingSummaries[session.SessionID]; summary != "" {
						return summary, nil
					}
					// Generate after local harness titles have landed, from the
					// authoritative archive rows and with bounded concurrency.
					return "", nil
				}, func(done, total int, unit string) {
					fmt.Fprintf(os.Stderr, "\r\033[K  %d/%d %s", done, total, truncLeft(unit, 60))
				}, indexAllowLoss)
			} else {
				one, err = index.Run(src, cl, st, index.Options{
					MigrateArchive:  true,
					AllowSourceLoss: indexAllowLoss,
					Tiers:           tiers,
					Limit:           indexLimit,
					Force:           indexForce,
					DryRun:          indexDryRun,
					ReadSide:        indexReadSide,
					Images:          images,
					Workers:         indexWorkers,
					Progress: func(done, total int, unit string) {
						fmt.Fprintf(os.Stderr, "\r\033[K  %d/%d %s", done, total, truncLeft(unit, 60))
					},
				})
			}
			fmt.Fprintln(os.Stderr)
			if err != nil {
				return err
			}
			fmt.Printf("%-11s %d units seen, %d indexed, %d unchanged, %d embedding tokens\n",
				sourceHarness(src), one.UnitsSeen, one.UnitsIndexed, one.UnitsSkipped, one.EmbeddingTokens)
			if len(one.RemovedMissingSessions) > 0 {
				fmt.Fprintf(os.Stderr, "archive upgrade removed sessions with missing sources: %s\n", strings.Join(one.RemovedMissingSessions, ", "))
			}
			addIndexReport(rep, one)
		}
		if indexSummarize {
			// A session may outlive its local transcript; that is the point of the
			// archive. Re-read the session namespace after applying local harness
			// titles and generate from the stored first prompt for anything left.
			rows, err := cl.ListSessionRows(-1, nil)
			if err != nil {
				return fmt.Errorf("list sessions after harness titles: %w", err)
			}
			changed, summaryErrors := claudeSummaries(rows)
			rep.Errors = append(rep.Errors, summaryErrors...)
			for start := 0; start < len(changed); start += 200 {
				end := start + 200
				if end > len(changed) {
					end = len(changed)
				}
				result, err := cl.PatchSessionSummaries(changed[start:end])
				if err != nil {
					return fmt.Errorf("write generated session summaries: %w", err)
				}
				rep.SessionRowsUpserted += result.RowsUpserted
			}
		}
		if !found {
			return fmt.Errorf("no transcripts at %s or %s", claudeRoot, trace.DefaultCodexRoot())
		}
		if sw, ok := cl.(index.SpanWriter); ok && !indexSummarize && indexLimit == 0 {
			// This host's dispatch runs, as trace facts for the Asks view on
			// other hosts sharing the archive. An archive in files is this
			// host's alone; its dashboard reads the run records directly.
			spans, err := index.RunWorkspaceTraceSpans(dispatch.Root(), w.Name, sw, st, indexDryRun)
			if err != nil {
				return err
			}
			rep.Errors = append(rep.Errors, spans.Errors...)
			fmt.Printf("trace spans %d seen, %d written, %d unchanged\n", spans.UnitsSeen, spans.UnitsIndexed, spans.UnitsSkipped)
		}
		if !indexDryRun && !indexSummarize {
			if err := st.Save(); err != nil {
				fmt.Fprintf(os.Stderr, "warning: could not save index state: %v\n", err)
			}
		}
		fmt.Printf("units   %d seen, %d indexed, %d unchanged\n", rep.UnitsSeen, rep.UnitsIndexed, rep.UnitsSkipped)
		fmt.Printf("content %d turns → %d chunks, %d blocks, %d sessions\n", rep.Turns, rep.Chunks, rep.Blocks, rep.Sessions)
		if indexDryRun {
			fmt.Println("dry run — nothing written")
		} else {
			fmt.Printf("written %d chunk, %d block, %d session rows; %d embedding tokens\n",
				rep.RowsUpserted, rep.BlockRowsUpserted, rep.SessionRowsUpserted, rep.EmbeddingTokens)
		}
		if im := rep.Images; im.Seen > 0 {
			where := "not stored (no image store)"
			if images != nil && images.Off {
				where = "not stored: image capture is off ([capture] images)"
			} else if images != nil && images.Store != nil && !indexDryRun {
				where = "kept in " + images.Store.Dir()
			}
			fmt.Printf("images  %d seen, %d stored (%d new), %d skipped; %s\n", im.Seen, im.Stored, im.Created, im.Skipped, where)
		}
		for _, e := range rep.Errors {
			fmt.Fprintf(os.Stderr, "error: %s\n", e)
		}
		if indexSummarize && len(rep.Errors) > 0 {
			return fmt.Errorf("could not summarize %d session(s)", len(rep.Errors))
		}
		return nil
	},
}

func sourceRoot(src trace.Source) string {
	root, _ := trace.SourceInfo(src)
	return root
}

func sourceHarness(src trace.Source) string {
	_, name := trace.SourceInfo(src)
	if name == "" {
		return "unknown"
	}
	return name
}

func addIndexReport(dst, src *index.Report) {
	if dst.Redactions == nil {
		dst.Redactions = map[string]int{}
	}
	dst.Redactions.Add(src.Redactions)
	dst.UnitsSeen += src.UnitsSeen
	dst.UnitsIndexed += src.UnitsIndexed
	dst.UnitsSkipped += src.UnitsSkipped
	dst.Turns += src.Turns
	dst.Chunks += src.Chunks
	dst.Blocks += src.Blocks
	dst.Sessions += src.Sessions
	dst.RowsUpserted += src.RowsUpserted
	dst.BlockRowsUpserted += src.BlockRowsUpserted
	dst.SessionRowsUpserted += src.SessionRowsUpserted
	dst.EmbeddingTokens += src.EmbeddingTokens
	dst.Images.Add(src.Images)
	dst.Errors = append(dst.Errors, src.Errors...)
}

func truncLeft(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return "…" + string(r[len(r)-max:])
}

func init() {
	queryCmd.Flags().StringArray("order", nil, "Only results for this exact dispatch order `name`")
	queryCmd.Flags().StringArray("tag", nil, "Only chunks indexed with this dispatch tag")
	queryCmd.Flags().StringVar(&queryContext, "context", "", "Only chunks from dispatch worker sessions given this context bundle digest")
	queryCmd.Flags().StringVar(&queryNamespace, "namespace", "", "Layer namespace (default $HEVLAYER_NAMESPACE or hev-traces)")
	queryCmd.Flags().IntVar(&queryTopK, "top", 8, "results to return")
	addLimitAlias(queryCmd, &queryTopK)
	queryCmd.Flags().StringVar(&queryPlan, "plan", "", "only chunks from this plan")
	queryCmd.Flags().StringVar(&queryWorkdir, "workdir", "", "only chunks from this working directory")
	queryCmd.Flags().StringVar(&queryHost, "host", "", "only chunks captured on this machine")
	_ = queryCmd.Flags().MarkHidden("host")
	queryCmd.Flags().StringVar(&queryHarness, "harness", "", "only chunks from this harness (claude_code, codex, dot, pi, opencode, agy or grok)")
	queryCmd.Flags().StringVar(&querySince, "since", "", "only chunks from within this window (e.g. 2h, 7d)")
	queryCmd.Flags().StringArrayVar(&queryAlso, "also", nil, "another phrasing of the same question (repeatable, up to 8 in all); fused on hev layer, OR on files")
	queryCmd.Flags().BoolVar(&queryRegex, "regex", false, "file archive: take the query as one Go regular expression")
	queryCmd.Flags().BoolVar(&queryJSON, "json", false, "print hits as JSON with full text and turn ids")

	indexCmd.Flags().StringVar(&indexNamespace, "namespace", "", "Layer namespace (default $HEVLAYER_NAMESPACE or hev-traces)")
	indexCmd.Flags().StringSliceVar(&indexTiers, "tier", nil, "text, tool_use, tool_result, or all (default text,tool_use)")
	indexCmd.Flags().IntVar(&indexLimit, "limit", 0, "stop after this many transcripts")
	indexCmd.Flags().BoolVar(&indexForce, "force", false, "re-index units even if unchanged")
	indexCmd.Flags().BoolVar(&indexDryRun, "dry-run", false, "parse and chunk without writing")
	indexCmd.Flags().IntVar(&indexWorkers, "workers", 1, "concurrent read-side transcripts (1–8; requires --read-side above 1)")
	indexCmd.Flags().BoolVar(&indexReadSide, "read-side", false, "write only the blocks and sessions namespaces; no chunks, no embedding (use with --force to backfill)")
	indexCmd.Flags().BoolVar(&indexAllowLoss, "allow-source-loss", false, "let the archive migration permanently remove sessions whose source transcripts are missing")
	indexCmd.Flags().StringVar(&indexRoot, "root", "", "Claude transcript root (default ~/.claude/projects; Codex is always ~/.codex/sessions, dot ~/.dot/traces)")
	indexCmd.Flags().BoolVar(&indexSummarize, "summarize", false, "fill missing session summaries using harness titles or local Claude Haiku")
}

func claudeSummary(session trace.SessionRow) (string, error) {
	titles, err := claudeSummaryBatch([]trace.SessionRow{session})
	if err != nil {
		return "", err
	}
	return titles[0], nil
}

func claudeSummaryBatch(sessions []trace.SessionRow) ([]string, error) {
	if len(sessions) > summaryBatchSize {
		return nil, fmt.Errorf("summary batch exceeds %d sessions", summaryBatchSize)
	}
	scrubber, err := redact.Load()
	if err != nil {
		return nil, err
	}
	type promptSession struct {
		FirstPrompt string `json:"first_prompt"`
	}
	input := make([]promptSession, len(sessions))
	for i, session := range sessions {
		clean, _ := scrubber.Text(trace.RequestText(session.FirstPrompt))
		firstPrompt := []rune(clean)
		if len(firstPrompt) > 1000 {
			firstPrompt = firstPrompt[:1000]
		}
		input[i].FirstPrompt = string(firstPrompt)
	}
	rawInput, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	schema := fmt.Sprintf(`{"type":"object","properties":{"titles":{"type":"array","items":{"type":"object","properties":{"task_present":{"type":"boolean"},"summary":{"type":"string"}},"required":["task_present","summary"],"additionalProperties":false},"minItems":%d,"maxItems":%d}},"required":["titles"]}`, len(sessions), len(sessions))
	prompt := "Write a short plain-language one-line summary of what each coding-agent session worked on, based only on the archived prompt. Do not invent outcomes. For each input return an object {\"task_present\":true,\"summary\":\"...\"}; use task_present=false and an empty summary only when the input is purely injected harness context (AGENTS.md/CLAUDE.md instruction text, environment_context, permission/sandbox text) with no job. A role or persona plus a job to do counts as a task. Task examples: You are the sous chef making one bounded delivery decision for oven-84 (summary: Sous chef delivery decision for oven-84); You are the gaffer for job x6rucn, coordinate this job; Begin a fresh shift, You are the BOH Expediter; Run one iteration of the @hevmind X loop. Name the job in the summary. Never summarize setup as work. Write a concise one-line title for each coding-agent session in the JSON array, preserving array order. Return exactly one title per input through the requested schema.\n\nSessions:\n" + string(rawInput)
	// Title generation is plumbing, not an operator trace. Persistence would
	// let an index loop archive each summarizer invocation as another empty
	// session, making backfill manufacture the work it is trying to finish.
	ctx, cancel := context.WithTimeout(context.Background(), summaryTimeout)
	defer cancel()
	command := exec.CommandContext(ctx, "claude", "-p", "--model", "haiku", "--no-session-persistence", "--tools", "", "--output-format", "json", "--json-schema", schema)
	command.Stdin = strings.NewReader(prompt)
	out, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("claude -p --model haiku: %w", err)
	}
	var response struct {
		StructuredOutput struct {
			Titles []json.RawMessage `json:"titles"`
		} `json:"structured_output"`
	}
	if err := json.Unmarshal(out, &response); err != nil {
		return nil, fmt.Errorf("decode claude titles: %w", err)
	}
	if len(response.StructuredOutput.Titles) != len(sessions) {
		return nil, fmt.Errorf("claude returned %d titles for %d sessions", len(response.StructuredOutput.Titles), len(sessions))
	}
	titles := make([]string, len(sessions))
	for i, answer := range response.StructuredOutput.Titles {
		titles[i], _ = scrubber.Text(string(answer))
	}
	return titles, nil
}

func claudeSummaries(rows []trace.SessionRow) ([]trace.SessionRow, []string) {
	const batchSize = summaryBatchSize
	type batchResult struct {
		start, end int
		titles     []string
		err        error
	}
	var missing []trace.SessionRow
	var errors []string
	for _, row := range rows {
		if strings.TrimSpace(row.Summary) != "" {
			continue
		}
		if strings.TrimSpace(row.FirstPrompt) == "" {
			row.FirstPrompt = row.FirstPromptShort
		}
		if strings.TrimSpace(row.FirstPrompt) == "" {
			errors = append(errors, fmt.Sprintf("%s summary: no archived prompt; use backfill --summaries to persist the reason", row.SessionID))
			continue
		}
		missing = append(missing, row)
	}
	results := make(chan batchResult, (len(missing)+batchSize-1)/batchSize)
	semaphore := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for start := 0; start < len(missing); start += batchSize {
		end := start + batchSize
		if end > len(missing) {
			end = len(missing)
		}
		wg.Add(1)
		go func(start, end int) {
			defer wg.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()
			titles, err := retrySummaryBatch(missing[start:end], claudeSummaryBatch)
			results <- batchResult{start: start, end: end, titles: titles, err: err}
		}(start, end)
	}
	wg.Wait()
	close(results)

	for result := range results {
		if result.err != nil {
			errors = append(errors, fmt.Sprintf("sessions %s..%s summaries: %v", missing[result.start].SessionID, missing[result.end-1].SessionID, result.err))
			continue
		}
		for i, summary := range result.titles {
			summary, valid := trace.ParseSummaryAnswer(summary)
			if !valid || trace.PreambleSummary(summary, missing[result.start+i].FirstPrompt) {
				errors = append(errors, fmt.Sprintf("%s summary: claude returned an empty title", missing[result.start+i].SessionID))
				continue
			}
			if chars := []rune(summary); len(chars) > 200 {
				summary = string(chars[:200])
			}
			missing[result.start+i].Summary = summary
		}
	}
	changed := missing[:0]
	for _, row := range missing {
		if row.Summary != "" {
			changed = append(changed, row)
		}
	}
	return changed, errors
}

func fillMissingSummaries(rows []trace.SessionRow, summarize func(trace.SessionRow) (string, error)) ([]trace.SessionRow, []string) {
	type result struct {
		summary string
		err     error
	}
	results := make([]result, len(rows))
	semaphore := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i := range rows {
		if strings.TrimSpace(rows[i].Summary) != "" {
			continue
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			semaphore <- struct{}{}
			defer func() { <-semaphore }()
			results[i].summary, results[i].err = summarize(rows[i])
		}(i)
	}
	wg.Wait()

	var changed []trace.SessionRow
	var errors []string
	for i, result := range results {
		if strings.TrimSpace(rows[i].Summary) != "" {
			continue
		}
		if result.err != nil {
			errors = append(errors, fmt.Sprintf("%s summary: %v", rows[i].SessionID, result.err))
			continue
		}
		if strings.TrimSpace(result.summary) == "" || trace.PreambleSummary(result.summary, rows[i].FirstPrompt) {
			errors = append(errors, fmt.Sprintf("%s summary: summarizer returned an empty summary", rows[i].SessionID))
			continue
		}
		rows[i].Summary = strings.Join(strings.Fields(result.summary), " ")
		changed = append(changed, rows[i])
	}
	return changed, errors
}

// contextChunkFilter limits a chunk filter to the given sessions.
func contextChunkFilter(filter any, rows []trace.SessionRow) any {
	ids := make([]string, 0, len(rows))
	seen := map[string]bool{}
	for _, r := range rows {
		if r.SessionID != "" && !seen[r.SessionID] {
			seen[r.SessionID] = true
			ids = append(ids, r.SessionID)
		}
	}
	sort.Strings(ids)
	clause := []any{"session_id", "In", ids}
	if filter == nil {
		return clause
	}
	return layer.And(filter, clause)
}
