package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const climbExample = `---
kind: climb
name: ascent
host: local
repo: app
base: main
harness: codex
model: gpt-6.1-sol
reply: owner
goal: Improve throughput
metric: {command: [metric], parser: json, timeout_min: 1}
direction: max
target: 100
protect: [fixtures/**, scorer.py]
budget: {attempts: 8, agent_hours: 8}
max_generations: 4
width: 1
timeout_min: 10
stop_rules: {timeout_min: 120}
---
Optimize the implementation.
`

func climbHome(t *testing.T, text string) {
	t.Helper()
	swarmHome(t)
	old := climbLaunch
	climbLaunch = func(string) error { return nil }
	t.Cleanup(func() { climbLaunch = old })
	if _, e := ClimbUp(text, false); e != nil {
		t.Fatal(e)
	}
}

type fakeClimb struct {
	evaluateDelay time.Duration
	rows          map[string]Row
	started       []string
	score         ClimbMeasurement
	dq            bool
	err           error
	startErr      error
	stops         int
}

func newFakeClimb() *fakeClimb {
	return &fakeClimb{rows: map[string]Row{}, score: ClimbMeasurement{Score: 10}}
}
func (f *fakeClimb) ResolveBase(context.Context, ClimbSpec) (string, error) {
	return strings.Repeat("a", 40), nil
}
func (f *fakeClimb) List(context.Context) (map[string]Row, error) { return f.rows, nil }
func (f *fakeClimb) Start(_ context.Context, n, text string) error {
	if _, ok := f.rows[n]; ok {
		return errRunExists
	}
	if f.startErr != nil {
		return f.startErr
	}
	if _, e := Parse(text); e != nil {
		return e
	}
	f.started = append(f.started, n)
	f.rows[n] = Row{State: "running"}
	return nil
}
func (f *fakeClimb) Stop(_ context.Context, n string) error {
	f.stops++
	f.rows[n] = Row{State: "stopped"}
	return nil
}
func (f *fakeClimb) Evaluate(context.Context, ClimbSpec, ClimbCandidate) (ClimbMeasurement, bool, error) {
	time.Sleep(f.evaluateDelay)
	return f.score, f.dq, f.err
}
func (f *fakeClimb) finish() {
	for n, r := range f.rows {
		if r.State == "running" {
			f.rows[n] = Row{State: "done", Head: strings.Repeat("b", 40)}
		}
	}
}
func climbTestTick(t *testing.T, f *fakeClimb) {
	t.Helper()
	if e := ClimbTick(context.Background(), "ascent", f, time.Now()); e != nil {
		t.Fatal(e)
	}
}
func climbTestState(t *testing.T) ClimbState {
	t.Helper()
	s, e := ClimbStatus("ascent")
	if e != nil {
		t.Fatal(e)
	}
	return s
}
func TestClimbSpecRules(t *testing.T) {
	for _, tc := range []struct{ name, old, new string }{
		{"missing budget", "budget: {attempts: 8, agent_hours: 8}\n", ""},
		{"zero budget", "budget: {attempts: 8, agent_hours: 8}", "budget: {}"},
		{"negative budget", "attempts: 8", "attempts: -1"},
		{"nonfinite budget", "agent_hours: 8", "agent_hours: .inf"},
		{"direction", "direction: max", "direction: sideways"},
		{"invalid glob", "fixtures/**", "[bad"},
		{"traversal glob", "fixtures/**", "../fixtures/**"},
		{"empty rung", "---\nOptimize", "rungs: [{name: ''}]\n---\nOptimize"},
		{"duplicate rung", "---\nOptimize", "rungs: [{name: small}, {name: small}]\n---\nOptimize"},
		{"credential env", "---\nOptimize", "rungs: [{name: small, env: {GH_TOKEN: secret}}]\n---\nOptimize"},
		{"unknown field", "---\nOptimize", "unlimited: true\n---\nOptimize"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, e := ParseClimb(strings.Replace(climbExample, tc.old, tc.new, 1)); e == nil {
				t.Fatal("must refuse")
			}
		})
	}
	for _, extra := range []string{"", "rungs: [{name: small, env: {CLIMB_SCALE_ROWS: '1000'}}, {name: large, args: ['--rows', '10000'], gate: {max_errors: 0, metric: 20}, budget_cap: 2, timeout_min: 20}]\n"} {
		if _, e := ParseClimb(strings.Replace(climbExample, "---\nOptimize", extra+"---\nOptimize", 1)); e != nil {
			t.Fatal(e)
		}
	}
}
func TestClimbDryRunWritesNothing(t *testing.T) {
	swarmHome(t)
	out, e := ClimbUp(climbExample, true)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = ParseOrchestrator(out); e != nil {
		t.Fatal(e)
	}
	if IsClimb("ascent") {
		t.Fatal("dry run persisted state")
	}
}
func TestClimbProtectionAndSelectionRules(t *testing.T) {
	for _, dq := range []bool{true, false} {
		t.Run(map[bool]string{true: "protected refused", false: "neighbor kept"}[dq], func(t *testing.T) {
			climbHome(t, climbExample)
			f := newFakeClimb()
			f.dq = dq
			climbTestTick(t, f)
			f.finish()
			climbTestTick(t, f)
			st := climbTestState(t)
			if dq {
				if st.Candidates[0].State != "disqualified" || st.Scoreboard[0].BestScore != nil {
					t.Fatal(st)
				}
			} else {
				if st.Candidates[0].State != "scored" || st.Scoreboard[0].BestScore == nil || st.Candidates[1].Parent != "d/ascent-g1-c1" {
					t.Fatal(st)
				}
			}
		})
	}
}
func TestClimbLadderPromotionAndCeilingRules(t *testing.T) {
	for _, reason := range []string{"gate", "budget", "timeout", "cap", "final"} {
		t.Run(reason, func(t *testing.T) {
			text := strings.Replace(climbExample, "---\nOptimize", "rungs: [{name: small, gate: {metric: 5}}, {name: medium, gate: {metric: 20}}, {name: large}]\n---\nOptimize", 1)
			if reason == "budget" {
				text = strings.Replace(text, "attempts: 8", "attempts: 2", 1)
			}
			if reason == "timeout" {
				text = strings.Replace(text, "{name: large}", "{name: large, timeout_min: 120}", 1)
			}
			if reason == "cap" {
				text = strings.Replace(text, "{name: large}", "{name: large, budget_cap: 0.01}", 1)
			}
			climbHome(t, text)
			f := newFakeClimb()
			climbTestTick(t, f)
			f.finish()
			climbTestTick(t, f)
			st := climbTestState(t)
			if st.Rung != 1 || len(f.started) != 2 || !st.Scoreboard[0].GatePassed {
				t.Fatal(st)
			}
			f.score.Score = 30
			if reason == "gate" {
				f.score.Errors = 1
			}
			f.finish()
			climbTestTick(t, f)
			st = climbTestState(t)
			if st.Scoreboard[1].Delta == nil || *st.Scoreboard[1].Delta != 20 {
				t.Fatal(st.Scoreboard)
			}
			if reason == "final" {
				if st.Stopped || st.Rung != 2 || len(f.started) != 3 {
					t.Fatal(st)
				}
				f.finish()
				climbTestTick(t, f)
				st = climbTestState(t)
			} else if len(f.started) != 2 {
				t.Fatalf("launched forbidden rung: %v", f.started)
			}
			if !st.Stopped || !strings.Contains(st.Reason, "rung") {
				t.Fatal(st)
			}
		})
	}
}
func TestClimbBudgetTargetAndLifecycleRules(t *testing.T) {
	climbHome(t, strings.Replace(climbExample, "target: 100", "target: 10", 1))
	f := newFakeClimb()
	if e := ClimbControl(context.Background(), "ascent", "pause", f); e != nil {
		t.Fatal(e)
	}
	climbTestTick(t, f)
	if len(f.started) != 0 {
		t.Fatal("paused launch")
	}
	if e := ClimbControl(context.Background(), "ascent", "resume", f); e != nil {
		t.Fatal(e)
	}
	climbTestTick(t, f)
	f.finish()
	climbTestTick(t, f)
	st := climbTestState(t)
	if !st.Stopped || !strings.Contains(st.Reason, "target met") {
		t.Fatal(st)
	}
	if _, e := ClimbPromote("ascent", ""); e != nil {
		t.Fatal(e)
	}
	if _, e := ClimbPromote("ascent", "absent"); e == nil {
		t.Fatal("unscored promotion")
	}
	if e := ClimbControl(context.Background(), "ascent", "down", f); e != nil {
		t.Fatal(e)
	}
	if !climbTestState(t).Down {
		t.Fatal("not down")
	}
	if e := ClimbControl(context.Background(), "ascent", "resume", f); e == nil {
		t.Fatal("down resume")
	}
}
func TestClimbRecoveryNeverDuplicatesReservation(t *testing.T) {
	climbHome(t, climbExample)
	f := newFakeClimb()
	climbTestTick(t, f)
	delete(f.rows, f.started[0])
	climbTestTick(t, f)
	st := climbTestState(t)
	if st.Attempts != 1 || len(st.Candidates) != 1 || len(f.started) != 2 {
		t.Fatal(st)
	}
}
func TestClimbRefusalAndOutputRedaction(t *testing.T) {
	climbHome(t, climbExample)
	f := newFakeClimb()
	climbTestTick(t, f)
	f.finish()
	f.err = errors.New("secret-token /home/private/credential")
	climbTestTick(t, f)
	st := climbTestState(t)
	b, _ := json.Marshal(st)
	if strings.Contains(string(b), "secret-token") || strings.Contains(string(b), "/home/private") {
		t.Fatal(string(b))
	}
	if !st.Stopped || len(st.Holds) == 0 {
		t.Fatal(st)
	}
	if _, e := ClimbPromote("ascent", ""); e == nil {
		t.Fatal("held promotion")
	}
}
func TestClimbGlobRules(t *testing.T) {
	for _, tc := range []struct {
		glob, path string
		want       bool
	}{{"fixtures/**", "fixtures/a/x", true}, {"fixtures/**", "fixtures-neighbor/a", false}, {"a/**/b", "a/b", true}, {"a/**/b", "a/x/y/b", true}, {"*.go", "dir/a.go", false}, {"*.go", "a.go", true}} {
		if got := climbGlob(tc.glob, tc.path); got != tc.want {
			t.Fatal(tc)
		}
	}
}
func TestClimbDownStopsLiveWorkers(t *testing.T) {
	climbHome(t, climbExample)
	f := newFakeClimb()
	climbTestTick(t, f)
	if e := ClimbControl(context.Background(), "ascent", "down", f); e != nil {
		t.Fatal(e)
	}
	if f.stops != 1 || len(climbTestState(t).ActiveRuns) != 0 {
		t.Fatal("worker not stopped")
	}
}
func TestClimbStateImmutable(t *testing.T) {
	climbHome(t, climbExample)
	if _, e := ClimbUp(climbExample, false); e != nil {
		t.Fatal(e)
	}
	if _, e := ClimbUp(strings.Replace(climbExample, "target: 100", "target: 200", 1), false); e == nil {
		t.Fatal("changed policy accepted")
	}
	if _, e := os.Stat(filepath.Join(OrchestratorDir("ascent"), "climb.json")); e != nil {
		t.Fatal(e)
	}
}

