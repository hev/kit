package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/hev/kit/internal/dispatch"
	"github.com/spf13/cobra"
)

var cliClimbControl = dispatch.ClimbControl

func newClimbCommand() *cobra.Command {
	c := &cobra.Command{Use: "climb", Short: "Optimize a scored goal with bounded generations and optional scale rungs"}
	var dry bool
	up := &cobra.Command{Use: "up FILE", Short: "Validate, compile and apply a climb", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		b, e := os.ReadFile(args[0])
		if e != nil {
			return fmt.Errorf("cannot read climb file")
		}
		text, e := dispatch.ClimbUp(string(b), dry)
		if e != nil {
			return e
		}
		if dry {
			fmt.Fprint(cmd.OutOrStdout(), text)
		} else {
			fmt.Fprintln(cmd.OutOrStdout(), "climb applied; code tick launches candidates")
		}
		return nil
	}}
	up.Flags().BoolVar(&dry, "dry-run", false, "Compile without writing state")
	c.AddCommand(up)
	for _, action := range []string{"status", "lineage"} {
		var asJSON bool
		sub := &cobra.Command{Use: action + " NAME", Short: "Show climb " + action, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			st, e := dispatch.ClimbStatus(args[0])
			if e != nil {
				return e
			}
			if action == "lineage" {
				if asJSON {
					return json.NewEncoder(cmd.OutOrStdout()).Encode(st.Candidates)
				}
				for _, v := range st.Candidates {
					fmt.Fprintf(cmd.OutOrStdout(), "%s -> %s %s %s\n", v.Parent, v.Run, v.State, v.Reason)
				}
				return nil
			}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(st)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s rung %d generation %d: %s\nBudget: %d attempts used, %d remaining; %.3f agent-hours used, %.3f remaining\n", st.Name, st.Rung, st.Generation, st.Reason, st.Attempts, st.AttemptsRemaining, st.HoursUsed, st.HoursRemaining)
			for _, r := range st.Scoreboard {
				fmt.Fprintf(cmd.OutOrStdout(), "  %s best=%v candidate=%s delta=%v\n", r.Name, climbNumber(r.BestScore), r.Candidate, climbNumber(r.Delta))
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Active: %v\nHolds: %v\nPaused: %v Down: %v\n", st.ActiveRuns, st.Holds, st.Paused, st.Down)
			return nil
		}}
		sub.Flags().BoolVar(&asJSON, "json", false, "Print JSON")
		c.AddCommand(sub)
	}
	c.AddCommand(&cobra.Command{Use: "promote NAME [CANDIDATE]", Short: "Mark a qualified candidate for human merge", Args: cobra.RangeArgs(1, 2), RunE: func(cmd *cobra.Command, args []string) error {
		candidate := ""
		if len(args) > 1 {
			candidate = args[1]
		}
		v, e := dispatch.ClimbPromote(args[0], candidate)
		if e != nil {
			return e
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s at %s marked for human merge\n", v.Branch, v.Head)
		return nil
	}})
	for _, action := range []string{"pause", "resume", "down"} {
		c.AddCommand(&cobra.Command{Use: action + " NAME", Short: action + " the climb", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			if e := cliClimbControl(cmd.Context(), args[0], action, nil); e != nil {
				return e
			}
			fmt.Fprintln(cmd.OutOrStdout(), action)
			return nil
		}})
	}
	for _, sub := range c.Commands() {
		sub.SilenceUsage = true
	}
	return c
}
func climbNumber(v *float64) any {
	if v == nil {
		return "-"
	}
	return *v
}
