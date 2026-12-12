package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hev/kit/internal/dispatch"
)

const cliClimb = `---
kind: climb
name: ascent
host: local
repo: app
base: main
harness: codex
model: gpt-6.1-sol
reply: owner
goal: Improve throughput
metric: {command: [metric], parser: json}
direction: max
budget: {attempts: 2}
max_generations: 2
---
Optimize.
`

func TestClimbCLICommandsAndJSON(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HEV_DISPATCH_CONFIG", filepath.Join(home, "missing.toml"))
	t.Setenv("HEV_ORCHESTRATOR", "")
	run := func(args ...string) (string, error) {
		c := newOrchestrateCommand()
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&out)
		c.SetArgs(append([]string{"climb"}, args...))
		e := c.Execute()
		return out.String(), e
	}
	file := filepath.Join(t.TempDir(), "climb.md")
	if e := os.WriteFile(file, []byte(cliClimb), 0600); e != nil {
		t.Fatal(e)
	}
	out, e := run("up", file, "--dry-run")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = dispatch.ParseOrchestrator(out); e != nil {
		t.Fatal(e)
	}
	if dispatch.IsClimb("ascent") {
		t.Fatal("dry run wrote state")
	}
	// Install a saved climb without starting a real supervisor.
	spec, e := dispatch.CompileClimbSpec(mustCLIClimb(t))
	if e != nil {
		t.Fatal(e)
	}
	if _, e = dispatch.ApplyOrchestrator(spec, false); e != nil {
		t.Fatal(e)
	}
	dir := dispatch.OrchestratorDir("ascent")
	if e = os.WriteFile(filepath.Join(dir, "climb.md"), []byte(cliClimb), 0600); e != nil {
		t.Fatal(e)
	}
	score := 12.0
	st := dispatch.ClimbState{Name: "ascent", Scoreboard: []dispatch.ClimbRungScore{{Name: "single", Candidate: "ascent-g1-c1"}}, Candidates: []dispatch.ClimbCandidate{{Run: "ascent-g1-c1", Parent: "main", Head: strings.Repeat("a", 40), Branch: "d/ascent-g1-c1", State: "scored", GatePassed: true, Score: &score}}}
	if e = dispatch.WriteJSON(filepath.Join(dir, "climb.json"), st); e != nil {
		t.Fatal(e)
	}
	for _, action := range []string{"status", "lineage"} {
		out, e = run(action, "ascent", "--json")
		if e != nil || !json.Valid([]byte(out)) {
			t.Fatalf("%s: %s %v", action, out, e)
		}
	}
	out, e = run("promote", "ascent")
	if e != nil || !strings.Contains(out, "d/ascent-g1-c1") {
		t.Fatal(out, e)
	}
	if _, e = run("promote", "ascent", "unknown"); e == nil {
		t.Fatal("unknown candidate accepted")
	}
	oldControl := cliClimbControl
	var actions []string
	cliClimbControl = func(_ context.Context, name, action string, _ dispatch.ClimbOps) error {
		actions = append(actions, name+":"+action)
		return nil
	}
	t.Cleanup(func() { cliClimbControl = oldControl })
	for _, action := range []string{"pause", "resume", "down"} {
		if out, e = run(action, "ascent"); e != nil {
			t.Fatal(out, e)
		}
	}
	if strings.Join(actions, ",") != "ascent:pause,ascent:resume,ascent:down" {
		t.Fatal(actions)
	}
	if out, e = run("up", "/private/secret-value/missing"); e == nil || strings.Contains(e.Error(), "secret-value") || strings.Contains(out, "/private/") {
		t.Fatal("path leaked", out, e)
	}
}
func mustCLIClimb(t *testing.T) dispatch.ClimbSpec {
	t.Helper()
	s, e := dispatch.ParseClimb(cliClimb)
	if e != nil {
		t.Fatal(e)
	}
	return s
}
