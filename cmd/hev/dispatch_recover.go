package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/spf13/cobra"
)

func recoverySummaryFromJSON(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	var rec dispatch.RecoveryRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return ""
	}
	return dispatch.RecoverySummary(rec, true)
}

func resolveRecoveryTarget(load func() (dispatch.Config, error), hostFlag string) (local bool, host dispatch.Host, err error) {
	if hostFlag == "" || hostFlag == "local" {
		selected, werr := currentWorkspace()
		if werr != nil {
			return false, dispatch.Host{}, werr
		}
		if err := selected.RequireHost(selfHostLabel()); err != nil {
			return false, dispatch.Host{}, err
		}
		return true, dispatch.Host{Local: true}, nil
	}
	cfg, err := load()
	if err != nil {
		return false, dispatch.Host{}, err
	}
	h, ok := cfg.Hosts[hostFlag]
	if !ok {
		return false, dispatch.Host{}, fmt.Errorf("unknown host %s", hostFlag)
	}
	return h.Local, h, nil
}

func callRecoveryRPC(ctx context.Context, load func() (dispatch.Config, error), hostFlag string, q dispatch.Request) (dispatch.Response, error) {
	local, h, err := resolveRecoveryTarget(load, hostFlag)
	if err != nil {
		return dispatch.Response{}, err
	}
	if local {
		return dispatch.Handle(q)
	}
	rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	caller := dispatch.DetectCaller()
	q.Caller = &caller
	return dispatch.RPC(rctx, h, q)
}

