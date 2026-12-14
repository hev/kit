package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Rule: `validate --check` selects hosts exactly as validate does and never
// writes validation state. Outside an orchestrator --host (or SOURCE/NAME
// --validator-host) names the validator target; inside one --host names the source.
func TestDispatchValidateCheckSelectors(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("HEV_WORKSPACE", "w")
	t.Setenv("HEV_ORCHESTRATOR", "")
	bin := t.TempDir()
	// Any transport attempt fails fast; nothing can launch.
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\nexit 255\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := filepath.Join(home, "hev.toml")
	if err := os.WriteFile(cfg, []byte("[workspaces.w]\ndir = \""+home+"\"\nhosts = [\"mini\", \"oven\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_CONFIG", cfg)
	dcfg := filepath.Join(home, "dispatch.toml")
	if err := os.WriteFile(dcfg, []byte("[hosts.mini]\nssh = \"mini\"\n[hosts.oven]\nssh = \"oven\"\n[hosts.tower]\nssh = \"tower\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(orch string, args ...string) string {
		t.Setenv("HEV_ORCHESTRATOR", orch)
		c := newDispatchCommand()
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&out)
		c.SetArgs(append([]string{"validate", "--check", "--config", dcfg}, args...))
		err := c.Execute()
		if err == nil {
			t.Fatalf("%v: expected refusal, got %q", args, out.String())
		}
		return err.Error() + out.String()
	}
	// Outside an orchestrator: --host is the validator target, so it is not "no host".
	if got := run("", "run", "--host", "oven"); strings.Contains(got, "no-validation-host") {
		t.Fatalf("outside orchestrator --host must be the validator target: %s", got)
	}
	// Inside one: --host is the source and no validator host is configured.
	if got := run("round", "run", "--host", "oven"); !strings.Contains(got, "no-validation-host") {
		t.Fatalf("inside orchestrator --host must be the source: %s", got)
	}
	// Explicit target outside the workspace is refused with scope guidance, both spellings.
	if got := run("", "oven/run", "--validator-host", "tower"); !strings.Contains(got, "host-outside-workspace") && !strings.Contains(got, "workspace boundary") {
		t.Fatalf("scope: %s", got)
	}
	if got := run("", "run", "--host", "tower"); !strings.Contains(got, "workspace boundary") {
		t.Fatalf("scope: %s", got)
	}
	// Read-only: no validation record, reservation or order state was written.
	_ = filepath.Walk(home, func(p string, _ os.FileInfo, _ error) error {
		if strings.Contains(filepath.Base(p), "validation") {
			t.Fatalf("check wrote %s", p)
		}
		return nil
	})
}
