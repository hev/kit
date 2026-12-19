package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/dispatchtag"
	"github.com/hev/kit/internal/nodes"
	"github.com/hev/kit/internal/peers"
	"github.com/hev/kit/internal/version"
	ordersapi "github.com/hev/kit/pkg/orders/v1"
	"github.com/spf13/cobra"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
)

func init() {
	dispatch.CallerSession = callerTmuxSession
	rootCmd.AddCommand(newDispatchCommand())
	// Keep the release-facing validation entry point on the same implementation.
	d := newDispatchCommand()
	v, _, _ := d.Find([]string{"validate"})
	d.RemoveCommand(v)
	v.Flags().AddFlagSet(d.PersistentFlags())
	rootCmd.AddCommand(v)
}

// dispatchInventory is replaced by tests with a fake set of hosts.
var dispatchInventory = dispatch.InventoryWith

func newDispatchCommand() *cobra.Command {
	var configPath, host string
	var asJSON, all, follow, allowSame, fromValidation, orphaned bool
	var adoptTo string
	var resolve, contextFile, amendContextFile, traceRef, supersedes string
	d := &cobra.Command{Use: "dispatch ORDER.md", Short: "Send agent work to configured machines", Args: cobra.ExactArgs(1)}
	d.Flags().StringArray("tag", nil, "Group this dispatch by tag")
	d.Flags().StringVar(&contextFile, "context-file", "", "Local context recipe for this dispatch only, carried in the order (see hev context plan)")
	d.Flags().StringVar(&traceRef, "trace", "", "Continue an existing trace (trace ID or W3C traceparent) instead of starting a new one")
	d.Flags().StringVar(&supersedes, "supersedes", "", "Close [HOST/]OLD_NAME as superseded once this run is admitted (and continue its trace unless --trace is set)")
	d.PersistentFlags().StringVar(&configPath, "config", "", "Dispatch TOML configuration")
	d.PersistentFlags().StringVar(&host, "host", "", "Select host")
	d.PersistentFlags().BoolVar(&asJSON, "json", false, "Print JSON")
	load := func() (dispatch.Config, error) {
		configPath = dispatch.ConfigPath(configPath)
		c, e := loadWorkspaceDispatch(configPath)
		if e == nil && host != "" {
			if err := c.SelectedWorkspace.RequireHost(host); err != nil {
				return c, err
			}
			if _, ok := c.Hosts[host]; !ok {
				return c, fmt.Errorf("unknown host %s", host)
			}
		}
		return c, e
	}
	emit := func(v any) error { return json.NewEncoder(d.OutOrStdout()).Encode(v) }
	d.RunE = func(cmd *cobra.Command, args []string) error {
		c, e := load()
		if e != nil {
			return e
		}
		b, e := os.ReadFile(args[0])
		if e != nil {
			return e
		}
		if b, e = carryContextFile(b, contextFile); e != nil {
			return e
		}
		// A trace: key is the sender's; the target never sees it.
		text, ref, e := dispatch.TakeTraceKey(string(b))
		if e != nil {
			return e
		}
		if traceRef != "" {
			ref = traceRef
		}
		if ref != "" {
			if _, _, e = dispatch.ParseTraceRef(ref); e != nil {
				return e
			}
		}
		// So is supersedes:; --supersedes overrides it.
		text, old, e := dispatch.TakeSupersedesKey(text)
		if e != nil {
			return e
		}
		if supersedes != "" {
			old = supersedes
		}
		if old != "" {
			if _, _, e = dispatch.SplitRunAddress(old); e != nil {
				return fmt.Errorf("--supersedes: %w", e)
			}
		}
		o, e := dispatch.Parse(text)
		if e != nil {
			return e
		}
		if host != "" {
			o.Host = host
		}
		if o.Host == "" {
			o.Host, e = dispatch.SelectQueueHost(c, dispatch.Inventory(c, ""))
			if e != nil {
				return e
			}
		}
		if err := c.SelectedWorkspace.RequireHost(o.Host); err != nil {
			return err
		}
		h, ok := c.Hosts[o.Host]
		if !ok {
			return fmt.Errorf("unknown or missing host %s", o.Host)
		}
		return startDispatch(cmd, c, h, o, text, configPath, ref, old)
	}
	d.AddCommand(newDispatchRun(load, &configPath, &host))
	d.AddCommand(newDispatchClose(load, &host, &asJSON))
	addDispatchWorkspaceCommands(d, load, &host, &asJSON)
	d.AddCommand(newDispatchPrune(load, &host, &asJSON))
	d.AddCommand(newDispatchJournalCommand(load, &host))
	d.AddCommand(&cobra.Command{Use: "redirect-follow NAME ID", Hidden: true, Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		return dispatch.FollowRedirect(args[0], args[1])
	}})
	d.AddCommand(newDispatchIdentityCommand())
	// notices reports an unknown --host itself, naming where joined hosts are listed.
	d.AddCommand(newDispatchNoticesCommand(func() (dispatch.Config, error) { return loadWorkspaceDispatch(dispatch.ConfigPath(configPath)) }, &host))
	for _, action := range []string{"say", "attach", "ls", "hosts", "show", "logs", "stop", "amend", "rework", "retry", "clean", "validate", "adopt", "reindex"} {
		action := action
		var live, compact, active, brief, checkOnly, journalView bool
		var tag, repo, match, states, sections string
		var tail int
		var legacyHosts, validatorHosts []string
		c := &cobra.Command{Use: action, Args: cobra.NoArgs}
		if action != "ls" && action != "hosts" {
			c.Use += " NAME"
			c.Args = cobra.ExactArgs(1)
		}
		if action == "reindex" {
			c.Use = "reindex [NAME | --all]"
			c.Short = "Replay orders onto the hosted order ledger"
			c.Long = "Replay one order, or with --all every order of the selected hosts (--host narrows), onto the hosted order ledger. A host with its own [kit] binding queues the backfill for its hevd, which publishes at a bounded rate; for other hosts this client replays each order with its own binding, a few at a time."
			c.Args = func(cmd *cobra.Command, args []string) error {
				if all != (len(args) == 0) {
					return fmt.Errorf("reindex takes NAME or --all")
				}
				return cobra.MaximumNArgs(1)(cmd, args)
			}
			c.Flags().BoolVar(&all, "all", false, "Backfill every order of the selected hosts")
		}
		if action == "amend" {
			c.Use += " [ORDER.md | -]"
			c.Args = cobra.RangeArgs(1, 2)
			c.Flags().StringVar(&amendContextFile, "context-file", "", "Local context recipe carried in the amended order")
		}
		if action == "rework" || action == "say" {
			c.Use += " NOTE..."
			c.Args = func(cmd *cobra.Command, args []string) error {
				if action == "say" && len(args) < 2 {
					return fmt.Errorf("say requires NAME and a message")
				}
				if len(args) == 0 || (len(args) == 1 && !fromValidation) {
					return fmt.Errorf("rework requires a note or --from-validation")
				}
				return nil
			}
		}
		c.RunE = func(cmd *cobra.Command, args []string) (runErr error) {
			defer func() {
				if runErr != nil && (action == "rework" || action == "say") {
					runErr = fmt.Errorf("Error: %w", runErr)
				}
			}()
			if action == "rework" || action == "say" {
				cmd.SilenceErrors, cmd.SilenceUsage = true, true
			}
			var stateFilter map[string]bool
			var view dispatchShowView
			var e error
			if action == "ls" {
				if tag, e = dispatchTagFlag(cmd); e != nil {
					return e
				}
				if tag != "" && orphaned {
					return fmt.Errorf("--tag cannot be combined with --orphaned")
				}
				if stateFilter, e = parseDispatchStateFilter(states, cmd.Flags().Changed("state"), active); e != nil {
					return e
				}
			}
			if action == "show" {
				if view, e = parseDispatchShowView(brief, sections, cmd.Flags().Changed("section"), tail, cmd.Flags().Changed("tail")); e != nil {
					return e
				}
				view.journal = journalView
			}
			if action == "validate" {
				if len(legacyHosts) > 0 && len(validatorHosts) > 0 {
					return fmt.Errorf("cannot combine --host and --validator-host")
				}
				if len(legacyHosts) > 1 || len(validatorHosts) > 1 {
					return fmt.Errorf("specify only one host selector")
				}
				source, _, err := dispatch.SplitRunAddress(args[0])
				if err != nil {
					return err
				}
				var target string
				if len(validatorHosts) > 0 {
					target = validatorHosts[0]
					if source == "" || strings.TrimSpace(target) == "" {
						return fmt.Errorf("use validate SOURCE/NAME --validator-host TARGET")
					}
				}
				if len(legacyHosts) > 0 {
					host = legacyHosts[0]
					if strings.TrimSpace(host) == "" {
						return fmt.Errorf("--host requires a host")
					}
					if source != "" && source != host {
						return fmt.Errorf("run address and --host disagree; use SOURCE/NAME --validator-host TARGET")
					}
				}
				cfg, err := load()
				if err != nil {
					return err
				}
				ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Minute)
				defer cancel()
				var r dispatch.Response
				if checkOnly {
					// Read-only: reports whether validate would be admitted; launches nothing.
					if target != "" {
						r, err = dispatch.CheckValidation(ctx, cfg, args[0], target, allowSame)
					} else {
						r, err = dispatch.CheckValidationLegacy(ctx, cfg, args[0], host, allowSame)
					}
				} else if target != "" {
					r, err = dispatch.ValidateOn(ctx, cfg, args[0], target, allowSame)
				} else {
					r, err = dispatch.Validate(ctx, cfg, args[0], host, allowSame)
				}
				if err != nil {
					return err
				}
				fmt.Fprintln(cmd.OutOrStdout(), r.Message)
				return nil
			}
			cfg, e := load()
			if e != nil {
				return e
			}
			if len(args) > 0 {
				namedHost, name, err := dispatch.SplitRunAddress(args[0])
				if err == nil && namedHost != "" {
					if err = cfg.SelectedWorkspace.RequireHost(namedHost); err != nil {
						return err
					}
					if host != "" && host != namedHost {
						return fmt.Errorf("run address and --host disagree")
					}
					host = namedHost
					args[0] = name
				}
			}
			cmd.SetContext(dispatch.WorkspaceContext(cmd.Context(), cfg.SelectedWorkspace))
			if action == "adopt" && adoptTo == "" {
				if adoptTo, e = ownerOwnAddress(cmd.Context()); e != nil {
					return e
				}
			}
			// Targets filter before reading secondary run files; older
			// targets ignore the filter and the filters below still apply.
			var filter *dispatch.ListFilter
			switch {
			case action == "ls" && !orphaned:
				filter = &dispatch.ListFilter{Tag: tag, Repo: repo}
				for state := range stateFilter {
					filter.States = append(filter.States, state)
				}
				sort.Strings(filter.States)
				filter.Visible = !all && stateFilter == nil && !asJSON
			case action == "reindex" && all:
				return reindexAll(cmd, cfg, host)
			case action != "ls" && action != "hosts" && len(args) > 0 && dispatch.ValidAddress(args[0]):
				filter = &dispatch.ListFilter{Names: []string{args[0]}}
			}
			var inv map[string]dispatch.Response
			if action == "ls" && !live && !orphaned && tag == "" {
				inv = hostedDispatchInventory(cmd, cfg, host, filter)
			}
			if inv == nil {
				inv = dispatchInventory(cfg, host, filter)
			}
			if action == "ls" && (repo != "" || tag != "") && !orphaned {
				for name, response := range inv {
					var rows []dispatch.Row
					for _, row := range response.Rows {
						if (repo == "" || row.Repo == repo) && (tag == "" || row.Tag == tag) {
							rows = append(rows, row)
						}
					}
					response.Rows = rows
					if tag != "" {
						// Names and sandbox detail cover the entire host, including unrelated orders.
						response.Names = nil
						response.Sandboxes = nil
						response.SandboxSummary = nil
					}
					inv[name] = response
				}
			}
			if action == "ls" && !orphaned {
				filterDispatchRows(inv, match, stateFilter)
			}
			if action == "ls" && orphaned {
				return printOrphans(cmd.OutOrStdout(), orphanRows(cmd.Context(), inv, map[string]bool{"run": true, "orch": true}), asJSON)
			}
			if action == "hosts" {
				annotateChannels(cmd.Context(), inv)
			}
			if action == "ls" || action == "hosts" {
				if asJSON {
					return emit(inv)
				}
				w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
				defer w.Flush()
				if action == "hosts" {
					fmt.Fprintln(w, "HOST\tCAP\tRUNNING\tFREE\tORCH\tREACHABLE\tVERSION\tCHANNEL\tBEHIND\tUPDATE")
				} else if compact {
					fmt.Fprintln(w, compactDispatchHeader)
				} else {
					fmt.Fprintln(w, "NAME\tHOST\tSENDER\tPOSITION\tKIND\tORCH\tSTATE\tDECISION\tVALIDATION\tAGE\tPR\tTAG\tTRACE\tROUNDS\tLAST\tNEXT\tSTEER\tERROR")
				}
				for _, n := range dispatch.SortedHosts(inv) {
					r := inv[n]
					if r.Error != "" {
						fmt.Fprintf(w, "%s: unreachable: %s\n", n, r.Error)
						continue
					}
					if action == "hosts" {
						v := r.Version
						if v != version.Version {
							v += " (version mismatch)"
						}
						channel, behind := r.Channel, r.Behind
						if channel == "" {
							channel, behind = "-", "-"
						}
						fmt.Fprintf(w, "%s\t%d\t%d\t%d\t%d\tyes\t%s\t%s\t%s\t%s\n", n, r.Cap, r.Running, r.Free, r.Orchestrators, v, channel, behind, hostUpdateColumn(r))
					} else {
						for _, row := range r.Rows {
							if all || stateFilter != nil || dispatch.VisibleByDefault(row) {
								if row.SameHost {
									row.Validation += " (same-host)"
								}
								position := "-"
								if row.Position > 0 {
									position = fmt.Sprint(row.Position)
								}
								if compact {
									compactDispatchRow(w, n, row, position)
									continue
								}
								steerCol := "-"
								if row.Steer != nil {
									steerCol = row.Steer.String()
								}
								fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%s\t%s\n", row.Name, n, row.Sender, position, row.Kind, row.Orchestrator, row.State, rowDecision(row), row.Validation, time.Since(row.Start).Round(time.Second), row.PR, row.Tag, row.Trace, row.Schedule.Rounds, roundTime(row.Schedule.Last), roundTime(row.Schedule.Next), steerCol, rowError(row))
							}
						}
					}
				}
				return nil
			}
			name := args[0]
			if !dispatch.ValidAddress(name) {
				return fmt.Errorf("invalid name")
			}
			matches := []string{}
			for n, r := range inv {
				for _, row := range r.Rows {
					if row.Name == name {
						matches = append(matches, n)
					}
				}
			}
			if action == "show" && !live && len(matches) == 0 {
				unreachable := cfg
				unreachable.Hosts = map[string]dispatch.Host{}
				for label, r := range inv {
					if target := cfg.Hosts[label]; !target.Local && r.Error != "" {
						unreachable.Hosts[label] = target
					}
				}
				if r, ok := hostedDispatchShow(cmd, unreachable, host, name); ok {
					return emitDispatchShowView(cmd.OutOrStdout(), r, asJSON, view, nil)
				}
			}
			if len(matches) != 1 {
				return fmt.Errorf("order not found or ambiguous; select --host; inventory hosts: %v", dispatch.SortedHosts(inv))
			}
			h := cfg.Hosts[matches[0]]
			if action == "reindex" {
				return dispatch.ReindexOrder(cmd.Context(), h, cfg.SelectedWorkspace.Name, name)
			}
			if action == "attach" {
				for hops := 0; ; hops++ {
					if hops == 16 {
						return fmt.Errorf("too many attach forwards")
					}
					r, err := dispatch.RPC(cmd.Context(), h, dispatch.Request{Action: "attach-route", Name: name})
					if err != nil {
						return err
					}
					if r.AttachHost == nil {
						return dispatchAttach(cmd, name, r.LogPath)
					}
					h = *r.AttachHost
				}
			}

			q := dispatch.Request{Action: action, Name: name, Cap: h.Cap}
			if action == "adopt" {
				if strings.HasPrefix(name, "o-") {
					return fmt.Errorf("%s is an orchestrator; use hev orchestrate adopt %s", name, strings.TrimPrefix(name, "o-"))
				}
				q.To = adoptTo
			}
			if action == "rework" || action == "retry" || action == "say" || action == "amend" {
				caller := dispatch.DetectCaller()
				q.Caller = &caller
			}
			if action == "amend" {
				path := "-"
				if len(args) > 1 {
					path = args[1]
				}
				var b []byte
				if path == "-" {
					b, e = io.ReadAll(cmd.InOrStdin())
				} else {
					b, e = os.ReadFile(path)
				}
				if e != nil {
					return e
				}
				if b, e = carryContextFile(b, amendContextFile); e != nil {
					return e
				}
				// An amend keeps the run's trace; a trace: key is dropped,
				// and so is supersedes:, which only a new dispatch acts on.
				text, _, err := dispatch.TakeTraceKey(string(b))
				if err != nil {
					return err
				}
				if text, _, err = dispatch.TakeSupersedesKey(text); err != nil {
					return err
				}
				b = []byte(text)
				o, err := dispatch.Parse(text)
				if err != nil {
					return err
				}
				if o.Name != name {
					return fmt.Errorf("amend cannot change name")
				}
				if err := cfg.SelectedWorkspace.RequireHost(o.Host); err != nil {
					return err
				}
				_, ok := cfg.Hosts[o.Host]
				if !ok {
					return fmt.Errorf("unknown host %s", o.Host)
				}
				q.Order = string(b)
			}
			if action == "rework" || action == "say" {
				q.Note, e = dispatchMessage(cmd, args[1:])
				if e != nil {
					return e
				}
				q.FromValidation = fromValidation
			}
			if action == "say" && resolve != "" {
				if e = checkOpenDecision(cmd.Context(), h, name, resolve); e != nil {
					return e
				}
				q.Resolve = resolve
				q.Meta.Sender = dispatch.LocalSender()
			}

			for {
				ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Minute)
				r, e := dispatch.RPC(ctx, h, q)
				cancel()
				if e != nil {
					if action == "show" && !live && !h.Local && dispatch.IsTransportError(e) {
						if snapshot, ok := hostedDispatchShow(cmd, cfg, matches[0], name); ok {
							return emitDispatchShowView(cmd.OutOrStdout(), snapshot, asJSON, view, nil)
						}
					}
					return e
				}
				if action == "show" {
					logs := func() (string, error) { return dispatchLogsFetch(cmd.Context(), h, name) }
					return emitDispatchShowView(cmd.OutOrStdout(), r, asJSON, view, logs)
				}
				if asJSON {
					return emit(r)
				}
				if action == "logs" {
					fmt.Fprint(cmd.OutOrStdout(), r.Log)
					q.Offset = r.Offset
					if follow && r.Active {
						select {
						case <-cmd.Context().Done():
							return cmd.Context().Err()
						case <-time.After(time.Second):
							continue
						}
					}
				} else if action == "adopt" && r.Adopt != nil {
					printAdopt(cmd.OutOrStdout(), "run", *r.Adopt)
				} else if action == "adopt" {
					return fmt.Errorf("host %s did not confirm the adopt; upgrade hev there", matches[0])
				} else {
					fmt.Fprintln(cmd.OutOrStdout(), r.Message)
				}
				return nil
			}
		}
		if action == "validate" {
			c.Use = "validate [SOURCE/]NAME"
			c.Short = "Validate a completed dispatch order"
			c.Long = "Validate SOURCE/NAME on [validation].host or use SOURCE/NAME --validator-host TARGET to select a separate validator. Both hosts must be in scope. Do not combine --host and --validator-host. Use --check to test that the validator is usable (hosts, model independence, orchestrator scope) without launching anything."
			// Shadow the inherited flag so repeated selectors cannot silently overwrite each other.
			c.Flags().StringArrayVar(&legacyHosts, "host", nil, "With NAME, select the validator `HOST` (in an orchestrator, select the source)")
			c.Flags().StringArrayVar(&validatorHosts, "validator-host", nil, "Validator `TARGET` for SOURCE/NAME, overriding [validation].host")
			c.Flags().BoolVar(&allowSame, "allow-same-model", false, "Allow the implementer's harness and model")
			c.Flags().BoolVar(&checkOnly, "check", false, "Only check that the validator is usable (hosts, model independence, orchestrator scope); launch nothing")
		}
		if action == "rework" {
			c.Flags().BoolVar(&fromValidation, "from-validation", false, "Use latest failed browser verdict")
		}
		if action == "say" {
			c.Flags().StringVar(&resolve, "resolve", "", "Answer the run's open decision KEY and rework it")
		}
		if action == "adopt" {
			c.Short = "Re-point a run's reply to another session and retry its failed completion notice"
			c.Flags().StringVar(&adoptTo, "to", "", "New owner HOST/SESSION (default: your own peers session)")
		}
		if action == "ls" || action == "show" {
			c.Flags().BoolVar(&live, "live", false, "Query dispatch hosts directly")
		}
		if action == "ls" {
			c.Flags().StringArray("tag", nil, "Only runs with this exact tag (direct inventory)")
			c.Flags().StringVar(&repo, "repo", "", "Only list runs for this repository")
			c.Flags().BoolVar(&orphaned, "orphaned", false, "List open runs and live orchestrators whose owner session is gone, with the adopt command")
			c.Flags().BoolVar(&all, "all", false, "Include completed runs")
			c.Flags().StringVar(&match, "match", "", "Only runs whose name contains this text (case-insensitive)")
			c.Flags().StringVar(&states, "state", "", "Only runs in these comma-separated states, e.g. running,blocked,needs-review (includes completed runs)")
			c.Flags().BoolVar(&active, "active", false, "Only open runs: "+strings.Join(activeDispatchStates, ", "))
			c.Flags().BoolVar(&compact, "compact", false, "Narrow table: drop TRACE, ROUNDS, LAST, NEXT and STEER and cap ERROR")
		}
		if action == "show" {
			c.Flags().BoolVar(&brief, "brief", false, "One-screen summary: name, host, state, branch, head, PR, decision or error, and the last lines of status.md and report.md")
			c.Flags().StringVar(&sections, "section", "", "Print only these comma-separated sections: "+strings.Join(dispatchShowSections, ", "))
			c.Flags().IntVar(&tail, "tail", 0, "Keep only the last N lines of each printed section")
			c.Flags().BoolVar(&journalView, "journal", false, "Print the order's timeline: steer, decisions, asks, status lines, report summary, rounds and journal entries (also in --json as journal)")
			c.Flags().BoolVar(&journalView, "updates", false, "Alias for --journal")
		}
		if action == "logs" {
			c.Flags().BoolVarP(&follow, "follow", "f", false, "Follow worker output")
		}
		if action == "hosts" {
			c.AddCommand(newHostsUpdateCommand(load, &host, &asJSON))
		}
		d.AddCommand(c)
	}
	d.AddCommand(&cobra.Command{Use: "sweep", Short: "Start waiting FIFO orders in free slots", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error { return dispatch.SweepQueue() }})
	d.AddCommand(newDispatchRecoverCommand(load, &host, &asJSON))
	d.AddCommand(&cobra.Command{Use: "notify-validation NAME", Hidden: true, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error { return dispatch.NotifyValidation(args[0]) }})
	var scheduledRun bool
	superviseRun := &cobra.Command{Use: "supervise NAME", Hidden: true, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		// A scheduled-task launch (Windows) carries its environment in a file.
		done, err := dispatch.AdoptRunLaunch(args[0], scheduledRun)
		if err != nil {
			return err
		}
		err = dispatch.Supervise(args[0])
		done(err)
		return err
	}}
	superviseRun.Flags().BoolVar(&scheduledRun, "scheduled", false, "Started by its scheduled task (Windows)")
	d.AddCommand(superviseRun)
	var nodeID string
	rpcCmd := &cobra.Command{Use: "rpc", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		var grant nodes.Access
		if nodeID != "" {
			var e error
			grant, e = nodes.Default().Grant(nodeID, os.Getenv("SSH_ORIGINAL_COMMAND"))
			if e != nil {
				return e
			}
		}
		var q dispatch.Request
		if e := json.NewDecoder(cmd.InOrStdin()).Decode(&q); e != nil {
			return e
		}
		var r dispatch.Response
		var e error
		if nodeID != "" {
			// Restricted keys reach peers only through HandleGrant (peer-send to
			// their own runs); the generic peers RPC is for unrestricted callers.
			r, e = dispatch.HandleGrant(q, grant.Name, grant.Allow)
		} else if q.Action == "orders-api" {
			selected, err := currentWorkspace()
			if err != nil {
				return err
			}
			ctx := dispatch.WorkspaceContext(cmd.Context(), selected)
			payload, err := json.Marshal(ordersapi.HandleRPC(ctx, q.Note))
			if err != nil {
				return err
			}
			return emit(dispatch.Response{Log: string(payload), Version: version.Version})
		} else if q.Action == "peers-api" {
			selected, err := currentWorkspace()
			if err != nil {
				return err
			}
			return emit(peers.HandleAPIRPC(dispatch.WorkspaceContext(cmd.Context(), selected), q.Note))
		} else if q.Action == "peers" {
			r = peers.HandleRPC(cmd.Context(), q.Note)
			r.Version = version.Version
			return emit(r)
		} else {
			r, e = dispatch.Handle(q)
		}
		r.Version = version.Version
		if e != nil {
			r.Error = e.Error()
		}
		return emit(r)
	}}
	rpcCmd.Flags().StringVar(&nodeID, "node", "", "Host-owned SSH grant ID")
	d.AddCommand(rpcCmd, dispatchRelayCommand(), &cobra.Command{
		Use: "mirror-order", Hidden: true, Args: cobra.NoArgs,
		Run: func(_ *cobra.Command, _ []string) { dispatch.RunOrderMirror() },
	})
	return d
}

