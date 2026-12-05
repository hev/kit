package main

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// parseTopLimit resets --top and --limit, parses args and runs the alias merge.
func parseTopLimit(t *testing.T, cmd *cobra.Command, args ...string) error {
	t.Helper()
	for _, name := range []string{"top", "limit"} {
		f := cmd.Flags().Lookup(name)
		if f == nil {
			t.Fatalf("%s has no --%s flag", cmd.Name(), name)
		}
		saved := f.DefValue
		_ = f.Value.Set(saved)
		f.Changed = false
		t.Cleanup(func() { _ = f.Value.Set(saved); f.Changed = false })
	}
	if err := cmd.ParseFlags(args); err != nil {
		return err
	}
	return cmd.PreRunE(cmd, cmd.Flags().Args())
}

// Rule: on every `hev traces` subcommand with --top, --limit N behaves
// exactly like --top N; both work; the default is unchanged; both with
// different values is refused; both with the same value is kept; --help
// lists --limit.
func TestTracesLimitAliasesTop(t *testing.T) {
	cases := []struct {
		name string
		cmd  *cobra.Command
		def  int
	}{
		{"search", queryCmd, 8},
		{"stats", newTracesStatsCmd(defaultStatsRuntime()), 15},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// --top is bound to the variable the command reads, so the flag
			// value is what the search or report uses.
			got := func(args ...string) (int, error) {
				if err := parseTopLimit(t, c.cmd, args...); err != nil {
					return 0, err
				}
				return mustInt(t, c.cmd, "top"), nil
			}
			for _, tc := range []struct {
				args []string
				want int
			}{
				{nil, c.def},
				{[]string{"--top", "3"}, 3},
				{[]string{"--limit", "3"}, 3},
				{[]string{"--limit=4"}, 4},
				{[]string{"--top", "5", "--limit", "5"}, 5},
				{[]string{"--limit", "0"}, 0},
			} {
				n, err := got(tc.args...)
				if err != nil || n != tc.want {
					t.Fatalf("%v: got %d, %v; want %d", tc.args, n, err, tc.want)
				}
			}
			for _, bad := range [][]string{
				{"--top", "3", "--limit", "4"},
				{"--limit", "4", "--top", "3"},
				{"--limit", "x"},
			} {
				if _, err := got(bad...); err == nil {
					t.Fatalf("%v: accepted", bad)
				}
			}
			if _, err := got("--top", "3", "--limit", "9"); err == nil || !strings.Contains(err.Error(), "--limit is an alias for --top") {
				t.Fatalf("conflict error does not explain the alias: %v", err)
			}
			usage := c.cmd.Flags().FlagUsages()
			if !strings.Contains(usage, "--limit") || !strings.Contains(usage, "--top") {
				t.Fatalf("--help must list --top and --limit:\n%s", usage)
			}
		})
	}
}

func mustInt(t *testing.T, cmd *cobra.Command, name string) int {
	t.Helper()
	n, err := cmd.Flags().GetInt(name)
	if err != nil {
		t.Fatal(err)
	}
	return n
}
