package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatch"
)

const briefSpec = "---\nkind: orchestrator\nname: train\ngoal: Keep the train moving\nreply: desk/foh-a\nnotify_route: pull\nmode: loop\nevery: 20m\nmax_lifetime: 1d\nmanages: {runs: {names: [task, other]}}\nbudget: {concurrent_runs: 2, runs_per_day: 5}\n---\nBrief\n"

func localRounds(t *testing.T, name string, n int) {
	t.Helper()
	for i := 1; i <= n; i++ {
		dir := filepath.Join(dispatch.OrchestratorDir(name), "rounds", fmt.Sprintf("%03d", i))
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		reply := fmt.Sprintf("\nround %d merged", i) + " one PR " + fakeLeakKey + "\nmore detail\n"
		if err := os.WriteFile(filepath.Join(dir, "reply.md"), []byte(reply), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// Rule: show --last N keeps only the last N rounds of the history line;
// show without it keeps every round; --last 0 or below is refused.
func TestOrchestrateShowLast(t *testing.T) {
	adoptHome(t, "")
	if _, err := dispatch.ApplyOrchestrator(briefSpec, false); err != nil {
		t.Fatal(err)
	}
	localRounds(t, "train", 5)
	out, _, err := runOrchestrate("show", "train")
	if err != nil || !strings.Contains(out, "Rounds: 001 002 003 004 005\n") {
		t.Fatalf("%v\n%s", err, out)
	}
	out, _, err = runOrchestrate("show", "train", "--last", "2")
	if err != nil || !strings.Contains(out, "Rounds (last 2 of 5): 004 005\n") || strings.Contains(out, "003") {
		t.Fatalf("%v\n%s", err, out)
	}
	out, _, err = runOrchestrate("show", "train", "--last", "9")
	if err != nil || !strings.Contains(out, "Rounds: 001 002 003 004 005\n") {
		t.Fatalf("--last past the history: %v\n%s", err, out)
	}
	for _, n := range []string{"0", "-1"} {
		if _, _, err := runOrchestrate("show", "train", "--last", n); err == nil || !strings.Contains(err.Error(), "--last must be a positive") {
			t.Fatalf("--last %s: %v", n, err)
		}
	}
}

// Rule: show --brief names the orchestrator, host, state, round count, the
// latest round and its summary, managed runs and caps, and leaves out the
// state files and every key.
func TestOrchestrateShowBriefLocal(t *testing.T) {
	adoptHome(t, "")
	if _, err := dispatch.ApplyOrchestrator(briefSpec, false); err != nil {
		t.Fatal(err)
	}
	localRounds(t, "train", 3)
	out, _, err := runOrchestrate("show", "train", "--brief")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Orchestrator: train", "Host:", "State:        ready", "Rounds:       3", "Latest round: 003 (ready)", "Summary:      round 3 merged one PR [redacted]", "Runs:         0 managed, 0 today (runs: task, other)", "Caps:         2 concurrent, 5/day"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	for _, not := range []string{"--- spec.md ---", "--- state.json ---", fakeLeakKey, "more detail", "round 2"} {
		if strings.Contains(out, not) {
			t.Fatalf("--brief printed %q:\n%s", not, out)
		}
	}
	if err := dispatch.OrchestratorControl("train", "stop", ""); err != nil {
		t.Fatal(err)
	}
	out, _, _ = runOrchestrate("show", "train", "--brief")
	if !strings.Contains(out, "State:        stopped") {
		t.Fatalf("stopped orchestrator: %s", out)
	}
}

// A remote --brief reads the show response's files and round names.
func TestOrchestrateShowBriefRemote(t *testing.T) {
	adoptHome(t, "[hosts.mini]\nssh = 'mini'\n")
	old := orchestrateRPC
	t.Cleanup(func() { orchestrateRPC = old })
	orchestrateRPC = func(_ context.Context, h dispatch.Host, q dispatch.Request) (dispatch.Response, error) {
		return dispatch.Response{Files: map[string]string{
			"spec.md":          briefSpec,
			"state.json":       `{"name":"train","state":"waiting","rounds":12,"managed_runs":2,"runs_today":4,"error":"gh: rate limited"}`,
			"last-notice.json": `{"message":"Merged kit#9; waiting on CI for kit#10"}`,
		}, Names: []string{"010", "011", "012"}}, nil
	}
	out, _, err := runOrchestrate("show", "train", "--host", "mini", "--brief")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Host:         mini", "State:        waiting", "Rounds:       12", "Latest round: 012 (waiting: gh: rate limited)", "Summary:      Merged kit#9; waiting on CI for kit#10", "Runs:         2 managed, 4 today"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q:\n%s", want, out)
		}
	}
	out, _, err = runOrchestrate("show", "train", "--host", "mini", "--last", "1")
	if err != nil || !strings.Contains(out, "Rounds (last 1 of 3): 012\n") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func replaceSpecFile(t *testing.T, spec string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "spec.md")
	if err := os.WriteFile(path, []byte(spec), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// fakeLocalRunning makes the local orchestrator look busy until stopped.
func fakeLocalRunning(t *testing.T, stopErr error) *int {
	t.Helper()
	oldBusy, oldStop, oldLaunch := orchestrateLocalBusy, orchestrateLocalStop, orchestrateLaunch
	t.Cleanup(func() { orchestrateLocalBusy, orchestrateLocalStop, orchestrateLaunch = oldBusy, oldStop, oldLaunch })
	stops := 0
	running := true
	orchestrateLocalBusy = func(string) error {
		if running {
			return errors.New("supervisor live")
		}
		return nil
	}
	orchestrateLocalStop = func(name string) error {
		stops++
		if stopErr != nil {
			return stopErr
		}
		running = false
		return dispatch.OrchestratorControl(name, "stop", "")
	}
	return &stops
}

// Rule: apply --replace stops a running local orchestrator, then applies;
// without a running one it stops nothing; --dry-run stops nothing and writes
// nothing; a stop failure is returned and nothing is applied.
func TestOrchestrateApplyReplaceLocal(t *testing.T) {
	adoptHome(t, "")
	if _, err := dispatch.ApplyOrchestrator(briefSpec, false); err != nil {
		t.Fatal(err)
	}
	stops := fakeLocalRunning(t, nil)
	launched := 0
	orchestrateLaunch = func(string) error { launched++; return nil }
	newSpec := strings.Replace(briefSpec, "Keep the train moving", "Keep the new train moving", 1)
	path := replaceSpecFile(t, newSpec)

	out, _, err := runOrchestrate("apply", "-f", path, "--replace", "--dry-run")
	if err != nil || !strings.Contains(out, "would replace running orchestrator train") || *stops != 0 {
		t.Fatalf("dry run: %v %d\n%s", err, *stops, out)
	}
	b, _ := os.ReadFile(filepath.Join(dispatch.OrchestratorDir("train"), "spec.md"))
	if strings.Contains(string(b), "new train") {
		t.Fatal("--dry-run wrote the new spec")
	}
	if _, err := os.Stat(filepath.Join(dispatch.OrchestratorDir("train"), "stop")); !os.IsNotExist(err) {
		t.Fatal("--dry-run stopped the orchestrator")
	}

	out, _, err = runOrchestrate("apply", "-f", path, "--replace")
	if err != nil || *stops != 1 || !strings.Contains(out, "stopped running orchestrator train") || !strings.Contains(out, "applied train") {
		t.Fatalf("replace: %v %d\n%s", err, *stops, out)
	}
	b, _ = os.ReadFile(filepath.Join(dispatch.OrchestratorDir("train"), "spec.md"))
	if !strings.Contains(string(b), "new train") {
		t.Fatal("replace did not apply the new spec")
	}
	// Apply clears the stop marker, as a fresh lifetime.
	if _, err := os.Stat(filepath.Join(dispatch.OrchestratorDir("train"), "stop")); !os.IsNotExist(err) {
		t.Fatal("replace left the orchestrator stopped")
	}

	// Not running: nothing to stop.
	out, _, err = runOrchestrate("apply", "-f", path, "--replace")
	if err != nil || *stops != 1 || strings.Contains(out, "stopped running") {
		t.Fatalf("idle replace: %v %d\n%s", err, *stops, out)
	}

	// Without --replace a running orchestrator is not stopped by apply.
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestOrchestrateApplyReplaceStopFailure(t *testing.T) {
	adoptHome(t, "")
	if _, err := dispatch.ApplyOrchestrator(briefSpec, false); err != nil {
		t.Fatal(err)
	}
	stops := fakeLocalRunning(t, errors.New("permission denied"))
	orchestrateLaunch = func(string) error { t.Fatal("launched after a failed stop"); return nil }
	path := replaceSpecFile(t, strings.Replace(briefSpec, "Keep the train moving", "Keep the new train moving", 1))
	_, _, err := runOrchestrate("apply", "-f", path, "--replace")
	if err == nil || !strings.Contains(err.Error(), "--replace: stop orchestrator train") || !strings.Contains(err.Error(), "permission denied") || *stops != 1 {
		t.Fatalf("%v %d", err, *stops)
	}
	b, _ := os.ReadFile(filepath.Join(dispatch.OrchestratorDir("train"), "spec.md"))
	if strings.Contains(string(b), "new train") {
		t.Fatal("applied after a failed stop")
	}
	// A bad spec is refused before anything is stopped.
	bad := replaceSpecFile(t, strings.Replace(briefSpec, "mode: loop", "mode: bogus", 1))
	if _, _, err := runOrchestrate("apply", "-f", bad, "--replace"); err == nil || *stops != 1 {
		t.Fatalf("bad spec: %v, stops %d", err, *stops)
	}
	// A stopped supervisor that never exits is reported, bounded.
	oldWait := replaceStopWait
	t.Cleanup(func() { replaceStopWait = oldWait })
	replaceStopWait = 300 * time.Millisecond
	orchestrateLocalStop = func(string) error { return nil }
	orchestrateLocalBusy = func(string) error { return errors.New("supervisor live") }
	if _, _, err := runOrchestrate("apply", "-f", path, "--replace"); err == nil || !strings.Contains(err.Error(), "still running after") {
		t.Fatalf("stuck supervisor: %v", err)
	}
	if _, _, err := runOrchestrate("apply", "-f", path, "--replace", "--scope-only-owner", "oven"); err == nil || !strings.Contains(err.Error(), "--replace needs an owner apply") {
		t.Fatalf("scope-only: %v", err)
	}
}

// Rule: on a remote target, --replace stops an open orchestrator there
// before the apply, never under --dry-run, and returns a stop failure.
func TestOrchestrateApplyReplaceRemote(t *testing.T) {
	scopeApplyHome(t)
	spec := "---\nkind: orchestrator\nname: remote\ngoal: Keep moving\nhost: oven\nmanages: {runs: {names: [task]}}\n---\nBrief\n"
	var calls []string
	state := "waiting"
	var stopErr error
	busyApplies := 0
	orchestrateApplyRPC = func(ctx context.Context, h dispatch.Host, req dispatch.Request) (dispatch.Response, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("RPC has no deadline")
		}
		calls = append(calls, req.Action)
		switch req.Action {
		case "list":
			return dispatch.Response{Rows: []dispatch.Row{{Kind: "orch", Meta: dispatch.Meta{Order: dispatch.Order{Name: "o-remote"}}, State: state}}}, nil
		case "stop":
			return dispatch.Response{}, stopErr
		case "orchestrator-apply":
			if busyApplies > 0 {
				busyApplies--
				return dispatch.Response{}, errors.New("stop orchestrator before applying changes: supervisor.json names a process that may still be running")
			}
		}
		return dispatch.Response{}, nil
	}
	out, err := runScopeApply(t, spec, "--replace", "--dry-run")
	if err != nil || strings.Join(calls, ",") != "list" || !strings.Contains(out, "would replace running orchestrator remote on oven") {
		t.Fatalf("dry run: %v %v\n%s", err, calls, out)
	}
	calls = nil
	busyApplies = 2
	out, err = runScopeApply(t, spec, "--replace")
	if err != nil || strings.Join(calls, ",") != "list,stop,orchestrator-apply,orchestrator-apply,orchestrator-apply" || !strings.Contains(out, "applied remote on oven") {
		t.Fatalf("replace: %v %v\n%s", err, calls, out)
	}
	calls, state = nil, "stopped"
	if _, err = runScopeApply(t, spec, "--replace"); err != nil || strings.Join(calls, ",") != "list,orchestrator-apply" {
		t.Fatalf("stopped one: %v %v", err, calls)
	}
	calls, state, stopErr = nil, "running", errors.New("ssh: connection reset")
	if _, err = runScopeApply(t, spec, "--replace"); err == nil || !strings.Contains(err.Error(), "connection reset") || strings.Join(calls, ",") != "list,stop" {
		t.Fatalf("stop failure: %v %v", err, calls)
	}
	// Without --replace a busy refusal is not retried.
	calls, stopErr, busyApplies = nil, nil, 1
	if _, err = runScopeApply(t, spec); err == nil || strings.Join(calls, ",") != "orchestrator-apply" {
		t.Fatalf("plain apply: %v %v", err, calls)
	}
}