func dispatchMessage(cmd *cobra.Command, args []string) (string, error) {
	if len(args) == 1 && args[0] == "-" {
		b, err := io.ReadAll(cmd.InOrStdin())
		return string(b), err
	}
	return strings.Join(args, " "), nil
}

func startDispatch(cmd *cobra.Command, c dispatch.Config, h dispatch.Host, o dispatch.Order, text, configPath, traceRef, supersedes string) error {
	if err := c.SelectedWorkspace.RequireHost(o.Host); err != nil {
		return err
	}
	cmd.SetContext(dispatch.WorkspaceContext(cmd.Context(), c.SelectedWorkspace))
	text = effectiveOrderHost(text, o.Host)
	tag, e := dispatchTagFlag(cmd)
	if e != nil {
		return e
	}
	if tag != "" {
		o.Tag = tag
	}
	var old supersededRun
	if supersedes != "" {
		old = lookupSuperseded(cmd.Context(), c, supersedes, cmd.ErrOrStderr())
		if traceRef == "" && old.TraceRef != "" {
			// Keep the replacement in the old run's ask-rooted trace.
			traceRef = old.TraceRef
		}
	}
	inherited := dispatchtag.WorkerTag()
	if dispatchtag.ValidTag(old.Tag) {
		inherited = old.Tag
	}
	o.Tag = dispatch.ResolveTag(o, inherited, dispatch.CallerOrchestrator())
	q := dispatch.Request{Action: "start", Name: o.Name, Order: text, Meta: dispatch.Meta{Order: o, SandboxRequested: h.Driver == "sandbox" || h.Mode == "sandbox", Namespace: h.Namespace, HarnessWrapper: h.HarnessWrapper}, Cap: h.Cap, Workspace: h.Workspace}
	if e = dispatch.StampTrace(&q.Meta, dispatch.TraceStart{Ref: traceRef, Orchestrator: dispatch.CallerOrchestrator(), Caller: dispatch.DetectCaller(), Text: dispatch.OrderAskText(text)}); e != nil {
		return e
	}
	q.Meta.ConfigPath = h.ConfigPath
	if h.Local && q.Meta.ConfigPath == "" {
		if configPath != "" {
			q.Meta.ConfigPath, e = filepath.Abs(configPath)
			if e != nil {
				return e
			}
		}
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Minute)
	defer cancel()
	r, e := dispatch.RPC(ctx, h, q)
	if e != nil {
		if strings.Contains(e.Error(), "host full") {
			inventory := dispatch.Inventory(c, "")
			for _, n := range dispatch.SortedHosts(inventory) {
				info := inventory[n]
				if info.Error != "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "%s: unreachable: %s\n", n, info.Error)
				} else {
					fmt.Fprintf(cmd.ErrOrStderr(), "%s: %d free\n", n, dispatch.AvailableSlots(c.Hosts[n], info))
				}
			}
		}
		cmd.SilenceErrors, cmd.SilenceUsage = true, true
		return fmt.Errorf("Error: %w", e)
	}
	if r.Tag != o.Tag {
		fmt.Fprintln(cmd.ErrOrStderr(), "Warning: target accepted the order but did not confirm its grouping tag. Check host version and dispatch show.")
	}
	out := cmd.OutOrStdout()
	if asJSON, _ := cmd.Flags().GetBool("json"); asJSON && cmd.Name() == "dispatch" {
		receipt := struct {
			Tag              string                     `json:"tag"`
			Name             string                     `json:"name"`
			Host             string                     `json:"host"`
			Message          string                     `json:"message"`
			Harness          string                     `json:"harness,omitempty"`
			Model            string                     `json:"model,omitempty"`
			ChoiceProvenance *dispatch.ChoiceProvenance `json:"choice_provenance,omitempty"`
		}{r.Tag, o.Name, o.Host, r.Message, r.Harness, r.Model, r.ChoiceProvenance}
		if err := json.NewEncoder(out).Encode(receipt); err != nil {
			return err
		}
		out = cmd.ErrOrStderr()
	} else {
		fmt.Fprintln(out, r.Message)
		if dispatchtag.ValidTag(r.Tag) {
			fmt.Fprintf(out, "Tag: %s\nhev dispatch ls --tag %s --all\n", r.Tag, r.Tag)
		}
	}
	if supersedes != "" {
		closeSuperseded(cmd.Context(), c, old, o.Host, o.Name, out, cmd.ErrOrStderr())
	}
	if o.Validation == "browser" {
		fmt.Fprintln(out, "Browser validation requested; inspect with hev dispatch show "+o.Name)
	}
	return nil
}

