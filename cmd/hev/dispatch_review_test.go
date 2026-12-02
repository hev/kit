package main

import (
	"bytes"
	"testing"

	"github.com/hev/kit/internal/dispatch"
	"github.com/spf13/cobra"
)

func TestAttachDirectsEveryHostToLogs(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Setenv("TMUX", "inside-tmux")
	for _, tc := range []struct{ path, want string }{
		{"~/.hev/orders/sample/log", "~/.hev/orders/sample/log"},
		{"", "~/dispatch/sample/log"},
	} {
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		if err := dispatchAttach(cmd, "sample", tc.path); err != nil {
			t.Fatal(err)
		}
		if got := out.String(); got != "Log: "+tc.want+"\nUse hev dispatch logs sample -f\n" {
			t.Fatal(got)
		}
	}
}

func TestInventoryNameSafety(t *testing.T) {
	used, err := inventoryNames(map[string]dispatch.Response{"remote": {Names: []string{"reserved"}, Rows: []dispatch.Row{{Meta: dispatch.Meta{Order: dispatch.Order{Name: "taken"}}}}}})
	if err != nil || !used["reserved"] || !used["taken"] {
		t.Fatalf("%v %v", used, err)
	}
	if _, err := inventoryNames(map[string]dispatch.Response{"offline": {Error: "unreachable"}}); err == nil {
		t.Fatal("unknown inventory accepted")
	}
}