func TestClimbErrorGateNeverPromotesFailedCandidate(t *testing.T) {
	climbHome(t, strings.Replace(climbExample, "target: 100", "target: 10", 1))
	f := newFakeClimb()
	f.score.Errors = 1
	climbTestTick(t, f)
	f.finish()
	climbTestTick(t, f)
	st := climbTestState(t)
	if st.Stopped || st.Candidates[1].Parent != "main" {
		t.Fatal(st)
	}
	if _, e := ClimbPromote("ascent", st.Candidates[0].Run); e == nil {
		t.Fatal("failed gate promoted")
	}
}

func TestClimbProjectionIncludesScoringElapsedTime(t *testing.T) {
	text := strings.Replace(climbExample, "timeout_min: 10", "timeout_min: 1", 1)
	text = strings.Replace(text, "timeout_min: 120", "timeout_min: 2", 1)
	text = strings.Replace(text, "---\nOptimize", "rungs: [{name: small}, {name: large}]\n---\nOptimize", 1)
	climbHome(t, text)
	f := newFakeClimb()
	// The first reservation fits with a small margin. Scoring consumes it.
	_, st, e := loadClimb("ascent")
	if e != nil {
		t.Fatal(e)
	}
	st.Started = time.Now().Add(200 * time.Millisecond)
	if e = saveClimb(&st); e != nil {
		t.Fatal(e)
	}
	climbTestTick(t, f)
	if len(f.started) != 1 {
		t.Fatal("first reservation did not fit")
	}
	f.evaluateDelay = 250 * time.Millisecond
	f.finish()
	climbTestTick(t, f)
	st = climbTestState(t)
	if !st.Stopped || len(f.started) != 1 || !strings.Contains(st.Reason, "timeout projection") {
		t.Fatal(st)
	}
}