func printRecoveryReport(w io.Writer, rep dispatch.RecoveryReport) {
	mode := "enabled"
	if !rep.Enabled {
		mode = "disabled (dispatch.toml)"
	}
	if rep.DryRun {
		mode += " [dry-run]"
	}
	fmt.Fprintf(w, "Recovery:     %s (max_attempts=%d, backoff=%s, max_backoff=%s)\n", mode, rep.MaxAttempts, rep.Backoff, rep.MaxBackoff)
	if rep.Hold != nil {
		until := "until released"
		if !rep.Hold.ExpiresAt.IsZero() {
			until = "until " + rep.Hold.ExpiresAt.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(w, "Hold:         %s (%s)\n", rep.Hold.Reason, until)
	} else {
		fmt.Fprintln(w, "Hold:         none")
	}
	if !rep.SweptAt.IsZero() {
		fmt.Fprintf(w, "Last sweep:   %s (recovered=%d, deferred=%d, exhausted=%d, delegated=%d, enrolled=%d, failed=%d)\n",
			rep.SweptAt.UTC().Format(time.RFC3339), rep.Recovered, rep.Deferred, rep.Exhausted, rep.Delegated, rep.Enrolled, rep.Failed)
	} else {
		fmt.Fprintln(w, "Last sweep:   none")
	}
	if len(rep.Items) == 0 {
		return
	}
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "KIND\tNAME\tACTION\tATTEMPT\tREASON")
	for _, it := range rep.Items {
		attempt := "-"
		if it.Attempt > 0 {
			if it.MaxAttempts > 0 {
				attempt = fmt.Sprintf("%d/%d", it.Attempt, it.MaxAttempts)
			} else {
				attempt = fmt.Sprintf("%d", it.Attempt)
			}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", it.Kind, it.Name, it.Action, attempt, scrubShown(it.Reason))
	}
	_ = tw.Flush()
}

func newDispatchRecoverCommand(load func() (dispatch.Config, error), host *string, asJSON *bool) *cobra.Command {
	var dryRun bool
	c := &cobra.Command{
		Use:   "recover",
		Short: "Reconcile, preview, or control automatic host-local recovery for interrupted workers and orchestrators",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := callRecoveryRPC(cmd.Context(), load, *host, dispatch.Request{
				Action: "recover",
				DryRun: dryRun,
			})
			if r.Recovery != nil && *asJSON {
				_ = json.NewEncoder(cmd.OutOrStdout()).Encode(r.Recovery)
				return err
			}
			if r.Recovery != nil {
				printRecoveryReport(cmd.OutOrStdout(), *r.Recovery)
			}
			return err
		},
	}
	c.Flags().BoolVar(&dryRun, "dry-run", false, "Report what recovery would do without terminating processes or launching supervisors")

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show host-local recovery policy, active hold, and last sweep report",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := callRecoveryRPC(cmd.Context(), load, *host, dispatch.Request{Action: "recover-status"})
			if err != nil {
				return err
			}
			if r.Recovery == nil {
				return fmt.Errorf("target did not return recovery status")
			}
			if *asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(r.Recovery)
			}
			printRecoveryReport(cmd.OutOrStdout(), *r.Recovery)
			return nil
		},
	}
	c.AddCommand(statusCmd)

	var holdFor, holdReason string
	holdCmd := &cobra.Command{
		Use:   "hold",
		Short: "Hold automatic host-local recovery on the target host",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if holdFor != "" {
				if d, err := time.ParseDuration(holdFor); err != nil || d <= 0 {
					return fmt.Errorf("--for %q must be a positive duration (e.g. 2h)", holdFor)
				}
			}
			r, err := callRecoveryRPC(cmd.Context(), load, *host, dispatch.Request{
				Action:     "recover-hold",
				Hold:       "set",
				HoldFor:    holdFor,
				HoldReason: holdReason,
			})
			if err != nil {
				return err
			}
			if *asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(r.Recovery)
			}
			if r.Recovery != nil && r.Recovery.Hold != nil {
				until := "until released"
				if !r.Recovery.Hold.ExpiresAt.IsZero() {
					until = "until " + r.Recovery.Hold.ExpiresAt.UTC().Format(time.RFC3339)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "recovery held (%s): %s\n", until, r.Recovery.Hold.Reason)
			}
			return nil
		},
	}
	holdCmd.Flags().StringVar(&holdFor, "for", "", "Hold duration (e.g. 2h); default until released")
	holdCmd.Flags().StringVar(&holdReason, "reason", "", "Reason for holding automatic recovery")
	c.AddCommand(holdCmd)

	releaseCmd := &cobra.Command{
		Use:   "release",
		Short: "Release a host-wide automatic recovery hold",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := callRecoveryRPC(cmd.Context(), load, *host, dispatch.Request{
				Action: "recover-hold",
				Hold:   "release",
			})
			if err != nil {
				return err
			}
			if *asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(r.Recovery)
			}
			fmt.Fprintln(cmd.OutOrStdout(), "recovery hold released")
			return nil
		},
	}
	c.AddCommand(releaseCmd)

	var disableReason string
	disableCmd := &cobra.Command{
		Use:   "disable NAME|o-NAME",
		Short: "Disable automatic recovery for one worker or orchestrator",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := callRecoveryRPC(cmd.Context(), load, *host, dispatch.Request{
				Action:  "recover-control",
				Name:    args[0],
				Disable: true,
				Note:    disableReason,
			})
			if err != nil {
				return err
			}
			if *asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(r.RecoveryRecord)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "disabled automatic recovery for %s\n", args[0])
			return nil
		},
	}
	disableCmd.Flags().StringVar(&disableReason, "reason", "", "Reason for disabling recovery on this item")
	c.AddCommand(disableCmd)

	var resetAttempts bool
	enableCmd := &cobra.Command{
		Use:   "enable NAME|o-NAME",
		Short: "Re-enable automatic recovery for one worker or orchestrator",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := callRecoveryRPC(cmd.Context(), load, *host, dispatch.Request{
				Action:  "recover-control",
				Name:    args[0],
				Disable: false,
				Reset:   resetAttempts,
			})
			if err != nil {
				return err
			}
			if *asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(r.RecoveryRecord)
			}
			msg := fmt.Sprintf("enabled automatic recovery for %s", args[0])
			if resetAttempts {
				msg += " (attempt counter reset)"
			}
			fmt.Fprintln(cmd.OutOrStdout(), msg)
			return nil
		},
	}
	enableCmd.Flags().BoolVar(&resetAttempts, "reset", false, "Reset durable recovery attempt count")
	c.AddCommand(enableCmd)

	return c
}
