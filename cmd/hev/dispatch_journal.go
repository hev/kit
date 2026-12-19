package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/spf13/cobra"
)

// dispatchJournalAppend appends locally; tests replace it.
var dispatchJournalAppend = dispatch.AppendJournal

// newDispatchJournalCommand is `hev dispatch journal`: append one entry to an
// order's journal.jsonl. Inside a worker (HEV_RUN) or an orchestrator round
// (HEV_ORCHESTRATOR), or from a directory inside a run record, the order is
// detected; --name selects one explicitly. Host-side hevd mirrors the entry
// to the hosted order ledger, so the caller needs no network or key.
func newDispatchJournalCommand(load func() (dispatch.Config, error), host *string) *cobra.Command {
	var name, kind, head, actor string
	var round int
	c := &cobra.Command{
		Use:   "journal [--name NAME] [--kind KIND] [--head SHA] [--round N] MESSAGE... | -",
		Short: "Append a progress entry to an order's journal (mirrored to the hosted order ledger)",
		Long: `Append one timestamped entry to the order journal (journal.jsonl in the run
or orchestrator record). Inside a dispatched worker or an orchestrator round
the order is detected from HEV_RUN, HEV_ORCHESTRATOR or the working directory;
otherwise pass --name NAME (o-NAME for an orchestrator) and, for a remote
order, --host.

Text is redacted (secrets, kit keys, local paths), truncated to 4096 bytes,
and refused above 64 KiB. Host-side hevd publishes the journal with the
order's other updates; read it back with hev dispatch show NAME --journal.`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return fmt.Errorf("journal requires a message (or - to read stdin)")
			}
			text, err := dispatchMessage(cmd, args)
			if err != nil {
				return err
			}
			if len(text) > dispatch.JournalMaxInput {
				return fmt.Errorf("journal message exceeds %d bytes", dispatch.JournalMaxInput)
			}
			entry := dispatch.JournalEntry{Kind: kind, Head: head, Round: round, Actor: actor, Text: text}
			if entry.Actor == "" {
				entry.Actor = journalActor()
			}
			target := name
			if target == "" {
				cwd, _ := os.Getwd()
				var ok bool
				if target, ok = dispatch.DetectJournalTarget(cwd); !ok {
					return fmt.Errorf("no order detected here; pass --name NAME")
				}
			}
			if !dispatch.ValidAddress(target) {
				return fmt.Errorf("invalid name")
			}
			asJSON, _ := cmd.Flags().GetBool("json")
			emit := func(e dispatch.JournalEntry, where string) error {
				if asJSON {
					return json.NewEncoder(cmd.OutOrStdout()).Encode(e)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "journaled %s%s (%s)\n", where, target, e.ID)
				if e.Truncated {
					fmt.Fprintln(cmd.ErrOrStderr(), "dispatch: journal text truncated to 4096 bytes")
				}
				return nil
			}
			// The order's record is on this host: no transport, no key.
			if *host == "" {
				e, err := dispatchJournalAppend(target, entry)
				if err == nil {
					return emit(e, "")
				}
				if name == "" || !strings.Contains(err.Error(), "not found") {
					return err
				}
			}
			cfg, err := load()
			if err != nil {
				return err
			}
			cmd.SetContext(dispatch.WorkspaceContext(cmd.Context(), cfg.SelectedWorkspace))
			hostName := *host
			if hostName == "" {
				inv := dispatchInventory(cfg, "", &dispatch.ListFilter{Names: []string{target}})
				var matches []string
				for n, r := range inv {
					for _, row := range r.Rows {
						if row.Name == target {
							matches = append(matches, n)
						}
					}
				}
				if len(matches) != 1 {
					return fmt.Errorf("order not found or ambiguous; select --host")
				}
				hostName = matches[0]
			}
			h, ok := cfg.Hosts[hostName]
			if !ok {
				return fmt.Errorf("unknown host %s", hostName)
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
			defer cancel()
			r, err := dispatch.RPC(ctx, h, dispatch.Request{Action: "journal", Name: target, Journal: &entry})
			if err != nil {
				return err
			}
			if r.JournalEntry == nil {
				return fmt.Errorf("host %s did not confirm the journal entry; upgrade hev there", hostName)
			}
			return emit(*r.JournalEntry, hostName+"/")
		},
	}
	c.Flags().StringVar(&name, "name", "", "Order name (o-NAME for an orchestrator); detected inside a worker or round")
	c.Flags().StringVar(&kind, "kind", "note", "Entry kind: lowercase word such as note, progress, decision, blocker, result")
	c.Flags().StringVar(&kind, "outcome", "note", "Alias for --kind")
	c.Flags().StringVar(&head, "head", "", "Commit SHA the entry describes")
	c.Flags().IntVar(&round, "round", 0, "Orchestrator round the entry belongs to")
	c.Flags().StringVar(&actor, "actor", "", "Who is writing (default: the detected harness session or local sender)")
	return c
}

func journalActor() string {
	caller := dispatch.DetectCaller()
	for _, v := range []string{caller.Session, caller.Harness, dispatch.LocalSender()} {
		if v != "" {
			return v
		}
	}
	return ""
}
