package main

import (
	"encoding/json"
	"fmt"

	"github.com/hev/kit/internal/peers"
	"github.com/hev/kit/internal/peers/compat"
	"github.com/spf13/cobra"
)

const closeLong = `Close one or more local tmux sessions and notify their orchestrators.

When called with no SESSION arguments inside tmux, closes the current tmux
session (resolved from $TMUX_PANE). Outside tmux, a SESSION name or tmux
session ID ($N) is required.

Enforces the current workspace scope, refuses machinery and orchestrator
sessions, closes the caller's own session last, and sends redacted
[owner-closed] handoff notices to orchestrators before closing.`

func init() {
	rootCmd.AddCommand(newCloseCommand(peers.New))
}

func newCloseCommand(newEngine func() *peers.Engine) *cobra.Command {
	var dryRun, asJSON bool
	c := &cobra.Command{
		Use:           "close [SESSION...] [--dry-run] [--json]",
		Short:         "Close local tmux sessions (default: current tmux session)",
		Long:          closeLong,
		Args:          cobra.ArbitraryArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(c *cobra.Command, args []string) error {
			selected, err := currentWorkspace()
			if err != nil {
				return err
			}
			scope, err := peersWorkspaceScope(selected)
			if err != nil {
				return err
			}
			engine := newEngine()
			if len(args) == 0 {
				id, err := engine.CurrentSessionID(c.Context())
				if err != nil {
					return err
				}
				args = []string{id}
			}
			return runPeersClose(c, engine, args, dryRun, asJSON, scope)
		},
	}
	c.Flags().BoolVar(&dryRun, "dry-run", false, "Show planned notices and closes")
	c.Flags().BoolVar(&asJSON, "json", false, "Print structured results")
	return c
}

func runPeersClose(c *cobra.Command, engine *peers.Engine, args []string, dryRun, asJSON bool, scope compat.Scope) error {
	result, err := engine.Close(c.Context(), args, dryRun, scope)
	for _, warning := range result.Warnings {
		fmt.Fprintln(c.ErrOrStderr(), "warning:", warning)
	}
	if asJSON {
		if writeErr := json.NewEncoder(c.OutOrStdout()).Encode(result); writeErr != nil {
			return writeErr
		}
	} else {
		for _, s := range result.Sessions {
			for _, notice := range s.Notices {
				fmt.Fprintf(c.OutOrStdout(), "%s: %s notice to %s/%s\n", s.Name, notice.Status, notice.Host, notice.Orchestrator)
			}
			fmt.Fprintf(c.OutOrStdout(), "%s: close %s\n", s.Name, s.Status)
		}
	}
	return err
}
