package main

import (
	"fmt"

	"github.com/spf13/cobra"
)

// addLimitAlias gives a command's --top flag a --limit alias: agents reach for
// --limit, and both spellings set the same value. Passing both with different
// values is an error rather than a silent pick. Call it after --top is
// registered.
func addLimitAlias(cmd *cobra.Command, top *int) {
	topFlag := cmd.Flags().Lookup("top")
	if topFlag == nil {
		panic("addLimitAlias: " + cmd.Name() + " has no --top flag")
	}
	limit := new(int)
	cmd.Flags().IntVar(limit, "limit", *top, "Alias for --top")
	prev := cmd.PreRunE
	cmd.PreRunE = func(cmd *cobra.Command, args []string) error {
		if err := mergeLimitIntoTop(cmd, top, *limit); err != nil {
			return err
		}
		if prev != nil {
			return prev(cmd, args)
		}
		return nil
	}
}

func mergeLimitIntoTop(cmd *cobra.Command, top *int, limit int) error {
	if !cmd.Flags().Changed("limit") {
		return nil
	}
	if cmd.Flags().Changed("top") && *top != limit {
		return fmt.Errorf("--top %d and --limit %d disagree: --limit is an alias for --top, pass one", *top, limit)
	}
	*top = limit
	return nil
}