func dispatchAttach(cmd *cobra.Command, name, logPath string) error {
	if logPath == "" {
		// Older receivers return the route without the log location.
		logPath = "~/dispatch/" + name + "/log"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Log: %s\nUse hev dispatch logs %s -f\n", logPath, name)
	return nil
}

func effectiveOrderHost(text, host string) string {
	// Persist the effective host, including --host, in the saved order.
	lines := strings.Split(text, "\n")
	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		found := false
		for i := 1; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "---" {
				if !found {
					lines = append(lines[:i], append([]string{"host: " + host}, lines[i:]...)...)
				}
				break
			}
			if strings.HasPrefix(lines[i], "host:") {
				lines[i] = "host: " + host
				found = true
			}
		}
		text = strings.Join(lines, "\n")
	}

	return text
}

func hostedDispatchInventory(cmd *cobra.Command, cfg dispatch.Config, host string, filter *dispatch.ListFilter) map[string]dispatch.Response {
	hosted, ok := dispatch.OpenHostedOrders(cfg)
	if !ok {
		return nil
	}
	q := dispatch.HostedQuery{Host: host}
	if filter != nil {
		q.States = filter.States
	}
	rows, err := hosted.InventoryQuery(cmd.Context(), cfg, q)
	if err != nil {
		// The reason is a fixed code (timeout, http 401, decode, ...),
		// never a URL, key or server body.
		fmt.Fprintf(cmd.ErrOrStderr(), "dispatch: hosted orders unavailable (%s); using direct inventory\n", dispatch.HostedReason(err))
		return nil
	}
	direct := cfg
	direct.Hosts = maps.Clone(cfg.Hosts)
	for name := range rows {
		delete(direct.Hosts, name)
	}
	if os.Getenv("HEV_KIT_MIRROR_DEBUG") == "1" {
		covered := slices.Sorted(maps.Keys(rows))
		fmt.Fprintf(cmd.ErrOrStderr(), "dispatch: hosted orders cover %v; direct inventory for the rest\n", covered)
	}
	inv := dispatchInventory(direct, host, filter)
	maps.Copy(inv, rows)
	return inv
}

