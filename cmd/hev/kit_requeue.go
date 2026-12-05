package main

import (
	"fmt"
	"time"

	"github.com/hev/kit/internal/daemon"
	"github.com/spf13/cobra"
)

var requeueSince string

// daemonRequeueCmd records archive sessions to be queued again for the
// hevmind.com service API. It recovers batches a kit before the deferred
// ledger refused at a full outbox, which it only counted in memory. It
// writes only the ledger: the daemon queues the sessions once the outbox
// drains, and a session sent twice is an idempotent upsert.
var daemonRequeueCmd = &cobra.Command{
	Use:   "requeue --since TIME",
	Short: "Queue archive sessions active since TIME again for the hevmind.com service API",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		since, err := time.Parse(time.RFC3339, requeueSince)
		if err != nil {
			return fmt.Errorf("--since wants an RFC 3339 time such as 2026-12-05T12:00:00Z: %w", err)
		}
		cfg, err := daemon.LoadConfig()
		if err != nil {
			return err
		}
		if !cfg.Kit.SignedIn() {
			return fmt.Errorf("not signed in to the hevmind.com service; nothing is queued for it")
		}
		target, err := daemon.OpenTargetRead(cfg, "")
		if err != nil {
			return err
		}
		if target.Kit == nil {
			return fmt.Errorf("signed in, but the capture target is not the hevmind.com service API")
		}
		n, err := target.Kit.DeferSince(since)
		if err != nil {
			return err
		}
		st, err := target.Kit.Outbox.Deferred()
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Recorded %d sessions active since %s; %d sessions now wait to be queued again once the outbox drains.\n",
			n, since.UTC().Format(time.RFC3339), st.Sessions)
		return nil
	},
}

func init() {
	daemonRequeueCmd.Flags().StringVar(&requeueSince, "since", "", "RFC 3339 time; sessions with activity at or after it are queued again")
	_ = daemonRequeueCmd.MarkFlagRequired("since")
	daemonCmd.AddCommand(daemonRequeueCmd)
}
