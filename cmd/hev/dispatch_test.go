package main

import (
	"reflect"
	"testing"
	"time"
)

func TestQueryOrderFilter(t *testing.T) {
	old := queryOrder
	defer func() { queryOrder = old }()
	queryOrder = "example"
	got, e := queryFilter(time.Now())
	if e != nil {
		t.Fatal(e)
	}
	if !reflect.DeepEqual(got, []any{"order", "Eq", "example"}) {
		t.Fatalf("%v", got)
	}
}
func TestDispatchCommandSurface(t *testing.T) {
	cmd := newDispatchCommand()
	for _, name := range []string{"ls", "hosts", "show", "logs", "stop", "amend", "rework", "clean", "close", "validate", "supervise", "rpc"} {
		c, _, e := cmd.Find([]string{name})
		if e != nil || c == cmd {
			t.Fatalf("missing %s: %v", name, e)
		}
	}
	for _, name := range []string{"host", "config", "json"} {
		if cmd.PersistentFlags().Lookup(name) == nil {
			t.Fatal(name)
		}
	}
	run, _, _ := cmd.Find([]string{"run"})
	closeCmd, _, _ := cmd.Find([]string{"close"})
	if cmd.Flags().Lookup("supersedes") == nil || run.Flags().Lookup("supersedes") == nil || closeCmd.Flags().Lookup("reason") == nil || closeCmd.Flags().Lookup("superseded-by") == nil {
		t.Fatal("missing close/supersedes flags")
	}
}

func TestOrderTimeWindow(t *testing.T) {
	for _, tc := range []struct {
		order         string
		explicit, all bool
		days          int
		want          bool
	}{
		{"example", false, false, 0, false}, {"example", true, false, 0, true},
		{"", false, false, 0, true}, {"example", false, true, 0, true},
	} {
		if got := orderUsesTimeWindow(tc.order, tc.explicit, tc.all, tc.days); got != tc.want {
			t.Fatalf("%+v: %v", tc, got)
		}
	}
}

func TestReview10ReworkNoteCheckedLocally(t *testing.T) {
	cmd := newDispatchCommand()
	rework, _, err := cmd.Find([]string{"rework"})
	if err != nil {
		t.Fatal(err)
	}
	if err = rework.Args(rework, []string{"example"}); err == nil {
		t.Fatal("missing note accepted")
	}
	if err = rework.Flags().Set("from-validation", "true"); err != nil {
		t.Fatal(err)
	}
	if err = rework.Args(rework, []string{"example"}); err != nil {
		t.Fatal(err)
	}
	if cmd.PersistentFlags().Lookup("config").DefValue != "" {
		t.Fatal("environment read outside Load")
	}
}

// Rule: `log` is an alias of `logs`; other names stay unknown.
func TestDispatchLogAlias(t *testing.T) {
	cmd := newDispatchCommand()
	logs, _, _ := cmd.Find([]string{"logs"})
	for _, name := range []string{"logs", "log"} {
		c, rest, err := cmd.Find([]string{name, "run1"})
		if err != nil || c != logs || len(rest) != 1 {
			t.Fatalf("%s: %v %v %v", name, c, rest, err)
		}
	}
	if err := logs.Args(logs, []string{"a", "b"}); err == nil {
		t.Fatal("logs accepted two names")
	}
	for _, name := range []string{"logz", "lo", "logss"} {
		if c, _, err := cmd.Find([]string{name}); err == nil && c != cmd {
			t.Fatalf("%s resolved to %s", name, c.Name())
		}
	}
	cmd.SetArgs([]string{"logz"})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	if err := cmd.Execute(); err == nil {
		t.Fatal("unknown subcommand accepted")
	}
}
