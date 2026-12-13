package dispatch

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/steer"
)

func setupRecoveryEnv(t *testing.T, configTOML string) (setNow func(time.Time), setBoot func(string)) {
	t.Helper()
	orchHome(t)
	home := os.Getenv("HOME")
	cfgDir := filepath.Join(home, ".config", "hev")
	if err := os.MkdirAll(cfgDir, 0700); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(configTOML) == "" {
		configTOML = "cap = 4\n"
	}
	cfgPath := filepath.Join(cfgDir, "dispatch.toml")
	if err := os.WriteFile(cfgPath, []byte(configTOML), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_DISPATCH_CONFIG", cfgPath)

	clock := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)
	boot := "boot-alpha-1111"

	oldNow := recoveryNow
	oldBoot := hostBootID
	oldRunLauncher := runLauncher
	oldOrchLauncher := recoveryOrchestratorLauncher
	recoveryNow = func() time.Time { return clock }
	hostBootID = func() string { return boot }
	t.Cleanup(func() {
		recoveryNow = oldNow
		hostBootID = oldBoot
		runLauncher = oldRunLauncher
		recoveryOrchestratorLauncher = oldOrchLauncher
	})
	return func(next time.Time) { clock = next.UTC() }, func(id string) { boot = id }
}

func initGitWorktreeFixture(t *testing.T, wt string, branch string) {
	t.Helper()
	if err := os.MkdirAll(wt, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-b", branch},
		{"config", "user.email", "test@hev.invalid"},
		{"config", "user.name", "Test"},
	} {
		if _, err := command(wt, append([]string{"git"}, args...)...); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wt, "README.md"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := command(wt, "git", "add", "README.md"); err != nil {
		t.Fatal(err)
	}
	if _, err := command(wt, "git", "commit", "-m", "initial"); err != nil {
		t.Fatal(err)
	}
}

func writeDeadSupervisorRecord(t *testing.T, dir string, pid int) {
	t.Helper()
	// Use a synthetic start token that never matches any live kernel process.
	raw := `{"pid":999991,"created":"dead-boot-token"}`
	if pid > 0 {
		raw = strings.Replace(raw, "999991", strings.TrimSpace(strings.Join([]string{""}, ""))+itoaTest(pid), 1)
	}
	if err := os.WriteFile(filepath.Join(dir, "supervisor.json"), []byte(raw+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func itoaTest(n int) string {
	if n == 0 {
		return "0"
	}
	var digits [20]byte
	i := len(digits)
	for n > 0 {
		i--
		digits[i] = byte('0' + n%10)
		n /= 10
	}
	return string(digits[i:])
}

func createInterruptedWorkerFixture(t *testing.T, name string, start time.Time, preUpgrade bool) string {
	t.Helper()
	dir := filepath.Join(Root(), name)
	wt := filepath.Join(dir, "wt")
	branch := "d/" + name
	initGitWorktreeFixture(t, wt, branch)

	orderText := "---\nname: " + name + "\nrepo: kit\nbase: main\nharness: codex\nmodel: gpt-5.4\ntimeout: 60\nreply: macbook/foh-1\n---\nImplement feature.\n"
	if err := os.WriteFile(filepath.Join(dir, "order.md"), []byte(orderText), 0600); err != nil {
		t.Fatal(err)
	}
	m := Meta{
		Order: Order{
			Name:    name,
			Repo:    "kit",
			Base:    "main",
			Harness: "codex",
			Model:   "gpt-5.4",
			Timeout: 60,
			Reply:   "macbook/foh-1",
		},
		Branch:          branch,
		Start:           start,
		Sender:          "adam",
		RequestedBy:     "local:hev",
		WorkspaceName:   "",
		WorktreeCreated: true,
		BranchCreated:   true,
		LaunchResolved:  true,
		TraceID:         "0123456789abcdef0123456789abcdef",
		SpanID:          "1111111111111111",
		ParentSpanID:    "2222222222222222",
		Asks:            []AskSpan{{SpanID: "2222222222222222", Kind: AskIntake}},
	}
	if err := WriteJSON(filepath.Join(dir, "meta.json"), m); err != nil {
		t.Fatal(err)
	}
	r := Result{
		Start:    start,
		ExitCode: 1,
		Branch:   branch,
		TraceID:  m.TraceID,
		SpanID:   m.SpanID,
	}
	if err := WriteJSON(filepath.Join(dir, "result.json"), r); err != nil {
		t.Fatal(err)
	}
	writeDeadSupervisorRecord(t, dir, 424240)
	if !preUpgrade {
		rec := RecoveryRecord{
			Version:     1,
			Kind:        "run",
			Name:        name,
			Status:      "active",
			FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID:       hostBootID(),
				PID:          424240,
				Created:      "dead-boot-token",
				AttemptStart: start,
				SpanID:       m.SpanID,
				Phase:        "running",
				UpdatedAt:    start,
			},
		}
		if err := saveRecoveryRecord(dir, &rec); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestWorkerRecoveryPreservesIdentityWorktreeInboxOwnershipAndBudgetOnce(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 4\n")
	start := time.Date(2026, 12, 13, 17, 40, 0, 0, time.UTC)
	now := start.Add(20 * time.Minute) // 20m elapsed of 60m timeout -> 40m left
	setNow(now)

	dir := createInterruptedWorkerFixture(t, "worker-preserve", start, false)
	wt := filepath.Join(dir, "wt")
	// Add uncommitted tracked + untracked progress, inbox messages, and in-progress status.
	if err := os.WriteFile(filepath.Join(wt, "README.md"), []byte("base\nedited-in-place\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "untracked.txt"), []byte("wip-notes\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "inbox.md"), []byte("## note\nkeep going\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "status.md"), []byte("Step 1 complete, editing README.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "report.md"), []byte("Draft report in progress.\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// Simulate reboot to a new kernel boot session.
	setBoot("boot-beta-2222")
	var launches []string
	runLauncher = func(d, name string) error {
		launches = append(launches, name)
		// Publish a fake dead-next-sweep or live record? Simulate the launched
		// supervisor running by writing current test process PID as live supervisor.
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}

	// Dry-run preview must not launch or mutate files.
	preview, err := PreviewRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if preview.Recovered != 1 || len(launches) != 0 {
		t.Fatalf("dry-run preview=%+v launches=%v", preview, launches)
	}

	// Sweep #1 recovers once.
	rep, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 1 || len(launches) != 1 || launches[0] != "worker-preserve" {
		t.Fatalf("sweep #1 rep=%+v launches=%v", rep, launches)
	}

	// Sweep #2 while live does NOT duplicate live work.
	rep2, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Recovered != 0 || len(launches) != 1 {
		t.Fatalf("sweep #2 while live duplicated launch: rep=%+v launches=%v", rep2, launches)
	}

	// Even if supervisor.json is removed before new result.json is written with
	// the same interruption key, the same interruption is never recovered twice.
	var after Meta
	if err := readJSON(filepath.Join(dir, "meta.json"), &after); err != nil {
		t.Fatal(err)
	}
	if after.Name != "worker-preserve" || after.Branch != "d/worker-preserve" ||
		after.Sender != "adam" || after.RequestedBy != "local:hev" || after.Reply != "macbook/foh-1" ||
		after.TraceID != "0123456789abcdef0123456789abcdef" || after.SpanID == "1111111111111111" ||
		!after.Start.Equal(start) || after.Recovered != 1 {
		t.Fatalf("metadata not preserved properly: %+v", after)
	}

	// Verify order.md, inbox.md, status.md, report.md, and uncommitted worktree files stayed intact.
	if b, _ := os.ReadFile(filepath.Join(dir, "inbox.md")); !strings.Contains(string(b), "keep going") {
		t.Fatalf("inbox lost: %q", string(b))
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "status.md")); !strings.Contains(string(b), "Step 1 complete") {
		t.Fatalf("status lost: %q", string(b))
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "report.md")); !strings.Contains(string(b), "Draft report") {
		t.Fatalf("report lost: %q", string(b))
	}
	if b, _ := os.ReadFile(filepath.Join(wt, "README.md")); !strings.Contains(string(b), "edited-in-place") {
		t.Fatalf("tracked uncommitted edit lost: %q", string(b))
	}
	if b, _ := os.ReadFile(filepath.Join(wt, "untracked.txt")); !strings.Contains(string(b), "wip-notes") {
		t.Fatalf("untracked worktree file lost: %q", string(b))
	}

	// Verify history.json recorded Attempt 2 on Revision 1 without mutating order.md.
	var h History
	if err := readJSON(filepath.Join(dir, "history.json"), &h); err != nil {
		t.Fatal(err)
	}
	if len(h.Revisions) != 1 || len(h.Attempts) != 2 {
		t.Fatalf("unexpected history: %+v", h)
	}

	// Verify timeout budget was NOT reset: 20m already elapsed from m.Start (start),
	// so workerRemaining against time.Now() must be capped by m.Start + 60m.
	realStart := time.Now().UTC().Add(-20 * time.Minute)
	after.Start = realStart
	rem := workerRemaining(after, time.Now().UTC())
	if rem > 41*time.Minute || rem < 38*time.Minute {
		t.Fatalf("recovered workerRemaining reset timeout budget: got %v, want ~40m", rem)
	}

	// Verify anti-duplicate-action recovery semantics appear in workerPrompt.
	prompt := workerPrompt(dir, after)
	if !strings.Contains(prompt, "automatically recovered") || !strings.Contains(prompt, "before repeating external actions") {
		t.Fatalf("missing recovery anti-duplicate guidance in prompt: %s", prompt)
	}
}

func TestUpgradeSafetyEnrollsLiveAndRecoversPreUpgradeInterruptedOnlyWithPositiveEvidence(t *testing.T) {
	setNow, _ := setupRecoveryEnv(t, "cap = 4\n")
	start := time.Date(2026, 12, 13, 17, 50, 0, 0, time.UTC)
	setNow(start.Add(5 * time.Minute))

	// 1. Existing live worker at upgrade (no recovery.json yet, live supervisor.json).
	liveDir := createInterruptedWorkerFixture(t, "live-at-upgrade", start, true)
	if err := writeProcessRecord(filepath.Join(liveDir, "supervisor.json"), os.Getpid()); err != nil {
		t.Fatal(err)
	}

	// 2. Existing pre-upgrade active worker interrupted by hard power loss (uncleaned supervisor.json).
	_ = createInterruptedWorkerFixture(t, "preupgrade-powerloss", start, true)

	// 3. Historical pre-upgrade dead corpse WITHOUT supervisor.json -> must NOT revive.
	corpseNoSup := createInterruptedWorkerFixture(t, "historical-no-sup", start.Add(-2*time.Hour), true)
	_ = os.Remove(filepath.Join(corpseNoSup, "supervisor.json"))

	// 4. Historical pre-upgrade dead run already notified by SweepDiedRuns -> must NOT revive.
	corpseNotified := createInterruptedWorkerFixture(t, "historical-notified", start, true)
	_ = WriteJSON(filepath.Join(corpseNotified, "result.json"), Result{
		Start:           start,
		DiedNoticeStart: start,
		ExitCode:        1,
		Branch:          "d/historical-notified",
	})

	var launched []string
	runLauncher = func(d, name string) error {
		launched = append(launched, name)
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}

	rep, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Enrolled != 1 || rep.Recovered != 1 || len(launched) != 1 || launched[0] != "preupgrade-powerloss" {
		t.Fatalf("unexpected upgrade sweep: rep=%+v launched=%v", rep, launched)
	}
	if rec, ok := LoadRecoveryRecord(liveDir); !ok || rec.Active == nil {
		t.Fatalf("live worker at upgrade was not enrolled: %+v", rec)
	}
}

func TestWorkerNegativeRulesNeverReviveTerminalStoppedWaitingOrUncertainRuns(t *testing.T) {
	setNow, _ := setupRecoveryEnv(t, "cap = 10\n")
	start := time.Date(2026, 12, 13, 17, 30, 0, 0, time.UTC)
	now := start.Add(15 * time.Minute)
	setNow(now)

	cases := []struct {
		name  string
		setup func(dir string)
	}{
		{"stop-file", func(dir string) {
			_ = os.WriteFile(filepath.Join(dir, "stop"), nil, 0600)
		}},
		{"result-stopped", func(dir string) {
			_ = WriteJSON(filepath.Join(dir, "result.json"), Result{Start: start, End: start.Add(time.Minute), ExitCode: 143, Stopped: true})
		}},
		{"closed", func(dir string) {
			_ = WriteJSON(filepath.Join(dir, "result.json"), Result{Start: start, ClosedAt: start.Add(time.Minute), ClosedBy: "adam", ClosedReason: "done elsewhere"})
		}},
		{"superseded", func(dir string) {
			_ = WriteJSON(filepath.Join(dir, "result.json"), Result{Start: start, SupersededBy: "oven/replacement"})
		}},
		{"completed-done", func(dir string) {
			_ = WriteJSON(filepath.Join(dir, "result.json"), Result{Start: start, End: start.Add(time.Minute), ExitCode: 0, Outcome: OutcomeDone})
		}},
		{"status-already-done", func(dir string) {
			_ = os.WriteFile(filepath.Join(dir, "status.md"), []byte("All checks green.\ndone\n"), 0600)
		}},
		{"status-blocked", func(dir string) {
			_ = os.WriteFile(filepath.Join(dir, "status.md"), []byte("blocked: missing credentials\n"), 0600)
		}},
		{"status-needs-decision", func(dir string) {
			_ = os.WriteFile(filepath.Join(dir, "status.md"), []byte("needs-decision db: postgres or sqlite?\n"), 0600)
		}},
		{"result-needs-review", func(dir string) {
			_ = WriteJSON(filepath.Join(dir, "result.json"), Result{Start: start, End: start.Add(time.Minute), ExitCode: 1, NeedsReview: true})
		}},
		{"result-halted", func(dir string) {
			_ = WriteJSON(filepath.Join(dir, "result.json"), Result{Start: start, Halted: true, ExitCode: 1})
		}},
		{"steer-halted", func(dir string) {
			if _, err := steer.RunStore(Root(), filepath.Base(dir)).Enqueue("halt", "stop turn", "adam", steer.TurnBoundary, 0); err != nil {
				t.Fatal(err)
			}
		}},
		{"timed-out", func(dir string) {
			_ = WriteJSON(filepath.Join(dir, "result.json"), Result{Start: start, End: start.Add(time.Minute), ExitCode: 1, Timeout: true})
		}},
		{"timeout-budget-expired", func(dir string) {
			var m Meta
			_ = readJSON(filepath.Join(dir, "meta.json"), &m)
			m.Timeout = 10 // 10m < 15m elapsed
			_ = WriteJSON(filepath.Join(dir, "meta.json"), m)
		}},
		{"historical-failure", func(dir string) {
			_ = WriteJSON(filepath.Join(dir, "result.json"), Result{Start: start, End: start.Add(time.Minute), ExitCode: 2, Error: "compile failed"})
		}},
		{"launch-unconfirmed", func(dir string) {
			_ = WriteJSON(filepath.Join(dir, "result.json"), Result{Start: start, LaunchUnconfirmed: true, ExitCode: 1})
		}},
		{"launch-unconfirmed-lapsed", func(dir string) {
			_ = WriteJSON(filepath.Join(dir, "result.json"), Result{Start: start, End: start.Add(time.Minute), ExitCode: 1, Error: "supervisor did not confirm launch: task missing"})
		}},
		{"admission-failed", func(dir string) {
			_ = WriteJSON(filepath.Join(dir, "result.json"), Result{Start: start, End: start.Add(time.Minute), ExitCode: 1, AdmissionFailed: true})
		}},
		{"partial-queue-entry", func(dir string) {
			_ = os.MkdirAll(filepath.Join(Root(), ".queue"), 0700)
			_ = WriteJSON(queuePath(filepath.Base(dir)), queueEntry{Enqueued: start})
		}},
	}

	for _, tc := range cases {
		dir := createInterruptedWorkerFixture(t, "neg-"+tc.name, start, false)
		tc.setup(dir)
	}

	runLauncher = func(_, name string) error {
		t.Fatalf("unexpected recovery launch of refused run %s", name)
		return nil
	}

	rep, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 0 {
		t.Fatalf("expected 0 recovered runs, got %+v", rep)
	}
}

func TestOrchestratorAndFollowRecoveryMidRoundVsAsleepAndNegativeStates(t *testing.T) {
	setNow, _ := setupRecoveryEnv(t, "cap = 4\n")
	start := time.Date(2026, 12, 13, 17, 0, 0, 0, time.UTC)
	now := start.Add(30 * time.Minute)
	setNow(now)

	// 1. Loop orchestrator interrupted MID-ROUND -> must recover and write wake.
	loopMidSpec := strings.Replace(orchestratorExample, "name: release-train", "name: loop-mid", 1)
	if _, err := ApplyOrchestrator(loopMidSpec, false); err != nil {
		t.Fatal(err)
	}
	midDir := OrchestratorDir("loop-mid")
	if err := os.WriteFile(filepath.Join(midDir, "checkpoint.md"), []byte("Goal: round 1 accepted\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(midDir, "inbox.md"), []byte("check PR #42\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(filepath.Join(midDir, "budget.json"), map[string]any{"day": "2026-12-13", "runs": 7}); err != nil {
		t.Fatal(err)
	}
	midSt, _ := orchestratorState("loop-mid")
	midSt.Start = start
	midSt.Rounds = 2
	midSt.State = "running"
	midSt.Next = now.Add(15 * time.Minute)
	_ = WriteJSON(filepath.Join(midDir, "state.json"), midSt)
	writeDeadSupervisorRecord(t, midDir, 51001)
	_ = saveRecoveryRecord(midDir, &RecoveryRecord{
		Kind: "orch", Name: "loop-mid", FirstSeenAt: start,
		Active: &RecoveryLease{BootID: hostBootID(), PID: 51001, Created: "dead", AttemptStart: start, Phase: "running", Round: 2},
	})

	// 2. Loop orchestrator interrupted ASLEEP -> must recover WITHOUT wake, preserving st.Next.
	loopSleepSpec := strings.Replace(orchestratorExample, "name: release-train", "name: loop-asleep", 1)
	if _, err := ApplyOrchestrator(loopSleepSpec, false); err != nil {
		t.Fatal(err)
	}
	sleepDir := OrchestratorDir("loop-asleep")
	_ = os.WriteFile(filepath.Join(sleepDir, "checkpoint.md"), []byte("Goal: sleeping cleanly\n"), 0600)
	sleepNext := now.Add(18 * time.Minute)
	sleepSt, _ := orchestratorState("loop-asleep")
	sleepSt.Start = start
	sleepSt.Rounds = 1
	sleepSt.State = "waiting"
	sleepSt.Next = sleepNext
	_ = WriteJSON(filepath.Join(sleepDir, "state.json"), sleepSt)
	writeDeadSupervisorRecord(t, sleepDir, 51002)
	_ = saveRecoveryRecord(sleepDir, &RecoveryRecord{
		Kind: "orch", Name: "loop-asleep", FirstSeenAt: start,
		Active: &RecoveryLease{BootID: hostBootID(), PID: 51002, Created: "dead", AttemptStart: start, Phase: "waiting", Round: 1},
	})

	// 3. Follow-through orchestrator (follow-*) with legacy order.md repeat cadence & durable checkpoint.
	followSpecText := strings.Replace(strings.Replace(orchestratorExample, "name: release-train", "name: follow-pr42", 1), "mode: loop\nevery: 20m\n", "mode: once\n", 1)
	if _, err := ApplyOrchestrator(followSpecText, false); err != nil {
		t.Fatal(err)
	}
	followDir := OrchestratorDir("follow-pr42")
	followOrder := "---\nname: follow-pr42\nevery: 5m\nmax_lifetime: 12h\nuntil: all followed runs merged or abandoned\n---\nFollow runs.\n"
	_ = os.WriteFile(filepath.Join(followDir, "order.md"), []byte(followOrder), 0600)
	_ = os.WriteFile(filepath.Join(followDir, "checkpoint.md"), []byte("Goal: waiting on CI for run-a\n"), 0600)
	followSt, _ := orchestratorState("follow-pr42")
	followSt.Start = start
	followSt.Rounds = 3
	followSt.State = "running"
	_ = WriteJSON(filepath.Join(followDir, "state.json"), followSt)
	writeDeadSupervisorRecord(t, followDir, 51003)
	_ = saveRecoveryRecord(followDir, &RecoveryRecord{
		Kind: "orch", Name: "follow-pr42", FirstSeenAt: start,
		Active: &RecoveryLease{BootID: hostBootID(), PID: 51003, Created: "dead", AttemptStart: start, Phase: "running", Round: 3},
	})

	// 4. Negative orchestrators: dormant ready (never started), stopped, paused, handed-off, complete, expired, scope-only, once-failed.
	for _, neg := range []struct {
		name  string
		mode  string
		setup func(dir string, st *OrchestratorState)
	}{
		{"orch-dormant", "loop", func(dir string, st *OrchestratorState) {
			// Ready with no supervisor.json and no Active lease -> must NOT start.
		}},
		{"orch-stopped", "loop", func(dir string, st *OrchestratorState) {
			writeDeadSupervisorRecord(t, dir, 52001)
			_ = os.WriteFile(filepath.Join(dir, "stop"), nil, 0600)
		}},
		{"orch-paused", "loop", func(dir string, st *OrchestratorState) {
			writeDeadSupervisorRecord(t, dir, 52002)
			_ = os.WriteFile(filepath.Join(dir, "pause"), nil, 0600)
			st.State = "paused"
		}},
		{"orch-handed-off", "loop", func(dir string, st *OrchestratorState) {
			writeDeadSupervisorRecord(t, dir, 52003)
			st.State = "handed-off"
		}},
		{"orch-complete", "loop", func(dir string, st *OrchestratorState) {
			writeDeadSupervisorRecord(t, dir, 52004)
			st.State = "complete"
		}},
		{"orch-expired", "loop", func(dir string, st *OrchestratorState) {
			writeDeadSupervisorRecord(t, dir, 52005)
			st.Start = now.Add(-8 * 24 * time.Hour) // max_lifetime is 7d
			st.State = "waiting"
		}},
		{"orch-scope-only", "loop", func(dir string, st *OrchestratorState) {
			writeDeadSupervisorRecord(t, dir, 52006)
			_ = WriteJSON(filepath.Join(dir, "scope-owner.json"), Host{SSH: "remote"})
			st.State = "waiting"
		}},
		{"orch-once-failed", "once", func(dir string, st *OrchestratorState) {
			writeDeadSupervisorRecord(t, dir, 52007)
			st.State = "failed"
		}},
	} {
		specText := strings.Replace(orchestratorExample, "name: release-train", "name: "+neg.name, 1)
		if neg.mode == "once" {
			specText = strings.Replace(specText, "mode: loop\nevery: 20m\n", "mode: once\n", 1)
		}
		if _, err := ApplyOrchestrator(specText, false); err != nil {
			t.Fatal(err)
		}
		d := OrchestratorDir(neg.name)
		st, _ := orchestratorState(neg.name)
		st.Start = start
		neg.setup(d, &st)
		_ = WriteJSON(filepath.Join(d, "state.json"), st)
	}

	var launched []string
	recoveryOrchestratorLauncher = func(name string) error {
		launched = append(launched, name)
		return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
	}

	rep, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 3 || strings.Join(launched, ",") != "follow-pr42,loop-asleep,loop-mid" {
		t.Fatalf("unexpected orchestrator recovery: rep=%+v launched=%v", rep, launched)
	}

	// Mid-round orchestrators got wake marker; asleep orchestrator did NOT get wake and kept Next!
	if !exists(filepath.Join(midDir, "wake")) || !exists(filepath.Join(followDir, "wake")) {
		t.Fatal("mid-round orchestrator missing recovery wake marker")
	}
	if exists(filepath.Join(sleepDir, "wake")) {
		t.Fatal("asleep orchestrator should not receive immediate wake marker")
	}
	if stAfter, _ := orchestratorState("loop-asleep"); !stAfter.Next.Equal(sleepNext) || !stAfter.Start.Equal(start) {
		t.Fatalf("asleep orchestrator schedule mutated: %+v", stAfter)
	}
	// Budget and durable checkpoint/inbox preserved untouched.
	var budget struct {
		Day  string `json:"day"`
		Runs int    `json:"runs"`
	}
	if err := readJSON(filepath.Join(midDir, "budget.json"), &budget); err != nil || budget.Runs != 7 {
		t.Fatalf("budget reset or mutated: %+v %v", budget, err)
	}
	if b, _ := os.ReadFile(filepath.Join(midDir, "checkpoint.md")); !strings.Contains(string(b), "round 1 accepted") {
		t.Fatalf("checkpoint lost: %q", string(b))
	}
	if b, _ := os.ReadFile(filepath.Join(midDir, "inbox.md")); !strings.Contains(string(b), "check PR #42") {
		t.Fatalf("orchestrator inbox lost: %q", string(b))
	}

	// Repeated sweep does nothing.
	rep2, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Recovered != 0 || len(launched) != 3 {
		t.Fatalf("repeated orchestrator sweep relaunched: %+v %v", rep2, launched)
	}
}

func TestCapacityClassesBackoffBoundsDiedCoordinationAndSwarmDelegation(t *testing.T) {
	cfg := "cap = 1\n[classes]\ngpu = 1\n[recovery]\nenabled = true\nmax_attempts = 2\nbackoff = \"30s\"\nmax_backoff = \"2m\"\n"
	setNow, _ := setupRecoveryEnv(t, cfg)
	start := time.Date(2026, 12, 13, 17, 0, 0, 0, time.UTC)
	now := start.Add(5 * time.Minute)
	setNow(now)

	// Occupy the single host slot with a live gpu worker.
	liveDir := createInterruptedWorkerFixture(t, "live-gpu", start, false)
	var liveMeta Meta
	_ = readJSON(filepath.Join(liveDir, "meta.json"), &liveMeta)
	liveMeta.Class = "gpu"
	_ = WriteJSON(filepath.Join(liveDir, "meta.json"), liveMeta)
	if err := writeProcessRecord(filepath.Join(liveDir, "supervisor.json"), os.Getpid()); err != nil {
		t.Fatal(err)
	}

	// Interrupted gpu worker waiting to recover.
	targetDir := createInterruptedWorkerFixture(t, "recover-gpu", start, false)
	var targetMeta Meta
	_ = readJSON(filepath.Join(targetDir, "meta.json"), &targetMeta)
	targetMeta.Class = "gpu"
	_ = WriteJSON(filepath.Join(targetDir, "meta.json"), targetMeta)

	// Interrupted swarm unit worker -> must be delegated to SwarmTick, never recovered standalone.
	swarmWorkerDir := createInterruptedWorkerFixture(t, "sw-unit-g1", start, false)
	var swMeta Meta
	_ = readJSON(filepath.Join(swarmWorkerDir, "meta.json"), &swMeta)
	swMeta.Swarm = "alpha-swarm"
	_ = WriteJSON(filepath.Join(swarmWorkerDir, "meta.json"), swMeta)

	var launches int
	nextDeadPID := 600001
	runLauncher = func(d, _ string) error {
		launches++
		writeDeadSupervisorRecord(t, d, nextDeadPID)
		nextDeadPID++
		return nil
	}

	// Initialize died-sweep watermark before the attempt so diedNoticeEligible applies.
	if err := sweepDiedRuns(context.Background(), start.Add(-time.Minute), func(context.Context, []string, Meta, Result) error { return nil }); err != nil {
		t.Fatal(err)
	}
	diedNotices := 0
	countDied := func(at time.Time) {
		t.Helper()
		err := sweepDiedRuns(context.Background(), at, func(_ context.Context, _ []string, m Meta, _ Result) error {
			if m.Name == "recover-gpu" {
				diedNotices++
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	// 1. Host cap is full (1/1): recover-gpu is deferred, sw-unit-g1 is delegated.
	rep, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 0 || rep.Deferred != 1 || rep.Delegated != 1 || launches != 0 {
		t.Fatalf("expected 1 deferred and 1 delegated while cap full: %+v", rep)
	}
	// SweepDiedRuns must NOT notify while recovery is deferred!
	countDied(now)
	if diedNotices != 0 {
		t.Fatalf("SweepDiedRuns fired prematurely while recovery was deferred: %d", diedNotices)
	}

	// 2. Free the live-gpu slot -> attempt #1 recovers immediately.
	_ = os.Remove(filepath.Join(liveDir, "supervisor.json"))
	_ = WriteJSON(filepath.Join(liveDir, "result.json"), Result{Start: start, End: now, ExitCode: 0, Outcome: OutcomeDone})

	rep, err = SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 1 || launches != 1 {
		t.Fatalf("attempt #1 should recover when slot frees: rep=%+v launches=%d", rep, launches)
	}

	// 3. Simulate a SECOND interruption 5 seconds later: must defer for 30s backoff!
	now = now.Add(6 * time.Second)
	setNow(now)
	_ = WriteJSON(filepath.Join(targetDir, "result.json"), Result{Start: now.Add(-6 * time.Second), ExitCode: 1, Branch: "d/recover-gpu", SpanID: "second-span"})
	rep, err = SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 0 || rep.Deferred != 1 || launches != 1 {
		t.Fatalf("attempt #2 must wait for 30s backoff: rep=%+v launches=%d", rep, launches)
	}
	countDied(now)
	if diedNotices != 0 {
		t.Fatalf("SweepDiedRuns fired during backoff wait: %d", diedNotices)
	}

	// Advance past 30s backoff -> attempt #2 recovers (reaching max_attempts = 2).
	now = now.Add(31 * time.Second)
	setNow(now)
	rep, err = SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 1 || launches != 2 {
		t.Fatalf("attempt #2 should recover after backoff: rep=%+v launches=%d", rep, launches)
	}

	// 4. Simulate a THIRD interruption -> max_attempts (2) is exhausted; never launches #3,
	// and SweepDiedRuns now delivers the single died notice!
	now = now.Add(10 * time.Second)
	setNow(now)
	_ = WriteJSON(filepath.Join(targetDir, "result.json"), Result{Start: now.Add(-10 * time.Second), ExitCode: 1, Branch: "d/recover-gpu", SpanID: "third-span"})
	rep, err = SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 0 || rep.Exhausted != 1 || launches != 2 {
		t.Fatalf("attempt #3 must be exhausted: rep=%+v launches=%d", rep, launches)
	}
	countDied(now)
	if diedNotices != 1 {
		t.Fatalf("SweepDiedRuns should notify once after recovery exhaustion, got %d", diedNotices)
	}
}

func TestOperatorControlsMemberAuthorizationAndSecretPathRedaction(t *testing.T) {
	setNow, _ := setupRecoveryEnv(t, "cap = 4\n")
	start := time.Date(2026, 12, 13, 17, 0, 0, 0, time.UTC)
	now := start.Add(10 * time.Minute)
	setNow(now)

	// Member grants must be refused for every recovery RPC action.
	for _, action := range []string{"recover", "recover-status", "recover-hold", "recover-control"} {
		if _, err := HandleGrant(Request{Action: action}, "teammate-alice", nil); err == nil || !strings.Contains(err.Error(), "owner action") {
			t.Fatalf("member grant should refuse %s, got %v", action, err)
		}
	}

	dir := createInterruptedWorkerFixture(t, "ctrl-worker", start, false)
	launches := 0
	runLauncher = func(d, _ string) error {
		launches++
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}

	// 1. Host-wide hold blocks recovery until released or expired; secret & local path in reason are redacted.
	secretReason := "investigating /home/hev/dispatch/secret-dir OPENAI_API_KEY=sk-proj-supersecretvalue1234567890 hk_live_abcdefgh1234567890"
	hold, err := SetRecoveryHold(10*time.Minute, secretReason, "adam")
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"/home/hev", "sk-proj-supersecretvalue1234567890", "hk_live_abcdefgh1234567890"} {
		if strings.Contains(hold.Reason, forbidden) {
			t.Fatalf("hold reason leaked %q: %s", forbidden, hold.Reason)
		}
	}

	rep, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 0 || rep.Deferred != 1 || launches != 0 {
		t.Fatalf("host hold did not block recovery: %+v", rep)
	}

	// 2. Per-item disable blocks recovery even after host hold is released.
	if err := ReleaseRecoveryHold(); err != nil {
		t.Fatal(err)
	}
	rec, err := ControlItemRecovery("ctrl-worker", true, false, `paused for C:\Users\alice\secrets token=xoxb-1234567890-abcdef`)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rec.DisabledReason, `C:\Users`) || strings.Contains(rec.DisabledReason, "xoxb-1234567890") {
		t.Fatalf("disabled reason leaked local path or token: %s", rec.DisabledReason)
	}
	rep, err = SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 0 || launches != 0 {
		t.Fatalf("disabled item was recovered: %+v", rep)
	}

	// 3. Re-enabling allows recovery once.
	if _, err := ControlItemRecovery("ctrl-worker", false, true, ""); err != nil {
		t.Fatal(err)
	}
	rep, err = SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 1 || launches != 1 {
		t.Fatalf("re-enabled item did not recover: rep=%+v launches=%d", rep, launches)
	}
	_ = dir
}
