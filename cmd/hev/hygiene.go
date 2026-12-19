package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/hev/kit/internal/daemon"
	"github.com/hev/kit/internal/hygiene"
	"github.com/hev/kit/internal/version"
	"github.com/spf13/cobra"
)

func newHygieneCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "hygiene",
		Short: "Run and inspect host disk-pressure and cache hygiene",
	}

	var dryRun, runJSON, runSystem, pruneTraces, noPruneOrders bool
	var pruneTracesAfter, pruneOrdersAfter string
	runCmd := &cobra.Command{
		Use:   "run",
		Short: "Execute one bounded disk-hygiene pass",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runHygienePass(ctx, cmd.OutOrStdout(), dryRun, runJSON, runSystem, func(cfg *hygiene.Config) {
				if pruneTraces {
					cfg.PruneTraces = true
				}
				if cmd.Flags().Changed("prune-traces-after") {
					cfg.PruneTracesAfter = pruneTracesAfter
				}
				if noPruneOrders {
					off := false
					cfg.PruneOrders = &off
				}
				if cmd.Flags().Changed("prune-orders-after") {
					cfg.PruneOrdersAfter = pruneOrdersAfter
				}
			})
		},
	}
	runCmd.Flags().BoolVar(&dryRun, "dry-run", false, "Report planned hygiene actions without making changes")
	runCmd.Flags().BoolVar(&runJSON, "json", false, "Print JSON")
	runCmd.Flags().BoolVar(&runSystem, "system", false, "Run only the system/Docker pass (as root, from the systemd timer or the system helper)")

	runCmd.Flags().BoolVar(&pruneTraces, "prune-traces", false, "Prune old, ingestion-verified harness traces")
	runCmd.Flags().StringVar(&pruneTracesAfter, "prune-traces-after", "", "Minimum trace age (at least 24h; accepts days, e.g. 14d)")
	runCmd.Flags().BoolVar(&noPruneOrders, "no-prune-orders", false, "Skip pruning mirrored done/closed run directories")
	runCmd.Flags().StringVar(&pruneOrdersAfter, "prune-orders-after", "", "Minimum age of mirrored done/closed runs to prune (at least 24h; accepts days, default 14d)")

	var statusJSON, statusSystem bool
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show last hygiene run state and configured thresholds",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return runHygieneStatus(cmd.Context(), cmd.OutOrStdout(), statusJSON, statusSystem)
		},
	}
	statusCmd.Flags().BoolVar(&statusJSON, "json", false, "Print JSON")
	statusCmd.Flags().BoolVar(&statusSystem, "system", false, "Show only system/Docker disk usage")

	unitsUser := hygiene.DefaultSystemUser
	unitsCmd := &cobra.Command{
		Use:   "system-units",
		Short: "Print Linux install templates and starter configuration for system/Docker hygiene",
		Long: "Print reviewed install templates for the root system/Docker hygiene pass.\n" +
			"Nothing is installed or changed on this host; review the output and install it as root.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			return printHygieneSystemUnits(cmd.OutOrStdout(), unitsUser)
		},
	}
	unitsCmd.Flags().StringVar(&unitsUser, "user", hygiene.DefaultSystemUser, "Unprivileged user allowed to run the system helper through sudo -n")

	root.AddCommand(runCmd, statusCmd, unitsCmd)
	return root
}

func init() {
	cmd := newHygieneCommand()
	cmd.Hidden = true
	rootCmd.AddCommand(cmd)
}