// reindexAll backfills every order of the selected hosts onto the hosted
// service. A host with its own [kit] binding queues the backfill for its
// hevd, which publishes at a bounded rate; for any other host this client
// replays each order itself, a few at a time, with its own binding.
func reindexAll(cmd *cobra.Command, cfg dispatch.Config, host string) error {
	out := cmd.OutOrStdout()
	var failed []string
	var names []string
	for n := range cfg.Hosts {
		if host == "" || host == n {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return fmt.Errorf("unknown host %s", host)
	}
	for _, name := range names {
		h := cfg.Hosts[name]
		ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
		r, err := dispatch.RPC(ctx, h, dispatch.Request{Action: "mirror-backfill", WorkspaceName: cfg.SelectedWorkspace.Name})
		cancel()
		if err == nil {
			fmt.Fprintf(out, "%s: %s (host-side hevd)\n", name, r.Message)
			if !r.HostMirrored {
				fmt.Fprintf(out, "%s: hevd is not mirroring yet; the queue waits for it\n", name)
			}
			continue
		}
		if dispatch.IsTransportError(err) {
			failed = append(failed, name)
			fmt.Fprintf(out, "%s: unreachable: %v\n", name, err)
			continue
		}
		n, errs := dispatch.ReindexHost(cmd.Context(), h, cfg.SelectedWorkspace.Name)
		fmt.Fprintf(out, "%s: no host-side binding; reindexed %d orders from this client, %d failed\n", name, n, errs)
		if errs > 0 {
			failed = append(failed, name)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("reindex incomplete on %v", failed)
	}
	return nil
}

func hostedDispatchShow(cmd *cobra.Command, cfg dispatch.Config, host, name string) (dispatch.Response, bool) {
	if len(cfg.Hosts) == 0 || !dispatch.ValidName(name) || cmd.Context().Err() != nil {
		return dispatch.Response{}, false
	}
	hosted, ok := dispatch.OpenHostedOrders(cfg)
	if !ok {
		return dispatch.Response{}, false
	}
	r, err := hosted.Show(cmd.Context(), cfg, host, name)
	if err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "dispatch: hosted order unavailable after direct inspection failed")
		return dispatch.Response{}, false
	}
	fmt.Fprintln(cmd.ErrOrStderr(), "dispatch: direct inspection unavailable; showing hosted order")
	return r, true
}

