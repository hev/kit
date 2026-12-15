package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/hev/kit/internal/codesearch"
	"github.com/hev/kit/internal/daemon"
	"github.com/hev/kit/internal/harness"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func init() { rootCmd.AddCommand(newCodeCommand()) }

func newCodeCommand() *cobra.Command {
	root := &cobra.Command{
		Use: "code", Short: "Search admitted Git snapshots (opt-in preview)",
		SilenceUsage: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			// The normal workspace error can echo user input. Resolve it with
			// the code policy instead and return a fixed diagnostic.
			if cmd.Flags().Changed("workspace") && workspaceFlag == "" {
				return codesearch.ErrUnavailable
			}
			return nil
		},
	}
	root.SetFlagErrorFunc(func(*cobra.Command, error) error {
		return errors.New("invalid code option (see hev code --help)")
	})
	contextCmd := &cobra.Command{
		Use: "context", Short: "Print local repository/worktree identifiers for admission",
		Args: cobra.ExactArgs(0), RunE: countCodeCall(codeContext),
	}
	contextCmd.Flags().Bool("json", false, "Print JSON")
	root.AddCommand(contextCmd, &cobra.Command{
		Use: "publish", Short: "Run one explicitly enabled publication/withdrawal cycle",
		Args: cobra.ExactArgs(0), RunE: countCodeCall(codePublish),
	}, newCodeSearchCommand())
	return root
}

func countCodeCall(run func(*cobra.Command, []string, *codesearch.Counters, string) error) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		home, err := os.UserHomeDir()
		if err != nil {
			return codesearch.ErrUnavailable
		}
		dir := filepath.Join(home, ".hev", "code")
		session := os.Getenv("HEV_SESSION_ID")
		if session == "" {
			_, session = harness.CallerIdentity()
		}
		counts := codesearch.Counters{Invocations: 1}
		start := time.Now()
		ctx, cancel := context.WithTimeout(cmd.Context(), 3*time.Minute)
		defer cancel()
		cmd.SetContext(ctx)
		err = run(cmd, args, &counts, dir)
		if err != nil {
			counts.Failures = 1
		}
		if counts.Searches != 0 {
			counts.LatencyMS = uint64(time.Since(start).Milliseconds())
		}
		codesearch.Record(dir, session, counts)
		return err
	}
}

func codeContext(cmd *cobra.Command, _ []string, _ *codesearch.Counters, _ string) error {
	cwd, err := os.Getwd()
	if err != nil {
		return codesearch.ErrUnavailable
	}
	_, c, err := codesearch.Discover(cmd.Context(), cwd)
	if err != nil {
		return err
	}
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(c)
	}
	branch := c.Branch
	if c.Detached {
		branch = "detached"
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "repo %s\nworktree %s\nbase %s\nbranch %s\n", c.RepoID, c.WorktreeID, c.BaseSHA, branch)
	return err
}

func codeClient(policy codesearch.Config) (codesearch.Client, error) {
	cfg, err := daemon.LoadConfig()
	if err != nil {
		return codesearch.Client{}, codesearch.ErrUnavailable
	}
	client, err := daemon.CodeClient(cfg, policy, workspaceFlag, nil)
	if err != nil || !policy.Current(cfg.ConfigPath) {
		return codesearch.Client{}, codesearch.ErrUnavailable
	}
	return client, nil
}

func codePublish(cmd *cobra.Command, _ []string, _ *codesearch.Counters, dir string) error {
	path := daemon.DefaultConfigPath()
	policy, err := codesearch.Load(path)
	if err != nil {
		return err
	}
	if !policy.Enabled {
		return errors.New("code publication is not enabled")
	}
	client, err := codeClient(policy)
	if err != nil {
		return err
	}
	defer client.HTTP.CloseIdleConnections()
	p := codesearch.Publisher{Client: client, StateDir: dir, ConfigPath: path}
	return p.Cycle(cmd.Context(), policy)
}

// pflag normally keeps the last value. A second scope or selector must
// never silently discard a constraint supplied earlier in the command.
type codeFilterValue struct {
	pflag.Value
	flag *pflag.Flag
}