func runHygienePass(ctx context.Context, out io.Writer, dryRun, asJSON, system bool, overrides ...func(*hygiene.Config)) error {
	cfg, err := hygiene.Load(daemon.DefaultConfigPath())
	if err != nil {
		return err
	}
	for _, override := range overrides {
		override(&cfg)
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	runner := hygieneRunner
	var rep hygiene.Report
	if system {
		rep, err = runner.RunSystem(ctx, cfg, dryRun)
	} else {
		rep, err = runner.Run(ctx, cfg, dryRun)
	}
	if rep.Timestamp.IsZero() && err != nil {
		return err
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return errors.Join(err, enc.Encode(rep))
	}
	if rep.DryRun {
		fmt.Fprintln(out, "Mode: dry-run (no files modified)")
	}
	fmt.Fprintf(out, "Disk free: %s -> %s (under pressure: %t)\n",
		formatBytes(rep.FreeBytesBefore), formatBytes(rep.FreeBytesAfter), rep.UnderPressure)
	if rep.DryRun {
		fmt.Fprintf(out, "Estimated bytes to free: %s\n", formatBytes(uint64(max(rep.BytesFreed, 0))))
	} else {
		fmt.Fprintf(out, "Bytes freed: %s\n", formatBytes(uint64(max(rep.BytesFreed, 0))))
	}
	if !rep.System {
		printHygieneUserActions(out, rep)
	}
	printDockerReport(out, rep.Docker, rep.DryRun)
	if len(rep.Errors) > 0 {
		fmt.Fprintf(out, "Warnings: %s\n", strings.Join(rep.Errors, "; "))
	}
	return err
}

func printHygieneUserActions(out io.Writer, rep hygiene.Report) {
	compactVerb := "Compacted"
	pruneVerb := "Pruned"
	evictVerb := "Evicted"
	if rep.DryRun {
		compactVerb = "Would compact"
		pruneVerb = "Would prune"
		evictVerb = "Could evict under continued pressure"
	}
	fmt.Fprintf(out, "Trace pruning: enabled=%t after=%s pruned=%d bytes=%d kept=%v\n", rep.Traces.Enabled, rep.Traces.After, rep.Traces.Pruned, rep.Traces.BytesFreed, rep.Traces.Kept)
	fmt.Fprintf(out, "%s dispatch runs (%d): %s\n", compactVerb, len(rep.CompactedRuns), joinOrNone(rep.CompactedRuns))
	if o := rep.Orders; o != nil {
		fmt.Fprintf(out, "%s mirrored orders older than %s (%d, %s): %s; kept unmirrored=%d active=%d recent=%d failed=%d\n",
			pruneVerb, o.OlderThan, o.Pruned, formatBytes(uint64(max(o.BytesFreed, 0))), joinOrNone(o.Names),
			o.SkippedUnmirrored, o.SkippedActive, o.SkippedRecent, o.Failed)
	} else {
		fmt.Fprintln(out, "Order pruning: disabled")
	}
	fmt.Fprintf(out, "%s tmp dirs (%d): %s\n", pruneVerb, len(rep.PrunedTmpDirs), joinOrNone(rep.PrunedTmpDirs))
	fmt.Fprintf(out, "%s workspace slots: %d\n", evictVerb, rep.EvictedSlots)
	apfsLine := rep.APFS.Action
	if rep.APFS.Reason != "" {
		apfsLine += " (" + rep.APFS.Reason + ")"
	} else if rep.APFS.TargetBytes > 0 {
		apfsLine += " (target " + formatBytes(rep.APFS.TargetBytes) + ")"
	}
	if rep.APFS.Error != "" {
		apfsLine += ": " + rep.APFS.Error
	}
	fmt.Fprintf(out, "APFS snapshots: %s\n", apfsLine)
}

// hygieneRunner is the runner the CLI uses; tests replace its exec hooks.
var hygieneRunner = hygiene.Runner{}

func printDockerReport(out io.Writer, d *hygiene.DockerReport, dryRun bool) {
	if d == nil {
		return
	}
	label := "Docker"
	if d.Delegated {
		label = "Docker (system helper)"
	}
	if d.SkippedReason != "" {
		fmt.Fprintf(out, "%s: skipped (%s)\n", label, d.SkippedReason)
		return
	}
	if len(d.Usage) == 0 && len(d.Actions) == 0 {
		fmt.Fprintf(out, "%s: unavailable: %s\n", label, d.Error)
		return
	}
	fmt.Fprintf(out, "%s: reclaimable %s\n", label, formatBytes(d.TotalReclaimableBytes()))
	for _, u := range d.Usage {
		fmt.Fprintf(out, "  %-14s total=%d active=%d size=%s reclaimable=%s\n",
			u.Type, u.TotalCount, u.Active, formatBytes(u.SizeBytes), formatBytes(u.ReclaimableBytes))
	}
	for _, v := range d.TopVolumes {
		fmt.Fprintf(out, "  volume %s size=%s links=%d persistent=%t\n", v.Name, v.Size, v.Links, v.Persistent)
	}
	for _, a := range d.Actions {
		line := fmt.Sprintf("  %s: %s", a.Action, a.Command)
		if len(a.ContainerNames) > 0 {
			line += " (" + strings.Join(a.ContainerNames, ", ") + ")"
		}
		if a.VolumeCount > 0 {
			line += fmt.Sprintf(" (%d volumes)", a.VolumeCount)
		}
		if a.ReclaimedBytes > 0 {
			line += " (reclaimed " + formatBytes(a.ReclaimedBytes) + ")"
		}
		if a.Reason != "" {
			line += " (" + a.Reason + ")"
		}
		fmt.Fprintln(out, line)
	}
	if len(d.Actions) > 0 {
		verb := "Docker bytes freed"
		if dryRun {
			verb = "Docker bytes freed (dry-run)"
		}
		fmt.Fprintf(out, "%s: %s\n", verb, formatBytes(uint64(max(d.BytesFreed, 0))))
	}
	if d.Error != "" {
		fmt.Fprintf(out, "%s error: %s\n", label, d.Error)
	}
}

func printHygieneSystemUnits(out io.Writer, user string) error {
	files, err := hygiene.SystemUnits(user)
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "# hev system/Docker hygiene install templates. Nothing was installed.")
	fmt.Fprintln(out, "# Review each file, install it as root with the mode shown, then:")
	fmt.Fprintln(out, "#   visudo -cf /etc/sudoers.d/hev-hygiene-system")
	fmt.Fprintln(out, "#   systemctl daemon-reload && systemctl enable --now hev-hygiene-system.timer")
	fmt.Fprintf(out, "# and set [hygiene] system_helper = %q in %s's hev config.\n", hygiene.SystemHelperPath, user)
	fmt.Fprintln(out, "# Save the root configuration block as hev-hygiene-config.toml for a fresh install:")
	fmt.Fprintf(out, "#   sudo install -D -o root -g root -m 0600 hev-hygiene-config.toml %s\n", hygiene.SystemConfigPath)
	fmt.Fprintln(out, "# For an existing root config, merge the settings into its [hygiene] section.")
	for _, f := range files {
		fmt.Fprintf(out, "\n# ==> %s (root:root %s) <==\n", f.Path, f.Mode)
		fmt.Fprint(out, f.Content)
	}
	return nil
}