// rowDecision shows what a finished run is waiting on.
// rowError is the ls ERROR column: the run's error, then any failed
// completion notification, each to its first line, then any Slack notice
// still retrying, failed or uncertain.
func rowError(row dispatch.Row) string {
	var parts []string
	if e := strings.SplitN(row.Error, "\n", 2)[0]; e != "" {
		parts = append(parts, e)
	}
	if row.NotifyError != "" {
		parts = append(parts, "notify failed: "+strings.SplitN(row.NotifyError, "\n", 2)[0])
	}
	if row.Attention != "" {
		parts = append(parts, row.Attention)
	}
	if row.Recovery != "" {
		parts = append(parts, "recovery: "+row.Recovery)
	}
	return strings.Join(parts, "; ")
}

// closedSummary is show's line for a closed run: when, by whom, why and
// what superseded it.
func closedSummary(resultJSON string) string {
	var r dispatch.Result
	if resultJSON == "" || json.Unmarshal([]byte(resultJSON), &r) != nil || !r.Closed() {
		return ""
	}
	s := "Closed " + r.ClosedAt.UTC().Format(time.RFC3339)
	if r.ClosedBy != "" {
		s += " by " + r.ClosedBy
	}
	if r.ClosedReason != "" {
		s += ": " + r.ClosedReason
	}
	if r.SupersededBy != "" {
		s += " (superseded by " + r.SupersededBy + ")"
	}
	return s
}

