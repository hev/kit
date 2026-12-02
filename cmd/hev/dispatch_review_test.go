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
	for _, host := range []dispatch.Host{{Local: true}, {OS: "linux", SSH: "example"}, {OS: "windows"}} {
		var out bytes.Buffer
		cmd := &cobra.Command{}
		cmd.SetOut(&out)
		if err := dispatchAttach(cmd, host, "sample"); err != nil {
			t.Fatal(err)
		}
		if got := out.String(); got != "Log: ~/dispatch/sample/log\nUse hev dispatch logs sample -f\n" {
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
