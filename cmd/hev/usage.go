package main

import (
	"encoding/json"
	"fmt"
	"math"
	"time"

	"github.com/hev/kit/internal/usage"
	"github.com/hev/kit/internal/workspace"
	"github.com/spf13/cobra"
)

func init() { rootCmd.AddCommand(newUsageCmd()) }
func usageOptions(threshold float64, refresh bool) (usage.Options, error) {
	w, e := currentWorkspace()
	if e != nil {
		return usage.Options{}, fmt.Errorf("cannot resolve usage workspace")
	}
	return usage.Options{Workspace: w.Name, Home: workspace.HostHome(), AgyHome: w.Profile("agy"), CodexHome: w.Profile("codex"), ClaudeHome: w.Profile("claude"), Threshold: threshold, Refresh: refresh}, nil
}
func newUsageCmd() *cobra.Command {
	var asJSON, refresh bool
	var threshold float64 = 20
	cmd := &cobra.Command{Use: "usage", Short: "Read subscription quota and low-quota warnings", Args: cobra.NoArgs, SilenceUsage: true, RunE: func(cmd *cobra.Command, _ []string) error {
		if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold < 0 || threshold > 100 {
			return fmt.Errorf("threshold must be between 0 and 100")
		}
		o, e := usageOptions(threshold, refresh)
		if e != nil {
			return e
		}
		s, e := usage.Sample(cmd.Context(), o)
		if e != nil {
			return e
		}
		if asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(s)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Workspace %s (low quota: <= %.0f%% remaining)\n", s.Workspace, s.Threshold)
		for _, h := range s.Harnesses {
			stale := ""
			if h.Stale {
				stale = " (stale)"
			}
			if h.Status != "ok" {
				fmt.Fprintf(cmd.OutOrStdout(), "%s: %s%s\n", h.Harness, h.Status, stale)
				continue
			}
			for _, b := range h.Buckets {
				warning := ""
				if b.Low {
					warning = " LOW QUOTA"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s %s: %.0f%% remaining%s%s\n", h.Harness, b.ID, b.Remaining, warning, stale)
			}
		}
		return nil
	}}
	cmd.PersistentFlags().BoolVar(&refresh, "refresh", false, "Bypass cache; explicitly allow Claude OAuth usage read")
	cmd.PersistentFlags().Float64Var(&threshold, "threshold", 20, "Low quota threshold (% remaining)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print stable quota JSON")
	var minimum float64 = 20
	check := &cobra.Command{Use: "check [HARNESS[/BUCKET]]", Short: "Exit 0 above minimum, 1 at/below, 2 unknown", Args: cobra.MaximumNArgs(1), SilenceUsage: true, SilenceErrors: true, RunE: func(cmd *cobra.Command, args []string) error {
		if math.IsNaN(minimum) || math.IsInf(minimum, 0) || minimum < 0 || minimum > 100 {
			return &commandExit{code: 2}
		}
		o, e := usageOptions(minimum, refresh)
		if e != nil {
			return &commandExit{code: 2}
		}
		s, e := usage.Sample(cmd.Context(), o)
		if e != nil {
			return &commandExit{code: 2}
		}
		selector := ""
		if len(args) > 0 {
			selector = args[0]
		}
		code := usage.Check(s, selector, minimum)
		if code != 0 {
			return &commandExit{code: code}
		}
		return nil
	}}
	check.Flags().Float64Var(&minimum, "min-remaining", 20, "Require strictly more than this percent remaining")
	cmd.AddCommand(check)
	return cmd
}
func cachedUsageWarnings() []string {
	o, e := usageOptions(20, false)
	if e != nil {
		return nil
	}
	s, e := usage.ReadCached(o.Home, o.Workspace, 20, time.Now())
	if e != nil || !s.LowQuota {
		return nil
	}
	return s.Warnings
}