func systemHygieneUpgradeWarning(executable string) string {
	return fmt.Sprintf("system hygiene binary version differs from the current hev; upgrade it with: sudo install -o root -g root -m 0755 %s %s",
		shellQuote(executable), hygiene.SystemHevBinary)
}

func runHygieneStatus(ctx context.Context, out io.Writer, asJSON, system bool) error {
	cfg, err := hygiene.Load(daemon.DefaultConfigPath())
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	runner := hygieneRunner
	var st hygiene.StatusReport
	if system {
		st, err = runner.SystemStatus(ctx, cfg)
	} else {
		st, err = runner.StatusContext(ctx, cfg)
	}
	if err != nil {
		return err
	}
	if executable, exeErr := os.Executable(); exeErr == nil && runner.SystemVersionDrift(ctx, cfg, version.String()) {
		st.Errors = append(st.Errors, systemHygieneUpgradeWarning(executable))
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(st)
	}
	if system {
		fmt.Fprintf(out, "Docker data free: %s (under pressure: %t)\n", formatBytes(st.CurrentFreeBytes), st.UnderPressure)
		fmt.Fprintf(out, "Prune docker after: %s  Prune unlabeled named volumes: %t\n",
			st.Config.PruneDockerAfter, st.Config.PruneUnlabeledNamedVolumes)
		printDockerReport(out, st.Docker, false)
		if len(st.Errors) > 0 {
			fmt.Fprintf(out, "Warnings: %s\n", strings.Join(st.Errors, "; "))
		}
		return nil
	}
	fmt.Fprintf(out, "Enabled: %t  Every: %s  Min free: %d GiB\n",
		st.Config.Enabled, st.Config.Every, st.Config.MinFreeGBValue())
	fmt.Fprintf(out, "Compact after: %s  Prune tmp after: %s  Thin APFS: %t\n",
		st.Config.CompactAfter, st.Config.PruneTmpAfter, st.Config.ThinAPFSSnapshots != nil && *st.Config.ThinAPFSSnapshots)
	fmt.Fprintf(out, "Prune traces: %t  After: %s\n", st.Config.PruneTraces, st.Config.PruneTracesAfter)
	fmt.Fprintf(out, "Prune mirrored orders: %t  After: %s\n", st.Config.PruneOrdersEnabled(), st.Config.PruneOrdersAfter)
	fmt.Fprintf(out, "Last trace cleanup: pruned=%d bytes=%d kept=%v\n", st.State.Traces.Pruned, st.State.Traces.BytesFreed, st.State.Traces.Kept)
	fmt.Fprintf(out, "Current free: %s (under pressure: %t)\n",
		formatBytes(st.CurrentFreeBytes), st.UnderPressure)
	if st.State.LastRun == nil {
		fmt.Fprintln(out, "Last run: never")
	} else {
		fmt.Fprintf(out, "Last run: %s  Free: %s -> %s  Freed: %s\n",
			st.State.LastRun.UTC().Format(time.RFC3339),
			formatBytes(st.State.FreeBytesBefore),
			formatBytes(st.State.FreeBytesAfter),
			formatBytes(uint64(max(st.State.BytesFreed, 0))))
		fmt.Fprintf(out, "Last actions: compacted=%d  pruned_tmp=%d  pruned_orders=%d (%s)  evicted_slots=%d  apfs_thinned=%t\n",
			st.State.CompactedRuns, st.State.PrunedTmpDirs, st.State.PrunedOrders, formatBytes(uint64(max(st.State.PrunedOrderBytes, 0))), st.State.EvictedSlots, st.State.APFSThinned)
		if st.State.LastError != "" {
			fmt.Fprintf(out, "Last error: %s\n", st.State.LastError)
		}
	}
	if st.NextRun != nil {
		fmt.Fprintf(out, "Next run: %s\n", st.NextRun.UTC().Format(time.RFC3339))
	}
	if st.Config.SystemHelper != "" {
		fmt.Fprintf(out, "System helper: %s\n", st.Config.SystemHelper)
	}
	printDockerReport(out, st.Docker, false)
	if len(st.Errors) > 0 {
		fmt.Fprintf(out, "Warnings: %s\n", strings.Join(st.Errors, "; "))
	}
	return nil
}

func joinOrNone(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}

func formatBytes(b uint64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case b >= gib:
		return fmt.Sprintf("%.2f GiB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.1f MiB", float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%.1f KiB", float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%d B", b)
	}
}
