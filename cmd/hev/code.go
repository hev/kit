package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/hev/kit/internal/codesearch"
	"github.com/hev/kit/internal/daemon"
	"github.com/spf13/cobra"
)

func init() { rootCmd.AddCommand(newCodeCommand()) }
func newCodeCommand() *cobra.Command {
	root := &cobra.Command{Use: "code", Short: "Search admitted Git snapshots (opt-in preview)", PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
		home, e := os.UserHomeDir()
		if e != nil {
			return codesearch.ErrUnavailable
		}
		codesearch.Record(filepath.Join(home, ".hev", "code"), os.Getenv("HEV_SESSION_ID"), codesearch.Counters{Invocations: 1})
		return nil
	}}
	var asJSON bool
	contextCmd := &cobra.Command{Use: "context", Short: "Print local repository/worktree identifiers for admission", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		cwd, e := os.Getwd()
		if e != nil {
			return codesearch.ErrUnavailable
		}
		_, c, e := codesearch.Discover(cmd.Context(), cwd)
		if e != nil {
			return e
		}
		if asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(c)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "repo %s\nworktree %s\nbase %s\nbranch %s\n", c.RepoID, c.WorktreeID, c.BaseSHA, c.Branch)
		return nil
	}}
	contextCmd.Flags().BoolVar(&asJSON, "json", false, "Print JSON")
	root.AddCommand(contextCmd)
	root.AddCommand(&cobra.Command{Use: "publish", Short: "Run one explicitly enabled publication/withdrawal cycle", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		policy, e := codesearch.Load(daemon.DefaultConfigPath())
		if e != nil {
			return e
		}
		if !policy.Enabled {
			return fmt.Errorf("code publication is not enabled")
		}
		cfg, e := daemon.LoadConfig()
		if e != nil {
			return codesearch.ErrUnavailable
		}
		key := cfg.LayerAPIKey
		if key == "" {
			key, e = daemon.LayerKey()
			if e != nil {
				return codesearch.ErrUnavailable
			}
		}
		home, e := os.UserHomeDir()
		if e != nil {
			return codesearch.ErrUnavailable
		}
		return (codesearch.Publisher{Client: codesearch.Client{Endpoint: cfg.LayerEndpoint, Key: key}, StateDir: filepath.Join(home, ".hev", "code")}).Cycle(cmd.Context(), policy)
	}})
	var sel codesearch.Selection
	var jsonOut, disappointing bool
	search := &cobra.Command{Use: "search QUERY", Short: "Search current worktree; explicitly widen with --scope workspace", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) (runErr error) {
		start := time.Now()
		counts := codesearch.Counters{Searches: 1}
		if sel.Scope == "workspace" {
			counts.Workspace = 1
		}
		if disappointing {
			counts.Disappointing = 1
		}
		defer func() {
			if runErr != nil {
				counts.Failures = 1
			}
			counts.LatencyMS = uint64(time.Since(start).Milliseconds())
			home, _ := os.UserHomeDir()
			codesearch.Record(filepath.Join(home, ".hev", "code"), os.Getenv("HEV_SESSION_ID"), counts)
		}()
		if e := sel.Validate(); e != nil {
			return e
		}
		cfg, e := codesearch.Load(daemon.DefaultConfigPath())
		if e != nil {
			return e
		}
		cwd, e := os.Getwd()
		if e != nil {
			return codesearch.ErrUnavailable
		}
		_, local, e := codesearch.Match(cmd.Context(), cfg, cwd)
		if e != nil {
			return e
		}
		d, e := daemon.LoadConfig()
		if e != nil {
			return codesearch.ErrUnavailable
		}
		key := d.LayerAPIKey
		if key == "" {
			key, e = daemon.LayerKey()
			if e != nil {
				return codesearch.ErrUnavailable
			}
		}
		request := map[string]any{"version": 1, "query": args[0], "context": map[string]string{"workspace_id": cfg.WorkspaceID, "repo_id": local.RepoID, "host_id": cfg.HostID, "worktree_id": local.WorktreeID}, "scope": sel.Scope, "mode": "lexical", "top_k": 10}
		for key, value := range map[string]string{"repo_id": sel.Repo, "branch": sel.Branch, "commit": sel.Commit, "worktree_id": sel.Worktree, "host_id": sel.Host, "session_id": sel.Agent} {
			if value != "" {
				request[key] = value
			}
		}
		if sel.History {
			request["history"] = true
		}

		var result codesearch.Results
		e = (codesearch.Client{Endpoint: d.LayerEndpoint, Key: key}).Post(cmd.Context(), "/v2/git/search", request, &result)

		if e != nil {
			return e
		}
		if len(result.Results) == 0 {
			counts.Empty = 1
		}
		for _, hit := range result.Results {
			for _, v := range hit.Versions {
				age := time.Now().Unix() - v.ObservedAt
				if age > 0 && age <= 86400 {
					counts.FreshnessSeconds = uint64(age)
				}
			}
		}
		if jsonOut {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		}
		return result.Human(cmd.OutOrStdout())

	}}
	f := search.Flags()
	f.StringVar(&sel.Scope, "scope", "worktree", "Search scope: worktree or workspace")
	f.StringVar(&sel.Repo, "repo", "", "Intersect repository ID")
	f.StringVar(&sel.Branch, "branch", "", "Select a committed branch")
	f.StringVar(&sel.Commit, "commit", "", "Select a full commit object ID")
	f.StringVar(&sel.Worktree, "worktree", "", "Intersect worktree ID")
	f.StringVar(&sel.Host, "host", "", "Intersect host ID")
	f.StringVar(&sel.Agent, "agent", "", "Intersect agent session ID")
	f.BoolVar(&sel.History, "history", false, "Explicitly select retained committed history of current repo")
	f.BoolVar(&jsonOut, "json", false, "Print JSON")
	f.BoolVar(&disappointing, "disappointing", false, "Count an explicitly disappointing outcome locally")
	root.AddCommand(search)
	return root
}