// notifyFailure is show's marker for a failed completion notification.
func notifyFailure(resultJSON string) string {
	var r dispatch.Result
	if resultJSON == "" || json.Unmarshal([]byte(resultJSON), &r) != nil || r.NotifyError == "" {
		return ""
	}
	return "notify failed: " + r.NotifyError
}

func printDispatchShow(w io.Writer, r dispatch.Response) {
	if r.History != nil {
		for _, rev := range r.History.Revisions {
			fmt.Fprintf(w, "Revision %d (%s)\n%s\n", rev.Number, rev.Time.Format(time.RFC3339), rev.Diff)
		}
		for _, attempt := range r.History.Attempts {
			fmt.Fprintf(w, "Attempt %d: revision %d, %s/%s %s, branch %s%s\n", attempt.Number, attempt.Revision, attempt.Meta.Host, attempt.Meta.Harness, attempt.Meta.Model, attempt.Meta.Branch, attemptContext(attempt.Meta))
		}
	}
	showContext(w, r.Files["meta.json"])
	if failed := notifyFailure(r.Files["result.json"]); failed != "" {
		fmt.Fprintln(w, failed)
	}
	if closed := closedSummary(r.Files["result.json"]); closed != "" {
		fmt.Fprintln(w, closed)
	}
	for _, f := range []string{"meta.json", "status.md", "report.md", "result.json", "inbox.md", "validation.json", "verdict.json", "schedule.json", "round-notes.md", "decisions.json"} {
		fmt.Fprintf(w, "--- %s ---\n%s\n", f, r.Files[f])
	}
	if notices := r.Files["attention.json"]; notices != "" {
		fmt.Fprintf(w, "--- attention notices ---\n%s\n", notices)
	}
	if r.Files["steer.json"] != "" {
		fmt.Fprintf(w, "--- steer receipts ---\n%s\n", steerReceiptTable(r.Files["steer.json"]))
	}
	if recSummary := recoverySummaryFromJSON(r.Files["recovery.json"]); recSummary != "" {
		fmt.Fprintf(w, "Recovery: %s\n--- recovery.json ---\n%s\n", scrubShown(recSummary), scrubShown(r.Files["recovery.json"]))
	}
	for _, notes := range r.ReviewNotes {
		fmt.Fprintln(w, notes.Line())
	}
	fmt.Fprintln(w, r.Message)
}