func (v codeFilterValue) Set(raw string) error {
	if v.flag.Changed && raw != v.String() {
		return codesearch.ErrSelection
	}
	return v.Value.Set(raw)
}

func newCodeSearchCommand() *cobra.Command {
	var sel codesearch.Selection
	var jsonOut, disappointing bool
	search := &cobra.Command{
		Use: "search QUERY", Short: "Search the current worktree or widen with --scope workspace",
		Long: `Search admitted snapshots from this Git worktree. With --branch, --commit
or --history, search committed versions of this repository. Filters narrow
the selected scope.

Lexical search is the default. Hybrid combines lexical and vector ranking.
Hybrid and vector send the query to Layer for embedding and may wake a worker.
Kit never retries automatically or falls back to another mode.

Verify the path, version and current bytes before editing.
Check hev peers and coordinate with anyone working on the same files.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.ExactArgs(1),
		RunE: countCodeCall(func(cmd *cobra.Command, args []string, counts *codesearch.Counters, _ string) error {
			counts.Searches = 1
			switch {
			case sel.History:
				counts.History = 1
			case sel.Commit != "":
				counts.Commit = 1
			case sel.Branch != "":
				counts.Branch = 1
			case sel.Scope == "workspace":
				counts.Workspace = 1
			default:
				counts.Worktree = 1
			}
			if disappointing {
				counts.Disappointing = 1
			}
			if sel.Mode == "" {
				return codesearch.ErrMode
			}
			for _, name := range []string{"scope", "repo", "branch", "commit", "worktree", "host", "agent"} {
				if cmd.Flags().Changed(name) && cmd.Flags().Lookup(name).Value.String() == "" {
					return codesearch.ErrSelection
				}
			}
			if err := sel.Validate(); err != nil {
				return err
			}
			policy, err := codesearch.Load(daemon.DefaultConfigPath())
			if err != nil {
				return err
			}
			cwd, err := os.Getwd()
			if err != nil {
				return codesearch.ErrUnavailable
			}
			scope, err := codesearch.Match(cmd.Context(), policy, cwd)
			if err != nil {
				return err
			}
			client, err := codeClient(policy)
			if err != nil {
				return err
			}
			defer client.HTTP.CloseIdleConnections()
			result, err := client.Search(cmd.Context(), scope, sel, args[0])
			if err != nil {
				return err
			}
			if len(result.Results) == 0 {
				counts.Empty = 1
			}
			now := time.Now().Unix()
			for _, hit := range result.Results {
				for _, v := range hit.Versions {
					counts.FreshnessSamples++
					counts.FreshnessSeconds += uint64(max(0, now-v.ObservedAt))
				}
			}
			if jsonOut {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
			}
			return result.Human(cmd.OutOrStdout())
		}),
	}
	f := search.Flags()
	f.StringVar(&sel.Mode, "mode", "lexical", "Search mode: lexical, hybrid or vector")
	f.StringVar(&sel.Scope, "scope", "worktree", "Search scope: worktree or workspace")
	f.StringVar(&sel.Repo, "repo", "", "Intersect repository ID")
	f.StringVar(&sel.Branch, "branch", "", "Select a committed branch")
	f.StringVar(&sel.Commit, "commit", "", "Select a full commit object ID")
	f.StringVar(&sel.Worktree, "worktree", "", "Intersect worktree ID")
	f.StringVar(&sel.Host, "host", "", "Intersect host ID")
	f.StringVar(&sel.Agent, "agent", "", "Intersect agent session ID")
	f.BoolVar(&sel.History, "history", false, "Explicitly select retained committed history of current repo")
	f.VisitAll(func(flag *pflag.Flag) {
		flag.Value = codeFilterValue{Value: flag.Value, flag: flag}
	})
	f.BoolVar(&jsonOut, "json", false, "Print JSON")
	f.BoolVar(&disappointing, "disappointing", false, "Count an explicitly disappointing outcome locally")
	return search
}
