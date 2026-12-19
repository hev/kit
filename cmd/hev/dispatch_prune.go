package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/spf13/cobra"
)

// dispatchPruneRPC sends one prune request; tests replace it.
var dispatchPruneRPC = dispatch.RPC

type prunedHost struct {
	Host   string                `json:"host"`
	Report *dispatch.PruneReport `json:"report,omitempty"`
	Error  string                `json:"error,omitempty"`
}

func newDispatchPrune(load func() (dispatch.Config, error), host *string, asJSON *bool) *cobra.Command {
	var olderThan string
	var allHosts, dryRun, force bool
	c := &cobra.Command{
		Use:   "prune [--older-than 14d] [--host HOST | --all-hosts] [--dry-run] [--force-unmirrored]",
		Short: "Delete old done or closed run directories already mirrored to the hosted service",
		Long: "Delete whole run directories of done or closed runs whose completion (closed_at or end)\n" +
			"is older than --older-than. The owning host enforces every rule: queued, running, halting,\n" +
			"blocked, needs-review, died and orchestrator records are always kept, and so is any run its\n" +
			"hevd has not mirrored (acknowledged, nothing pending) unless --force-unmirrored is given.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			if allHosts && *host != "" {
				return errors.New("--host and --all-hosts are mutually exclusive")
			}
			age, err := dispatch.ParsePruneAge(olderThan)
			if err != nil {
				return fmt.Errorf("--older-than: %w", err)
			}
			targets, err := pruneTargets(load, *host, allHosts)
			if err != nil {
				return err
			}
			req := dispatch.Request{Action: "prune", OlderThan: dispatch.FormatPruneAge(age), DryRun: dryRun, ForceUnmirrored: force}
			var results []prunedHost
			var failed []string
			for _, t := range targets {
				ctx, cancel := context.WithTimeout(cmd.Context(), 6*time.Minute)
				r, err := dispatchPruneRPC(ctx, t.host, req)
				cancel()
				res := prunedHost{Host: t.label, Report: r.Prune}
				if err == nil && r.Prune == nil {
					err = errors.New("host does not support prune; upgrade hev there")
				}
				if err != nil {
					res.Error = err.Error()
					failed = append(failed, t.label)
				}
				results = append(results, res)
			}
			out := cmd.OutOrStdout()
			if *asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				var v any = results
				if !allHosts {
					v = results[0]
				}
				if err := enc.Encode(v); err != nil {
					return err
				}
			} else {
				for _, res := range results {
					printPruneResult(out, res, len(results) > 1 || res.Host != "local")
				}
			}
			if len(failed) > 0 {
				return fmt.Errorf("prune failed on %s", strings.Join(failed, ", "))
			}
			return nil
		},
	}
	c.Flags().StringVar(&olderThan, "older-than", "14d", "Minimum age since a run was done or closed (days such as 14d, or a Go duration; at least 1h)")
	c.Flags().BoolVar(&allHosts, "all-hosts", false, "Prune on every configured host")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "Report counts, bytes and candidate names without deleting")
	c.Flags().BoolVar(&force, "force-unmirrored", false, "Also delete eligible runs the host's hevd never mirrored")
	return c
}

type pruneTarget struct {
	label string
	host  dispatch.Host
}

func pruneTargets(load func() (dispatch.Config, error), host string, all bool) ([]pruneTarget, error) {
	cfg, err := load()
	if err != nil && (!os.IsNotExist(err) || host != "") {
		return nil, err
	}
	if host != "" {
		h, ok := cfg.Hosts[host]
		if !ok {
			return nil, fmt.Errorf("unknown host %s", host)
		}
		return []pruneTarget{{host, h}}, nil
	}
	if !all || len(cfg.Hosts) == 0 {
		return []pruneTarget{{"local", dispatch.Host{Local: true}}}, nil
	}
	var names []string
	for n := range cfg.Hosts {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []pruneTarget
	for _, n := range names {
		out = append(out, pruneTarget{n, cfg.Hosts[n]})
	}
	return out, nil
}

func printPruneResult(out io.Writer, res prunedHost, labeled bool) {
	prefix := ""
	if labeled {
		prefix = res.Host + ": "
	}
	if res.Report == nil {
		fmt.Fprintf(out, "%serror: %s\n", prefix, res.Error)
		return
	}
	r := res.Report
	verb := "pruned"
	if r.DryRun {
		verb = "would prune"
	}
	fmt.Fprintf(out, "%s%s %d runs older than %s, %s; skipped %d unmirrored, %d active, %d recent; %d failed\n",
		prefix, verb, r.Pruned, r.OlderThan, formatBytes(uint64(max(r.BytesFreed, 0))),
		r.SkippedUnmirrored, r.SkippedActive, r.SkippedRecent, r.Failed)
	for _, n := range r.Names {
		fmt.Fprintf(out, "%s  %s %s\n", prefix, verb, n)
	}
	for _, s := range r.Skipped {
		if s.Reason != "" {
			fmt.Fprintf(out, "%s  kept %s: %s\n", prefix, s.Name, s.Reason)
		}
	}
	if r.Truncated {
		fmt.Fprintf(out, "%s  stopped at the per-call limit; run prune again for the rest\n", prefix)
	}
	if res.Error != "" {
		fmt.Fprintf(out, "%s  error: %s\n", prefix, res.Error)
	}
}