func rowDecision(row dispatch.Row) string {
	if row.State == dispatch.StateClosed {
		s := "closed"
		if row.ClosedReason != "" {
			s += ": " + row.ClosedReason
		}
		return s
	}
	switch row.Outcome {
	case dispatch.OutcomeNeedsDecision:
		if row.State == "needs-review" {
			return row.Key + ": " + row.Question
		}
	case dispatch.OutcomeBlocked:
		return "blocked: " + row.Reason
	}
	return "-"
}

// checkOpenDecision refuses a resolve before it is sent. A host running an
// older hev ignores the resolve field and would rework without recording the
// answer; it never reports an open decision, so the resolve stops here.
func checkOpenDecision(ctx context.Context, h dispatch.Host, name, key string) error {
	if !dispatch.ValidDecisionKey(key) {
		return fmt.Errorf("invalid decision key %q", key)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	r, err := dispatch.RPC(ctx, h, dispatch.Request{Action: "show", Name: name})
	if err != nil {
		return err
	}
	var result dispatch.Result
	_ = json.Unmarshal([]byte(r.Files["result.json"]), &result)
	if r.Active {
		return fmt.Errorf("resolve requires an ended run; %s is running", name)
	}
	if !dispatch.OpenDecision(&result) {
		var ledger []dispatch.Decision
		_ = json.Unmarshal([]byte(r.Files["decisions.json"]), &ledger)
		for _, d := range ledger {
			if d.Key == key && !d.Resolved.IsZero() {
				return fmt.Errorf("decision %s already resolved: %s", key, d.Answer)
			}
		}
		return fmt.Errorf("unknown decision key %s; %s has no open decision", key, name)
	}
	if result.Key != key {
		return fmt.Errorf("unknown decision key %s; open decision is %s", key, result.Key)
	}
	return nil
}

func roundTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

// carryContextFile adds a local recipe file to an order as context_recipe.
// The recipe is checked here and again on the target; only the recipe
// travels, never a bundle or digest.
func carryContextFile(order []byte, path string) ([]byte, error) {
	if path == "" {
		return order, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	text, err := dispatch.WithContextRecipe(string(order), raw)
	if err != nil {
		return nil, fmt.Errorf("--context-file %s: %w", path, err)
	}
	return []byte(text), nil
}

// attemptContext names the context digest an attempt was given.
func attemptContext(m dispatch.Meta) string {
	if m.ContextDigest == "" {
		return ""
	}
	return ", context " + shortDigest(m.ContextDigest)
}

func shortDigest(d string) string {
	if len(d) > 12 {
		return d[:12]
	}
	return d
}

// showContext prints the current attempt's context recipe and bundle digest.
// Records written before context recipes have neither and print nothing.
func showContext(w io.Writer, metaJSON string) {
	var m dispatch.Meta
	if json.Unmarshal([]byte(metaJSON), &m) != nil || (m.Context == "" && m.ContextBundle == nil && m.ContextRecipeSHA256 == "") {
		return
	}
	c := m.ContextBundle
	if c == nil {
		name := m.Context
		if name == "" {
			name = "carried in the order"
		}
		fmt.Fprintf(w, "Context: recipe %s (no bundle built for this attempt)\n", name)
		return
	}
	where := fmt.Sprintf("at %s (origin/%s)", shortDigest(c.RecipeCommit), c.Base)
	if c.Origin == "order" {
		where = "carried in the order, pinned in the run record"
	}
	fmt.Fprintf(w, "Context: digest %s\n  recipe %s sha256 %s %s\n  bundle %s, %d sources, delivered on %s\n  review: hev context review --run %s\n",
		c.Digest, c.Recipe, c.RecipeSHA256, where, c.Bundle, len(c.Sources), c.Delivery, m.Name)
	if len(c.Instructions) > 0 {
		fmt.Fprintf(w, "  instruction files (%s; files the recipe does not name are %s):\n", c.InPlace, c.Uncovered)
		for _, f := range c.Instructions {
			size := fmt.Sprintf("%d bytes", f.Bytes)
			if f.Form == dispatch.FormNarrowed {
				size = fmt.Sprintf("%d of %d bytes", f.Bytes, f.SourceBytes)
			}
			if f.Form == dispatch.FormExcluded {
				size = fmt.Sprintf("%d bytes not loaded", f.SourceBytes)
			}
			reason := ""
			if f.Reason != "" {
				reason = " (" + f.Reason + ")"
			}
			fmt.Fprintf(w, "    %-8s %s, %s%s\n", f.Form, f.Path, size, reason)
		}
	} else if len(c.HarnessAlsoLoads) > 0 {
		fmt.Fprintf(w, "  harness may also load on its own: %s\n", strings.Join(c.HarnessAlsoLoads, ", "))
	}
}

// callerTmuxSession names the tmux session of the pane hev runs in, on the
// caller's own tmux server, for the ask span's caller.
func callerTmuxSession() string {
	if os.Getenv("TMUX") == "" {
		return ""
	}
	args := []string{"display-message", "-p"}
	if pane := os.Getenv("TMUX_PANE"); pane != "" {
		args = append(args, "-t", pane)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tmux", append(args, "#S")...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// hostUpdateColumn is hev dispatch hosts' UPDATE column: a hold, a deferred
// automatic update, or "-". Older hosts report neither.
func hostUpdateColumn(r dispatch.Response) string {
	var parts []string
	if r.UpdateHold != nil {
		parts = append(parts, r.UpdateHold.String())
	}
	if r.UpdateDeferred != "" {
		parts = append(parts, "deferred "+r.UpdateDeferred)
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, "; ")
}

func loadWorkspaceDispatch(path string) (dispatch.Config, error) {
	w, err := currentWorkspace()
	if err != nil {
		return dispatch.Config{}, err
	}
	c, err := dispatch.Load(path)
	if err == nil {
		c.ScopeWorkspace(w)
	}
	return c, err
}

func dispatchTagFlag(cmd *cobra.Command) (string, error) {
	if !cmd.Flags().Changed("tag") {
		return "", nil
	}
	names, err := cmd.Flags().GetStringArray("tag")
	if err != nil || len(names) != 1 {
		return "", fmt.Errorf("--tag requires exactly one tag")
	}
	if cmd.Name() != "dispatch" && cmd.Name() != "run" {
		names[0] = strings.ToLower(names[0])
	}
	return names[0], dispatchtag.CheckTag(names[0])
}
