package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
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

	var envMu sync.RWMutex
	clock := time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC)
	boot := "boot-alpha-1111"

	oldNetwork := recoveryNetworkReady
	recoveryNetworkReady = func(context.Context) bool { return true }
	oldNow := recoveryNow
	oldBoot := hostBootID
	oldRunLauncher := runLauncher
	oldOrchLauncher := recoveryOrchestratorLauncher
	recoveryNow = func() time.Time {
		envMu.RLock()
		defer envMu.RUnlock()
		return clock
	}
	hostBootID = func() string {
		envMu.RLock()
		defer envMu.RUnlock()
		return boot
	}
	t.Cleanup(func() {
		recoveryNetworkReady = oldNetwork
		recoveryNow = oldNow
		hostBootID = oldBoot
		runLauncher = oldRunLauncher
		recoveryOrchestratorLauncher = oldOrchLauncher
	})
	return func(next time.Time) {
			envMu.Lock()
			clock = next.UTC()
			envMu.Unlock()
		}, func(id string) {
			envMu.Lock()
			boot = id
			envMu.Unlock()
		}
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

func testDeadBootToken() string {
	if processIdentityGOOS == "linux" || processIdentityGOOS == "windows" {
		return "18446744073709551001"
	}
	return "utc:1970-01-02T00:00:01.000001Z"
}

func testAltDeadBootToken() string {
	if processIdentityGOOS == "linux" || processIdentityGOOS == "windows" {
		return "18446744073709551002"
	}
	return "utc:1970-01-02T00:00:02.000002Z"
}

func writeDeadProcessFileWithToken(t *testing.T, path string, pid int, token string) {
	t.Helper()
	if pid <= 0 {
		pid = 999991
	}
	createdJSON := `"` + token + `"`
	if runtime.GOOS == "windows" && validDecimalProcessCreatedToken(token) {
		createdJSON = token
	}
	raw := `{"pid":` + itoaTest(pid) + `,"created":` + createdJSON + `}` + "\n"
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
}

func writeDeadSupervisorRecord(t *testing.T, dir string, pid int) {
	t.Helper()
	// Use a platform-valid start token that never matches any live kernel process.
	writeDeadProcessFileWithToken(t, filepath.Join(dir, "supervisor.json"), pid, testDeadBootToken())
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
				Created:      testDeadBootToken(),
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
	setNow, setBoot := setupRecoveryEnv(t, "cap = 6\n")
	setBoot("boot-upgrade-1")
	start := time.Date(2026, 12, 13, 17, 50, 0, 0, time.UTC)
	setNow(start.Add(5 * time.Minute))

	// 1. Existing live worker and live orchestrator at upgrade (no recovery.json yet, live supervisor.json).
	liveDir := createInterruptedWorkerFixture(t, "live-at-upgrade", start, true)
	if err := writeProcessRecord(filepath.Join(liveDir, "supervisor.json"), os.Getpid()); err != nil {
		t.Fatal(err)
	}
	liveOrchSpec := strings.Replace(orchestratorExample, "name: release-train", "name: live-orch-at-upgrade", 1)
	if _, err := ApplyOrchestrator(liveOrchSpec, false); err != nil {
		t.Fatal(err)
	}
	liveOrchDir := OrchestratorDir("live-orch-at-upgrade")
	liveOrchSt, _ := orchestratorState("live-orch-at-upgrade")
	liveOrchSt.Start, liveOrchSt.Rounds, liveOrchSt.State = start, 1, "running"
	_ = WriteJSON(filepath.Join(liveOrchDir, "state.json"), liveOrchSt)
	if err := writeProcessRecord(filepath.Join(liveOrchDir, "supervisor.json"), os.Getpid()); err != nil {
		t.Fatal(err)
	}

	// 2. Unenrolled pre-upgrade dead supervisor.json (both worker and orchestrator) -> must fail closed, never replay without a lease.
	unenrolledDeadWorker := createInterruptedWorkerFixture(t, "preupgrade-unenrolled-dead", start, true)
	_ = os.Remove(filepath.Join(unenrolledDeadWorker, "result.json"))
	unenrolledOrchSpec := strings.Replace(orchestratorExample, "name: release-train", "name: preupgrade-unenrolled-orch", 1)
	if _, err := ApplyOrchestrator(unenrolledOrchSpec, false); err != nil {
		t.Fatal(err)
	}
	unenrolledOrchDir := OrchestratorDir("preupgrade-unenrolled-orch")
	unenrolledOrchSt, _ := orchestratorState("preupgrade-unenrolled-orch")
	unenrolledOrchSt.Start, unenrolledOrchSt.Rounds, unenrolledOrchSt.State = start, 1, "running"
	_ = WriteJSON(filepath.Join(unenrolledOrchDir, "state.json"), unenrolledOrchSt)
	writeDeadSupervisorRecord(t, unenrolledOrchDir, 429901)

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

	var launchedWorkers, launchedOrchs []string
	runLauncher = func(d, name string) error {
		launchedWorkers = append(launchedWorkers, name)
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}
	recoveryOrchestratorLauncher = func(name string) error {
		launchedOrchs = append(launchedOrchs, name)
		return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
	}

	// Sweep 1 enrolls ONLY the 2 provably live supervisors and skips all 4 unenrolled dead items.
	rep, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Enrolled != 2 || rep.Recovered != 0 || len(launchedWorkers) != 0 || len(launchedOrchs) != 0 {
		t.Fatalf("unexpected upgrade enrollment sweep: rep=%+v workers=%v orchs=%v", rep, launchedWorkers, launchedOrchs)
	}
	if rec, ok := LoadRecoveryRecord(liveDir); !ok || rec.Active == nil || !rec.Active.EnrolledLegacy {
		t.Fatalf("live worker at upgrade was not enrolled: %+v", rec)
	}
	if rec, ok := LoadRecoveryRecord(liveOrchDir); !ok || rec.Active == nil || !rec.Active.EnrolledLegacy {
		t.Fatalf("live orchestrator at upgrade was not enrolled: %+v", rec)
	}

	// Simulate power-loss interruption of the 2 newly enrolled items across reboot -> ONLY the 2 enrolled items recover once!
	writeDeadSupervisorRecord(t, liveDir, 429911)
	_, _ = updateRecoveryRecord(liveDir, func(rec *RecoveryRecord, _ bool) bool {
		rec.Active.PID, rec.Active.Created = 429911, testDeadBootToken()
		return true
	})
	writeDeadSupervisorRecord(t, liveOrchDir, 429912)
	_, _ = updateRecoveryRecord(liveOrchDir, func(rec *RecoveryRecord, _ bool) bool {
		rec.Active.PID, rec.Active.Created = 429912, testDeadBootToken()
		return true
	})
	setBoot("boot-upgrade-2")
	setNow(start.Add(10 * time.Minute))
	rep2, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Recovered != 2 || strings.Join(launchedWorkers, ",") != "live-at-upgrade" || strings.Join(launchedOrchs, ",") != "live-orch-at-upgrade" {
		t.Fatalf("expected ONLY enrolled live-at-upgrade items to recover after interruption, got rep=%+v workers=%v orchs=%v",
			rep2, launchedWorkers, launchedOrchs)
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
		Active: &RecoveryLease{BootID: hostBootID(), PID: 51001, Created: testDeadBootToken(), AttemptStart: start, Phase: "running", Round: 2},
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
		Active: &RecoveryLease{BootID: hostBootID(), PID: 51002, Created: testDeadBootToken(), AttemptStart: start, Phase: "waiting", Round: 1},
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
		Active: &RecoveryLease{BootID: hostBootID(), PID: 51003, Created: testDeadBootToken(), AttemptStart: start, Phase: "running", Round: 3},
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
	var targetMetaAfter1 Meta
	_ = readJSON(filepath.Join(targetDir, "meta.json"), &targetMetaAfter1)
	_ = WriteJSON(filepath.Join(targetDir, "result.json"), Result{Start: now.Add(-6 * time.Second), ExitCode: 1, Branch: "d/recover-gpu", SpanID: targetMetaAfter1.SpanID})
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
	var targetMetaAfter2 Meta
	_ = readJSON(filepath.Join(targetDir, "meta.json"), &targetMetaAfter2)
	_ = WriteJSON(filepath.Join(targetDir, "result.json"), Result{Start: now.Add(-10 * time.Second), ExitCode: 1, Branch: "d/recover-gpu", SpanID: targetMetaAfter2.SpanID})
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

func writeLockedDeadSupervisorRecord(t *testing.T, dir string, pid int) {
	t.Helper()
	unlock, err := lockDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	writeDeadSupervisorRecord(t, dir, pid)
}

func createInterruptedOrchestratorFixture(t *testing.T, name string, start time.Time, pid int) string {
	t.Helper()
	specText := strings.Replace(orchestratorExample, "name: release-train", "name: "+name, 1)
	if _, err := ApplyOrchestrator(specText, false); err != nil {
		t.Fatal(err)
	}
	dir := OrchestratorDir(name)
	st, err := orchestratorState(name)
	if err != nil {
		t.Fatal(err)
	}
	st.Start = start
	st.Rounds = 1
	st.State = "running"
	if err := WriteJSON(filepath.Join(dir, "state.json"), st); err != nil {
		t.Fatal(err)
	}
	writeDeadSupervisorRecord(t, dir, pid)
	rec := RecoveryRecord{
		Kind:        "orch",
		Name:        name,
		Status:      "active",
		FirstSeenAt: start,
		Active: &RecoveryLease{
			BootID:       hostBootID(),
			PID:          pid,
			Created:      testDeadBootToken(),
			AttemptStart: start,
			Phase:        "running",
			Round:        1,
			UpdatedAt:    start,
		},
	}
	if err := saveRecoveryRecord(dir, &rec); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRecoveryImmediateSupervisorLifecycleRacePreservesBoundsAndActiveLease(t *testing.T) {
	t.Run("immediate_recordRecoveryActive_preserves_attempts_key_and_bounds", func(t *testing.T) {
		cfg := "cap = 8\n[recovery]\nenabled = true\nmax_attempts = 2\nbackoff = \"30s\"\nmax_backoff = \"2m\"\n"
		setNow, _ := setupRecoveryEnv(t, cfg)
		start := time.Date(2026, 12, 13, 17, 0, 0, 0, time.UTC)
		now := start.Add(5 * time.Minute)
		setNow(now)

		wDir := createInterruptedWorkerFixture(t, "race-active-worker", start, false)
		oDir := createInterruptedOrchestratorFixture(t, "race-active-orch", start, 51101)

		var wMetaBefore Meta
		_ = readJSON(filepath.Join(wDir, "meta.json"), &wMetaBefore)
		var wResBefore Result
		_ = readJSON(filepath.Join(wDir, "result.json"), &wResBefore)
		wRecBefore, _ := LoadRecoveryRecord(wDir)
		wantWorkerKey := workerInterruptionKey(wMetaBefore, wResBefore, wRecBefore, filepath.Join(wDir, "supervisor.json"))

		oStBefore, _ := orchestratorState("race-active-orch")
		oRecBefore, _ := LoadRecoveryRecord(oDir)
		wantOrchKey := orchestratorInterruptionKey(oDir, oStBefore, oRecBefore, filepath.Join(oDir, "supervisor.json"))

		var wg sync.WaitGroup
		var pidMu sync.Mutex
		nextWorkerPID := 700101
		nextOrchPID := 800101

		runLauncher = func(d, name string) error {
			pidMu.Lock()
			pid := nextWorkerPID
			nextWorkerPID++
			pidMu.Unlock()
			writeLockedDeadSupervisorRecord(t, d, pid)
			var m Meta
			_ = readJSON(filepath.Join(d, "meta.json"), &m)
			// Call recordRecoveryActive both immediately in-line and concurrently
			// in a racing goroutine while recoverWorkerLocked finalizes post-launch.
			recordRecoveryActive(d, "run", name, m.Start, m.SpanID, "running", 0)
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 8; i++ {
					recordRecoveryActive(d, "run", name, m.Start, m.SpanID, "running", 0)
				}
			}()
			return nil
		}
		recoveryOrchestratorLauncher = func(name string) error {
			d := OrchestratorDir(name)
			pidMu.Lock()
			pid := nextOrchPID
			nextOrchPID++
			pidMu.Unlock()
			writeLockedDeadSupervisorRecord(t, d, pid)
			st, _ := orchestratorState(name)
			recordRecoveryActive(d, "orch", name, st.Start, "", "running", st.Rounds)
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 8; i++ {
					recordRecoveryActive(d, "orch", name, st.Start, "", "running", st.Rounds)
				}
			}()
			return nil
		}

		rep, err := SweepRecovery(context.Background())
		wg.Wait()
		if err != nil || rep.Recovered != 2 {
			t.Fatalf("attempt #1 sweep err=%v rep=%+v", err, rep)
		}

		wRec, ok := LoadRecoveryRecord(wDir)
		if !ok || wRec.Attempts != 1 || wRec.LastInterruptionKey != wantWorkerKey || wRec.LastRecoveredAt.IsZero() ||
			wRec.Active == nil || wRec.Active.PID != 700101 || wRec.Active.Created != testDeadBootToken() {
			t.Fatalf("worker recovery.json lost attempt or active lease: %+v", wRec)
		}
		oRec, ok := LoadRecoveryRecord(oDir)
		if !ok || oRec.Attempts != 1 || oRec.LastInterruptionKey != wantOrchKey || oRec.LastRecoveredAt.IsZero() ||
			oRec.Active == nil || oRec.Active.PID != 800101 || oRec.Active.Created != testDeadBootToken() {
			t.Fatalf("orchestrator recovery.json lost attempt or active lease: %+v", oRec)
		}

		// Simulate a second interruption 16s later (>15s launch grace, <30s backoff):
		// because Attempts==1 was preserved, both MUST defer for 30s backoff.
		var wMetaAfter1 Meta
		_ = readJSON(filepath.Join(wDir, "meta.json"), &wMetaAfter1)
		_ = WriteJSON(filepath.Join(wDir, "result.json"), Result{
			Start:    now,
			ExitCode: 1,
			Branch:   wMetaAfter1.Branch,
			SpanID:   wMetaAfter1.SpanID,
		})
		now = now.Add(16 * time.Second)
		setNow(now)
		repBackoff, err := SweepRecovery(context.Background())
		wg.Wait()
		if err != nil || repBackoff.Recovered != 0 || repBackoff.Deferred != 2 {
			t.Fatalf("expected 2 backoff deferrals on attempt #2, got err=%v rep=%+v", err, repBackoff)
		}

		// Advance past 30s backoff (from 17:05:16 -> 17:05:47) -> attempt #2 recovers and reaches Attempts==2.
		now = now.Add(31 * time.Second)
		setNow(now)
		rep2, err := SweepRecovery(context.Background())
		wg.Wait()
		if err != nil || rep2.Recovered != 2 {
			t.Fatalf("expected 2 recoveries after backoff, got err=%v rep=%+v", err, rep2)
		}
		wRec2, _ := LoadRecoveryRecord(wDir)
		oRec2, _ := LoadRecoveryRecord(oDir)
		if wRec2.Attempts != 2 || wRec2.Active == nil || wRec2.Active.PID != 700102 ||
			oRec2.Attempts != 2 || oRec2.Active == nil || oRec2.Active.PID != 800102 {
			t.Fatalf("attempt #2 state corrupted: worker=%+v orch=%+v", wRec2, oRec2)
		}

		// Simulate a third interruption -> max_attempts (2) MUST be exhausted for both!
		var wMetaAfter2 Meta
		_ = readJSON(filepath.Join(wDir, "meta.json"), &wMetaAfter2)
		_ = WriteJSON(filepath.Join(wDir, "result.json"), Result{
			Start:    now,
			ExitCode: 1,
			Branch:   wMetaAfter2.Branch,
			SpanID:   wMetaAfter2.SpanID,
		})
		now = now.Add(20 * time.Second)
		setNow(now)
		rep3, err := SweepRecovery(context.Background())
		wg.Wait()
		if err != nil || rep3.Recovered != 0 || rep3.Exhausted != 2 {
			t.Fatalf("expected max_attempts exhaustion for both items, got err=%v rep=%+v", err, rep3)
		}
	})

	t.Run("immediate_markRecoveryInterrupted_and_finishRecoveryActive_never_clobbered", func(t *testing.T) {
		setNow, _ := setupRecoveryEnv(t, "cap = 8\n")
		start := time.Date(2026, 12, 13, 17, 0, 0, 0, time.UTC)
		now := start.Add(10 * time.Minute)
		setNow(now)

		wSigDir := createInterruptedWorkerFixture(t, "race-sigterm-worker", start, false)
		wFinDir := createInterruptedWorkerFixture(t, "race-finish-worker", start, false)
		oSigDir := createInterruptedOrchestratorFixture(t, "race-sigterm-orch", start, 52101)
		oFinDir := createInterruptedOrchestratorFixture(t, "race-finish-orch", start, 52102)

		var wg sync.WaitGroup
		runLauncher = func(d, name string) error {
			var m Meta
			_ = readJSON(filepath.Join(d, "meta.json"), &m)
			if strings.Contains(name, "sigterm") {
				writeLockedDeadSupervisorRecord(t, d, 710101)
				recordRecoveryActive(d, "run", name, m.Start, m.SpanID, "running", 0)
				wg.Add(1)
				go func() {
					defer wg.Done()
					markRecoveryInterrupted(d, "run", name, m.Start, m.SpanID, "terminated", "running", 0)
				}()
				return nil
			}
			writeLockedDeadSupervisorRecord(t, d, 720101)
			recordRecoveryActive(d, "run", name, m.Start, m.SpanID, "running", 0)
			finishRecoveryActive(d)
			wg.Add(1)
			go func() {
				defer wg.Done()
				finishRecoveryActive(d)
			}()
			return nil
		}
		recoveryOrchestratorLauncher = func(name string) error {
			d := OrchestratorDir(name)
			st, _ := orchestratorState(name)
			if strings.Contains(name, "sigterm") {
				writeLockedDeadSupervisorRecord(t, d, 810101)
				recordRecoveryActive(d, "orch", name, st.Start, "", "running", st.Rounds)
				wg.Add(1)
				go func() {
					defer wg.Done()
					markRecoveryInterrupted(d, "orch", name, st.Start, "", "terminated", "running", st.Rounds)
				}()
				return nil
			}
			writeLockedDeadSupervisorRecord(t, d, 820101)
			recordRecoveryActive(d, "orch", name, st.Start, "", "running", st.Rounds)
			finishRecoveryActive(d)
			wg.Add(1)
			go func() {
				defer wg.Done()
				finishRecoveryActive(d)
			}()
			return nil
		}

		rep, err := SweepRecovery(context.Background())
		wg.Wait()
		if err != nil || rep.Recovered != 4 {
			t.Fatalf("unexpected sweep result: err=%v rep=%+v", err, rep)
		}

		for _, tc := range []struct {
			label string
			dir   string
			pid   int
		}{
			{"worker-sigterm", wSigDir, 710101},
			{"orch-sigterm", oSigDir, 810101},
		} {
			rec, ok := LoadRecoveryRecord(tc.dir)
			if !ok || rec.Attempts != 1 || rec.LastInterruptionKey == "" ||
				rec.Active == nil || rec.Active.PID != tc.pid || !rec.Active.Interrupted || rec.Active.Signal != "terminated" {
				t.Fatalf("%s lost interrupted lease or attempt: %+v", tc.label, rec)
			}
		}

		for _, tc := range []struct {
			label string
			dir   string
		}{
			{"worker-finish", wFinDir},
			{"orch-finish", oFinDir},
		} {
			rec, ok := LoadRecoveryRecord(tc.dir)
			if !ok || rec.Attempts != 1 || rec.LastInterruptionKey == "" || rec.Active != nil {
				t.Fatalf("%s fast-finishing supervisor had Active resurrected or attempt lost: %+v", tc.label, rec)
			}
		}
	})

	t.Run("launch_failure_rollback_and_concurrent_controls_serialized", func(t *testing.T) {
		cfg := "cap = 4\n[recovery]\nenabled = true\nmax_attempts = 2\nbackoff = \"15s\"\nmax_backoff = \"1m\"\n"
		setNow, _ := setupRecoveryEnv(t, cfg)
		start := time.Date(2026, 12, 13, 17, 0, 0, 0, time.UTC)
		now := start.Add(5 * time.Minute)
		setNow(now)

		wDir := createInterruptedWorkerFixture(t, "rollback-worker", start, false)
		oDir := createInterruptedOrchestratorFixture(t, "rollback-orch", start, 53101)

		runLauncher = func(string, string) error { return errors.New("fork EAGAIN") }
		recoveryOrchestratorLauncher = func(string) error { return errors.New("fork EAGAIN") }

		repFail, err := SweepRecovery(context.Background())
		if err == nil || repFail.Failed != 2 || repFail.Recovered != 0 {
			t.Fatalf("expected 2 failed launches, got err=%v rep=%+v", err, repFail)
		}
		for _, d := range []string{wDir, oDir} {
			rec, ok := LoadRecoveryRecord(d)
			if !ok || rec.Attempts != 1 || rec.LastInterruptionKey != "" || rec.Status != "deferred" || rec.Active == nil || rec.NextAttemptAt.IsZero() {
				t.Fatalf("failed launch did not charge attempt and schedule backoff cleanly: %+v", rec)
			}
		}

		// After backoff expires, working launchers recover cleanly as Attempt #2.
		now = now.Add(20 * time.Second)
		setNow(now)
		runLauncher = func(d, name string) error {
			unlock, err := lockDirectory(d)
			if err != nil {
				return err
			}
			err = writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
			unlock()
			if err != nil {
				return err
			}
			recordRecoveryActive(d, "run", name, start, "span-live", "running", 0)
			return nil
		}
		recoveryOrchestratorLauncher = func(name string) error {
			d := OrchestratorDir(name)
			unlock, err := lockDirectory(d)
			if err != nil {
				return err
			}
			err = writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
			unlock()
			if err != nil {
				return err
			}
			recordRecoveryActive(d, "orch", name, start, "", "running", 1)
			return nil
		}
		repOK, err := SweepRecovery(context.Background())
		if err != nil || repOK.Recovered != 2 {
			t.Fatalf("expected recovery after transient launch failure, got err=%v rep=%+v", err, repOK)
		}
		for _, d := range []string{wDir, oDir} {
			rec, _ := LoadRecoveryRecord(d)
			if rec.Attempts != 2 || rec.LastInterruptionKey == "" || rec.Active == nil || rec.Active.PID != os.Getpid() {
				t.Fatalf("expected Attempts==2 and live Active lease after retry: %+v", rec)
			}
		}

		// Hammer ControlItemRecovery concurrently with recordRecoveryActive under -race.
		var cwg sync.WaitGroup
		cwg.Add(2)
		go func() {
			defer cwg.Done()
			for i := 0; i < 16; i++ {
				_, _ = ControlItemRecovery("rollback-worker", i%2 == 0, false, "operator toggle")
			}
		}()
		go func() {
			defer cwg.Done()
			for i := 0; i < 16; i++ {
				recordRecoveryActive(wDir, "run", "rollback-worker", start, "span-live", "running", i)
			}
		}()
		cwg.Wait()
		if _, err := ControlItemRecovery("rollback-worker", true, false, "final disable"); err != nil {
			t.Fatal(err)
		}
		recordRecoveryActive(wDir, "run", "rollback-worker", start, "span-live", "running", 99)
		finalRec, ok := LoadRecoveryRecord(wDir)
		if !ok || !finalRec.Disabled || finalRec.Attempts != 2 || finalRec.Active == nil || finalRec.Active.Round != 99 {
			t.Fatalf("concurrent ControlItemRecovery and recordRecoveryActive clobbered fields: %+v", finalRec)
		}
	})
}

func TestRepeatingWorkerInterruptedAsleepAfterRoundTimeoutRecoversWithoutResettingScheduleOrLifetime(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 8\n")
	t0 := time.Date(2026, 12, 13, 16, 0, 0, 0, time.UTC)
	round1End := t0.Add(10 * time.Minute)
	nextWake := t0.Add(30 * time.Minute)
	now := t0.Add(15 * time.Minute)
	setNow(now)

	makeRepeatingAfterTimeout := func(name string, customize func(dir string, m *Meta, sched *Schedule, r *Result, rec *RecoveryRecord)) string {
		dir := createInterruptedWorkerFixture(t, name, t0, false)
		var m Meta
		if err := readJSON(filepath.Join(dir, "meta.json"), &m); err != nil {
			t.Fatal(err)
		}
		m.Every = "30m"
		m.MaxLifetime = "2h"
		m.Timeout = 10
		m.Until = "all checks green"
		m.Start = t0

		sched := Schedule{
			Start:     t0,
			Completed: round1End,
			Rounds:    1,
			Last:      t0,
			Next:      nextWake,
		}
		r := Result{
			Start:    t0,
			End:      round1End,
			ExitCode: 1,
			Timeout:  true,
			Branch:   m.Branch,
			TraceID:  m.TraceID,
			SpanID:   m.SpanID,
		}
		rec, _ := LoadRecoveryRecord(dir)
		if rec.Active != nil {
			rec.Active.Phase = "asleep"
			rec.Active.Round = 1
			rec.Active.UpdatedAt = round1End
		}
		if customize != nil {
			customize(dir, &m, &sched, &r, &rec)
		}
		if err := WriteJSON(filepath.Join(dir, "meta.json"), m); err != nil {
			t.Fatal(err)
		}
		if m.Every != "" || !sched.Start.IsZero() {
			if err := WriteJSON(filepath.Join(dir, "schedule.json"), sched); err != nil {
				t.Fatal(err)
			}
		}
		if err := WriteJSON(filepath.Join(dir, "result.json"), r); err != nil {
			t.Fatal(err)
		}
		if err := saveRecoveryRecord(dir, &rec); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	// Positive cases: repeating worker interrupted while asleep after a timed-out round
	// (both hard power loss across boot and orderly SIGTERM).
	powerlossDir := makeRepeatingAfterTimeout("rep-timeout-asleep-powerloss", nil)
	sigtermDir := makeRepeatingAfterTimeout("rep-timeout-asleep-sigterm", func(_ string, _ *Meta, _ *Schedule, _ *Result, rec *RecoveryRecord) {
		rec.Active.Interrupted = true
		rec.Active.Signal = "terminated"
	})

	// Negative cases: one-shot worker timeout remains terminal, and repeating worker
	// expiry bounds (max_lifetime, sched.End, until-met.json) remain enforced.
	_ = makeRepeatingAfterTimeout("neg-oneshot-timeout", func(dir string, m *Meta, sched *Schedule, _ *Result, _ *RecoveryRecord) {
		m.Every = ""
		m.MaxLifetime = ""
		m.Until = ""
		*sched = Schedule{}
		_ = os.Remove(filepath.Join(dir, "schedule.json"))
	})
	_ = makeRepeatingAfterTimeout("neg-rep-lifetime-expired", func(_ string, m *Meta, _ *Schedule, _ *Result, _ *RecoveryRecord) {
		m.MaxLifetime = "12m" // t0 + 12m <= now (t0 + 15m)
	})
	_ = makeRepeatingAfterTimeout("neg-rep-schedule-ended", func(_ string, _ *Meta, sched *Schedule, _ *Result, _ *RecoveryRecord) {
		sched.End = t0.Add(12 * time.Minute)
		sched.Next = time.Time{}
		sched.Reason = "max_lifetime"
	})
	_ = makeRepeatingAfterTimeout("neg-rep-until-met", func(dir string, _ *Meta, _ *Schedule, _ *Result, _ *RecoveryRecord) {
		_ = WriteJSON(filepath.Join(dir, "until-met.json"), map[string]any{"met": true, "reason": "goal reached"})
	})

	setBoot("boot-beta-2222")
	var launched []string
	runLauncher = func(d, name string) error {
		launched = append(launched, name)
		unlock, err := lockDirectory(d)
		if err != nil {
			return err
		}
		defer unlock()
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}

	rep, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 2 || strings.Join(launched, ",") != "rep-timeout-asleep-powerloss,rep-timeout-asleep-sigterm" {
		t.Fatalf("unexpected recovery after round timeout: rep=%+v launched=%v", rep, launched)
	}

	for _, d := range []string{powerlossDir, sigtermDir} {
		schedAfter := loadSchedule(d)
		if !schedAfter.Start.Equal(t0) || schedAfter.Rounds != 1 || !schedAfter.Next.Equal(nextWake) || !schedAfter.End.IsZero() {
			t.Fatalf("repeating schedule was reset or mutated for %s: %+v", filepath.Base(d), schedAfter)
		}
		var mAfter Meta
		if err := readJSON(filepath.Join(d, "meta.json"), &mAfter); err != nil {
			t.Fatal(err)
		}
		if !mAfter.Start.Equal(t0) || mAfter.MaxLifetime != "2h" || mAfter.Recovered != 1 {
			t.Fatalf("repeating lifetime/start was reset for %s: %+v", filepath.Base(d), mAfter)
		}
	}

	// Drive repeatRoundsNotify on the recovered worker to prove it sleeps until
	// the preserved nextWake (t0+30m) without launching early, and terminates at
	// the original max_lifetime deadline (t0+2h, not now+2h).
	var mRecovered Meta
	if err := readJSON(filepath.Join(powerlossDir, "meta.json"), &mRecovered); err != nil {
		t.Fatal(err)
	}
	simClock := now // t0 + 15m
	var roundStartTimes []time.Time
	err = repeatRoundsNotify(
		powerlossDir,
		mRecovered,
		make(chan os.Signal),
		func() time.Time { return simClock },
		func() { simClock = simClock.Add(time.Minute) },
		func(string) error {
			roundStartTimes = append(roundStartTimes, simClock)
			simClock = simClock.Add(2 * time.Minute)
			return WriteJSON(filepath.Join(powerlossDir, "result.json"), Result{
				Start:    simClock.Add(-2 * time.Minute),
				End:      simClock,
				ExitCode: 0,
				Branch:   mRecovered.Branch,
			})
		},
		func(Meta, Result) error { return nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	// Expected rounds after t0+15m with every=30m and max_lifetime=2h from t0:
	// t0+30m (round 2), t0+60m (round 3), t0+90m (round 4), then max_lifetime at t0+120m!
	if len(roundStartTimes) != 3 || !roundStartTimes[0].Equal(nextWake) {
		t.Fatalf("unexpected resumed round times (want 3 rounds starting at %v): %v", nextWake, roundStartTimes)
	}
	finalSched := loadSchedule(powerlossDir)
	if finalSched.Reason != "max_lifetime" || !finalSched.End.Equal(t0.Add(2*time.Hour)) {
		t.Fatalf("expected max_lifetime bound at original t0+2h (%v), got %+v", t0.Add(2*time.Hour), finalSched)
	}
}

func TestRolloutHoldPreservesPreUpgradeEligibilityForWorkerAndOrchestrator(t *testing.T) {
	setNow, _ := setupRecoveryEnv(t, "cap = 6\n")
	start := time.Date(2026, 12, 13, 17, 0, 0, 0, time.UTC)
	now := start.Add(5 * time.Minute)
	setNow(now)

	// Positive pre-upgrade candidates enrolled while live under pre-start rollout hold, then interrupted before release.
	preWorkerDir := createInterruptedWorkerFixture(t, "hold-preupgrade-worker", start, true)
	if err := writeProcessRecord(filepath.Join(preWorkerDir, "supervisor.json"), os.Getpid()); err != nil {
		t.Fatal(err)
	}
	specText := strings.Replace(orchestratorExample, "name: release-train", "name: hold-preupgrade-orch", 1)
	if _, err := ApplyOrchestrator(specText, false); err != nil {
		t.Fatal(err)
	}
	preOrchDir := OrchestratorDir("hold-preupgrade-orch")
	st, err := orchestratorState("hold-preupgrade-orch")
	if err != nil {
		t.Fatal(err)
	}
	st.Start = start
	st.Rounds = 1
	st.State = "running"
	if err := WriteJSON(filepath.Join(preOrchDir, "state.json"), st); err != nil {
		t.Fatal(err)
	}
	if err := writeProcessRecord(filepath.Join(preOrchDir, "supervisor.json"), os.Getpid()); err != nil {
		t.Fatal(err)
	}

	// Negative pre-upgrade items: unenrolled dead supervisor.json, corpse without supervisor.json, dormant ready orchestrator, and stopped worker.
	_ = createInterruptedWorkerFixture(t, "hold-unenrolled-dead-sup", start, true)
	corpseDir := createInterruptedWorkerFixture(t, "hold-corpse-no-sup", start, true)
	_ = os.Remove(filepath.Join(corpseDir, "supervisor.json"))
	stoppedDir := createInterruptedWorkerFixture(t, "hold-stopped-worker", start, true)
	_ = os.WriteFile(filepath.Join(stoppedDir, "stop"), []byte("stop"), 0600)
	dormantSpec := strings.Replace(orchestratorExample, "name: release-train", "name: hold-dormant-orch", 1)
	if _, err := ApplyOrchestrator(dormantSpec, false); err != nil {
		t.Fatal(err)
	}

	var workerLaunches, orchLaunches []string
	runLauncher = func(d, name string) error {
		workerLaunches = append(workerLaunches, name)
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}
	recoveryOrchestratorLauncher = func(name string) error {
		orchLaunches = append(orchLaunches, name)
		return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
	}

	// Place pre-start rollout hold before first sweep; live supervisors enroll even under hold, while unenrolled dead supervisors fail closed.
	if _, err := SetRecoveryHold(time.Hour, "rollout check", "adam"); err != nil {
		t.Fatal(err)
	}
	if err := sweepDiedRuns(context.Background(), start.Add(-time.Minute), func(context.Context, []string, Meta, Result) error { return nil }); err != nil {
		t.Fatal(err)
	}
	repEnroll, err := SweepRecovery(context.Background())
	if err != nil || repEnroll.Enrolled != 2 || repEnroll.Recovered != 0 {
		t.Fatalf("expected 2 live enrollments under rollout hold, got err=%v rep=%+v", err, repEnroll)
	}
	// Simulate hard interruption of both enrolled pre-upgrade items while still under hold.
	writeDeadSupervisorRecord(t, preWorkerDir, 991100)
	_, _ = updateRecoveryRecord(preWorkerDir, func(rec *RecoveryRecord, _ bool) bool {
		rec.Active.PID, rec.Active.Created = 991100, testDeadBootToken()
		return true
	})
	writeDeadSupervisorRecord(t, preOrchDir, 991101)
	_, _ = updateRecoveryRecord(preOrchDir, func(rec *RecoveryRecord, _ bool) bool {
		rec.Active.PID, rec.Active.Created = 991101, testDeadBootToken()
		return true
	})

	// Sweeps while held persist recovery.json (status="held") without launching or losing eligibility.
	for i := 0; i < 2; i++ {
		repHeld, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if repHeld.Recovered != 0 || repHeld.Deferred != 2 || len(workerLaunches) != 0 || len(orchLaunches) != 0 {
			t.Fatalf("held sweep #%d unexpected: rep=%+v workers=%v orchs=%v", i+1, repHeld, workerLaunches, orchLaunches)
		}
	}
	// SweepDiedRuns must hold off while pre-upgrade worker is held.
	diedNotices := 0
	if err := sweepDiedRuns(context.Background(), now, func(_ context.Context, _ []string, m Meta, _ Result) error {
		if m.Name == "hold-preupgrade-worker" {
			diedNotices++
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if diedNotices != 0 {
		t.Fatalf("SweepDiedRuns fired while pre-upgrade worker was held: %d", diedNotices)
	}

	// Also exercise operator disable -> enable toggle on the pre-upgrade worker before release.
	if _, err := ControlItemRecovery("hold-preupgrade-worker", true, false, "canary check"); err != nil {
		t.Fatal(err)
	}
	if _, err := ControlItemRecovery("hold-preupgrade-worker", false, false, ""); err != nil {
		t.Fatal(err)
	}

	// Release rollout hold: both pre-upgrade candidates MUST recover once, while negative items stay untouched.
	if err := ReleaseRecoveryHold(); err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Second)
	setNow(now)
	repRel, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if repRel.Recovered != 2 || strings.Join(workerLaunches, ",") != "hold-preupgrade-worker" || strings.Join(orchLaunches, ",") != "hold-preupgrade-orch" {
		t.Fatalf("expected held pre-upgrade worker and orchestrator to recover on release: rep=%+v workers=%v orchs=%v", repRel, workerLaunches, orchLaunches)
	}
	// Repeated sweep does not duplicate either recovery.
	repAfter, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if repAfter.Recovered != 0 || len(workerLaunches) != 1 || len(orchLaunches) != 1 {
		t.Fatalf("repeated sweep after hold release duplicated recovery: rep=%+v workers=%v orchs=%v", repAfter, workerLaunches, orchLaunches)
	}
	_ = preWorkerDir
}

func TestFailedLaunchHonorsBackoffDeadlineAndMaxAttemptsForWorkerAndOrchestrator(t *testing.T) {
	cfg := "cap = 6\n[recovery]\nenabled = true\nmax_attempts = 2\nbackoff = \"15s\"\nmax_backoff = \"1m\"\n"
	setNow, _ := setupRecoveryEnv(t, cfg)
	start := time.Date(2026, 12, 13, 17, 0, 0, 0, time.UTC)
	t0 := start.Add(5 * time.Minute)
	setNow(t0)

	// Cover both post-upgrade and enrolled-legacy workers and orchestrators.
	_ = createInterruptedWorkerFixture(t, "backoff-worker", start, false)
	backoffPreDir := createInterruptedWorkerFixture(t, "backoff-pre-worker", start, false)
	_, _ = updateRecoveryRecord(backoffPreDir, func(rec *RecoveryRecord, _ bool) bool {
		rec.Active.EnrolledLegacy = true
		return true
	})
	_ = createInterruptedOrchestratorFixture(t, "backoff-orch", start, 64101)

	workerCalls := map[string]int{}
	orchCalls := map[string]int{}
	runLauncher = func(_, name string) error {
		workerCalls[name]++
		return errors.New("launcher unavailable")
	}
	recoveryOrchestratorLauncher = func(name string) error {
		orchCalls[name]++
		return errors.New("launcher unavailable")
	}

	// Sweep 1 at t=0s: attempt 1 fails for each item (1 call each).
	rep1, err := SweepRecovery(context.Background())
	if err == nil || rep1.Failed != 3 || rep1.Recovered != 0 {
		t.Fatalf("t=0s expected 3 failed launches, got err=%v rep=%+v", err, rep1)
	}
	// Sweeps at t=1s, t=2s, and t=14s MUST honor NextAttemptAt (15s backoff): ZERO launcher calls!
	for _, dt := range []time.Duration{1 * time.Second, 2 * time.Second, 14 * time.Second} {
		setNow(t0.Add(dt))
		repWait, werr := SweepRecovery(context.Background())
		if werr != nil || repWait.Failed != 0 || repWait.Recovered != 0 || repWait.Deferred != 3 {
			t.Fatalf("t=+%v expected 3 backoff deferrals and 0 launch calls, got err=%v rep=%+v workerCalls=%v orchCalls=%v",
				dt, werr, repWait, workerCalls, orchCalls)
		}
	}
	if workerCalls["backoff-worker"] != 1 || workerCalls["backoff-pre-worker"] != 1 || orchCalls["backoff-orch"] != 1 {
		t.Fatalf("expected exactly 1 call per item inside 15s backoff window, got workers=%v orchs=%v", workerCalls, orchCalls)
	}

	// Sweep at t=15s: backoff deadline reached -> attempt 2 runs and fails (2nd call each, hitting max_attempts=2).
	setNow(t0.Add(15 * time.Second))
	rep2, err := SweepRecovery(context.Background())
	if err == nil || rep2.Failed != 3 || rep2.Recovered != 0 {
		t.Fatalf("t=15s expected 3 second-attempt failures, got err=%v rep=%+v", err, rep2)
	}
	if workerCalls["backoff-worker"] != 2 || workerCalls["backoff-pre-worker"] != 2 || orchCalls["backoff-orch"] != 2 {
		t.Fatalf("expected 2 calls per item at t=15s, got workers=%v orchs=%v", workerCalls, orchCalls)
	}

	// Sweep at t=16s transitions all 3 items to exhausted (2/2) with ZERO additional launch calls.
	setNow(t0.Add(16 * time.Second))
	repEx, eerr := SweepRecovery(context.Background())
	if eerr != nil || repEx.Exhausted != 3 || repEx.Failed != 0 || repEx.Recovered != 0 {
		t.Fatalf("t=+16s expected 3 exhausted items and 0 launches, got err=%v rep=%+v workers=%v orchs=%v",
			eerr, repEx, workerCalls, orchCalls)
	}
	// Further sweeps at t=60s preserve durable "exhausted" status in recovery.json and never launch again.
	setNow(t0.Add(60 * time.Second))
	repAfterEx, aerr := SweepRecovery(context.Background())
	if aerr != nil || repAfterEx.Failed != 0 || repAfterEx.Recovered != 0 {
		t.Fatalf("t=+60s expected 0 launches after exhaustion, got err=%v rep=%+v", aerr, repAfterEx)
	}
	for _, d := range []string{
		filepath.Join(Root(), "backoff-worker"),
		filepath.Join(Root(), "backoff-pre-worker"),
		OrchestratorDir("backoff-orch"),
	} {
		rec, ok := LoadRecoveryRecord(d)
		if !ok || rec.Status != "exhausted" || rec.Attempts != 2 {
			t.Fatalf("expected durable exhausted status (2/2) in %s, got %+v", filepath.Base(d), rec)
		}
	}
	if workerCalls["backoff-worker"] != 2 || workerCalls["backoff-pre-worker"] != 2 || orchCalls["backoff-orch"] != 2 {
		t.Fatalf("max_attempts=2 exceeded: workers=%v orchs=%v", workerCalls, orchCalls)
	}
}

func TestCrossBootHistoricalChildSignalOutsideShutdownWindowStaysTerminalForWorkerAndOrchestrator(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 8\n")
	setBoot("boot-old-1")
	tStart := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	tStaleFail := tStart.Add(5 * time.Minute) // 40m before reboot at 15:45!

	// 1. Stale worker child signal 40m before reboot with NO intervening sweep -> MUST NOT revive.
	setNow(tStaleFail)
	staleWorkerDir := createInterruptedWorkerFixture(t, "stale-child-worker", tStart, false)
	markRecoveryChildSignaled(staleWorkerDir, "run", "stale-child-worker", tStart, "1111111111111111", "terminated", "running", 0)
	finishRecoveryActive(staleWorkerDir)
	_ = os.Remove(filepath.Join(staleWorkerDir, "supervisor.json"))
	_ = WriteJSON(filepath.Join(staleWorkerDir, "result.json"), Result{
		Start:    tStart,
		End:      tStaleFail,
		ExitCode: 143,
		Branch:   "d/stale-child-worker",
		SpanID:   "1111111111111111",
	})

	// 2. Stale once-orchestrator AND loop-orchestrator child signal 40m before reboot with NO intervening sweep -> MUST NOT revive.
	onceSpec := strings.Replace(strings.Replace(orchestratorExample, "name: release-train", "name: stale-child-once-orch", 1), "mode: loop\nevery: 20m\n", "mode: once\n", 1)
	if _, err := ApplyOrchestrator(onceSpec, false); err != nil {
		t.Fatal(err)
	}
	staleOnceDir := OrchestratorDir("stale-child-once-orch")
	onceSt, _ := orchestratorState("stale-child-once-orch")
	onceSt.Start, onceSt.Rounds, onceSt.State, onceSt.Error = tStart, 1, "failed", "signal: terminated"
	_ = WriteJSON(filepath.Join(staleOnceDir, "state.json"), onceSt)
	writeDeadSupervisorRecord(t, staleOnceDir, 981001)
	recordRecoveryActive(staleOnceDir, "orch", "stale-child-once-orch", tStart, "", "running", 1)
	markRecoveryChildSignaled(staleOnceDir, "orch", "stale-child-once-orch", tStart, "", "terminated", "running", 1)
	finishRecoveryActive(staleOnceDir)
	_ = os.Remove(filepath.Join(staleOnceDir, "supervisor.json"))

	loopSpec := strings.Replace(orchestratorExample, "name: release-train", "name: stale-child-loop-orch", 1)
	if _, err := ApplyOrchestrator(loopSpec, false); err != nil {
		t.Fatal(err)
	}
	staleLoopDir := OrchestratorDir("stale-child-loop-orch")
	loopSt, _ := orchestratorState("stale-child-loop-orch")
	loopSt.Start, loopSt.Rounds, loopSt.State, loopSt.Error = tStart, 1, "failed", "signal: terminated"
	_ = WriteJSON(filepath.Join(staleLoopDir, "state.json"), loopSt)
	writeDeadSupervisorRecord(t, staleLoopDir, 981002)
	recordRecoveryActive(staleLoopDir, "orch", "stale-child-loop-orch", tStart, "", "running", 1)
	markRecoveryChildSignaled(staleLoopDir, "orch", "stale-child-loop-orch", tStart, "", "terminated", "running", 1)
	finishRecoveryActive(staleLoopDir)
	_ = os.Remove(filepath.Join(staleLoopDir, "supervisor.json"))

	// 3. Missing-timestamp child-signal record -> fails closed across reboot.
	noTsWorkerDir := createInterruptedWorkerFixture(t, "nots-child-worker", tStart, false)
	_ = os.Remove(filepath.Join(noTsWorkerDir, "supervisor.json"))
	_ = WriteJSON(filepath.Join(noTsWorkerDir, "result.json"), Result{Start: tStart, End: tStaleFail, ExitCode: 143, Branch: "d/nots-child-worker"})
	noTsRec := RecoveryRecord{
		Version: 1,
		Kind:    "run",
		Name:    "nots-child-worker",
		LastEnded: &RecoveryLease{
			BootID:        "boot-old-1",
			PID:           444,
			ChildSignaled: true,
			Signal:        "terminated",
		},
	}
	if err := saveRecoveryRecord(noTsWorkerDir, &noTsRec); err != nil {
		t.Fatal(err)
	}

	// 4. Positive contrast: worker and once-orchestrator whose child was signaled 30s right before reboot -> recovers once!
	tReboot := tStaleFail.Add(40 * time.Minute) // 15:45 (40m after stale failures)
	tShutdownRace := tReboot.Add(-30 * time.Second)
	setNow(tShutdownRace)

	freshWorkerDir := createInterruptedWorkerFixture(t, "fresh-child-worker", tReboot.Add(-5*time.Minute), false)
	writeDeadSupervisorRecord(t, freshWorkerDir, 981003)
	recordRecoveryActive(freshWorkerDir, "run", "fresh-child-worker", tReboot.Add(-5*time.Minute), "1111111111111111", "running", 0)
	markRecoveryChildSignaled(freshWorkerDir, "run", "fresh-child-worker", tReboot.Add(-5*time.Minute), "1111111111111111", "terminated", "running", 0)
	finishRecoveryActive(freshWorkerDir)
	_ = os.Remove(filepath.Join(freshWorkerDir, "supervisor.json"))
	_ = WriteJSON(filepath.Join(freshWorkerDir, "result.json"), Result{
		Start:    tReboot.Add(-5 * time.Minute),
		End:      tShutdownRace,
		ExitCode: 143,
		Branch:   "d/fresh-child-worker",
		SpanID:   "1111111111111111",
	})

	freshOnceSpec := strings.Replace(strings.Replace(orchestratorExample, "name: release-train", "name: fresh-child-once-orch", 1), "mode: loop\nevery: 20m\n", "mode: once\n", 1)
	if _, err := ApplyOrchestrator(freshOnceSpec, false); err != nil {
		t.Fatal(err)
	}
	freshOnceDir := OrchestratorDir("fresh-child-once-orch")
	fSt, _ := orchestratorState("fresh-child-once-orch")
	fSt.Start, fSt.Rounds, fSt.State, fSt.Error = tReboot.Add(-5*time.Minute), 1, "failed", "signal: terminated"
	_ = WriteJSON(filepath.Join(freshOnceDir, "state.json"), fSt)
	writeDeadSupervisorRecord(t, freshOnceDir, 981004)
	recordRecoveryActive(freshOnceDir, "orch", "fresh-child-once-orch", fSt.Start, "", "running", 1)
	markRecoveryChildSignaled(freshOnceDir, "orch", "fresh-child-once-orch", fSt.Start, "", "terminated", "running", 1)
	finishRecoveryActive(freshOnceDir)
	_ = os.Remove(filepath.Join(freshOnceDir, "supervisor.json"))

	// Unrelated reboot at tReboot (40m after stale failures, 30s after fresh shutdown race) with NO prior sweep!
	setBoot("boot-new-2")
	setNow(tReboot)

	var launchedWorkers, launchedOrchs []string
	runLauncher = func(d, name string) error {
		launchedWorkers = append(launchedWorkers, name)
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}
	recoveryOrchestratorLauncher = func(name string) error {
		launchedOrchs = append(launchedOrchs, name)
		return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
	}

	rep, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 2 || strings.Join(launchedWorkers, ",") != "fresh-child-worker" || strings.Join(launchedOrchs, ",") != "fresh-child-once-orch" {
		t.Fatalf("expected only fresh shutdown-window items to recover, got rep=%+v workers=%v orchs=%v", rep, launchedWorkers, launchedOrchs)
	}
}

func TestEnrolledLegacySIGTERMWorkerRecoversAcrossRebootWithoutReplayingOrdinaryStops(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 10\n")
	setBoot("boot-pre-move")
	tStart := time.Date(2026, 12, 13, 20, 0, 0, 0, time.UTC)
	setNow(tStart.Add(5 * time.Minute))

	enrollLiveLegacy := func(name string, timeoutMin int) string {
		dir := createInterruptedWorkerFixture(t, name, tStart, true)
		var m Meta
		_ = readJSON(filepath.Join(dir, "meta.json"), &m)
		m.Timeout = timeoutMin
		_ = WriteJSON(filepath.Join(dir, "meta.json"), m)
		if err := writeProcessRecord(filepath.Join(dir, "supervisor.json"), os.Getpid()); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	// Enroll live pre-upgrade workers on boot-pre-move.
	moveWorkerDir := enrollLiveLegacy("legacy-move-worker", 240)
	explicitStopDir := enrollLiveLegacy("legacy-explicit-stop", 240)
	haltedDir := enrollLiveLegacy("legacy-halted-stop", 240)
	emptySigDir := enrollLiveLegacy("legacy-empty-signal", 240)
	killedSigDir := enrollLiveLegacy("legacy-killed-signal", 240)

	repEnroll, err := SweepRecovery(context.Background())
	if err != nil || repEnroll.Enrolled != 5 || repEnroll.Recovered != 0 {
		t.Fatalf("expected 5 enrolled live legacy workers, got err=%v rep=%+v", err, repEnroll)
	}

	// Also add an un-enrolled historical stopped worker (no dir/stop, Stopped=true, Signal=terminated).
	unenrolledDir := createInterruptedWorkerFixture(t, "legacy-unenrolled-stopped", tStart, true)
	_ = os.Remove(filepath.Join(unenrolledDir, "supervisor.json"))

	// Simulate OS shutdown on boot-pre-move: old run.go writes Stopped=true, Signal="terminated", removes supervisor.json,
	// and does NOT call finishRecoveryActive.
	tShutdown := tStart.Add(10 * time.Minute)
	setNow(tShutdown)
	nextOldPID := 982001
	simulateOldExit := func(dir, name, sig string) {
		_ = os.Remove(filepath.Join(dir, "supervisor.json"))
		exitedPID := nextOldPID
		nextOldPID++
		_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, ok bool) bool {
			if !ok || rec.Active == nil {
				return false
			}
			rec.Active.PID = exitedPID
			rec.Active.Created = testDeadBootToken()
			return true
		})
		_ = WriteJSON(filepath.Join(dir, "result.json"), Result{
			Start:    tStart,
			End:      tShutdown,
			ExitCode: 143,
			Stopped:  true,
			Signal:   sig,
			Branch:   "d/" + name,
			SpanID:   "1111111111111111",
		})
	}
	simulateOldExit(moveWorkerDir, "legacy-move-worker", "terminated")
	simulateOldExit(explicitStopDir, "legacy-explicit-stop", "terminated")
	_ = os.WriteFile(filepath.Join(explicitStopDir, "stop"), nil, 0600)
	simulateOldExit(haltedDir, "legacy-halted-stop", "terminated")
	if _, err := steer.RunStore(Root(), "legacy-halted-stop").Enqueue("halt", "stop turn", "adam", steer.TurnBoundary, 0); err != nil {
		t.Fatal(err)
	}
	simulateOldExit(emptySigDir, "legacy-empty-signal", "")
	simulateOldExit(killedSigDir, "legacy-killed-signal", "killed")
	simulateOldExit(unenrolledDir, "legacy-unenrolled-stopped", "terminated")

	var launched []string
	runLauncher = func(d, name string) error {
		launched = append(launched, name)
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}

	// Same-boot sweep 2s after SIGTERM must NOT recover on the same boot, while preserving EnrolledLegacy within the shutdown window.
	setNow(tShutdown.Add(2 * time.Second))
	repSameBoot, err := SweepRecovery(context.Background())
	if err != nil || repSameBoot.Recovered != 0 || len(launched) != 0 {
		t.Fatalf("same-boot sweep must not recover stopped legacy worker: err=%v rep=%+v launched=%v", err, repSameBoot, launched)
	}

	// Host powers back on 90 minutes later after physical cluster move on a new kernel boot_id!
	setBoot("boot-post-move")
	setNow(tShutdown.Add(90 * time.Minute))
	repMove, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if repMove.Recovered != 1 || strings.Join(launched, ",") != "legacy-move-worker" {
		t.Fatalf("expected ONLY legacy-move-worker to recover across confirmed move reboot, got rep=%+v launched=%v", repMove, launched)
	}

	// Verify same-boot non-shutdown survival (>10m on old boot) retires an enrolled legacy SIGTERM worker so a later reboot never replays it.
	setBoot("boot-stay-up-1")
	tStart2 := tShutdown.Add(2 * time.Hour)
	setNow(tStart2)
	staleLegacyDir := createInterruptedWorkerFixture(t, "legacy-killed-midboot", tStart2, true)
	var m2 Meta
	_ = readJSON(filepath.Join(staleLegacyDir, "meta.json"), &m2)
	m2.Timeout = 240
	_ = WriteJSON(filepath.Join(staleLegacyDir, "meta.json"), m2)
	_ = writeProcessRecord(filepath.Join(staleLegacyDir, "supervisor.json"), os.Getpid())
	if _, err := SweepRecovery(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(staleLegacyDir, "supervisor.json"))
	_, _ = updateRecoveryRecord(staleLegacyDir, func(rec *RecoveryRecord, ok bool) bool {
		if !ok || rec.Active == nil {
			return false
		}
		rec.Active.PID = 982099
		rec.Active.Created = testDeadBootToken()
		return true
	})
	_ = WriteJSON(filepath.Join(staleLegacyDir, "result.json"), Result{
		Start:    tStart2,
		End:      tStart2.Add(time.Minute),
		ExitCode: 143,
		Stopped:  true,
		Signal:   "terminated",
		Branch:   "d/legacy-killed-midboot",
		SpanID:   "1111111111111111",
	})
	// Host keeps running and sweeping on boot-stay-up-1 for 25 minutes (>10m shutdown window), then reboots later.
	setNow(tStart2.Add(25 * time.Minute))
	if _, err := SweepRecovery(context.Background()); err != nil {
		t.Fatal(err)
	}
	setBoot("boot-stay-up-2")
	setNow(tStart2.Add(30 * time.Minute))
	repLaterReboot, err := SweepRecovery(context.Background())
	if err != nil || repLaterReboot.Recovered != 0 || len(launched) != 1 {
		t.Fatalf("mid-boot legacy SIGTERM retired after 25m on same boot must not revive on later reboot: err=%v rep=%+v launched=%v", err, repLaterReboot, launched)
	}
}

func TestCrossBootShutdownEvidencePinnedAcrossDelayedHoldReleaseAndClearedOnTerminalOrBootOrAttemptChange(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 16\n")
	setBoot("boot-old-hold-1")
	tStart := time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC)
	tStaleFail := tStart.Add(5 * time.Minute) // 40m before reboot at 15:45

	nextHoldPID := 983001
	makeChildSignalWorker := func(name string, attemptStart, exitAt time.Time, sig string, timeoutMin int) string {
		setNow(exitAt)
		dir := createInterruptedWorkerFixture(t, name, attemptStart, false)
		var m Meta
		_ = readJSON(filepath.Join(dir, "meta.json"), &m)
		m.Timeout = timeoutMin
		_ = WriteJSON(filepath.Join(dir, "meta.json"), m)
		writeDeadSupervisorRecord(t, dir, nextHoldPID)
		nextHoldPID++
		recordRecoveryActive(dir, "run", name, attemptStart, "1111111111111111", "running", 0)
		markRecoveryChildSignaled(dir, "run", name, attemptStart, "1111111111111111", sig, "running", 0)
		finishRecoveryActive(dir)
		_ = os.Remove(filepath.Join(dir, "supervisor.json"))
		_ = WriteJSON(filepath.Join(dir, "result.json"), Result{
			Start:    attemptStart,
			End:      exitAt,
			ExitCode: 143,
			Branch:   "d/" + name,
			SpanID:   "1111111111111111",
		})
		return dir
	}

	makeChildSignalOnceOrch := func(name string, attemptStart, exitAt time.Time, sig string) string {
		setNow(exitAt)
		onceSpec := strings.Replace(strings.Replace(orchestratorExample, "name: release-train", "name: "+name, 1), "mode: loop\nevery: 20m\n", "mode: once\n", 1)
		if _, err := ApplyOrchestrator(onceSpec, false); err != nil {
			t.Fatal(err)
		}
		dir := OrchestratorDir(name)
		st, _ := orchestratorState(name)
		st.Start, st.Rounds, st.State, st.Error = attemptStart, 1, "failed", "signal: "+sig
		_ = WriteJSON(filepath.Join(dir, "state.json"), st)
		writeDeadSupervisorRecord(t, dir, nextHoldPID)
		nextHoldPID++
		recordRecoveryActive(dir, "orch", name, attemptStart, "", "running", 1)
		markRecoveryChildSignaled(dir, "orch", name, attemptStart, "", sig, "running", 1)
		finishRecoveryActive(dir)
		_ = os.Remove(filepath.Join(dir, "supervisor.json"))
		return dir
	}

	// 1. Stale controls (40m before reboot with NO intervening sweep on boot-old-hold-1).
	staleWorkerDir := makeChildSignalWorker("delayed-stale-worker", tStart, tStaleFail, "terminated", 180)
	staleOrchDir := makeChildSignalOnceOrch("delayed-stale-orch", tStart, tStaleFail, "terminated")

	// 2. Fresh OS-shutdown child-signal candidates (30s before reboot on boot-old-hold-1).
	tReboot := tStaleFail.Add(40 * time.Minute) // 15:45:00
	tShutdownRace := tReboot.Add(-30 * time.Second)
	freshStart := tReboot.Add(-5 * time.Minute)

	freshWorkerDir := makeChildSignalWorker("delayed-fresh-worker", freshStart, tShutdownRace, "terminated", 120)
	freshOrchDir := makeChildSignalOnceOrch("delayed-fresh-orch", freshStart, tShutdownRace, "terminated")

	// 3. Held candidates that later receive explicit terminal actions, attempt changes, or a later unrelated reboot.
	stoppedWorkerDir := makeChildSignalWorker("delayed-stopped-worker", freshStart, tShutdownRace, "terminated", 120)
	closedWorkerDir := makeChildSignalWorker("delayed-closed-worker", freshStart, tShutdownRace, "terminated", 120)
	attemptChangedWorkerDir := makeChildSignalWorker("delayed-attempt-worker", freshStart, tShutdownRace, "terminated", 120)
	laterBootWorkerDir := makeChildSignalWorker("delayed-laterboot-worker", freshStart, tShutdownRace, "terminated", 180)

	stoppedOrchDir := makeChildSignalOnceOrch("delayed-stopped-orch", freshStart, tShutdownRace, "terminated")
	retiredOrchDir := makeChildSignalOnceOrch("delayed-retired-orch", freshStart, tShutdownRace, "terminated")
	attemptChangedOrchDir := makeChildSignalOnceOrch("delayed-attempt-orch", freshStart, tShutdownRace, "terminated")
	laterBootOrchDir := makeChildSignalOnceOrch("delayed-laterboot-orch", freshStart, tShutdownRace, "terminated")

	var launchedWorkers, launchedOrchs []string
	runLauncher = func(d, name string) error {
		launchedWorkers = append(launchedWorkers, name)
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}
	recoveryOrchestratorLauncher = func(name string) error {
		launchedOrchs = append(launchedOrchs, name)
		return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
	}

	// Reboot onto boot-new-hold-2 with a 1-hour pre-start rollout hold active.
	setBoot("boot-new-hold-2")
	setNow(tReboot)
	if _, err := SetRecoveryHold(time.Hour, "rollout check", "adam"); err != nil {
		t.Fatal(err)
	}

	// Sweep 1 at tReboot (+30s after child exit): pins fresh items to boot-new-hold-2 while holding them,
	// and immediately skips/clears stale 40m-old controls.
	rep1, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep1.Recovered != 0 || len(launchedWorkers) != 0 || len(launchedOrchs) != 0 || rep1.Deferred != 10 {
		t.Fatalf("sweep 1 under hold expected 10 held items and 0 launches, got rep=%+v workers=%v orchs=%v", rep1, launchedWorkers, launchedOrchs)
	}
	for _, d := range []string{staleWorkerDir, staleOrchDir} {
		rec, ok := LoadRecoveryRecord(d)
		if !ok || rec.Status != "skipped" || rec.LastEnded != nil {
			t.Fatalf("expected stale control %s to be skipped and cleared on sweep 1, got %+v", filepath.Base(d), rec)
		}
	}
	for _, d := range []string{freshWorkerDir, freshOrchDir} {
		rec, ok := LoadRecoveryRecord(d)
		if !ok || rec.Status != "held" || rec.LastEnded == nil || rec.LastEnded.AcceptedBootID != "boot-new-hold-2" {
			t.Fatalf("expected fresh candidate %s to be held with AcceptedBootID=boot-new-hold-2, got %+v", filepath.Base(d), rec)
		}
	}

	// Multiple sweeps while still held PAST the 10-minute window (at +15m and +30m) + dry-run preview:
	// pinned candidates MUST remain held and MUST NOT expire!
	for _, dt := range []time.Duration{15 * time.Minute, 30 * time.Minute} {
		setNow(tReboot.Add(dt))
		prev, perr := PreviewRecovery(context.Background())
		if perr != nil || prev.Recovered != 0 || prev.Deferred != 10 {
			t.Fatalf("dry-run at +%v lost held candidates: err=%v prev=%+v", dt, perr, prev)
		}
		repHeld, herr := SweepRecovery(context.Background())
		if herr != nil || repHeld.Recovered != 0 || repHeld.Deferred != 10 || len(launchedWorkers) != 0 || len(launchedOrchs) != 0 {
			t.Fatalf("held sweep at +%v lost held candidates: err=%v rep=%+v", dt, herr, repHeld)
		}
	}

	// While held at +35m, apply explicit terminal actions, attempt changes, and per-item disablement:
	setNow(tReboot.Add(35 * time.Minute))
	if _, err := Handle(Request{Action: "stop", Name: "delayed-stopped-worker"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Handle(Request{Action: "close", Name: "delayed-closed-worker", Note: "handled manually"}); err != nil {
		t.Fatal(err)
	}
	if err := OrchestratorControl("delayed-stopped-orch", "stop", ""); err != nil {
		t.Fatal(err)
	}
	if err := OrchestratorControl("delayed-retired-orch", "retire", "macbook/foh-2"); err != nil {
		t.Fatal(err)
	}
	// Verify explicit terminal actions cleared pinned LastEnded immediately.
	for _, d := range []string{stoppedWorkerDir, closedWorkerDir, stoppedOrchDir, retiredOrchDir} {
		rec, ok := LoadRecoveryRecord(d)
		if !ok || rec.LastEnded != nil || rec.Active != nil {
			t.Fatalf("explicit terminal action on %s did not clear pinned recovery evidence: %+v", filepath.Base(d), rec)
		}
	}

	// Simulate attempt changes on attemptChangedWorkerDir (new span/start) and attemptChangedOrchDir (new round 2 failure).
	newAttemptTime := tReboot.Add(35 * time.Minute)
	var awMeta Meta
	_ = readJSON(filepath.Join(attemptChangedWorkerDir, "meta.json"), &awMeta)
	awMeta.Start = newAttemptTime
	awMeta.SpanID = "9999999999999999"
	_ = WriteJSON(filepath.Join(attemptChangedWorkerDir, "meta.json"), awMeta)
	_ = WriteJSON(filepath.Join(attemptChangedWorkerDir, "result.json"), Result{
		Start:    newAttemptTime,
		End:      newAttemptTime.Add(time.Minute),
		ExitCode: 1,
		Branch:   "d/delayed-attempt-worker",
		SpanID:   "9999999999999999",
	})
	aoSt, _ := orchestratorState("delayed-attempt-orch")
	aoSt.Rounds = 2
	aoSt.State = "failed"
	aoSt.Error = "ordinary round 2 failure"
	_ = WriteJSON(filepath.Join(attemptChangedOrchDir, "state.json"), aoSt)

	// Disable laterBoot items on boot-new-hold-2 so they remain unrecovered on boot-new-hold-2 and test boot pinning on boot-3.
	if _, err := ControlItemRecovery("delayed-laterboot-worker", true, false, "keep disabled on boot 2"); err != nil {
		t.Fatal(err)
	}
	if _, err := ControlItemRecovery("o-delayed-laterboot-orch", true, false, "keep disabled on boot 2"); err != nil {
		t.Fatal(err)
	}

	// Release hold 45 minutes after reboot (within 1h hold and original 120m budget, well past 10m window!).
	setNow(tReboot.Add(45 * time.Minute))
	if err := ReleaseRecoveryHold(); err != nil {
		t.Fatal(err)
	}
	previewAfterRelease, err := PreviewRecovery(context.Background())
	if err != nil || previewAfterRelease.Recovered != 2 {
		t.Fatalf("dry-run after delayed hold release expected 2 recoveries, got err=%v rep=%+v", err, previewAfterRelease)
	}
	repRelease, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if repRelease.Recovered != 2 ||
		strings.Join(launchedWorkers, ",") != "delayed-fresh-worker" ||
		strings.Join(launchedOrchs, ",") != "delayed-fresh-orch" {
		t.Fatalf("expected ONLY delayed-fresh-worker and delayed-fresh-orch to launch once after 45m hold release, got rep=%+v workers=%v orchs=%v",
			repRelease, launchedWorkers, launchedOrchs)
	}

	// Repeated sweep on boot-new-hold-2 does not duplicate launches.
	setNow(tReboot.Add(46 * time.Minute))
	repRepeat, err := SweepRecovery(context.Background())
	if err != nil || repRepeat.Recovered != 0 || len(launchedWorkers) != 1 || len(launchedOrchs) != 1 {
		t.Fatalf("repeated sweep duplicated launch: err=%v rep=%+v workers=%v orchs=%v", err, repRepeat, launchedWorkers, launchedOrchs)
	}

	// Reboot onto a THIRD boot ("boot-unrelated-3") 30 minutes later and re-enable the items that were pinned to boot-new-hold-2:
	// Because accepted evidence is pinned strictly to boot-new-hold-2, they MUST NOT revive on boot-unrelated-3!
	setBoot("boot-unrelated-3")
	setNow(tReboot.Add(75 * time.Minute))
	if _, err := ControlItemRecovery("delayed-laterboot-worker", false, false, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := ControlItemRecovery("o-delayed-laterboot-orch", false, false, ""); err != nil {
		t.Fatal(err)
	}
	repBoot3, err := SweepRecovery(context.Background())
	if err != nil || repBoot3.Recovered != 0 || len(launchedWorkers) != 1 || len(launchedOrchs) != 1 {
		t.Fatalf("evidence pinned to boot-new-hold-2 leaked onto boot-unrelated-3: err=%v rep=%+v workers=%v orchs=%v",
			err, repBoot3, launchedWorkers, launchedOrchs)
	}
	for _, d := range []string{laterBootWorkerDir, laterBootOrchDir} {
		rec, ok := LoadRecoveryRecord(d)
		if !ok || rec.Status != "skipped" || rec.LastEnded != nil {
			t.Fatalf("expected %s to be skipped and cleared on boot-unrelated-3, got %+v", filepath.Base(d), rec)
		}
	}
}

func TestOperatorSIGINTNeverTreatedAsOSShutdownAcrossLegacyAndCrossBootPaths(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 12\n")
	setBoot("boot-sigint-1")
	tStart := time.Date(2026, 12, 13, 19, 0, 0, 0, time.UTC)
	setNow(tStart.Add(2 * time.Minute))

	enrollLiveLegacy := func(name string) string {
		dir := createInterruptedWorkerFixture(t, name, tStart, true)
		var m Meta
		_ = readJSON(filepath.Join(dir, "meta.json"), &m)
		m.Timeout = 240
		_ = WriteJSON(filepath.Join(dir, "meta.json"), m)
		if err := writeProcessRecord(filepath.Join(dir, "supervisor.json"), os.Getpid()); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	// Enroll live legacy workers on boot-sigint-1.
	sigintSweptDir := enrollLiveLegacy("legacy-sigint-swept")
	sigintUnsweptDir := enrollLiveLegacy("legacy-sigint-unswept")
	sigtermPositiveDir := enrollLiveLegacy("legacy-sigterm-positive")
	sighupPositiveDir := enrollLiveLegacy("legacy-sighup-positive")

	repEnroll, err := SweepRecovery(context.Background())
	if err != nil || repEnroll.Enrolled != 4 {
		t.Fatalf("expected 4 enrolled live legacy workers, got err=%v rep=%+v", err, repEnroll)
	}

	// Operator interrupts legacy-sigint-swept with SIGINT (Stopped=true, Signal=interrupt, no stop file).
	tInterrupt := tStart.Add(5 * time.Minute)
	setNow(tInterrupt)
	nextExitedPID := 994401
	writeLegacyExit := func(dir, name, sig string, exitAt time.Time) {
		_ = os.Remove(filepath.Join(dir, "supervisor.json"))
		exitedPID := nextExitedPID
		nextExitedPID++
		_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, ok bool) bool {
			if !ok || rec.Active == nil {
				return false
			}
			rec.Active.PID = exitedPID
			rec.Active.Created = testDeadBootToken()
			return true
		})
		_ = WriteJSON(filepath.Join(dir, "result.json"), Result{
			Start:    tStart,
			End:      exitAt,
			ExitCode: 130,
			Stopped:  true,
			Signal:   sig,
			Branch:   "d/" + name,
			SpanID:   "1111111111111111",
		})
	}
	writeLegacyExit(sigintSweptDir, "legacy-sigint-swept", "interrupt", tInterrupt)

	var launchedWorkers, launchedOrchs []string
	runLauncher = func(d, name string) error {
		launchedWorkers = append(launchedWorkers, name)
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}
	recoveryOrchestratorLauncher = func(name string) error {
		launchedOrchs = append(launchedOrchs, name)
		return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
	}

	// Same-boot sweep 2s after SIGINT skips it AND immediately clears Active lease.
	setNow(tInterrupt.Add(2 * time.Second))
	repSame, err := SweepRecovery(context.Background())
	if err != nil || repSame.Recovered != 0 || len(launchedWorkers) != 0 {
		t.Fatalf("same-boot sweep after SIGINT must not launch: err=%v rep=%+v launched=%v", err, repSame, launchedWorkers)
	}
	if rec, ok := LoadRecoveryRecord(sigintSweptDir); !ok || rec.Active != nil || rec.Status != "skipped" {
		t.Fatalf("expected legacy-sigint-swept Active lease to be cleared immediately on SIGINT skip, got %+v", rec)
	}

	// Now legacy-sigint-unswept ALSO receives SIGINT right before reboot with NO same-boot sweep,
	// alongside cross-boot child-signal worker/orchestrator with Signal="interrupt",
	// plus positive legacy SIGTERM/SIGHUP workers.
	tShutdown := tInterrupt.Add(3 * time.Minute)
	setNow(tShutdown)
	writeLegacyExit(sigintUnsweptDir, "legacy-sigint-unswept", "interrupt", tShutdown)
	writeLegacyExit(sigtermPositiveDir, "legacy-sigterm-positive", "terminated", tShutdown)
	writeLegacyExit(sighupPositiveDir, "legacy-sighup-positive", "hangup", tShutdown)

	childSigintWorkerDir := createInterruptedWorkerFixture(t, "child-sigint-worker", tStart, false)
	_ = os.Remove(filepath.Join(childSigintWorkerDir, "supervisor.json"))
	recordRecoveryActive(childSigintWorkerDir, "run", "child-sigint-worker", tStart, "1111111111111111", "running", 0)
	markRecoveryChildSignaled(childSigintWorkerDir, "run", "child-sigint-worker", tStart, "1111111111111111", "interrupt", "running", 0)
	finishRecoveryActive(childSigintWorkerDir)
	_ = WriteJSON(filepath.Join(childSigintWorkerDir, "result.json"), Result{
		Start:    tStart,
		End:      tShutdown,
		ExitCode: 130,
		Branch:   "d/child-sigint-worker",
		SpanID:   "1111111111111111",
	})

	onceSpec := strings.Replace(strings.Replace(orchestratorExample, "name: release-train", "name: child-sigint-orch", 1), "mode: loop\nevery: 20m\n", "mode: once\n", 1)
	if _, err := ApplyOrchestrator(onceSpec, false); err != nil {
		t.Fatal(err)
	}
	childSigintOrchDir := OrchestratorDir("child-sigint-orch")
	oSt, _ := orchestratorState("child-sigint-orch")
	oSt.Start, oSt.Rounds, oSt.State, oSt.Error = tStart, 1, "failed", "signal: interrupt"
	_ = WriteJSON(filepath.Join(childSigintOrchDir, "state.json"), oSt)
	recordRecoveryActive(childSigintOrchDir, "orch", "child-sigint-orch", tStart, "", "running", 1)
	markRecoveryChildSignaled(childSigintOrchDir, "orch", "child-sigint-orch", tStart, "", "interrupt", "running", 1)
	finishRecoveryActive(childSigintOrchDir)

	// Reboot 90 minutes later onto boot-sigint-2 (also test under a 20m hold then release!).
	setBoot("boot-sigint-2")
	setNow(tShutdown.Add(90 * time.Minute))
	if _, err := SetRecoveryHold(time.Hour, "post-move check", "adam"); err != nil {
		t.Fatal(err)
	}
	if _, err := SweepRecovery(context.Background()); err != nil {
		t.Fatal(err)
	}
	setNow(tShutdown.Add(110 * time.Minute))
	if err := ReleaseRecoveryHold(); err != nil {
		t.Fatal(err)
	}
	repReboot, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if repReboot.Recovered != 2 ||
		strings.Join(launchedWorkers, ",") != "legacy-sighup-positive,legacy-sigterm-positive" ||
		len(launchedOrchs) != 0 {
		t.Fatalf("expected ONLY legacy SIGTERM/SIGHUP workers to recover and ZERO SIGINT items, got rep=%+v workers=%v orchs=%v",
			repReboot, launchedWorkers, launchedOrchs)
	}
}

func TestFallbackCompletionAndTerminalDominanceNeverReplayAcrossRebootForWorkerAndOrchestrator(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 20\n")
	setBoot("boot-dom-1")
	tStart := time.Date(2026, 12, 13, 21, 0, 0, 0, time.UTC)
	tExit := tStart.Add(2 * time.Minute)
	setNow(tExit)

	// 1. Exact TestReviewFallbackCompletion scenario: primary child terminated by SIGTERM
	// (recording ChildSignaled), followed by a succeeding fallback and final ExitCode == 0
	// (even without status.md "done" written).
	fbSuccessWorkerDir := createInterruptedWorkerFixture(t, "fb-success-worker", tStart, false)
	writeDeadSupervisorRecord(t, fbSuccessWorkerDir, 984001)
	recordRecoveryActive(fbSuccessWorkerDir, "run", "fb-success-worker", tStart, "1111111111111111", "running", 0)
	markRecoveryChildSignaled(fbSuccessWorkerDir, "run", "fb-success-worker", tStart, "1111111111111111", "terminated", "running", 0)
	finishRecoveryActive(fbSuccessWorkerDir)
	_ = os.Remove(filepath.Join(fbSuccessWorkerDir, "supervisor.json"))
	_ = WriteJSON(filepath.Join(fbSuccessWorkerDir, "result.json"), Result{
		Start:    tStart,
		End:      tExit,
		ExitCode: 0,
		Branch:   "d/fb-success-worker",
		SpanID:   "1111111111111111",
		Attempts: []HarnessAttempt{
			{FallbackTarget: FallbackTarget{Harness: "codex", Model: "gpt-5.4"}, Status: "failed", Error: "exit 143"},
			{FallbackTarget: FallbackTarget{Harness: "claude", Model: "sonnet"}, Status: "succeeded"},
		},
	})

	// 2. Active-interrupted / dead-supervisor worker whose final result.json still completed with ExitCode == 0.
	activeCompletedWorkerDir := createInterruptedWorkerFixture(t, "active-completed-worker", tStart, false)
	markRecoveryInterrupted(activeCompletedWorkerDir, "run", "active-completed-worker", tStart, "1111111111111111", "terminated", "running", 0)
	_ = WriteJSON(filepath.Join(activeCompletedWorkerDir, "result.json"), Result{
		Start:    tStart,
		End:      tExit,
		ExitCode: 0,
		Branch:   "d/active-completed-worker",
		SpanID:   "1111111111111111",
	})

	// 3. Validator run (Parent != "") with cross-boot child signal AND completed Verdict/ExitCode == 0.
	valCompletedDir := createInterruptedWorkerFixture(t, "validator-completed-worker", tStart, false)
	var valMeta Meta
	_ = readJSON(filepath.Join(valCompletedDir, "meta.json"), &valMeta)
	valMeta.Parent = "impl-parent"
	_ = WriteJSON(filepath.Join(valCompletedDir, "meta.json"), valMeta)
	writeDeadSupervisorRecord(t, valCompletedDir, 984002)
	recordRecoveryActive(valCompletedDir, "run", "validator-completed-worker", tStart, "1111111111111111", "running", 0)
	markRecoveryChildSignaled(valCompletedDir, "run", "validator-completed-worker", tStart, "1111111111111111", "terminated", "running", 0)
	finishRecoveryActive(valCompletedDir)
	_ = os.Remove(filepath.Join(valCompletedDir, "supervisor.json"))
	_ = WriteJSON(filepath.Join(valCompletedDir, "result.json"), Result{
		Start:    tStart,
		End:      tExit,
		ExitCode: 0,
		Branch:   "d/validator-completed-worker",
		SpanID:   "1111111111111111",
		Verdict:  &Verdict{Verdict: "pass"},
	})

	// 4. Worker terminal states (closed, halted, timeout, blocked, needs-decision, status done) paired with cross-boot child signal.
	nextDomPID := 984010
	for _, tc := range []struct {
		name   string
		mutate func(dir string, r *Result)
	}{
		{"dom-closed-worker", func(_ string, r *Result) { r.ClosedAt = tExit; r.ClosedBy = "adam" }},
		{"dom-halted-worker", func(_ string, r *Result) { r.Halted = true }},
		{"dom-timeout-worker", func(_ string, r *Result) { r.Timeout = true }},
		{"dom-blocked-worker", func(_ string, r *Result) { r.Outcome = OutcomeBlocked }},
		{"dom-decision-worker", func(_ string, r *Result) { r.Outcome = OutcomeNeedsDecision }},
		{"dom-statusdone-worker", func(dir string, _ *Result) {
			_ = os.WriteFile(filepath.Join(dir, "status.md"), []byte("done\n"), 0600)
		}},
	} {
		d := createInterruptedWorkerFixture(t, tc.name, tStart, false)
		writeDeadSupervisorRecord(t, d, nextDomPID)
		nextDomPID++
		recordRecoveryActive(d, "run", tc.name, tStart, "1111111111111111", "running", 0)
		markRecoveryChildSignaled(d, "run", tc.name, tStart, "1111111111111111", "terminated", "running", 0)
		finishRecoveryActive(d)
		_ = os.Remove(filepath.Join(d, "supervisor.json"))
		res := Result{Start: tStart, End: tExit, ExitCode: 143, Branch: "d/" + tc.name, SpanID: "1111111111111111"}
		tc.mutate(d, &res)
		_ = WriteJSON(filepath.Join(d, "result.json"), res)
	}

	// 5. Orchestrator runOrchestratorCandidates fallback: primary fails while fallback succeeds, AND primary fails with
	// signal while fallback fails with ordinary non-signal error -> neither leaves LastEnded child-signal evidence.
	makeOnceOrchWithFallback := func(name string) (OrchestratorSpec, string) {
		specText := strings.Replace(strings.Replace(orchestratorExample, "name: release-train", "name: "+name, 1),
			"mode: loop\nevery: 20m\n",
			"mode: once\nfallbacks:\n  - harness: codex\n    model: gpt-5.4\n", 1)
		s, err := ApplyOrchestrator(specText, false)
		if err != nil {
			t.Fatal(err)
		}
		return s, OrchestratorDir(name)
	}

	fbOrchSpec, fbOrchDir := makeOnceOrchWithFallback("fb-success-orch")
	fbOrchSt, _ := orchestratorState("fb-success-orch")
	fbOrchSt.Start = tStart
	recordRecoveryActive(fbOrchDir, "orch", "fb-success-orch", tStart, "", "running", 1)
	// Simulate pre-existing ChildSignaled from primary attempt before fallback succeeds.
	markRecoveryChildSignaled(fbOrchDir, "orch", "fb-success-orch", tStart, "", "terminated", "running", 1)
	callIdx := 0
	fbDriver := OrchestratorDriver{
		Now:    func() time.Time { return tExit },
		Gather: func(context.Context, OrchestratorSpec) ([]OrchestratorEvidence, error) { return nil, nil },
		Notify: func(context.Context, OrchestratorNotice) error { return nil },
		Session: func(_ context.Context, _ OrchestratorSpec, roundDir string, _ OrchestratorPacket) error {
			callIdx++
			if callIdx == 1 {
				return errors.New("primary failed before fallback")
			}
			return os.WriteFile(filepath.Join(roundDir, "checkpoint.md"), []byte("Fallback round succeeded.\n"), 0600)
		},
	}
	if err := RunOrchestratorRound(context.Background(), fbOrchSpec, &fbOrchSt, fbDriver); err != nil {
		t.Fatal(err)
	}
	fbOrchSt.State = "complete"
	_ = WriteJSON(filepath.Join(fbOrchDir, "state.json"), fbOrchSt)
	finishRecoveryActive(fbOrchDir)
	if rec, ok := LoadRecoveryRecord(fbOrchDir); ok && rec.LastEnded != nil {
		t.Fatalf("orchestrator fallback success must clear ChildSignaled/LastEnded: %+v", rec)
	}

	// Also test fixture-level orchestrator terminal dominance (complete, waiting once-round finished, attempts succeeded, stopped, handed-off)
	// even if LastEnded.ChildSignaled is present on disk.
	for _, otc := range []struct {
		name   string
		mutate func(dir string, st *OrchestratorState)
	}{
		{"dom-complete-orch", func(_ string, st *OrchestratorState) { st.State = "complete"; st.Rounds = 1 }},
		{"dom-waiting-once-orch", func(_ string, st *OrchestratorState) { st.State = "waiting"; st.Rounds = 1; st.Deferred = "" }},
		{"dom-attempts-succeeded-orch", func(_ string, st *OrchestratorState) {
			st.State = "failed"
			st.Rounds = 1
			st.Attempts = []HarnessAttempt{
				{FallbackTarget: FallbackTarget{Harness: "claude"}, Status: "failed", Error: "signal: terminated"},
				{FallbackTarget: FallbackTarget{Harness: "codex"}, Status: "succeeded"},
			}
		}},
		{"dom-stopped-orch", func(_ string, st *OrchestratorState) { st.State = "stopped"; st.Rounds = 1 }},
		{"dom-handedoff-orch", func(_ string, st *OrchestratorState) { st.State = "handed-off"; st.Rounds = 1 }},
	} {
		_, d := makeOnceOrchWithFallback(otc.name)
		st, _ := orchestratorState(otc.name)
		st.Start = tStart
		otc.mutate(d, &st)
		_ = WriteJSON(filepath.Join(d, "state.json"), st)
		writeDeadSupervisorRecord(t, d, nextDomPID)
		nextDomPID++
		recordRecoveryActive(d, "orch", otc.name, tStart, "", "running", 1)
		markRecoveryChildSignaled(d, "orch", otc.name, tStart, "", "terminated", "running", 1)
		finishRecoveryActive(d)
		_ = os.Remove(filepath.Join(d, "supervisor.json"))
	}

	// 6. Positive contrast: genuinely unfinished worker and once-orchestrator whose final attempt died by OS-shutdown child SIGTERM.
	posWorkerDir := createInterruptedWorkerFixture(t, "dom-positive-worker", tStart, false)
	writeDeadSupervisorRecord(t, posWorkerDir, 984091)
	recordRecoveryActive(posWorkerDir, "run", "dom-positive-worker", tStart, "1111111111111111", "running", 0)
	markRecoveryChildSignaled(posWorkerDir, "run", "dom-positive-worker", tStart, "1111111111111111", "terminated", "running", 0)
	finishRecoveryActive(posWorkerDir)
	_ = os.Remove(filepath.Join(posWorkerDir, "supervisor.json"))
	_ = WriteJSON(filepath.Join(posWorkerDir, "result.json"), Result{
		Start:    tStart,
		End:      tExit,
		ExitCode: 143,
		Branch:   "d/dom-positive-worker",
		SpanID:   "1111111111111111",
	})

	_, posOrchDir := makeOnceOrchWithFallback("dom-positive-orch")
	posOrchSt, _ := orchestratorState("dom-positive-orch")
	posOrchSt.Start, posOrchSt.Rounds, posOrchSt.State, posOrchSt.Error = tStart, 1, "failed", "signal: terminated"
	_ = WriteJSON(filepath.Join(posOrchDir, "state.json"), posOrchSt)
	writeDeadSupervisorRecord(t, posOrchDir, 984092)
	recordRecoveryActive(posOrchDir, "orch", "dom-positive-orch", tStart, "", "running", 1)
	markRecoveryChildSignaled(posOrchDir, "orch", "dom-positive-orch", tStart, "", "terminated", "running", 1)
	finishRecoveryActive(posOrchDir)
	_ = os.Remove(filepath.Join(posOrchDir, "supervisor.json"))

	// Simulate reboot 1 minute later onto boot-dom-2.
	setBoot("boot-dom-2")
	setNow(tExit.Add(time.Minute))

	var launchedWorkers, launchedOrchs []string
	runLauncher = func(d, name string) error {
		launchedWorkers = append(launchedWorkers, name)
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}
	recoveryOrchestratorLauncher = func(name string) error {
		launchedOrchs = append(launchedOrchs, name)
		return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
	}

	rep, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 2 ||
		strings.Join(launchedWorkers, ",") != "dom-positive-worker" ||
		strings.Join(launchedOrchs, ",") != "dom-positive-orch" {
		t.Fatalf("expected ONLY genuinely interrupted positive items to launch across reboot, got rep=%+v workers=%v orchs=%v",
			rep, launchedWorkers, launchedOrchs)
	}

	// Repeated sweep launches nothing.
	setNow(tExit.Add(2 * time.Minute))
	rep2, err := SweepRecovery(context.Background())
	if err != nil || rep2.Recovered != 0 || len(launchedWorkers) != 1 || len(launchedOrchs) != 1 {
		t.Fatalf("repeated sweep duplicated launches: err=%v rep=%+v workers=%v orchs=%v", err, rep2, launchedWorkers, launchedOrchs)
	}
}

func TestMalformedMissingLiveUnknownAndStaleAttemptEvidenceRefusedForWorkerAndOrchestrator(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 20\n")
	setBoot("boot-mal-1")
	tStart := time.Date(2026, 12, 13, 21, 10, 0, 0, time.UTC)
	now := tStart.Add(3 * time.Minute)
	setNow(now)

	// 1. Exact TestReviewMalformedSupervisor + malformed variants on pre-upgrade workers & orchestrators (no lease, no result.json).
	for i, badSup := range []string{
		"{",
		"{}",
		"null",
		`{"pid":0,"created":"tok"}`,
		`{"pid":-5,"created":"tok"}`,
		`{"pid":424242}`,
		`{"pid":424242,"created":""}`,
		`{"pid":424242,"created":null}`,
		`{"pid":424242,"created":"tok"} trailing`,
	} {
		wName := "mal-pre-sup-worker-" + itoaTest(i)
		wDir := createInterruptedWorkerFixture(t, wName, tStart, true)
		_ = os.Remove(filepath.Join(wDir, "result.json"))
		if err := os.WriteFile(filepath.Join(wDir, "supervisor.json"), []byte(badSup), 0600); err != nil {
			t.Fatal(err)
		}

		oName := "mal-pre-sup-orch-" + itoaTest(i)
		specText := strings.Replace(orchestratorExample, "name: release-train", "name: "+oName, 1)
		if _, err := ApplyOrchestrator(specText, false); err != nil {
			t.Fatal(err)
		}
		oDir := OrchestratorDir(oName)
		oSt, _ := orchestratorState(oName)
		oSt.Start, oSt.Rounds, oSt.State = tStart, 1, "running"
		_ = WriteJSON(filepath.Join(oDir, "state.json"), oSt)
		if err := os.WriteFile(filepath.Join(oDir, "supervisor.json"), []byte(badSup), 0600); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Post-upgrade items WITH valid Active lease AND malformed process records (live-unknown: supervisor.json, harness.json, admission.json).
	malLiveSupWorker := createInterruptedWorkerFixture(t, "mal-leased-sup-worker", tStart, false)
	_ = os.WriteFile(filepath.Join(malLiveSupWorker, "supervisor.json"), []byte("{"), 0600)

	malLiveHarWorker := createInterruptedWorkerFixture(t, "mal-leased-har-worker", tStart, false)
	_ = os.WriteFile(filepath.Join(malLiveHarWorker, "harness.json"), []byte("{"), 0600)

	malLiveAdmWorker := createInterruptedWorkerFixture(t, "mal-leased-adm-worker", tStart, false)
	_ = os.WriteFile(filepath.Join(malLiveAdmWorker, "admission.json"), []byte("{"), 0600)

	malLiveSupOrch := createInterruptedOrchestratorFixture(t, "mal-leased-sup-orch", tStart, 61001)
	_ = os.WriteFile(filepath.Join(malLiveSupOrch, "supervisor.json"), []byte("{"), 0600)

	malLiveHarOrch := createInterruptedOrchestratorFixture(t, "mal-leased-har-orch", tStart, 61002)
	_ = os.WriteFile(filepath.Join(malLiveHarOrch, "harness.json"), []byte("{"), 0600)

	// 3. Malformed recovery.json, result.json, meta.json, state.json, schedule.json, until-met.json, swarm.json, climb.json.
	malRecWorker := createInterruptedWorkerFixture(t, "mal-rec-worker", tStart, true)
	_ = os.WriteFile(filepath.Join(malRecWorker, "recovery.json"), []byte("{"), 0600)

	malRecOrch := createInterruptedOrchestratorFixture(t, "mal-rec-orch", tStart, 61003)
	_ = os.WriteFile(filepath.Join(malRecOrch, "recovery.json"), []byte("{"), 0600)

	malResWorker := createInterruptedWorkerFixture(t, "mal-result-worker", tStart, false)
	_ = os.WriteFile(filepath.Join(malResWorker, "result.json"), []byte("{"), 0600)

	emptyResWorker := createInterruptedWorkerFixture(t, "empty-result-worker", tStart, false)
	_ = os.WriteFile(filepath.Join(emptyResWorker, "result.json"), []byte("{}"), 0600)

	emptyMetaWorker := createInterruptedWorkerFixture(t, "empty-meta-worker", tStart, false)
	_ = os.WriteFile(filepath.Join(emptyMetaWorker, "meta.json"), []byte("{}"), 0600)

	emptyStateOrch := createInterruptedOrchestratorFixture(t, "empty-state-orch", tStart, 61004)
	_ = os.WriteFile(filepath.Join(emptyStateOrch, "state.json"), []byte("{}"), 0600)

	malSchedWorker := createInterruptedWorkerFixture(t, "mal-sched-worker", tStart, false)
	var repM Meta
	_ = readJSON(filepath.Join(malSchedWorker, "meta.json"), &repM)
	repM.Every, repM.MaxLifetime, repM.Until = "30m", "2h", "goal"
	_ = WriteJSON(filepath.Join(malSchedWorker, "meta.json"), repM)
	_ = os.WriteFile(filepath.Join(malSchedWorker, "schedule.json"), []byte("{"), 0600)

	malUntilWorker := createInterruptedWorkerFixture(t, "mal-until-worker", tStart, false)
	_ = WriteJSON(filepath.Join(malUntilWorker, "meta.json"), repM)
	_ = os.WriteFile(filepath.Join(malUntilWorker, "until-met.json"), []byte("{"), 0600)

	malSwarmOrch := createInterruptedOrchestratorFixture(t, "mal-swarm-orch", tStart, 61005)
	_ = os.WriteFile(filepath.Join(malSwarmOrch, "swarm.json"), []byte("{"), 0600)

	malClimbOrch := createInterruptedOrchestratorFixture(t, "mal-climb-orch", tStart, 61006)
	_ = os.WriteFile(filepath.Join(malClimbOrch, "climb.json"), []byte("{"), 0600)

	// 4. Stale attempt leases (Active.Interrupted and LastEnded.ChildSignaled from Attempt 1 must NOT revive Attempt 2, even with dead supervisor.json present!).
	tNewAttempt := tStart.Add(time.Minute)
	staleLeaseWorker := createInterruptedWorkerFixture(t, "stale-attempt-worker", tStart, false)
	markRecoveryInterrupted(staleLeaseWorker, "run", "stale-attempt-worker", tStart, "1111111111111111", "terminated", "running", 0)
	var staleWM Meta
	_ = readJSON(filepath.Join(staleLeaseWorker, "meta.json"), &staleWM)
	staleWM.Start = tNewAttempt
	staleWM.SpanID = "2222222222222222"
	_ = WriteJSON(filepath.Join(staleLeaseWorker, "meta.json"), staleWM)
	_ = WriteJSON(filepath.Join(staleLeaseWorker, "result.json"), Result{
		Start:    tNewAttempt,
		End:      tNewAttempt.Add(30 * time.Second),
		ExitCode: 2,
		Error:    "ordinary attempt 2 failure",
		Branch:   "d/stale-attempt-worker",
		SpanID:   "2222222222222222",
	})

	staleOnceSpec := strings.Replace(strings.Replace(orchestratorExample, "name: release-train", "name: stale-attempt-orch", 1), "mode: loop\nevery: 20m\n", "mode: once\n", 1)
	if _, err := ApplyOrchestrator(staleOnceSpec, false); err != nil {
		t.Fatal(err)
	}
	staleOrchDir := OrchestratorDir("stale-attempt-orch")
	writeDeadSupervisorRecord(t, staleOrchDir, 61007)
	recordRecoveryActive(staleOrchDir, "orch", "stale-attempt-orch", tStart, "", "running", 1)
	markRecoveryInterrupted(staleOrchDir, "orch", "stale-attempt-orch", tStart, "", "terminated", "running", 1)
	staleOSt, _ := orchestratorState("stale-attempt-orch")
	staleOSt.Start = tNewAttempt // Re-applied lineage with new Start, dormant ready!
	staleOSt.Rounds = 0
	staleOSt.State = "ready"
	_ = WriteJSON(filepath.Join(staleOrchDir, "state.json"), staleOSt)

	staleRoundOrchSpec := strings.Replace(strings.Replace(orchestratorExample, "name: release-train", "name: stale-round-orch", 1), "mode: loop\nevery: 20m\n", "mode: once\n", 1)
	if _, err := ApplyOrchestrator(staleRoundOrchSpec, false); err != nil {
		t.Fatal(err)
	}
	staleRoundOrchDir := OrchestratorDir("stale-round-orch")
	writeDeadSupervisorRecord(t, staleRoundOrchDir, 61008)
	recordRecoveryActive(staleRoundOrchDir, "orch", "stale-round-orch", tStart, "", "running", 1)
	markRecoveryInterrupted(staleRoundOrchDir, "orch", "stale-round-orch", tStart, "", "terminated", "running", 1)
	staleRSt, _ := orchestratorState("stale-round-orch")
	staleRSt.Start = tStart
	staleRSt.Rounds = 2
	staleRSt.State = "failed"
	staleRSt.Error = "round 2 ordinary failure"
	_ = WriteJSON(filepath.Join(staleRoundOrchDir, "state.json"), staleRSt)

	// 5. Unenrolled dead supervisor.json WITHOUT recovery.json is ALSO refused (must not replay without confirmed lease),
	// while positive controls WITH confirmed complete leases recover once.
	unenrolledPreWorker := createInterruptedWorkerFixture(t, "unenrolled-pre-sup-worker", tStart, true)
	_ = os.Remove(filepath.Join(unenrolledPreWorker, "result.json"))
	unenrolledPreOrchSpec := strings.Replace(orchestratorExample, "name: release-train", "name: unenrolled-pre-sup-orch", 1)
	if _, err := ApplyOrchestrator(unenrolledPreOrchSpec, false); err != nil {
		t.Fatal(err)
	}
	unenrolledPreOrchDir := OrchestratorDir("unenrolled-pre-sup-orch")
	unenrolledOSt, _ := orchestratorState("unenrolled-pre-sup-orch")
	unenrolledOSt.Start, unenrolledOSt.Rounds, unenrolledOSt.State = tStart, 1, "running"
	_ = WriteJSON(filepath.Join(unenrolledPreOrchDir, "state.json"), unenrolledOSt)
	writeDeadSupervisorRecord(t, unenrolledPreOrchDir, 699990)

	validPreWorker := createInterruptedWorkerFixture(t, "valid-pre-sup-worker", tStart, false)
	_ = os.Remove(filepath.Join(validPreWorker, "result.json"))
	_, _ = updateRecoveryRecord(validPreWorker, func(rec *RecoveryRecord, _ bool) bool {
		rec.Active.EnrolledLegacy = true
		return true
	})

	validPreOrchDir := createInterruptedOrchestratorFixture(t, "valid-pre-sup-orch", tStart, 699991)
	_, _ = updateRecoveryRecord(validPreOrchDir, func(rec *RecoveryRecord, _ bool) bool {
		rec.Active.EnrolledLegacy = true
		return true
	})

	setBoot("boot-mal-2")
	var launchedWorkers, launchedOrchs []string
	runLauncher = func(d, name string) error {
		launchedWorkers = append(launchedWorkers, name)
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}
	recoveryOrchestratorLauncher = func(name string) error {
		launchedOrchs = append(launchedOrchs, name)
		return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
	}

	rep, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 2 ||
		strings.Join(launchedWorkers, ",") != "valid-pre-sup-worker" ||
		strings.Join(launchedOrchs, ",") != "valid-pre-sup-orch" {
		t.Fatalf("expected ONLY structurally valid pre-upgrade items to recover, got rep=%+v workers=%v orchs=%v",
			rep, launchedWorkers, launchedOrchs)
	}

	// Verify malformed harness.json and malformed recovery.json were preserved untouched (never unlinked or clobbered).
	for _, h := range []string{filepath.Join(malLiveHarWorker, "harness.json"), filepath.Join(malLiveHarOrch, "harness.json")} {
		if b, rerr := os.ReadFile(h); rerr != nil || string(b) != "{" {
			t.Fatalf("malformed harness.json %s was removed or altered: %q %v", h, string(b), rerr)
		}
	}
	for _, rpath := range []string{filepath.Join(malRecWorker, "recovery.json"), filepath.Join(malRecOrch, "recovery.json")} {
		if b, rerr := os.ReadFile(rpath); rerr != nil || string(b) != "{" {
			t.Fatalf("malformed recovery.json %s was overwritten instead of failing closed: %q %v", rpath, string(b), rerr)
		}
	}
}

func TestWorkerResultAttemptBindingRejectsStaleTimestampsAndConflictingIdentityAcrossSweepsAndLaunchRecheck(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 24\n")
	setBoot("boot-bind-1")

	t2100 := time.Date(2026, 12, 13, 21, 0, 0, 0, time.UTC)
	t2110 := time.Date(2026, 12, 13, 21, 10, 0, 0, time.UTC)
	t2111 := time.Date(2026, 12, 13, 21, 11, 0, 0, time.UTC)
	t2112 := time.Date(2026, 12, 13, 21, 12, 0, 0, time.UTC)
	t2115 := time.Date(2026, 12, 13, 21, 15, 0, 0, time.UTC)
	t2116 := time.Date(2026, 12, 13, 21, 16, 0, 0, time.UTC)
	setNow(t2111)

	makeBareWorker := func(name string, mStart time.Time, mSpan string, r Result) string {
		dir := createInterruptedWorkerFixture(t, name, mStart, true)
		_ = os.Remove(filepath.Join(dir, "supervisor.json"))
		_ = os.Remove(filepath.Join(dir, "recovery.json"))
		var m Meta
		if err := readJSON(filepath.Join(dir, "meta.json"), &m); err != nil {
			t.Fatal(err)
		}
		m.Start = mStart
		m.SpanID = mSpan
		if err := WriteJSON(filepath.Join(dir, "meta.json"), m); err != nil {
			t.Fatal(err)
		}
		if err := WriteJSON(filepath.Join(dir, "result.json"), r); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	// 1. Exact TestReviewAttemptBinding reproduction:
	// No lease, no supervisor.json, terminated/interrupted result ended at 21:11,
	// newer meta.json with different span started at 21:12.
	staleBindingDir := makeBareWorker("bind-stale-span-and-time", t2112, "2222222222222222", Result{
		Start:       t2110,
		End:         t2111,
		ExitCode:    143,
		Interrupted: true,
		Signal:      "terminated",
		Branch:      "d/bind-stale-span-and-time",
		TraceID:     "0123456789abcdef0123456789abcdef",
		SpanID:      "1111111111111111",
	})

	// 2. Stale timestamp ONLY (untraced / empty span and same span, plus end-before-start).
	staleTimeEmptySpanDir := makeBareWorker("bind-stale-time-emptyspan", t2112, "", Result{
		Start:       t2110,
		End:         t2111,
		ExitCode:    143,
		Interrupted: true,
		Signal:      "terminated",
		Branch:      "d/bind-stale-time-emptyspan",
	})
	staleTimeSameSpanDir := makeBareWorker("bind-stale-time-samespan", t2112, "2222222222222222", Result{
		Start:       t2111,
		End:         t2111.Add(30 * time.Second),
		ExitCode:    143,
		Interrupted: true,
		Signal:      "terminated",
		Branch:      "d/bind-stale-time-samespan",
		SpanID:      "2222222222222222",
	})
	endBeforeStartDir := makeBareWorker("bind-end-before-start", t2112, "2222222222222222", Result{
		Start:       t2112,
		End:         t2111,
		ExitCode:    143,
		Interrupted: true,
		Signal:      "terminated",
		Branch:      "d/bind-end-before-start",
		SpanID:      "2222222222222222",
	})

	// 3. Conflicting identity ONLY (timestamps >= m.Start, e.g. preserved m.Start after recovery or same-instant rework):
	// conflicting nonempty SpanID, conflicting TraceID, conflicting Branch, and conflicting SpanID even with lease/dead supervisor.json.
	conflictSpanDir := makeBareWorker("bind-conflict-span", t2112, "2222222222222222", Result{
		Start:       t2112,
		End:         t2115,
		ExitCode:    143,
		Interrupted: true,
		Signal:      "terminated",
		Branch:      "d/bind-conflict-span",
		TraceID:     "0123456789abcdef0123456789abcdef",
		SpanID:      "1111111111111111",
	})
	conflictTraceDir := makeBareWorker("bind-conflict-trace", t2112, "2222222222222222", Result{
		Start:       t2112,
		End:         t2115,
		ExitCode:    143,
		Interrupted: true,
		Signal:      "terminated",
		Branch:      "d/bind-conflict-trace",
		TraceID:     "fedcba9876543210fedcba9876543210",
		SpanID:      "2222222222222222",
	})
	conflictBranchDir := makeBareWorker("bind-conflict-branch", t2112, "2222222222222222", Result{
		Start:       t2112,
		End:         t2115,
		ExitCode:    143,
		Interrupted: true,
		Signal:      "terminated",
		Branch:      "d/other-worker",
		TraceID:     "0123456789abcdef0123456789abcdef",
		SpanID:      "2222222222222222",
	})
	conflictWithLeaseDir := createInterruptedWorkerFixture(t, "bind-conflict-with-lease", t2112, false)
	_ = WriteJSON(filepath.Join(conflictWithLeaseDir, "result.json"), Result{
		Start:       t2112,
		End:         t2115,
		ExitCode:    143,
		Interrupted: true,
		Signal:      "terminated",
		Branch:      "d/bind-conflict-with-lease",
		TraceID:     "0123456789abcdef0123456789abcdef",
		SpanID:      "deadbeefdeadbeef",
	})

	// 4. Bare interrupted result WITHOUT a confirmed lease is ALSO refused (single lease-backed positive evidence rule).
	_ = makeBareWorker("bind-bare-no-lease", t2112, "2929292929292929", Result{
		Start:       t2112.Add(2 * time.Second),
		End:         t2115,
		ExitCode:    143,
		Interrupted: true,
		Signal:      "terminated",
		Branch:      "d/bind-bare-no-lease",
		TraceID:     "0123456789abcdef0123456789abcdef",
		SpanID:      "2929292929292929",
	})

	// 5. Positive controls with confirmed complete leases preserving legitimate current, post-recovery, enrolled-legacy, and repeating worker semantics:
	// (a) Matching current attempt with confirmed lease (supervisor.json already unlinked on SIGTERM, r.Interrupted=true, matching span & timestamp).
	validCtrlDir := makeBareWorker("bind-valid-control", t2112, "3333333333333333", Result{
		Start:       t2112.Add(2 * time.Second),
		End:         t2115,
		ExitCode:    143,
		Interrupted: true,
		Signal:      "terminated",
		Branch:      "d/bind-valid-control",
		TraceID:     "0123456789abcdef0123456789abcdef",
		SpanID:      "3333333333333333",
	})
	_ = saveRecoveryRecord(validCtrlDir, &RecoveryRecord{
		Version: 1, Kind: "run", Name: "bind-valid-control", Status: "active", FirstSeenAt: t2112,
		Active: &RecoveryLease{
			BootID: "boot-bind-1", PID: 712341, Created: testDeadBootToken(),
			AttemptStart: t2112.Add(2 * time.Second), SpanID: "3333333333333333",
			Phase: "running", Interrupted: true, Signal: "terminated", UpdatedAt: t2115,
		},
	})
	// (b) Matching previously-recovered attempt where original m.Start (21:00) < r.Start (21:12) and nonempty spans + lease match.
	validRecoveredDir := makeBareWorker("bind-valid-recovered", t2100, "4444444444444444", Result{
		Start:       t2112,
		End:         t2115,
		ExitCode:    143,
		Interrupted: true,
		Signal:      "terminated",
		Branch:      "d/bind-valid-recovered",
		TraceID:     "0123456789abcdef0123456789abcdef",
		SpanID:      "4444444444444444",
	})
	var recMeta Meta
	_ = readJSON(filepath.Join(validRecoveredDir, "meta.json"), &recMeta)
	recMeta.Recovered = 1
	_ = WriteJSON(filepath.Join(validRecoveredDir, "meta.json"), recMeta)
	_ = saveRecoveryRecord(validRecoveredDir, &RecoveryRecord{
		Version: 1, Kind: "run", Name: "bind-valid-recovered", Status: "active", FirstSeenAt: t2100,
		Active: &RecoveryLease{
			BootID: "boot-bind-1", PID: 712342, Created: testDeadBootToken(),
			AttemptStart: t2112, SpanID: "4444444444444444",
			Phase: "running", Interrupted: true, Signal: "terminated", UpdatedAt: t2115,
		},
	})

	// (c) Matching repeating worker where m.Start is 21:00 and Round 2 result started at 21:12 with matching SpanID.
	validRepeatDir := createInterruptedWorkerFixture(t, "bind-valid-repeat", t2100, false)
	var repMeta Meta
	_ = readJSON(filepath.Join(validRepeatDir, "meta.json"), &repMeta)
	repMeta.Every = "30m"
	repMeta.MaxLifetime = "2h"
	repMeta.SpanID = "5555555555555555"
	_ = WriteJSON(filepath.Join(validRepeatDir, "meta.json"), repMeta)
	_ = WriteJSON(filepath.Join(validRepeatDir, "schedule.json"), Schedule{
		Start:     t2100,
		Completed: t2115,
		Rounds:    2,
		Last:      t2112,
		Next:      t2112.Add(30 * time.Minute),
	})
	_ = WriteJSON(filepath.Join(validRepeatDir, "result.json"), Result{
		Start:    t2112,
		End:      t2115,
		ExitCode: 0,
		Branch:   "d/bind-valid-repeat",
		TraceID:  repMeta.TraceID,
		SpanID:   "5555555555555555",
	})
	writeDeadSupervisorRecord(t, validRepeatDir, 712345)
	recordRecoveryActive(validRepeatDir, "run", "bind-valid-repeat", t2100, "5555555555555555", "asleep", 2)

	// (d) Matching enrolled-legacy worker with dead supervisor.json where r.SpanID is empty (pre-span result).
	validPreSpanDir := createInterruptedWorkerFixture(t, "bind-valid-prespan", t2112, false)
	_ = WriteJSON(filepath.Join(validPreSpanDir, "result.json"), Result{
		Start:    t2112,
		ExitCode: 1,
		Branch:   "d/bind-valid-prespan",
	})
	_, _ = updateRecoveryRecord(validPreSpanDir, func(rec *RecoveryRecord, _ bool) bool {
		rec.Active.EnrolledLegacy = true
		return true
	})

	// Simulate new boot at 21:16 UTC.
	setBoot("boot-bind-2")
	setNow(t2116)

	var launched []string
	runLauncher = func(d, name string) error {
		launched = append(launched, name)
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}

	preview, err := PreviewRecovery(context.Background())
	if err != nil || preview.Recovered != 4 {
		t.Fatalf("dry-run expected 4 valid controls and 0 inconsistent launches, got err=%v preview=%+v", err, preview)
	}

	rep1, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wantLaunched := "bind-valid-control,bind-valid-prespan,bind-valid-recovered,bind-valid-repeat"
	if rep1.Recovered != 4 || strings.Join(launched, ",") != wantLaunched {
		t.Fatalf("sweep 1 expected ONLY %s to launch, got rep=%+v launched=%v", wantLaunched, rep1, launched)
	}

	// Verify repeated sweeps (sweep 2 and sweep 3) launch neither rejected items nor already-recovered controls.
	for i := 1; i <= 2; i++ {
		setNow(t2116.Add(time.Duration(i) * time.Minute))
		repNext, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if repNext.Recovered != 0 || len(launched) != 4 {
			t.Fatalf("sweep %d duplicated or revived work: rep=%+v launched=%v", i+1, repNext, launched)
		}
	}

	// Verify recoverWorkerLocked launch recheck ALSO rejects stale timestamps, conflicting identity,
	// and missing positive evidence directly if state changes between sweep evaluation and launch.
	policy, err := recoveryPolicy()
	if err != nil {
		t.Fatal(err)
	}
	for _, negDir := range []string{
		staleBindingDir,
		staleTimeEmptySpanDir,
		staleTimeSameSpanDir,
		endBeforeStartDir,
		conflictSpanDir,
		conflictTraceDir,
		conflictBranchDir,
		conflictWithLeaseDir,
	} {
		if recoveryPending(negDir, Result{Start: t2110, End: t2111, Interrupted: true, SpanID: "1111111111111111"}) {
			t.Fatalf("recoveryPending must return false for inconsistent result in %s", filepath.Base(negDir))
		}
		out, lerr := recoverWorkerLocked(filepath.Base(negDir), negDir, "manual-recheck-key", "boot-bind-2", false, policy, t2116)
		if lerr != nil || out.skippedReason != "inconsistent result record" || len(launched) != 4 {
			t.Fatalf("recoverWorkerLocked launch recheck must reject %s as inconsistent result record, got out=%+v err=%v launched=%v",
				filepath.Base(negDir), out, lerr, launched)
		}
	}
}

func TestStaleSupervisorNeverBypassesRejectedLeaseOrAuthorizesNewerAttemptForWorkerAndOrchestrator(t *testing.T) {
	t.Run("direct_sweep_across_boot_and_launch_recheck", func(t *testing.T) {
		setNow, setBoot := setupRecoveryEnv(t, "cap = 32\n")
		setBoot("boot-stale-sup-1")

		tOld := time.Date(2026, 12, 13, 21, 10, 0, 0, time.UTC)
		tSignal := time.Date(2026, 12, 13, 21, 11, 0, 0, time.UTC)
		tNew := time.Date(2026, 12, 13, 21, 12, 0, 0, time.UTC)
		tReboot := time.Date(2026, 12, 13, 21, 15, 0, 0, time.UTC)
		setNow(tSignal)

		makeUncertainWorkerWithDeadSup := func(name string, mStart time.Time, mSpan string, pid int, rec *RecoveryRecord) string {
			dir := createInterruptedWorkerFixture(t, name, mStart, true)
			_ = os.Remove(filepath.Join(dir, "result.json"))
			var m Meta
			if err := readJSON(filepath.Join(dir, "meta.json"), &m); err != nil {
				t.Fatal(err)
			}
			m.Start = mStart
			m.SpanID = mSpan
			if err := WriteJSON(filepath.Join(dir, "meta.json"), m); err != nil {
				t.Fatal(err)
			}
			writeDeadSupervisorRecord(t, dir, pid)
			if rec != nil {
				rec.Kind = "run"
				rec.Name = name
				if err := saveRecoveryRecord(dir, rec); err != nil {
					t.Fatal(err)
				}
			}
			return dir
		}

		makeOrchWithDeadSup := func(name, mode string, stStart time.Time, rounds int, state string, pid int, rec *RecoveryRecord) string {
			specText := strings.Replace(orchestratorExample, "name: release-train", "name: "+name, 1)
			if mode == "once" {
				specText = strings.Replace(specText, "mode: loop\nevery: 20m\n", "mode: once\n", 1)
			}
			if _, err := ApplyOrchestrator(specText, false); err != nil {
				t.Fatal(err)
			}
			dir := OrchestratorDir(name)
			_ = os.Remove(filepath.Join(dir, recoveryFile))
			st, err := orchestratorState(name)
			if err != nil {
				t.Fatal(err)
			}
			st.Start = stStart
			st.Rounds = rounds
			st.State = state
			if err := WriteJSON(filepath.Join(dir, "state.json"), st); err != nil {
				t.Fatal(err)
			}
			writeDeadSupervisorRecord(t, dir, pid)
			if rec != nil {
				rec.Kind = "orch"
				rec.Name = name
				if err := saveRecoveryRecord(dir, rec); err != nil {
					t.Fatal(err)
				}
			}
			return dir
		}

		// --- Negative Worker fixtures (dead supervisor.json + rejected lease or prior recovery state) ---
		var negUncertainWorkers []string
		// (a) Rejected rec.Active due to newer meta.json Start (uncertain admission, no result.json).
		negUncertainWorkers = append(negUncertainWorkers, makeUncertainWorkerWithDeadSup(
			"neg-w-active-newer-start", tNew, "2222222222222222", 81001, &RecoveryRecord{
				Status:      "active",
				FirstSeenAt: tOld,
				Active: &RecoveryLease{
					BootID:       "boot-stale-sup-1",
					PID:          81001,
					Created:      testDeadBootToken(),
					AttemptStart: tOld,
					SpanID:       "1111111111111111",
					Phase:        "running",
					Interrupted:  true,
					Signal:       "terminated",
					UpdatedAt:    tSignal,
				},
			}))
		// (b) Rejected rec.Active due to newer SpanID on preserved Start (m.Recovered > 0).
		negNewSpanDir := makeUncertainWorkerWithDeadSup(
			"neg-w-active-newer-span", tOld, "2222222222222222", 81002, &RecoveryRecord{
				Status:      "active",
				FirstSeenAt: tOld,
				Active: &RecoveryLease{
					BootID:       "boot-stale-sup-1",
					PID:          81002,
					Created:      testDeadBootToken(),
					AttemptStart: tOld,
					SpanID:       "1111111111111111",
					Phase:        "running",
					UpdatedAt:    tSignal,
				},
			})
		var mSpan Meta
		_ = readJSON(filepath.Join(negNewSpanDir, "meta.json"), &mSpan)
		mSpan.Recovered = 1
		_ = WriteJSON(filepath.Join(negNewSpanDir, "meta.json"), mSpan)
		negUncertainWorkers = append(negUncertainWorkers, negNewSpanDir)

		// (c) Rejected enrolled-legacy rec.Active due to newer meta.json Start.
		negUncertainWorkers = append(negUncertainWorkers, makeUncertainWorkerWithDeadSup(
			"neg-w-active-legacy-newer", tNew, "2222222222222222", 81003, &RecoveryRecord{
				Status:      "active",
				FirstSeenAt: tOld,
				Active: &RecoveryLease{
					BootID:         "boot-stale-sup-1",
					PID:            81003,
					Created:        testDeadBootToken(),
					AttemptStart:   tOld,
					SpanID:         "1111111111111111",
					Phase:          "running",
					EnrolledLegacy: true,
					UpdatedAt:      tSignal,
				},
			}))

		// (d) Rejected rec.LastEnded (cross-boot child signal within 10m shutdown window!) from earlier attempt, no result.json.
		negUncertainWorkers = append(negUncertainWorkers, makeUncertainWorkerWithDeadSup(
			"neg-w-lastended-newer-start", tNew, "2222222222222222", 81004, &RecoveryRecord{
				Status:      "active",
				FirstSeenAt: tOld,
				LastEnded: &RecoveryLease{
					BootID:        "boot-stale-sup-1",
					PID:           81004,
					Created:       testDeadBootToken(),
					AttemptStart:  tOld,
					SpanID:        "1111111111111111",
					Phase:         "running",
					ChildSignaled: true,
					Signal:        "terminated",
					UpdatedAt:     tReboot.Add(-30 * time.Second),
				},
			}))

		// (e) rec.LastEnded even with matching Start/SpanID when result.json is absent (uncertain admission, not a finished worker).
		negUncertainWorkers = append(negUncertainWorkers, makeUncertainWorkerWithDeadSup(
			"neg-w-lastended-missing-result", tOld, "1111111111111111", 81005, &RecoveryRecord{
				Status:      "active",
				FirstSeenAt: tOld,
				LastEnded: &RecoveryLease{
					BootID:        "boot-stale-sup-1",
					PID:           81005,
					Created:       testDeadBootToken(),
					AttemptStart:  tOld,
					SpanID:        "1111111111111111",
					Phase:         "running",
					ChildSignaled: true,
					Signal:        "terminated",
					UpdatedAt:     tReboot.Add(-30 * time.Second),
				},
			}))

		// (f) Prior completed recovery (Attempts > 0) and post-upgrade settled/reset status="active" with nil leases.
		negUncertainWorkers = append(negUncertainWorkers, makeUncertainWorkerWithDeadSup(
			"neg-w-attempts-gt-zero", tNew, "2222222222222222", 81006, &RecoveryRecord{
				Status:              "recovered",
				Attempts:            1,
				LastInterruptionKey: "run:prior",
				FirstSeenAt:         tOld,
			}))
		negUncertainWorkers = append(negUncertainWorkers, makeUncertainWorkerWithDeadSup(
			"neg-w-postupgrade-settled", tNew, "2222222222222222", 81007, &RecoveryRecord{
				Status:      "active",
				FirstSeenAt: tOld,
			}))

		// (g) Newer worker WITH an in-progress non-interrupted result.json, rejected rec.Active, and dead supervisor.json.
		negInProgResWorker := makeUncertainWorkerWithDeadSup(
			"neg-w-inprog-result-rejected-lease", tNew, "2222222222222222", 81008, &RecoveryRecord{
				Status:      "active",
				FirstSeenAt: tOld,
				Active: &RecoveryLease{
					BootID:       "boot-stale-sup-1",
					PID:          81008,
					Created:      testDeadBootToken(),
					AttemptStart: tOld,
					SpanID:       "1111111111111111",
					Phase:        "running",
					UpdatedAt:    tSignal,
				},
			})
		_ = WriteJSON(filepath.Join(negInProgResWorker, "result.json"), Result{
			Start:    tNew,
			ExitCode: 1,
			Branch:   "d/neg-w-inprog-result-rejected-lease",
			TraceID:  "0123456789abcdef0123456789abcdef",
			SpanID:   "2222222222222222",
		})

		// --- Negative Orchestrator fixtures (dead supervisor.json + newer Start or advanced Rounds + rejected Active / LastEnded) ---
		// (a) Newer Start + rejected rec.Active (both ready and running states).
		_ = makeOrchWithDeadSup("neg-o-active-newer-ready", "loop", tNew, 0, "ready", 82001, &RecoveryRecord{
			Status:      "active",
			FirstSeenAt: tOld,
			Active: &RecoveryLease{
				BootID:       "boot-stale-sup-1",
				PID:          82001,
				Created:      testDeadBootToken(),
				AttemptStart: tOld,
				Phase:        "running",
				Round:        1,
				Interrupted:  true,
				Signal:       "terminated",
				UpdatedAt:    tSignal,
			},
		})
		_ = makeOrchWithDeadSup("neg-o-active-newer-running", "loop", tNew, 1, "running", 82002, &RecoveryRecord{
			Status:      "active",
			FirstSeenAt: tOld,
			Active: &RecoveryLease{
				BootID:       "boot-stale-sup-1",
				PID:          82002,
				Created:      testDeadBootToken(),
				AttemptStart: tOld,
				Phase:        "running",
				Round:        1,
				UpdatedAt:    tSignal,
			},
		})

		// (b) Same Start + advanced Rounds (Round=1 and Round=0 leases vs st.Rounds=2) + rejected rec.Active.
		_ = makeOrchWithDeadSup("neg-o-active-adv-rounds", "loop", tOld, 2, "running", 82003, &RecoveryRecord{
			Status:      "active",
			FirstSeenAt: tOld,
			Active: &RecoveryLease{
				BootID:       "boot-stale-sup-1",
				PID:          82003,
				Created:      testDeadBootToken(),
				AttemptStart: tOld,
				Phase:        "running",
				Round:        1,
				Interrupted:  true,
				Signal:       "terminated",
				UpdatedAt:    tSignal,
			},
		})
		_ = makeOrchWithDeadSup("neg-o-active-round0-adv", "loop", tOld, 1, "waiting", 82004, &RecoveryRecord{
			Status:      "active",
			FirstSeenAt: tOld,
			Active: &RecoveryLease{
				BootID:       "boot-stale-sup-1",
				PID:          82004,
				Created:      testDeadBootToken(),
				AttemptStart: tOld,
				Phase:        "waiting",
				Round:        0,
				UpdatedAt:    tSignal,
			},
		})

		// (c) Newer Start + rejected rec.LastEnded (cross-boot child signal within 10m shutdown window).
		_ = makeOrchWithDeadSup("neg-o-lastended-newer-start", "loop", tNew, 1, "running", 82005, &RecoveryRecord{
			Status:      "active",
			FirstSeenAt: tOld,
			LastEnded: &RecoveryLease{
				BootID:        "boot-stale-sup-1",
				PID:           82005,
				Created:       testDeadBootToken(),
				AttemptStart:  tOld,
				Phase:         "running",
				Round:         1,
				ChildSignaled: true,
				Signal:        "terminated",
				UpdatedAt:     tReboot.Add(-30 * time.Second),
			},
		})

		// (d) Advanced Rounds + rejected rec.LastEnded (both loop running and once failed).
		_ = makeOrchWithDeadSup("neg-o-lastended-adv-loop", "loop", tOld, 2, "running", 82006, &RecoveryRecord{
			Status:      "active",
			FirstSeenAt: tOld,
			LastEnded: &RecoveryLease{
				BootID:        "boot-stale-sup-1",
				PID:           82006,
				Created:       testDeadBootToken(),
				AttemptStart:  tOld,
				Phase:         "running",
				Round:         1,
				ChildSignaled: true,
				Signal:        "terminated",
				UpdatedAt:     tReboot.Add(-30 * time.Second),
			},
		})
		_ = makeOrchWithDeadSup("neg-o-lastended-adv-once", "once", tOld, 2, "failed", 82007, &RecoveryRecord{
			Status:      "active",
			FirstSeenAt: tOld,
			LastEnded: &RecoveryLease{
				BootID:        "boot-stale-sup-1",
				PID:           82007,
				Created:       testDeadBootToken(),
				AttemptStart:  tOld,
				Phase:         "running",
				Round:         1,
				ChildSignaled: true,
				Signal:        "terminated",
				UpdatedAt:     tReboot.Add(-30 * time.Second),
			},
		})

		// (e) Prior recovery Attempts > 0 and post-apply/settled Status="active" with nil leases.
		_ = makeOrchWithDeadSup("neg-o-attempts-gt-zero", "loop", tNew, 1, "running", 82008, &RecoveryRecord{
			Status:              "recovered",
			Attempts:            1,
			LastInterruptionKey: "orch:prior",
			FirstSeenAt:         tOld,
		})
		_ = makeOrchWithDeadSup("neg-o-postapply-ready", "loop", tNew, 1, "ready", 82009, &RecoveryRecord{
			Status:      "active",
			FirstSeenAt: tOld,
		})

		// Unenrolled dead supervisor with NO recovery.json is ALSO negative (never replayed without confirmed lease).
		_ = makeUncertainWorkerWithDeadSup("neg-w-unenrolled-norec", tNew, "3030303030303030", 82901, nil)
		_ = makeOrchWithDeadSup("neg-o-unenrolled-norec", "loop", tNew, 1, "running", 82902, nil)

		// --- Positive Controls ---
		// 1. Enrolled-while-live pre-upgrade supervisor (worker without result.json + orchestrator).
		_ = makeUncertainWorkerWithDeadSup("pos-w-preupgrade-enrolled", tNew, "3333333333333333", 83001, &RecoveryRecord{
			Status:      "active",
			FirstSeenAt: tNew,
			Active: &RecoveryLease{
				BootID:         "boot-stale-sup-1",
				PID:            83001,
				Created:        testDeadBootToken(),
				AttemptStart:   tNew,
				SpanID:         "3333333333333333",
				Phase:          "running",
				UpdatedAt:      tNew,
				EnrolledLegacy: true,
			},
		})
		_ = makeOrchWithDeadSup("pos-o-preupgrade-enrolled", "loop", tNew, 1, "running", 83002, &RecoveryRecord{
			Status:      "active",
			FirstSeenAt: tNew,
			Active: &RecoveryLease{
				BootID:         "boot-stale-sup-1",
				PID:            83002,
				Created:        testDeadBootToken(),
				AttemptStart:   tNew,
				Phase:          "running",
				Round:          1,
				UpdatedAt:      tNew,
				EnrolledLegacy: true,
			},
		})

		// 2. Matching active lease across boot (worker without result.json + orchestrator).
		_ = makeUncertainWorkerWithDeadSup("pos-w-matching-lease", tNew, "4444444444444444", 83003, &RecoveryRecord{
			Status:      "active",
			FirstSeenAt: tNew,
			Active: &RecoveryLease{
				BootID:       "boot-stale-sup-1",
				PID:          83003,
				Created:      testDeadBootToken(),
				AttemptStart: tNew,
				SpanID:       "4444444444444444",
				Phase:        "running",
				UpdatedAt:    tNew,
			},
		})
		_ = makeOrchWithDeadSup("pos-o-matching-lease", "loop", tNew, 2, "running", 83004, &RecoveryRecord{
			Status:      "active",
			FirstSeenAt: tNew,
			Active: &RecoveryLease{
				BootID:       "boot-stale-sup-1",
				PID:          83004,
				Created:      testDeadBootToken(),
				AttemptStart: tNew,
				Phase:        "running",
				Round:        2,
				UpdatedAt:    tNew,
			},
		})

		// Simulate reboot before Sweep 1.
		setBoot("boot-stale-sup-2")
		setNow(tReboot)

		policy, err := recoveryPolicy()
		if err != nil {
			t.Fatal(err)
		}

		var workerLaunches, orchLaunches []string
		runLauncher = func(d, name string) error {
			workerLaunches = append(workerLaunches, name)
			return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
		}
		recoveryOrchestratorLauncher = func(name string) error {
			orchLaunches = append(orchLaunches, name)
			return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
		}

		// Verify direct recoverWorkerLocked launch recheck BEFORE any sweep mutates recovery.json!
		for _, negDir := range negUncertainWorkers {
			out, lerr := recoverWorkerLocked(filepath.Base(negDir), negDir, "recheck-before-sweep", "boot-stale-sup-2", false, policy, tReboot)
			if lerr != nil || out.skippedReason != "uncertain admission without result record" || len(workerLaunches) != 0 {
				t.Fatalf("pre-sweep recoverWorkerLocked must reject %s as uncertain admission, got out=%+v err=%v launches=%v",
					filepath.Base(negDir), out, lerr, workerLaunches)
			}
		}
		if out, lerr := recoverWorkerLocked(filepath.Base(negInProgResWorker), negInProgResWorker, "recheck-inprog", "boot-stale-sup-2", false, policy, tReboot); lerr != nil || out.skippedReason != "no confirmed recovery lease" || len(workerLaunches) != 0 {
			t.Fatalf("pre-sweep recoverWorkerLocked must reject in-progress worker without matching lease, got out=%+v err=%v", out, lerr)
		}

		preview, err := PreviewRecovery(context.Background())
		if err != nil || preview.Recovered != 4 {
			t.Fatalf("dry-run expected 4 positive controls and 0 stale-supervisor launches, got err=%v preview=%+v", err, preview)
		}

		// Sweep 1: ONLY the 4 positive controls launch once; all negative items have 0 launches.
		rep1, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		wantWorkers := "pos-w-matching-lease,pos-w-preupgrade-enrolled"
		wantOrchs := "pos-o-matching-lease,pos-o-preupgrade-enrolled"
		if rep1.Recovered != 4 ||
			strings.Join(workerLaunches, ",") != wantWorkers ||
			strings.Join(orchLaunches, ",") != wantOrchs {
			t.Fatalf("sweep 1 expected ONLY %s and %s, got rep=%+v workers=%v orchs=%v",
				wantWorkers, wantOrchs, rep1, workerLaunches, orchLaunches)
		}

		// Repeated sweeps (Sweep 2 and Sweep 3) across advancing clock and even a disable -> enable --reset toggle on skipped items -> 0 additional launches.
		if _, err := ControlItemRecovery("neg-w-active-newer-start", true, false, "audit"); err != nil {
			t.Fatal(err)
		}
		if _, err := ControlItemRecovery("neg-w-active-newer-start", false, true, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := ControlItemRecovery("o-neg-o-active-adv-rounds", true, false, "audit"); err != nil {
			t.Fatal(err)
		}
		if _, err := ControlItemRecovery("o-neg-o-active-adv-rounds", false, true, ""); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 2; i++ {
			setNow(tReboot.Add(time.Duration(i) * time.Minute))
			repNext, err := SweepRecovery(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if repNext.Recovered != 0 || len(workerLaunches) != 2 || len(orchLaunches) != 2 {
				t.Fatalf("repeated sweep %d launched stale or duplicate work: rep=%+v workers=%v orchs=%v",
					i+1, repNext, workerLaunches, orchLaunches)
			}
		}

		// Post-sweep direct recoverWorkerLocked recheck STILL rejects every negative worker.
		for _, negDir := range negUncertainWorkers {
			out, lerr := recoverWorkerLocked(filepath.Base(negDir), negDir, "recheck-after-sweep", "boot-stale-sup-2", false, policy, tReboot.Add(3*time.Minute))
			if lerr != nil || out.skippedReason != "uncertain admission without result record" || len(workerLaunches) != 2 {
				t.Fatalf("post-sweep recoverWorkerLocked must still reject %s, got out=%+v err=%v",
					filepath.Base(negDir), out, lerr)
			}
		}
	})

	t.Run("rollout_hold_release_preserves_genuine_preupgrade_while_rejecting_stale_supervisor", func(t *testing.T) {
		setNow, setBoot := setupRecoveryEnv(t, "cap = 16\n")
		setBoot("boot-hold-sup-1")

		tOld := time.Date(2026, 12, 13, 22, 0, 0, 0, time.UTC)
		tNew := time.Date(2026, 12, 13, 22, 2, 0, 0, time.UTC)
		tReboot := time.Date(2026, 12, 13, 22, 5, 0, 0, time.UTC)
		setNow(tOld)

		// Enrolled-while-live pre-upgrade worker (no result.json, EnrolledLegacy lease, dead supervisor.json) and orchestrator.
		preWDir := createInterruptedWorkerFixture(t, "hold-pos-pre-worker", tNew, true)
		_ = os.Remove(filepath.Join(preWDir, "result.json"))
		writeDeadSupervisorRecord(t, preWDir, 84001)
		_ = saveRecoveryRecord(preWDir, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "hold-pos-pre-worker", Status: "active", FirstSeenAt: tNew,
			Active: &RecoveryLease{
				BootID: "boot-hold-sup-1", PID: 84001, Created: testDeadBootToken(),
				AttemptStart: tNew, SpanID: "1111111111111111", Phase: "running", UpdatedAt: tNew, EnrolledLegacy: true,
			},
		})

		preOSpec := strings.Replace(orchestratorExample, "name: release-train", "name: hold-pos-pre-orch", 1)
		if _, err := ApplyOrchestrator(preOSpec, false); err != nil {
			t.Fatal(err)
		}
		preODir := OrchestratorDir("hold-pos-pre-orch")
		preOSt, _ := orchestratorState("hold-pos-pre-orch")
		preOSt.Start, preOSt.Rounds, preOSt.State = tNew, 1, "running"
		_ = WriteJSON(filepath.Join(preODir, "state.json"), preOSt)
		writeDeadSupervisorRecord(t, preODir, 84002)
		_ = saveRecoveryRecord(preODir, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "hold-pos-pre-orch", Status: "active", FirstSeenAt: tNew,
			Active: &RecoveryLease{
				BootID: "boot-hold-sup-1", PID: 84002, Created: testDeadBootToken(),
				AttemptStart: tNew, Phase: "running", Round: 1, UpdatedAt: tNew, EnrolledLegacy: true,
			},
		})

		// Unenrolled dead supervisor.json items (no recovery.json) alongside stale-supervisor items -> all refused!
		unWDir := createInterruptedWorkerFixture(t, "hold-neg-unenrolled-worker", tNew, true)
		_ = os.Remove(filepath.Join(unWDir, "result.json"))
		writeDeadSupervisorRecord(t, unWDir, 84011)

		// Stale-supervisor worker and orchestrator with rejected leases alongside the held pre-upgrade items.
		negWDir := createInterruptedWorkerFixture(t, "hold-neg-stale-worker", tNew, true)
		_ = os.Remove(filepath.Join(negWDir, "result.json"))
		writeDeadSupervisorRecord(t, negWDir, 84003)
		_ = saveRecoveryRecord(negWDir, &RecoveryRecord{
			Kind: "run", Name: "hold-neg-stale-worker", Status: "active", FirstSeenAt: tOld,
			Active: &RecoveryLease{BootID: "boot-hold-sup-1", PID: 84003, Created: testDeadBootToken(), AttemptStart: tOld, SpanID: "old-span", Phase: "running", UpdatedAt: tOld},
		})

		negOSpec := strings.Replace(orchestratorExample, "name: release-train", "name: hold-neg-stale-orch", 1)
		if _, err := ApplyOrchestrator(negOSpec, false); err != nil {
			t.Fatal(err)
		}
		negODir := OrchestratorDir("hold-neg-stale-orch")
		negOSt, _ := orchestratorState("hold-neg-stale-orch")
		negOSt.Start, negOSt.Rounds, negOSt.State = tOld, 2, "running"
		_ = WriteJSON(filepath.Join(negODir, "state.json"), negOSt)
		writeDeadSupervisorRecord(t, negODir, 84004)
		_ = saveRecoveryRecord(negODir, &RecoveryRecord{
			Kind: "orch", Name: "hold-neg-stale-orch", Status: "active", FirstSeenAt: tOld,
			Active: &RecoveryLease{BootID: "boot-hold-sup-1", PID: 84004, Created: testDeadBootToken(), AttemptStart: tOld, Phase: "running", Round: 1, UpdatedAt: tOld},
		})

		setBoot("boot-hold-sup-2")
		setNow(tReboot)
		if _, err := SetRecoveryHold(time.Hour, "pre-start canary hold", "adam"); err != nil {
			t.Fatal(err)
		}

		var workerLaunches, orchLaunches []string
		runLauncher = func(d, name string) error {
			workerLaunches = append(workerLaunches, name)
			return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
		}
		recoveryOrchestratorLauncher = func(name string) error {
			orchLaunches = append(orchLaunches, name)
			return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
		}

		// Held sweep holds ONLY the 2 genuine pre-upgrade items and skips the 2 stale-supervisor items.
		repHeld, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if repHeld.Recovered != 0 || repHeld.Deferred != 2 || len(workerLaunches) != 0 || len(orchLaunches) != 0 {
			t.Fatalf("held sweep expected 2 held pre-upgrade items and 0 launches, got rep=%+v", repHeld)
		}

		if err := ReleaseRecoveryHold(); err != nil {
			t.Fatal(err)
		}
		setNow(tReboot.Add(20 * time.Minute))

		// Release sweep recovers ONLY the 2 genuine pre-upgrade controls once.
		repRel, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if repRel.Recovered != 2 ||
			strings.Join(workerLaunches, ",") != "hold-pos-pre-worker" ||
			strings.Join(orchLaunches, ",") != "hold-pos-pre-orch" {
			t.Fatalf("release sweep expected ONLY genuine pre-upgrade controls, got rep=%+v workers=%v orchs=%v",
				repRel, workerLaunches, orchLaunches)
		}

		// Repeated sweeps after release launch nothing.
		for i := 1; i <= 2; i++ {
			setNow(tReboot.Add(time.Duration(20+i) * time.Minute))
			repAfter, err := SweepRecovery(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if repAfter.Recovered != 0 || len(workerLaunches) != 1 || len(orchLaunches) != 1 {
				t.Fatalf("post-release sweep %d duplicated or revived work: rep=%+v workers=%v orchs=%v",
					i, repAfter, workerLaunches, orchLaunches)
			}
		}
	})
}

func TestHeldAndDeferredEvidenceBindingRejectsReplacementsAcrossAllTransitions(t *testing.T) {
	writeDeadSupWithToken := func(t *testing.T, dir string, pid int, token string) {
		t.Helper()
		writeDeadProcessFileWithToken(t, filepath.Join(dir, "supervisor.json"), pid, token)
	}

	makePreUpgradeWorker := func(t *testing.T, name string, start time.Time, pid int) string {
		t.Helper()
		dir := createInterruptedWorkerFixture(t, name, start, true)
		_ = os.Remove(filepath.Join(dir, "result.json"))
		writeDeadSupervisorRecord(t, dir, pid)
		var m Meta
		_ = readJSON(filepath.Join(dir, "meta.json"), &m)
		_ = saveRecoveryRecord(dir, &RecoveryRecord{
			Version: 1, Kind: "run", Name: name, Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: hostBootID(), PID: pid, Created: testDeadBootToken(),
				AttemptStart: start, SpanID: m.SpanID, Phase: "running", UpdatedAt: start,
				EnrolledLegacy: true,
			},
		})
		return dir
	}

	makeLeasedWorker := func(t *testing.T, name string, start time.Time, pid int, repeater bool) string {
		t.Helper()
		dir := createInterruptedWorkerFixture(t, name, start, false)
		writeDeadSupervisorRecord(t, dir, pid)
		var m Meta
		_ = readJSON(filepath.Join(dir, "meta.json"), &m)
		round := 0
		phase := "running"
		if repeater {
			m.Every = "30m"
			m.MaxLifetime = "6h"
			_ = WriteJSON(filepath.Join(dir, "meta.json"), m)
			round = 2
			phase = "asleep"
			_ = WriteJSON(filepath.Join(dir, "schedule.json"), Schedule{
				Start:     start,
				Completed: start.Add(2 * time.Minute),
				Rounds:    2,
				Last:      start.Add(time.Minute),
				Next:      start.Add(31 * time.Minute),
			})
		}
		_ = saveRecoveryRecord(dir, &RecoveryRecord{
			Version: 1, Kind: "run", Name: name, Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: hostBootID(), PID: pid, Created: testDeadBootToken(),
				AttemptStart: start, SpanID: m.SpanID, Phase: phase, Round: round, UpdatedAt: start,
			},
		})
		return dir
	}

	makeOrchestrator := func(t *testing.T, name string, start time.Time, rounds int, pid int, preUpgrade bool) string {
		t.Helper()
		specText := strings.Replace(orchestratorExample, "name: release-train", "name: "+name, 1)
		if _, err := ApplyOrchestrator(specText, false); err != nil {
			t.Fatal(err)
		}
		dir := OrchestratorDir(name)
		st, err := orchestratorState(name)
		if err != nil {
			t.Fatal(err)
		}
		st.Start = start
		st.Rounds = rounds
		st.State = "running"
		st.Next = start.Add(20 * time.Minute)
		if err := WriteJSON(filepath.Join(dir, "state.json"), st); err != nil {
			t.Fatal(err)
		}
		writeDeadSupervisorRecord(t, dir, pid)
		_ = saveRecoveryRecord(dir, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: name, Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: hostBootID(), PID: pid, Created: testDeadBootToken(),
				AttemptStart: start, Phase: "running", Round: rounds, UpdatedAt: start,
				EnrolledLegacy: preUpgrade,
			},
		})
		return dir
	}

	t.Run("held_attempt_and_supervisor_replacements_reproducing_TestReviewHeldAttemptReplacement", func(t *testing.T) {
		setNow, setBoot := setupRecoveryEnv(t, "cap = 32\n")
		setBoot("boot-rev8-hold-1")
		t0 := time.Date(2026, 12, 14, 1, 0, 0, 0, time.UTC)
		tLater := t0.Add(4 * time.Minute)
		setNow(t0)

		// Positive controls (must recover once on release, 0 on subsequent sweeps).
		_ = makePreUpgradeWorker(t, "hold-ctrl-pre-w", t0, 91001)
		_ = makeLeasedWorker(t, "hold-ctrl-lease-w", t0, 91002, true)
		_ = makeOrchestrator(t, "hold-ctrl-pre-o", t0, 1, 91003, true)
		_ = makeOrchestrator(t, "hold-ctrl-lease-o", t0, 2, 91004, false)

		// Exact TestReviewHeldAttemptReplacement pre-upgrade pair (start/span changed while supervisor.json unchanged).
		repPreW := makePreUpgradeWorker(t, "hold-rep-pre-w-startspan", t0, 91011)
		repPreO := makeOrchestrator(t, "hold-rep-pre-o-start", t0, 1, 91012, true)

		// Additional held replacement variants (span-only, round-only, and supervisor.json-alone changes) for both types.
		repSpanW := makePreUpgradeWorker(t, "hold-rep-pre-w-span", t0, 91013)
		repRoundW := makeLeasedWorker(t, "hold-rep-lease-w-round", t0, 91014, true)
		repSupPIDW := makePreUpgradeWorker(t, "hold-rep-pre-w-suppid", t0, 91015)
		repSupTokW := makeLeasedWorker(t, "hold-rep-lease-w-suptok", t0, 91016, false)
		repSupGoneW := makePreUpgradeWorker(t, "hold-rep-pre-w-supgone", t0, 91017)

		repRoundO := makeOrchestrator(t, "hold-rep-pre-o-round", t0, 1, 91018, true)
		repSupPIDO := makeOrchestrator(t, "hold-rep-pre-o-suppid", t0, 1, 91019, true)
		repSupTokO := makeOrchestrator(t, "hold-rep-lease-o-suptok", t0, 2, 91020, false)
		repSupGoneO := makeOrchestrator(t, "hold-rep-pre-o-supgone", t0, 1, 91021, true)

		// Simulated new boot + active host hold.
		setBoot("boot-rev8-hold-2")
		setNow(t0.Add(2 * time.Minute))
		if _, err := SetRecoveryHold(time.Hour, "rollout hold check", "adam"); err != nil {
			t.Fatal(err)
		}

		var workerLaunches, orchLaunches []string
		runLauncher = func(d, name string) error {
			workerLaunches = append(workerLaunches, name)
			return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
		}
		recoveryOrchestratorLauncher = func(name string) error {
			orchLaunches = append(orchLaunches, name)
			return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
		}

		// Sweep 1 holds all 15 candidates and binds original evidence in recovery.json.
		repHeld, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if repHeld.Recovered != 0 || repHeld.Deferred != 15 || len(workerLaunches) != 0 || len(orchLaunches) != 0 {
			t.Fatalf("held sweep expected 15 held items and 0 launches, got rep=%+v", repHeld)
		}
		for _, dir := range []string{repPreW, repPreO, repSupPIDW, repSupPIDO} {
			rec, ok := LoadRecoveryRecord(dir)
			if !ok || rec.Bound == nil || rec.Bound.SupervisorPID <= 0 {
				t.Fatalf("held item %s missing bound evidence after held sweep: ok=%v rec=%+v", filepath.Base(dir), ok, rec)
			}
		}

		// Mutate the 11 replacement items during the hold while keeping the 4 controls untouched.
		var m Meta
		_ = readJSON(filepath.Join(repPreW, "meta.json"), &m)
		m.Start = tLater
		m.SpanID = "aaaa2222bbbb3333"
		_ = WriteJSON(filepath.Join(repPreW, "meta.json"), m)

		_ = readJSON(filepath.Join(repSpanW, "meta.json"), &m)
		m.SpanID = "cccc4444dddd5555"
		_ = WriteJSON(filepath.Join(repSpanW, "meta.json"), m)

		var sched Schedule
		_ = readJSON(filepath.Join(repRoundW, "schedule.json"), &sched)
		sched.Rounds = 3
		_ = WriteJSON(filepath.Join(repRoundW, "schedule.json"), sched)

		writeDeadSupervisorRecord(t, repSupPIDW, 99881)
		writeDeadSupWithToken(t, repSupTokW, 91016, testAltDeadBootToken())
		_ = os.Remove(filepath.Join(repSupGoneW, "supervisor.json"))

		st, _ := orchestratorState("hold-rep-pre-o-start")
		st.Start = tLater
		_ = WriteJSON(filepath.Join(repPreO, "state.json"), st)

		stRound, _ := orchestratorState("hold-rep-pre-o-round")
		stRound.Rounds = 2
		_ = WriteJSON(filepath.Join(repRoundO, "state.json"), stRound)

		writeDeadSupervisorRecord(t, repSupPIDO, 99882)
		writeDeadSupWithToken(t, repSupTokO, 91020, testAltDeadBootToken())
		_ = os.Remove(filepath.Join(repSupGoneO, "supervisor.json"))

		// Release hold -> ONLY the 4 unchanged controls may launch!
		if err := ReleaseRecoveryHold(); err != nil {
			t.Fatal(err)
		}
		setNow(tLater.Add(time.Minute))
		repRel, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		wantW := "hold-ctrl-lease-w,hold-ctrl-pre-w"
		wantO := "hold-ctrl-lease-o,hold-ctrl-pre-o"
		if repRel.Recovered != 4 ||
			strings.Join(workerLaunches, ",") != wantW ||
			strings.Join(orchLaunches, ",") != wantO {
			t.Fatalf("release sweep launched replaced items! want workers=%s orchs=%s, got rep=%+v workers=%v orchs=%v",
				wantW, wantO, repRel, workerLaunches, orchLaunches)
		}

		// Repeat sweeps on same boot, across another new boot, and after manual enable --reset on replaced items -> 0 launches!
		for _, target := range []string{
			"hold-rep-pre-w-startspan", "hold-rep-pre-w-suppid", "hold-rep-lease-w-suptok",
			"o-hold-rep-pre-o-start", "o-hold-rep-pre-o-suppid", "o-hold-rep-lease-o-suptok",
		} {
			if _, err := ControlItemRecovery(target, false, true, ""); err != nil {
				t.Fatal(err)
			}
		}
		for i, boot := range []string{"boot-rev8-hold-2", "boot-rev8-hold-3"} {
			setBoot(boot)
			setNow(tLater.Add(time.Duration(5+i*5) * time.Minute))
			repNext, err := SweepRecovery(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if repNext.Recovered != 0 || len(workerLaunches) != 2 || len(orchLaunches) != 2 {
				t.Fatalf("post-release sweep %d (boot %s) launched replaced or duplicate items: rep=%+v workers=%v orchs=%v",
					i+1, boot, repNext, workerLaunches, orchLaunches)
			}
		}
	})

	t.Run("disabled_policy_per_item_capacity_failed_launch_and_launch_recheck_replacements", func(t *testing.T) {
		// Start with [recovery] enabled = false in dispatch.toml to verify policy-disabled binding first.
		setNow, setBoot := setupRecoveryEnv(t, "cap = 32\n\n[recovery]\nenabled = false\nmax_attempts = 3\nbackoff = \"30s\"\n")
		cfgPath := os.Getenv("HEV_DISPATCH_CONFIG")
		setBoot("boot-rev8-def-1")
		t0 := time.Date(2026, 12, 14, 2, 0, 0, 0, time.UTC)
		setNow(t0)

		polCtrlW := makePreUpgradeWorker(t, "pol-ctrl-w", t0, 92001)
		polRepStartW := makePreUpgradeWorker(t, "pol-rep-start-w", t0, 92002)
		polRepSupW := makePreUpgradeWorker(t, "pol-rep-sup-w", t0, 92003)

		polCtrlO := makeOrchestrator(t, "pol-ctrl-o", t0, 1, 92004, true)
		polRepStartO := makeOrchestrator(t, "pol-rep-start-o", t0, 1, 92005, true)
		polRepSupO := makeOrchestrator(t, "pol-rep-sup-o", t0, 1, 92006, true)

		var workerLaunches, orchLaunches []string
		failNames := map[string]bool{}
		raceMutateOnLaunch := map[string]func(dir string){}
		runLauncher = func(d, name string) error {
			if failNames[name] {
				return errors.New("simulated worker launch failure")
			}
			workerLaunches = append(workerLaunches, name)
			return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
		}
		recoveryOrchestratorLauncher = func(name string) error {
			if failNames[name] {
				return errors.New("simulated orchestrator launch failure")
			}
			orchLaunches = append(orchLaunches, name)
			return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
		}
		_ = polCtrlW
		_ = polCtrlO

		// 1. Policy-disabled sweep binds all 6 items without launching.
		setBoot("boot-rev8-def-2")
		setNow(t0.Add(time.Minute))
		repPol, err := SweepRecovery(context.Background())
		if err != nil || repPol.Recovered != 0 || len(workerLaunches) != 0 || len(orchLaunches) != 0 {
			t.Fatalf("policy-disabled sweep should not launch: err=%v rep=%+v", err, repPol)
		}
		// Mutate 2 workers and 2 orchestrators while policy-disabled.
		var m Meta
		_ = readJSON(filepath.Join(polRepStartW, "meta.json"), &m)
		m.Start = t0.Add(2 * time.Minute)
		_ = WriteJSON(filepath.Join(polRepStartW, "meta.json"), m)
		writeDeadSupervisorRecord(t, polRepSupW, 92999)

		st, _ := orchestratorState("pol-rep-start-o")
		st.Start = t0.Add(2 * time.Minute)
		_ = WriteJSON(filepath.Join(polRepStartO, "state.json"), st)
		writeDeadSupervisorRecord(t, polRepSupO, 92998)

		// Enable policy in dispatch.toml (cap = 1 temporarily to test cap deferral next, or cap = 32 now).
		if err := os.WriteFile(cfgPath, []byte("cap = 32\n\n[recovery]\nenabled = true\nmax_attempts = 3\nbackoff = \"30s\"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		setNow(t0.Add(3 * time.Minute))
		repPolOn, err := SweepRecovery(context.Background())
		if err != nil || repPolOn.Recovered != 2 ||
			strings.Join(workerLaunches, ",") != "pol-ctrl-w" ||
			strings.Join(orchLaunches, ",") != "pol-ctrl-o" {
			t.Fatalf("policy re-enable expected ONLY pol-ctrl-w and pol-ctrl-o, got err=%v rep=%+v w=%v o=%v",
				err, repPolOn, workerLaunches, orchLaunches)
		}

		// 2. Per-item disable BEFORE sweep -> mutate -> enable (and enable --reset).
		workerLaunches, orchLaunches = nil, nil
		t1 := t0.Add(10 * time.Minute)
		setNow(t1)
		_ = makePreUpgradeWorker(t, "itemdis-ctrl-w", t1, 93001)
		disRepW := makePreUpgradeWorker(t, "itemdis-rep-w", t1, 93002)
		disSupW := makePreUpgradeWorker(t, "itemdis-sup-w", t1, 93003)
		_ = makeOrchestrator(t, "itemdis-ctrl-o", t1, 1, 93004, true)
		disRepO := makeOrchestrator(t, "itemdis-rep-o", t1, 1, 93005, true)
		disSupO := makeOrchestrator(t, "itemdis-sup-o", t1, 1, 93006, true)

		for _, item := range []string{
			"itemdis-ctrl-w", "itemdis-rep-w", "itemdis-sup-w",
			"o-itemdis-ctrl-o", "o-itemdis-rep-o", "o-itemdis-sup-o",
		} {
			if _, err := ControlItemRecovery(item, true, false, "operator review"); err != nil {
				t.Fatal(err)
			}
		}
		// Sweep while per-item disabled -> 0 launches.
		if repDis, err := SweepRecovery(context.Background()); err != nil || repDis.Recovered != 0 {
			t.Fatalf("per-item disabled sweep launched work: err=%v rep=%+v", err, repDis)
		}
		// Mutate while disabled.
		_ = readJSON(filepath.Join(disRepW, "meta.json"), &m)
		m.SpanID = "9999eeee8888dddd"
		_ = WriteJSON(filepath.Join(disRepW, "meta.json"), m)
		writeDeadSupWithToken(t, disSupW, 93003, testAltDeadBootToken())

		stDis, _ := orchestratorState("itemdis-rep-o")
		stDis.Rounds = 4
		_ = WriteJSON(filepath.Join(disRepO, "state.json"), stDis)
		writeDeadSupWithToken(t, disSupO, 93006, testAltDeadBootToken())

		for _, item := range []string{
			"itemdis-ctrl-w", "itemdis-rep-w", "itemdis-sup-w",
			"o-itemdis-ctrl-o", "o-itemdis-rep-o", "o-itemdis-sup-o",
		} {
			if _, err := ControlItemRecovery(item, false, true, ""); err != nil {
				t.Fatal(err)
			}
		}
		setNow(t1.Add(time.Minute))
		repEn, err := SweepRecovery(context.Background())
		if err != nil || repEn.Recovered != 2 ||
			strings.Join(workerLaunches, ",") != "itemdis-ctrl-w" ||
			strings.Join(orchLaunches, ",") != "itemdis-ctrl-o" {
			t.Fatalf("per-item enable expected ONLY itemdis-ctrl-w and itemdis-ctrl-o, got err=%v rep=%+v w=%v o=%v",
				err, repEn, workerLaunches, orchLaunches)
		}

		// 3. Capacity deferral (cap = 3, already 3 live workers running from earlier substeps!) -> bind -> mutate -> raise cap.
		workerLaunches, orchLaunches = nil, nil
		t2 := t0.Add(20 * time.Minute)
		setNow(t2)
		if err := os.WriteFile(cfgPath, []byte("cap = 1\n\n[recovery]\nenabled = true\nmax_attempts = 3\nbackoff = \"30s\"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		_ = makePreUpgradeWorker(t, "cap-ctrl-w", t2, 94001)
		capRepStartW := makePreUpgradeWorker(t, "cap-rep-start-w", t2, 94002)
		capRepSupW := makePreUpgradeWorker(t, "cap-rep-sup-w", t2, 94003)

		// Because pol-ctrl-w and itemdis-ctrl-w are live (os.Getpid()), cap=1 defers all 3 new worker candidates and binds them!
		repCap, err := SweepRecovery(context.Background())
		if err != nil || repCap.Recovered != 0 || repCap.Deferred < 3 {
			t.Fatalf("cap-deferred sweep expected 0 launches and >=3 deferrals, got err=%v rep=%+v", err, repCap)
		}
		_ = readJSON(filepath.Join(capRepStartW, "meta.json"), &m)
		m.Start = t2.Add(time.Minute)
		_ = WriteJSON(filepath.Join(capRepStartW, "meta.json"), m)
		writeDeadSupervisorRecord(t, capRepSupW, 94999)

		if err := os.WriteFile(cfgPath, []byte("cap = 32\n\n[recovery]\nenabled = true\nmax_attempts = 3\nbackoff = \"30s\"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		setNow(t2.Add(2 * time.Minute))
		repCapFree, err := SweepRecovery(context.Background())
		if err != nil || repCapFree.Recovered != 1 || strings.Join(workerLaunches, ",") != "cap-ctrl-w" {
			t.Fatalf("cap release expected ONLY cap-ctrl-w, got err=%v rep=%+v w=%v", err, repCapFree, workerLaunches)
		}

		// 4. Failed launch + backoff deferral across same-boot rescan and new boot -> mutate -> backoff expires.
		workerLaunches, orchLaunches = nil, nil
		t3 := t0.Add(30 * time.Minute)
		setNow(t3)
		_ = makePreUpgradeWorker(t, "fl-ctrl-w", t3, 95001)
		flRepStartW := makePreUpgradeWorker(t, "fl-rep-start-w", t3, 95002)
		flRepSupW := makePreUpgradeWorker(t, "fl-rep-sup-w", t3, 95003)
		_ = makeOrchestrator(t, "fl-ctrl-o", t3, 1, 95004, true)
		flRepRoundO := makeOrchestrator(t, "fl-rep-round-o", t3, 1, 95005, true)
		flRepSupO := makeOrchestrator(t, "fl-rep-sup-o", t3, 1, 95006, true)

		for _, fn := range []string{"fl-ctrl-w", "fl-rep-start-w", "fl-rep-sup-w", "fl-ctrl-o", "fl-rep-round-o", "fl-rep-sup-o"} {
			failNames[fn] = true
		}
		repFail, err := SweepRecovery(context.Background())
		if err == nil || repFail.Recovered != 0 || repFail.Failed != 6 {
			t.Fatalf("failed-launch sweep expected launch error, 6 failures and 0 recoveries, got err=%v rep=%+v", err, repFail)
		}
		failNames = map[string]bool{}

		// Same-boot rescan 10s later (inside 30s backoff) must launch 0.
		setNow(t3.Add(10 * time.Second))
		if repBackoff, err := SweepRecovery(context.Background()); err != nil || repBackoff.Recovered != 0 {
			t.Fatalf("rescan inside backoff window launched work: err=%v rep=%+v", err, repBackoff)
		}

		// Mutate 2 workers and 2 orchestrators during backoff, then reboot past backoff!
		_ = readJSON(filepath.Join(flRepStartW, "meta.json"), &m)
		m.Start = t3.Add(15 * time.Second)
		_ = WriteJSON(filepath.Join(flRepStartW, "meta.json"), m)
		writeDeadSupervisorRecord(t, flRepSupW, 95999)

		stFl, _ := orchestratorState("fl-rep-round-o")
		stFl.Rounds = 3
		_ = WriteJSON(filepath.Join(flRepRoundO, "state.json"), stFl)
		writeDeadSupervisorRecord(t, flRepSupO, 95998)

		setBoot("boot-rev8-def-3")
		setNow(t3.Add(45 * time.Second))
		repRetry, err := SweepRecovery(context.Background())
		if err != nil || repRetry.Recovered != 2 ||
			strings.Join(workerLaunches, ",") != "fl-ctrl-w" ||
			strings.Join(orchLaunches, ",") != "fl-ctrl-o" {
			t.Fatalf("post-backoff sweep expected ONLY fl-ctrl-w and fl-ctrl-o, got err=%v rep=%+v w=%v o=%v",
				err, repRetry, workerLaunches, orchLaunches)
		}

		// 5. Direct pre-launch recheck race: recoverWorkerWithBoundLocked rejects metadata or supervisor mutation occurring before lockRoot launch!
		workerLaunches = nil
		t4 := t0.Add(40 * time.Minute)
		setNow(t4)
		raceWDir := makePreUpgradeWorker(t, "race-recheck-w", t4, 96001)
		raceBound := &RecoveryEvidence{
			Source:            "active",
			InterruptionKey:   "pre-upgrade-race",
			MetaStart:         t4,
			AttemptStart:      t4,
			SpanID:            "1111111111111111",
			LeaseBootID:       "boot-rev8-def-3",
			LeasePID:          96001,
			LeaseCreated:      testDeadBootToken(),
			SupervisorPresent: true,
			SupervisorPID:     96001,
			SupervisorCreated: testDeadBootToken(),
		}
		// Mutate supervisor.json alone right before recoverWorkerWithBoundLocked acquires locks.
		writeDeadSupervisorRecord(t, raceWDir, 96999)
		_ = raceMutateOnLaunch
		policyCfg, _ := Load(cfgPath)
		out, lerr := recoverWorkerWithBoundLocked("race-recheck-w", raceWDir, "pre-upgrade-race", raceBound, "boot-rev8-def-3", false, policyCfg, t4)
		if lerr != nil || out.attempt > 0 || out.skippedReason == "" || len(workerLaunches) != 0 {
			t.Fatalf("recoverWorkerWithBoundLocked must reject supervisor mutation at launch recheck: out=%+v err=%v launches=%v",
				out, lerr, workerLaunches)
		}
	})

	t.Run("first_observation_legacy_attribution_and_corrupt_or_conflicting_history_refused", func(t *testing.T) {
		setNow, setBoot := setupRecoveryEnv(t, "cap = 32\n")
		setBoot("boot-rev8-attr-1")
		t0 := time.Date(2026, 12, 14, 3, 0, 0, 0, time.UTC)
		setNow(t0)

		// Positive controls: single-attempt pre-upgrade worker and active pre-upgrade orchestrator.
		_ = makePreUpgradeWorker(t, "attr-pos-w", t0, 97001)
		_ = makeOrchestrator(t, "attr-pos-o", t0, 1, 97002, true)

		// Negative 0: Unenrolled dead supervisor.json (both worker and orchestrator, no recovery.json) -> refused.
		unenrolledW := createInterruptedWorkerFixture(t, "attr-neg-unenrolled-w", t0, true)
		_ = os.Remove(filepath.Join(unenrolledW, "result.json"))
		writeDeadSupervisorRecord(t, unenrolledW, 97008)
		unenrolledOSpec := strings.Replace(orchestratorExample, "name: release-train", "name: attr-neg-unenrolled-o", 1)
		if _, err := ApplyOrchestrator(unenrolledOSpec, false); err != nil {
			t.Fatal(err)
		}
		unenrolledODir := OrchestratorDir("attr-neg-unenrolled-o")
		unenrolledOSt, _ := orchestratorState("attr-neg-unenrolled-o")
		unenrolledOSt.Start, unenrolledOSt.Rounds, unenrolledOSt.State = t0, 1, "running"
		_ = WriteJSON(filepath.Join(unenrolledODir, "state.json"), unenrolledOSt)
		writeDeadSupervisorRecord(t, unenrolledODir, 97009)

		// Negative 1: Re-applied/dormant non-Climb orchestrator in state="ready" with leftover dead supervisor.json and no recovery.json.
		readyOSpec := strings.Replace(orchestratorExample, "name: release-train", "name: attr-neg-ready-o", 1)
		if _, err := ApplyOrchestrator(readyOSpec, false); err != nil {
			t.Fatal(err)
		}
		writeDeadSupervisorRecord(t, OrchestratorDir("attr-neg-ready-o"), 97010)

		// Negative 2: Multi-attempt reworked worker (m.Lineage < m.Start, no result.json, no recovery.json) + leftover dead supervisor.json.
		reworkWDir := makePreUpgradeWorker(t, "attr-neg-reworked-w", t0, 97011)
		_ = os.Remove(filepath.Join(reworkWDir, "recovery.json"))
		var m Meta
		_ = readJSON(filepath.Join(reworkWDir, "meta.json"), &m)
		m.Lineage = t0.Add(-30 * time.Minute).UTC().Format(time.RFC3339Nano)
		_ = WriteJSON(filepath.Join(reworkWDir, "meta.json"), m)

		// Negative 3: Multi-attempt worker with 2 history.json entries, no result.json, no recovery.json + dead supervisor.json.
		histMultiWDir := makePreUpgradeWorker(t, "attr-neg-multi-hist-w", t0, 97012)
		_ = os.Remove(filepath.Join(histMultiWDir, "recovery.json"))
		var mHist Meta
		_ = readJSON(filepath.Join(histMultiWDir, "meta.json"), &mHist)
		mPrev := mHist
		mPrev.Start = t0.Add(-20 * time.Minute)
		mPrev.SpanID = "0000111122223333"
		_ = WriteJSON(filepath.Join(histMultiWDir, "history.json"), History{
			Attempts: []Attempt{
				{Number: 1, Revision: 1, Meta: mPrev},
				{Number: 2, Revision: 1, Meta: mHist},
			},
		})

		// Negative 4: Worker with archived result.json.<stamp>, no current result.json, no recovery.json + dead supervisor.json.
		archWDir := makePreUpgradeWorker(t, "attr-neg-archived-res-w", t0, 97013)
		_ = os.Remove(filepath.Join(archWDir, "recovery.json"))
		_ = WriteJSON(filepath.Join(archWDir, "result.json.20261214T020000Z"), Result{
			Start: t0.Add(-time.Hour), End: t0.Add(-50 * time.Minute), ExitCode: 1,
		})

		// Negative 5: Corrupt recovery.json (ControlItemRecovery must also return error and NOT overwrite corrupt recovery.json!).
		corruptRecWDir := makePreUpgradeWorker(t, "attr-neg-corrupt-rec-w", t0, 97014)
		if err := os.WriteFile(filepath.Join(corruptRecWDir, "recovery.json"), []byte("{corrupt-json"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := ControlItemRecovery("attr-neg-corrupt-rec-w", false, true, ""); err == nil {
			t.Fatal("ControlItemRecovery must fail closed on corrupt recovery.json instead of overwriting it")
		}

		// Negative 6: Corrupt history.json and corrupt archived result.json.<stamp> even WITH a matching lease!
		corruptHistWDir := makeLeasedWorker(t, "attr-neg-corrupt-hist-w", t0, 97015, false)
		_ = os.WriteFile(filepath.Join(corruptHistWDir, "history.json"), []byte("[broken"), 0600)

		corruptArchWDir := makeLeasedWorker(t, "attr-neg-corrupt-arch-w", t0, 97016, false)
		_ = os.WriteFile(filepath.Join(corruptArchWDir, "result.json.bad"), []byte("{broken"), 0600)

		// Negative 7: Malformed supervisor.exited.json present alongside dead supervisor.json on leased worker & orchestrator.
		exitedWDir := makePreUpgradeWorker(t, "attr-neg-sup-exited-w", t0, 97017)
		_ = os.WriteFile(filepath.Join(exitedWDir, supervisorExitFile), []byte(`{corrupt-exit`), 0600)
		exitedODir := makeOrchestrator(t, "attr-neg-sup-exited-o", t0, 1, 97018, true)
		_ = os.WriteFile(filepath.Join(exitedODir, supervisorExitFile), []byte(`{corrupt-exit`), 0600)

		setBoot("boot-rev8-attr-2")
		setNow(t0.Add(2 * time.Minute))

		var workerLaunches, orchLaunches []string
		runLauncher = func(d, name string) error {
			workerLaunches = append(workerLaunches, name)
			return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
		}
		recoveryOrchestratorLauncher = func(name string) error {
			orchLaunches = append(orchLaunches, name)
			return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
		}

		rep, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if rep.Recovered != 2 ||
			strings.Join(workerLaunches, ",") != "attr-pos-w" ||
			strings.Join(orchLaunches, ",") != "attr-pos-o" {
			t.Fatalf("expected ONLY attr-pos-w and attr-pos-o, got rep=%+v w=%v o=%v", rep, workerLaunches, orchLaunches)
		}
	})
}

func TestMultiMoveDurabilityExhaustionPreservesBoundEvidenceAndOperatorReset(t *testing.T) {
	t.Run("four_sequential_moves_exhaustion_preserves_evidence_and_post_exhaustion_reset", func(t *testing.T) {
		// Keep default bounds: max_attempts = 3, backoff = 30s! Do NOT raise cap.
		setNow, setBoot := setupRecoveryEnv(t, "cap = 16\n\n[recovery]\nenabled = true\nmax_attempts = 3\nbackoff = \"30s\"\nmax_backoff = \"10m\"\n")
		t0 := time.Date(2026, 12, 14, 4, 0, 0, 0, time.UTC)
		setBoot("boot-move-0")
		setNow(t0)

		// 1. Create the SAME one-shot worker and SAME sleeping/running orchestrator that will endure 4 physical moves.
		wDir := createInterruptedWorkerFixture(t, "move-seq-worker", t0, false)
		var origMeta Meta
		if err := readJSON(filepath.Join(wDir, "meta.json"), &origMeta); err != nil {
			t.Fatal(err)
		}
		origMeta.Timeout = 240 // 4h original timeout budget
		if err := WriteJSON(filepath.Join(wDir, "meta.json"), origMeta); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wDir, "inbox.md"), []byte("Keep uncommitted work safe across moves.\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(wDir, "wt", "progress.txt"), []byte("boot-0\n"), 0600); err != nil {
			t.Fatal(err)
		}
		// Start live on boot-move-0.
		if err := writeProcessRecord(filepath.Join(wDir, "supervisor.json"), os.Getpid()); err != nil {
			t.Fatal(err)
		}
		recordRecoveryActive(wDir, "run", "move-seq-worker", origMeta.Start, origMeta.SpanID, "running", 0)

		oSpec := strings.Replace(orchestratorExample, "name: release-train", "name: move-seq-orch", 1)
		if _, err := ApplyOrchestrator(oSpec, false); err != nil {
			t.Fatal(err)
		}
		oDir := OrchestratorDir("move-seq-orch")
		origSt, _ := orchestratorState("move-seq-orch")
		origSt.Start = t0
		origSt.Rounds = 1
		origSt.State = "waiting"
		origSt.Next = t0.Add(25 * time.Minute)
		if err := WriteJSON(filepath.Join(oDir, "state.json"), origSt); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(oDir, "checkpoint.md"), []byte("Goal: boot-0\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeProcessRecord(filepath.Join(oDir, "supervisor.json"), os.Getpid()); err != nil {
			t.Fatal(err)
		}
		recordRecoveryActive(oDir, "orch", "move-seq-orch", origSt.Start, "", "waiting", origSt.Rounds)

		var workerLaunches, orchLaunches int
		runLauncher = func(d, name string) error {
			if name == "move-seq-worker" {
				workerLaunches++
			}
			if err := writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid()); err != nil {
				return err
			}
			var cm Meta
			_ = readJSON(filepath.Join(d, "meta.json"), &cm)
			// Simulate the newly launched supervisor writing result.json and enrolling its live lease on this boot.
			_ = WriteJSON(filepath.Join(d, "result.json"), Result{
				Start: cm.Start, ExitCode: 1, Branch: cm.Branch, TraceID: cm.TraceID, SpanID: cm.SpanID,
			})
			recordRecoveryActive(d, "run", name, cm.Start, cm.SpanID, "running", 0)
			return nil
		}
		recoveryOrchestratorLauncher = func(name string) error {
			if name == "move-seq-orch" {
				orchLaunches++
			}
			d := OrchestratorDir(name)
			if err := writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid()); err != nil {
				return err
			}
			cst, _ := orchestratorState(name)
			recordRecoveryActive(d, "orch", name, cst.Start, "", cst.State, cst.Rounds)
			return nil
		}

		// Execute Moves 1, 2, and 3 (each 15 minutes apart on a new kernel boot ID).
		for move := 1; move <= 3; move++ {
			nowMove := t0.Add(time.Duration(move*15) * time.Minute)
			deadPID := 61000 + move*10
			// Power loss kills both live supervisors before shutdown cleanup.
			writeDeadSupervisorRecord(t, wDir, deadPID)
			// Re-sync lease PID/token as if deadPID had been the live PID on the outgoing boot before power cut.
			_, _ = updateRecoveryRecord(wDir, func(rec *RecoveryRecord, _ bool) bool {
				if rec.Active != nil {
					rec.Active.PID = deadPID
					rec.Active.Created = testDeadBootToken()
				}
				return true
			})
			writeDeadSupervisorRecord(t, oDir, deadPID+1)
			_, _ = updateRecoveryRecord(oDir, func(rec *RecoveryRecord, _ bool) bool {
				if rec.Active != nil {
					rec.Active.PID = deadPID + 1
					rec.Active.Created = testDeadBootToken()
				}
				return true
			})

			setBoot("boot-move-" + itoaTest(move))
			setNow(nowMove)

			// Startup sweep on new boot MUST recover immediately (no false 30s deferral!) and launch each exactly once.
			rep, err := SweepRecovery(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if rep.Recovered != 2 || workerLaunches != move || orchLaunches != move {
				t.Fatalf("move %d expected immediate recovery (w=%d o=%d), got rep=%+v w=%d o=%d",
					move, move, move, rep, workerLaunches, orchLaunches)
			}

			// Extra sweeps on the same boot while live launch ZERO duplicates.
			for extra := 1; extra <= 2; extra++ {
				setNow(nowMove.Add(time.Duration(extra) * time.Minute))
				repExtra, err := SweepRecovery(context.Background())
				if err != nil || repExtra.Recovered != 0 || workerLaunches != move || orchLaunches != move {
					t.Fatalf("move %d extra sweep %d duplicated launch: err=%v rep=%+v w=%d o=%d",
						move, extra, err, repExtra, workerLaunches, orchLaunches)
				}
			}

			// Simulate uncommitted worker progress and advancing orchestrator checkpoint/round on this boot.
			prevProg, _ := os.ReadFile(filepath.Join(wDir, "wt", "progress.txt"))
			_ = os.WriteFile(filepath.Join(wDir, "wt", "progress.txt"), append(prevProg, []byte("boot-"+itoaTest(move)+"\n")...), 0600)

			cst, _ := orchestratorState("move-seq-orch")
			cst.Rounds = 1 + move
			cst.State = "waiting"
			cst.Next = nowMove.Add(20 * time.Minute)
			_ = WriteJSON(filepath.Join(oDir, "state.json"), cst)
			_ = os.WriteFile(filepath.Join(oDir, "checkpoint.md"), []byte("Goal: boot-"+itoaTest(move)+"\n"), 0600)
			recordRecoveryActive(oDir, "orch", "move-seq-orch", cst.Start, "", "waiting", cst.Rounds)

			// Verify original Start budgets were NEVER reset!
			var cm Meta
			_ = readJSON(filepath.Join(wDir, "meta.json"), &cm)
			if !cm.Start.Equal(origMeta.Start) || cm.Timeout != 240 || cm.Recovered != move {
				t.Fatalf("move %d corrupted worker Start/Timeout/Recovered: %+v", move, cm)
			}
			if !cst.Start.Equal(origSt.Start) {
				t.Fatalf("move %d reset orchestrator Start: got %v want %v", move, cst.Start, origSt.Start)
			}
		}

		// Move 4 (4th distinct boot interruption): hits max_attempts = 3 -> MUST mark exhausted AND preserve bound evidence!
		nowMove4 := t0.Add(60 * time.Minute)
		writeDeadSupervisorRecord(t, wDir, 61040)
		_, _ = updateRecoveryRecord(wDir, func(rec *RecoveryRecord, _ bool) bool {
			rec.Active.PID, rec.Active.Created = 61040, testDeadBootToken()
			return true
		})
		writeDeadSupervisorRecord(t, oDir, 61041)
		_, _ = updateRecoveryRecord(oDir, func(rec *RecoveryRecord, _ bool) bool {
			rec.Active.PID, rec.Active.Created = 61041, testDeadBootToken()
			return true
		})

		setBoot("boot-move-4")
		setNow(nowMove4)
		repEx1, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if repEx1.Recovered != 0 || repEx1.Exhausted != 2 || workerLaunches != 3 || orchLaunches != 3 {
			t.Fatalf("move 4 sweep 1 expected 2 exhausted and 0 launches, got rep=%+v w=%d o=%d", repEx1, workerLaunches, orchLaunches)
		}

		// Repeated sweeps while exhausted (and across another boot boot-move-4b) MUST keep Status="exhausted",
		// launch 0, not re-emit Exhausted transitions, AND preserve Active + Bound evidence!
		for i, b := range []string{"boot-move-4", "boot-move-4b"} {
			setBoot(b)
			setNow(nowMove4.Add(time.Duration(i+1) * time.Minute))
			repExNext, err := SweepRecovery(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if repExNext.Recovered != 0 || repExNext.Exhausted != 0 || workerLaunches != 3 || orchLaunches != 3 {
				t.Fatalf("exhausted repeat sweep %d unexpected report: %+v", i+1, repExNext)
			}
			for _, dir := range []string{wDir, oDir} {
				rec, ok := LoadRecoveryRecord(dir)
				if !ok || rec.Status != "exhausted" || rec.Attempts != 3 || rec.Active == nil || rec.Bound == nil {
					t.Fatalf("exhausted repeat sweep %d lost bound/active evidence for %s: ok=%v rec=%+v",
						i+1, filepath.Base(dir), ok, rec)
				}
			}
		}

		// Add negative exhausted items (stopped, completed, expired, and replaced metadata/supervisor)
		// to prove enable --reset ONLY allows genuine current unfinished work!
		negStopW := createInterruptedWorkerFixture(t, "move-neg-stop-w", nowMove4, false)
		_ = os.WriteFile(filepath.Join(negStopW, "stop"), []byte("stop"), 0600)
		_, _ = updateRecoveryRecord(negStopW, func(rec *RecoveryRecord, _ bool) bool {
			rec.Attempts, rec.Status = 3, "exhausted"
			return true
		})

		negDoneW := createInterruptedWorkerFixture(t, "move-neg-done-w", nowMove4, false)
		_ = os.WriteFile(filepath.Join(negDoneW, "status.md"), []byte("All finished.\ndone\n"), 0600)
		_, _ = updateRecoveryRecord(negDoneW, func(rec *RecoveryRecord, _ bool) bool {
			rec.Attempts, rec.Status = 3, "exhausted"
			return true
		})

		negReplacedW := createInterruptedWorkerFixture(t, "move-neg-replaced-w", nowMove4, false)
		_, _ = updateRecoveryRecord(negReplacedW, func(rec *RecoveryRecord, _ bool) bool {
			rec.Attempts, rec.Status = 3, "exhausted"
			rec.Bound = &RecoveryEvidence{
				Source: "active", InterruptionKey: "run-replaced-key", MetaStart: nowMove4, AttemptStart: nowMove4,
				SpanID: "1111111111111111", LeaseBootID: hostBootID(), LeasePID: 424240, LeaseCreated: testDeadBootToken(),
				SupervisorPresent: true, SupervisorPID: 424240, SupervisorCreated: testDeadBootToken(),
			}
			return true
		})
		// Mutate negReplacedW's SpanID after exhaustion!
		var negM Meta
		_ = readJSON(filepath.Join(negReplacedW, "meta.json"), &negM)
		negM.SpanID = "ffff0000eeee1111"
		_ = WriteJSON(filepath.Join(negReplacedW, "meta.json"), negM)

		negStopOSpec := strings.Replace(orchestratorExample, "name: release-train", "name: move-neg-stop-o", 1)
		_, _ = ApplyOrchestrator(negStopOSpec, false)
		negStopODir := OrchestratorDir("move-neg-stop-o")
		writeDeadSupervisorRecord(t, negStopODir, 61901)
		_ = os.WriteFile(filepath.Join(negStopODir, "stop"), []byte("stop"), 0600)

		negReplacedOSpec := strings.Replace(orchestratorExample, "name: release-train", "name: move-neg-replaced-o", 1)
		_, _ = ApplyOrchestrator(negReplacedOSpec, false)
		negReplacedODir := OrchestratorDir("move-neg-replaced-o")
		negOSt, _ := orchestratorState("move-neg-replaced-o")
		negOSt.Start, negOSt.Rounds, negOSt.State = nowMove4, 2, "running"
		_ = WriteJSON(filepath.Join(negReplacedODir, "state.json"), negOSt)
		writeDeadSupervisorRecord(t, negReplacedODir, 61902)
		_ = saveRecoveryRecord(negReplacedODir, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "move-neg-replaced-o", Status: "exhausted", Attempts: 3, FirstSeenAt: nowMove4,
			Active: &RecoveryLease{BootID: "boot-move-3", PID: 61902, Created: testDeadBootToken(), AttemptStart: nowMove4, Phase: "running", Round: 2, UpdatedAt: nowMove4},
			Bound: &RecoveryEvidence{
				Source: "active", InterruptionKey: "orch-replaced-key", MetaStart: nowMove4, AttemptStart: nowMove4, Round: 2,
				LeaseBootID: "boot-move-3", LeasePID: 61902, LeaseCreated: testDeadBootToken(),
				SupervisorPresent: true, SupervisorPID: 61902, SupervisorCreated: testDeadBootToken(),
			},
		})
		// Mutate supervisor.json ALONE after exhaustion!
		writeDeadSupervisorRecord(t, negReplacedODir, 61999)

		var otherLaunches []string
		prevRunLauncher := runLauncher
		runLauncher = func(d, name string) error {
			if name != "move-seq-worker" {
				otherLaunches = append(otherLaunches, name)
			}
			return prevRunLauncher(d, name)
		}
		prevOrchLauncher := recoveryOrchestratorLauncher
		recoveryOrchestratorLauncher = func(name string) error {
			if name != "move-seq-orch" {
				otherLaunches = append(otherLaunches, "o-"+name)
			}
			return prevOrchLauncher(name)
		}

		// Operator runs explicit reset (`hev dispatch recover enable <item> --reset`) on ALL items!
		for _, target := range []string{
			"move-seq-worker", "o-move-seq-orch",
			"move-neg-stop-w", "move-neg-done-w", "move-neg-replaced-w",
			"o-move-neg-stop-o", "o-move-neg-replaced-o",
		} {
			if _, err := ControlItemRecovery(target, false, true, ""); err != nil {
				t.Fatal(err)
			}
		}

		setNow(nowMove4.Add(5 * time.Minute))
		repAfterReset, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if repAfterReset.Recovered != 2 || workerLaunches != 4 || orchLaunches != 4 || len(otherLaunches) != 0 {
			t.Fatalf("post-exhaustion reset expected ONLY move-seq-worker & move-seq-orch (4th launch each), got rep=%+v w=%d o=%d other=%v",
				repAfterReset, workerLaunches, orchLaunches, otherLaunches)
		}

		// Verify all accumulated worktree progress across boots 0..3 is intact!
		progBytes, err := os.ReadFile(filepath.Join(wDir, "wt", "progress.txt"))
		if err != nil || string(progBytes) != "boot-0\nboot-1\nboot-2\nboot-3\n" {
			t.Fatalf("uncommitted worktree progress lost across 4 moves: err=%v got=%q", err, string(progBytes))
		}
		cpBytes, err := os.ReadFile(filepath.Join(oDir, "checkpoint.md"))
		if err != nil || string(cpBytes) != "Goal: boot-3\n" {
			t.Fatalf("orchestrator checkpoint lost across 4 moves: err=%v got=%q", err, string(cpBytes))
		}

		// Extra sweeps and even another enable --reset while still live launch 0 duplicates!
		if _, err := ControlItemRecovery("move-seq-worker", false, true, ""); err != nil {
			t.Fatal(err)
		}
		if _, err := ControlItemRecovery("o-move-seq-orch", false, true, ""); err != nil {
			t.Fatal(err)
		}
		setNow(nowMove4.Add(6 * time.Minute))
		if repIdle, err := SweepRecovery(context.Background()); err != nil || repIdle.Recovered != 0 || workerLaunches != 4 || orchLaunches != 4 {
			t.Fatalf("reset while live without new interruption launched duplicate: err=%v rep=%+v", err, repIdle)
		}
	})

	t.Run("proactive_reset_while_live_allows_fourth_move_and_refuses_terminal", func(t *testing.T) {
		setNow, setBoot := setupRecoveryEnv(t, "cap = 16\n\n[recovery]\nenabled = true\nmax_attempts = 3\nbackoff = \"30s\"\n")
		t0 := time.Date(2026, 12, 14, 6, 0, 0, 0, time.UTC)
		setBoot("boot-pro-3")
		setNow(t0)

		// Live worker, live orchestrator, and stopped worker already at Attempts=3 before a planned 4th physical move.
		wDir := createInterruptedWorkerFixture(t, "pro-live-w", t0, false)
		_ = writeProcessRecord(filepath.Join(wDir, "supervisor.json"), os.Getpid())
		recordRecoveryActive(wDir, "run", "pro-live-w", t0, "1111111111111111", "running", 0)
		_, _ = updateRecoveryRecord(wDir, func(rec *RecoveryRecord, _ bool) bool {
			rec.Attempts, rec.Status = 3, "recovered"
			rec.LastRecoveredAt = t0.Add(-10 * time.Minute)
			return true
		})

		stopWDir := createInterruptedWorkerFixture(t, "pro-stopped-w", t0, false)
		_ = os.WriteFile(filepath.Join(stopWDir, "stop"), []byte("stop"), 0600)
		_, _ = updateRecoveryRecord(stopWDir, func(rec *RecoveryRecord, _ bool) bool {
			rec.Attempts, rec.Status = 3, "recovered"
			return true
		})

		oSpec := strings.Replace(orchestratorExample, "name: release-train", "name: pro-live-o", 1)
		_, _ = ApplyOrchestrator(oSpec, false)
		oDir := OrchestratorDir("pro-live-o")
		st, _ := orchestratorState("pro-live-o")
		st.Start, st.Rounds, st.State = t0, 3, "waiting"
		st.Next = t0.Add(20 * time.Minute)
		_ = WriteJSON(filepath.Join(oDir, "state.json"), st)
		_ = writeProcessRecord(filepath.Join(oDir, "supervisor.json"), os.Getpid())
		recordRecoveryActive(oDir, "orch", "pro-live-o", t0, "", "waiting", 3)
		_, _ = updateRecoveryRecord(oDir, func(rec *RecoveryRecord, _ bool) bool {
			rec.Attempts, rec.Status = 3, "recovered"
			rec.LastRecoveredAt = t0.Add(-10 * time.Minute)
			return true
		})

		// Proactive reset WHILE LIVE before shutting down for Move 4.
		for _, target := range []string{"pro-live-w", "pro-stopped-w", "o-pro-live-o"} {
			if _, err := ControlItemRecovery(target, false, true, ""); err != nil {
				t.Fatal(err)
			}
		}

		var wLaunched, oLaunched []string
		runLauncher = func(d, name string) error {
			wLaunched = append(wLaunched, name)
			return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
		}
		recoveryOrchestratorLauncher = func(name string) error {
			oLaunched = append(oLaunched, name)
			return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
		}

		// Same-boot sweep while still live launches 0.
		if repLive, err := SweepRecovery(context.Background()); err != nil || repLive.Recovered != 0 {
			t.Fatalf("sweep while live after proactive reset must launch 0: err=%v rep=%+v", err, repLive)
		}

		// Simulate Move 4 power cut!
		writeDeadSupervisorRecord(t, wDir, 62001)
		_, _ = updateRecoveryRecord(wDir, func(rec *RecoveryRecord, _ bool) bool {
			rec.Active.PID, rec.Active.Created = 62001, testDeadBootToken()
			return true
		})
		writeDeadSupervisorRecord(t, oDir, 62002)
		_, _ = updateRecoveryRecord(oDir, func(rec *RecoveryRecord, _ bool) bool {
			rec.Active.PID, rec.Active.Created = 62002, testDeadBootToken()
			return true
		})

		setBoot("boot-pro-4")
		setNow(t0.Add(15 * time.Minute))
		repMove4, err := SweepRecovery(context.Background())
		if err != nil || repMove4.Recovered != 2 ||
			strings.Join(wLaunched, ",") != "pro-live-w" ||
			strings.Join(oLaunched, ",") != "pro-live-o" {
			t.Fatalf("move 4 after proactive reset expected pro-live-w & pro-live-o only, got err=%v rep=%+v w=%v o=%v",
				err, repMove4, wLaunched, oLaunched)
		}
	})
}

func TestSupervisorEvidenceAndCompleteLeaseRulesEnforcedForWorkerAndOrchestrator(t *testing.T) {
	writeDeadSupToken := func(t *testing.T, dir string, pid int, tok string) {
		t.Helper()
		writeDeadProcessFileWithToken(t, filepath.Join(dir, "supervisor.json"), pid, tok)
	}

	makeUncertainWorker := func(t *testing.T, name string, start time.Time, span string) string {
		t.Helper()
		dir := createInterruptedWorkerFixture(t, name, start, true)
		_ = os.Remove(filepath.Join(dir, "supervisor.json"))
		_ = os.Remove(filepath.Join(dir, "result.json"))
		_ = os.Remove(filepath.Join(dir, "recovery.json"))
		var m Meta
		if err := readJSON(filepath.Join(dir, "meta.json"), &m); err != nil {
			t.Fatal(err)
		}
		m.Start = start
		m.SpanID = span
		if err := WriteJSON(filepath.Join(dir, "meta.json"), m); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	makeRunningOrch := func(t *testing.T, name string, start time.Time, rounds int) string {
		t.Helper()
		specText := strings.Replace(orchestratorExample, "name: release-train", "name: "+name, 1)
		if _, err := ApplyOrchestrator(specText, false); err != nil {
			t.Fatal(err)
		}
		dir := OrchestratorDir(name)
		st, err := orchestratorState(name)
		if err != nil {
			t.Fatal(err)
		}
		st.Start = start
		st.Rounds = rounds
		st.State = "running"
		st.Next = start.Add(20 * time.Minute)
		if err := WriteJSON(filepath.Join(dir, "state.json"), st); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(dir, "supervisor.json"))
		_ = os.Remove(filepath.Join(dir, "recovery.json"))
		return dir
	}

	t.Run("deleted_supervisor_with_live_lease_same_and_cross_boot", func(t *testing.T) {
		setNow, setBoot := setupRecoveryEnv(t, "cap = 32\n")
		setBoot("boot-rev9-live-1")
		start := time.Date(2026, 12, 14, 7, 0, 0, 0, time.UTC)
		setNow(start.Add(2 * time.Minute))

		selfPID, selfCreated, err := currentProcessIdentity()
		if err != nil {
			t.Fatal(err)
		}

		// Negative 1: Live supervisor enrolled in rec.Active on SAME boot, then supervisor.json deleted
		// (write liveSameO/harness.json AFTER all ApplyOrchestrator calls so ApplyOrchestrator does not see selfPID as an active parent round!).
		liveSameW := createInterruptedWorkerFixture(t, "neg-live-nosup-same-w", start, false)
		_ = os.Remove(filepath.Join(liveSameW, "supervisor.json"))
		_ = saveRecoveryRecord(liveSameW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-live-nosup-same-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-rev9-live-1", PID: selfPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})

		liveSameO := makeRunningOrch(t, "neg-live-nosup-same-o", start, 1)
		_ = saveRecoveryRecord(liveSameO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "neg-live-nosup-same-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-rev9-live-1", PID: selfPID, Created: selfCreated,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		// Negative 2: Live supervisor.json intact on disk (matching controls from TestReviewSupervisorEvidence).
		liveIntactW := createInterruptedWorkerFixture(t, "neg-live-intact-w", start, false)
		_ = writeProcessRecord(filepath.Join(liveIntactW, "supervisor.json"), selfPID)
		_ = saveRecoveryRecord(liveIntactW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-live-intact-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-rev9-live-1", PID: selfPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})

		liveIntactO := makeRunningOrch(t, "neg-live-intact-o", start, 1)
		_ = writeProcessRecord(filepath.Join(liveIntactO, "supervisor.json"), selfPID)
		_ = saveRecoveryRecord(liveIntactO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "neg-live-intact-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-rev9-live-1", PID: selfPID, Created: selfCreated,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		// Negative 3: Same-boot live PID in rec.LastEnded and in rec.Bound with supervisor.json deleted.
		liveEndedW := createInterruptedWorkerFixture(t, "neg-live-ended-w", start, true)
		_ = os.Remove(filepath.Join(liveEndedW, "supervisor.json"))
		_ = WriteJSON(filepath.Join(liveEndedW, "result.json"), Result{
			Start: start, End: start.Add(time.Minute), ExitCode: 143, Branch: "d/neg-live-ended-w",
			TraceID: "0123456789abcdef0123456789abcdef", SpanID: "1111111111111111",
		})
		_ = saveRecoveryRecord(liveEndedW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-live-ended-w", Status: "active", FirstSeenAt: start,
			LastEnded: &RecoveryLease{
				BootID: "boot-rev9-live-1", PID: selfPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running",
				ChildSignaled: true, Signal: "terminated", UpdatedAt: start.Add(time.Minute),
			},
		})

		liveEndedO := makeRunningOrch(t, "neg-live-ended-o", start, 1)
		_ = saveRecoveryRecord(liveEndedO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "neg-live-ended-o", Status: "active", FirstSeenAt: start,
			LastEnded: &RecoveryLease{
				BootID: "boot-rev9-live-1", PID: selfPID, Created: selfCreated,
				AttemptStart: start, Phase: "running", Round: 1,
				ChildSignaled: true, Signal: "terminated", UpdatedAt: start.Add(time.Minute),
			},
		})

		liveBoundW := createInterruptedWorkerFixture(t, "neg-live-bound-w", start, true)
		_ = os.Remove(filepath.Join(liveBoundW, "supervisor.json"))
		_ = saveRecoveryRecord(liveBoundW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-live-bound-w", Status: "deferred", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-rev9-live-1", PID: selfPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
			Bound: &RecoveryEvidence{
				Source: "active", InterruptionKey: "live-bound-w-key", ObservedBootID: "boot-rev9-live-1", ObservedAt: start,
				MetaStart: start, AttemptStart: start, SpanID: "1111111111111111",
				LeaseBootID: "boot-rev9-live-1", LeasePID: selfPID, LeaseCreated: selfCreated,
			},
		})

		// Positive controls: supervisor.json DELETED, AND leased PID in same-boot rec.Active / cross-boot rec.LastEnded is confirmed DEAD.
		posDeadActW := createInterruptedWorkerFixture(t, "pos-dead-nosup-act-w", start, false)
		_ = os.Remove(filepath.Join(posDeadActW, "supervisor.json"))
		_ = saveRecoveryRecord(posDeadActW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "pos-dead-nosup-act-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-rev9-live-1", PID: 918201, Created: testDeadBootToken(),
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running",
				Interrupted: true, Signal: "terminated", UpdatedAt: start.Add(time.Minute),
			},
		})

		posDeadActO := makeRunningOrch(t, "pos-dead-nosup-act-o", start, 1)
		_ = saveRecoveryRecord(posDeadActO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "pos-dead-nosup-act-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-rev9-live-1", PID: 918202, Created: testDeadBootToken(),
				AttemptStart: start, Phase: "running", Round: 1,
				Interrupted: true, Signal: "terminated", UpdatedAt: start.Add(time.Minute),
			},
		})

		posDeadEndW := createInterruptedWorkerFixture(t, "pos-dead-nosup-end-w", start, true)
		_ = os.Remove(filepath.Join(posDeadEndW, "supervisor.json"))
		_ = WriteJSON(filepath.Join(posDeadEndW, "result.json"), Result{
			Start: start, End: start.Add(time.Minute), ExitCode: 143, Branch: "d/pos-dead-nosup-end-w",
			TraceID: "0123456789abcdef0123456789abcdef", SpanID: "1111111111111111",
		})
		_ = saveRecoveryRecord(posDeadEndW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "pos-dead-nosup-end-w", Status: "active", FirstSeenAt: start,
			LastEnded: &RecoveryLease{
				BootID: "boot-rev9-prior", PID: 918203, Created: testDeadBootToken(),
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running",
				ChildSignaled: true, Signal: "terminated", UpdatedAt: start.Add(time.Minute),
			},
		})

		posDeadEndO := makeRunningOrch(t, "pos-dead-nosup-end-o", start, 1)
		_ = saveRecoveryRecord(posDeadEndO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "pos-dead-nosup-end-o", Status: "active", FirstSeenAt: start,
			LastEnded: &RecoveryLease{
				BootID: "boot-rev9-prior", PID: 918204, Created: testDeadBootToken(),
				AttemptStart: start, Phase: "running", Round: 1,
				ChildSignaled: true, Signal: "terminated", UpdatedAt: start.Add(time.Minute),
			},
		})

		// Now that all ApplyOrchestrator calls are done, attach live harness.json to liveSameW and liveSameO.
		_ = writeProcessRecord(filepath.Join(liveSameW, "harness.json"), selfPID)
		_ = writeProcessRecord(filepath.Join(liveSameO, "harness.json"), selfPID)

		var workerLaunches, orchLaunches []string
		runLauncher = func(d, name string) error {
			workerLaunches = append(workerLaunches, name)
			return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
		}
		recoveryOrchestratorLauncher = func(name string) error {
			orchLaunches = append(orchLaunches, name)
			return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
		}

		// SweepDiedRuns must NOT emit a false died notice when supervisor.json is deleted while lease PID is live.
		if err := sweepDiedRuns(context.Background(), start.Add(-time.Minute), func(context.Context, []string, Meta, Result) error { return nil }); err != nil {
			t.Fatal(err)
		}
		diedLive := 0
		if err := sweepDiedRuns(context.Background(), start.Add(2*time.Minute), func(_ context.Context, _ []string, m Meta, _ Result) error {
			if strings.HasPrefix(m.Name, "neg-live-") {
				diedLive++
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if diedLive != 0 {
			t.Fatalf("SweepDiedRuns notified live-lease worker with deleted supervisor.json: %d", diedLive)
		}

		// Direct recoverWorkerLocked launch recheck must ALSO refuse live lease when supervisor.json is absent.
		policy, err := recoveryPolicy()
		if err != nil {
			t.Fatal(err)
		}
		if out, lerr := recoverWorkerLocked("neg-live-nosup-same-w", liveSameW, "manual-key", "boot-rev9-live-1", false, policy, start.Add(2*time.Minute)); lerr != nil || out.skippedReason == "" || len(workerLaunches) != 0 {
			t.Fatalf("recoverWorkerLocked must refuse live leased PID even without supervisor.json, got out=%+v err=%v", out, lerr)
		}

		rep1, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		wantW := "pos-dead-nosup-act-w,pos-dead-nosup-end-w"
		wantO := "pos-dead-nosup-act-o,pos-dead-nosup-end-o"
		if rep1.Recovered != 4 ||
			strings.Join(workerLaunches, ",") != wantW ||
			strings.Join(orchLaunches, ",") != wantO {
			t.Fatalf("expected ONLY confirmed-dead leased controls (%s / %s), got rep=%+v w=%v o=%v",
				wantW, wantO, rep1, workerLaunches, orchLaunches)
		}

		// Verify live-leased items preserved rec.Active and harness.json untouched.
		for _, d := range []string{liveSameW, liveSameO} {
			if !exists(filepath.Join(d, "harness.json")) {
				t.Fatalf("live harness.json in %s was improperly removed!", filepath.Base(d))
			}
			rec, ok := LoadRecoveryRecord(d)
			if !ok || rec.Active == nil || rec.Active.PID != selfPID {
				t.Fatalf("live rec.Active in %s was clobbered: %+v", filepath.Base(d), rec)
			}
		}

		// Repeated sweep on same boot still launches 0 duplicates and 0 live-leased items.
		setNow(start.Add(5 * time.Minute))
		if rep2, err := SweepRecovery(context.Background()); err != nil || rep2.Recovered != 0 || len(workerLaunches) != 2 || len(orchLaunches) != 2 {
			t.Fatalf("sweep 2 duplicated or launched live-leased item: err=%v rep=%+v w=%v o=%v", err, rep2, workerLaunches, orchLaunches)
		}
	})

	t.Run("incomplete_partial_and_pending_leases_within_and_after_grace", func(t *testing.T) {
		setNow, setBoot := setupRecoveryEnv(t, "cap = 64\n")
		setBoot("boot-rev9-part-1")
		start := time.Date(2026, 12, 14, 8, 0, 0, 0, time.UTC)
		// Start sweep within launchGrace (+3s), then sweep past launchGrace (+5m), then across reboot (+10m).
		setNow(start.Add(3 * time.Second))

		startJSON, err := json.Marshal(start)
		if err != nil {
			t.Fatal(err)
		}
		ts := string(startJSON)

		badLeasePayloads := []struct {
			tag      string
			workerJS string
			orchJS   string
		}{
			{
				tag:      "timestamp-and-round-only",
				workerJS: `{"version":1,"kind":"run","status":"active","active":{"attempt_start":` + ts + `,"span_id":"1111111111111111","phase":"running","round":0}}`,
				orchJS:   `{"version":1,"kind":"orch","status":"active","active":{"attempt_start":` + ts + `,"phase":"running","round":1}}`,
			},
			{
				tag:      "pid-zero",
				workerJS: `{"version":1,"kind":"run","status":"active","active":{"boot_id":"boot-rev9-part-1","pid":0,"created":"` + testDeadBootToken() + `","attempt_start":` + ts + `,"span_id":"1111111111111111","phase":"running"}}`,
				orchJS:   `{"version":1,"kind":"orch","status":"active","active":{"boot_id":"boot-rev9-part-1","pid":0,"created":"` + testDeadBootToken() + `","attempt_start":` + ts + `,"phase":"running","round":1}}`,
			},
			{
				tag:      "pid-negative",
				workerJS: `{"version":1,"kind":"run","status":"active","active":{"boot_id":"boot-rev9-part-1","pid":-7,"created":"` + testDeadBootToken() + `","attempt_start":` + ts + `,"span_id":"1111111111111111","phase":"running"}}`,
				orchJS:   `{"version":1,"kind":"orch","status":"active","active":{"boot_id":"boot-rev9-part-1","pid":-7,"created":"` + testDeadBootToken() + `","attempt_start":` + ts + `,"phase":"running","round":1}}`,
			},
			{
				tag:      "missing-created",
				workerJS: `{"version":1,"kind":"run","status":"active","active":{"boot_id":"boot-rev9-part-1","pid":93001,"attempt_start":` + ts + `,"span_id":"1111111111111111","phase":"running"}}`,
				orchJS:   `{"version":1,"kind":"orch","status":"active","active":{"boot_id":"boot-rev9-part-1","pid":93002,"attempt_start":` + ts + `,"phase":"running","round":1}}`,
			},
			{
				tag:      "zero-created",
				workerJS: `{"version":1,"kind":"run","status":"active","active":{"boot_id":"boot-rev9-part-1","pid":93003,"created":"0","attempt_start":` + ts + `,"span_id":"1111111111111111","phase":"running"}}`,
				orchJS:   `{"version":1,"kind":"orch","status":"active","active":{"boot_id":"boot-rev9-part-1","pid":93004,"created":"0","attempt_start":` + ts + `,"phase":"running","round":1}}`,
			},
			{
				tag:      "missing-boot-id",
				workerJS: `{"version":1,"kind":"run","status":"active","active":{"pid":93005,"created":"` + testDeadBootToken() + `","attempt_start":` + ts + `,"span_id":"1111111111111111","phase":"running"}}`,
				orchJS:   `{"version":1,"kind":"orch","status":"active","active":{"pid":93006,"created":"` + testDeadBootToken() + `","attempt_start":` + ts + `,"phase":"running","round":1}}`,
			},
			{
				tag:      "missing-attempt-start",
				workerJS: `{"version":1,"kind":"run","status":"active","active":{"boot_id":"boot-rev9-part-1","pid":93007,"created":"` + testDeadBootToken() + `","span_id":"1111111111111111","phase":"running"}}`,
				orchJS:   `{"version":1,"kind":"orch","status":"active","active":{"boot_id":"boot-rev9-part-1","pid":93008,"created":"` + testDeadBootToken() + `","phase":"running","round":1}}`,
			},
			{
				tag:      "interrupted-without-signal",
				workerJS: `{"version":1,"kind":"run","status":"active","active":{"boot_id":"boot-rev9-part-1","pid":93009,"created":"` + testDeadBootToken() + `","attempt_start":` + ts + `,"span_id":"1111111111111111","interrupted":true}}`,
				orchJS:   `{"version":1,"kind":"orch","status":"active","active":{"boot_id":"boot-rev9-part-1","pid":93010,"created":"` + testDeadBootToken() + `","attempt_start":` + ts + `,"round":1,"interrupted":true}}`,
			},
			{
				tag:      "child-signaled-without-signal",
				workerJS: `{"version":1,"kind":"run","status":"active","last_ended":{"boot_id":"boot-rev9-part-1","pid":93011,"created":"` + testDeadBootToken() + `","attempt_start":` + ts + `,"span_id":"1111111111111111","child_signaled":true,"updated_at":` + ts + `}}`,
				orchJS:   `{"version":1,"kind":"orch","status":"active","last_ended":{"boot_id":"boot-rev9-part-1","pid":93012,"created":"` + testDeadBootToken() + `","attempt_start":` + ts + `,"round":1,"child_signaled":true,"updated_at":` + ts + `}}`,
			},
			{
				tag:      "pending-launch-without-active",
				workerJS: `{"version":1,"kind":"run","status":"recovered","attempts":1,"last_interruption_key":"prior","pending_launch":{"boot_id":"boot-rev9-part-1","attempt_start":` + ts + `,"span_id":"1111111111111111","phase":"running","committed_at":` + ts + `}}`,
				orchJS:   `{"version":1,"kind":"orch","status":"recovered","attempts":1,"last_interruption_key":"prior","pending_launch":{"boot_id":"boot-rev9-part-1","attempt_start":` + ts + `,"phase":"running","round":1,"committed_at":` + ts + `}}`,
			},
			{
				tag:      "active-status-nil-lease",
				workerJS: `{"version":1,"kind":"run","status":"active","first_seen_at":` + ts + `}`,
				orchJS:   `{"version":1,"kind":"orch","status":"active","first_seen_at":` + ts + `}`,
			},
			{
				tag:      "truncated-json-write",
				workerJS: `{"version":1,"kind":"run","status":"active","active":{"boot_id":"boot-rev9-part-1"`,
				orchJS:   `{"version":1,"kind":"orch","status":"active","active":{"boot_id":"boot-rev9-part-1"`,
			},
		}

		for _, tc := range badLeasePayloads {
			wDir := makeUncertainWorker(t, "neg-part-w-"+tc.tag, start, "1111111111111111")
			if err := os.WriteFile(filepath.Join(wDir, "recovery.json"), []byte(tc.workerJS), 0600); err != nil {
				t.Fatal(err)
			}
			oDir := makeRunningOrch(t, "neg-part-o-"+tc.tag, start, 1)
			if err := os.WriteFile(filepath.Join(oDir, "recovery.json"), []byte(tc.orchJS), 0600); err != nil {
				t.Fatal(err)
			}
		}

		// Also test pending scheduled launch (supervisor-launch.json) without an Active lease:
		// deferred within grace (+3s), then skipped ("launch unconfirmed") past grace (+5m), NEVER launched!
		schedUnconfW := makeUncertainWorker(t, "neg-sched-unconf-w", start, "1111111111111111")
		_ = WriteJSON(filepath.Join(schedUnconfW, supervisorLaunchFile), supervisorLaunch{Task: "hev-test-w"})
		schedUnconfO := makeRunningOrch(t, "neg-sched-unconf-o", start, 1)
		_ = WriteJSON(filepath.Join(schedUnconfO, supervisorLaunchFile), supervisorLaunch{Task: "hev-test-o"})

		// Also test truncated supervisor-launch.json write even WITH a complete lease -> refused!
		malLaunchW := makeUncertainWorker(t, "neg-mallaunch-w", start, "1111111111111111")
		writeDeadSupervisorRecord(t, malLaunchW, 93201)
		_ = saveRecoveryRecord(malLaunchW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-mallaunch-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{BootID: "boot-rev9-part-1", PID: 93201, Created: testDeadBootToken(), AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start},
		})
		_ = os.WriteFile(filepath.Join(malLaunchW, supervisorLaunchFile), []byte(`{"task":`), 0600)

		malLaunchO := makeRunningOrch(t, "neg-mallaunch-o", start, 1)
		writeDeadSupervisorRecord(t, malLaunchO, 93202)
		_ = saveRecoveryRecord(malLaunchO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "neg-mallaunch-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{BootID: "boot-rev9-part-1", PID: 93202, Created: testDeadBootToken(), AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start},
		})
		_ = os.WriteFile(filepath.Join(malLaunchO, supervisorLaunchFile), []byte(`{"task":`), 0600)

		// Matching positive controls: uncertain worker & running orchestrator with COMPLETE confirmed leases!
		posCompW := makeUncertainWorker(t, "pos-complete-lease-w", start, "1111111111111111")
		writeDeadSupervisorRecord(t, posCompW, 93301)
		_ = saveRecoveryRecord(posCompW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "pos-complete-lease-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-rev9-part-1", PID: 93301, Created: testDeadBootToken(),
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})

		posCompO := makeRunningOrch(t, "pos-complete-lease-o", start, 1)
		writeDeadSupervisorRecord(t, posCompO, 93302)
		_ = saveRecoveryRecord(posCompO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "pos-complete-lease-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-rev9-part-1", PID: 93302, Created: testDeadBootToken(),
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		var workerLaunches, orchLaunches []string
		runLauncher = func(d, name string) error {
			workerLaunches = append(workerLaunches, name)
			return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
		}
		recoveryOrchestratorLauncher = func(name string) error {
			orchLaunches = append(orchLaunches, name)
			return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
		}

		// Sweep 1 within launchGrace (+3s): ONLY the 2 complete-lease controls launch; scheduled-launch items defer; partial leases skip!
		rep1, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if rep1.Recovered != 2 ||
			strings.Join(workerLaunches, ",") != "pos-complete-lease-w" ||
			strings.Join(orchLaunches, ",") != "pos-complete-lease-o" {
			t.Fatalf("within-grace sweep expected ONLY complete-lease controls, got rep=%+v w=%v o=%v",
				rep1, workerLaunches, orchLaunches)
		}

		// Sweep 2 well past launchGrace (+5m) AND Sweep 3 across new BootID (+10m): ZERO additional launches!
		setNow(start.Add(5 * time.Minute))
		if rep2, err := SweepRecovery(context.Background()); err != nil || rep2.Recovered != 0 || len(workerLaunches) != 1 || len(orchLaunches) != 1 {
			t.Fatalf("post-grace sweep launched incomplete or unconfirmed item: err=%v rep=%+v w=%v o=%v",
				err, rep2, workerLaunches, orchLaunches)
		}
		setBoot("boot-rev9-part-2")
		setNow(start.Add(10 * time.Minute))
		if rep3, err := SweepRecovery(context.Background()); err != nil || rep3.Recovered != 0 || len(workerLaunches) != 1 || len(orchLaunches) != 1 {
			t.Fatalf("cross-boot post-grace sweep launched incomplete or unconfirmed item: err=%v rep=%+v w=%v o=%v",
				err, rep3, workerLaunches, orchLaunches)
		}
	})

	t.Run("unenrolled_old_dead_supervisor_mismatched_identity_and_failed_startup_refused", func(t *testing.T) {
		setNow, setBoot := setupRecoveryEnv(t, "cap = 64\n")
		setBoot("boot-rev9-old-1")
		start := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
		setNow(start)

		// Negative 1 (Exact TestReviewSupervisorEvidence probe 3):
		// Dead supervisor.json predating meta.json / state.json by 24 hours with no recovery.json.
		oldMtime := start.Add(-24 * time.Hour)
		oldSupW := makeUncertainWorker(t, "neg-old-mtime-sup-w", start, "1111111111111111")
		writeDeadSupervisorRecord(t, oldSupW, 94001)
		_ = os.Chtimes(filepath.Join(oldSupW, "supervisor.json"), oldMtime, oldMtime)
		_ = os.Chtimes(filepath.Join(oldSupW, "meta.json"), start, start)

		oldSupO := makeRunningOrch(t, "neg-old-mtime-sup-o", start, 1)
		writeDeadSupervisorRecord(t, oldSupO, 94002)
		_ = os.Chtimes(filepath.Join(oldSupO, "supervisor.json"), oldMtime, oldMtime)
		_ = os.Chtimes(filepath.Join(oldSupO, "state.json"), start, start)

		// Negative 2: Unenrolled dead supervisor.json with NEWER mtime than meta.json / state.json (proving no metadata+mtime heuristic).
		newMtime := start.Add(5 * time.Minute)
		newSupW := makeUncertainWorker(t, "neg-new-mtime-sup-w", start, "1111111111111111")
		writeDeadSupervisorRecord(t, newSupW, 94003)
		_ = os.Chtimes(filepath.Join(newSupW, "supervisor.json"), newMtime, newMtime)

		newSupO := makeRunningOrch(t, "neg-new-mtime-sup-o", start, 1)
		writeDeadSupervisorRecord(t, newSupO, 94004)
		_ = os.Chtimes(filepath.Join(newSupO, "supervisor.json"), newMtime, newMtime)

		// Negative 3: Stale/mismatched supervisor.json PID or Created token vs complete rec.Active.
		misPIDW := makeUncertainWorker(t, "neg-mismatch-pid-w", start, "1111111111111111")
		writeDeadSupToken(t, misPIDW, 94999, testDeadBootToken())
		_ = saveRecoveryRecord(misPIDW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-mismatch-pid-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{BootID: "boot-rev9-old-1", PID: 94011, Created: testDeadBootToken(), AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start},
		})

		misTokW := makeUncertainWorker(t, "neg-mismatch-tok-w", start, "1111111111111111")
		writeDeadSupToken(t, misTokW, 94012, testAltDeadBootToken())
		_ = saveRecoveryRecord(misTokW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-mismatch-tok-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{BootID: "boot-rev9-old-1", PID: 94012, Created: testDeadBootToken(), AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start},
		})

		misPIDO := makeRunningOrch(t, "neg-mismatch-pid-o", start, 1)
		writeDeadSupToken(t, misPIDO, 94998, testDeadBootToken())
		_ = saveRecoveryRecord(misPIDO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "neg-mismatch-pid-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{BootID: "boot-rev9-old-1", PID: 94013, Created: testDeadBootToken(), AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start},
		})

		misTokO := makeRunningOrch(t, "neg-mismatch-tok-o", start, 1)
		writeDeadSupToken(t, misTokO, 94014, testAltDeadBootToken())
		_ = saveRecoveryRecord(misTokO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "neg-mismatch-tok-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{BootID: "boot-rev9-old-1", PID: 94014, Created: testDeadBootToken(), AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start},
		})

		// Negative 4: Missing/mismatched SpanID on worker lease and non-empty SpanID on orchestrator lease.
		emptyLeaseSpanW := makeUncertainWorker(t, "neg-empty-lease-span-w", start, "1111111111111111")
		writeDeadSupervisorRecord(t, emptyLeaseSpanW, 94021)
		_ = saveRecoveryRecord(emptyLeaseSpanW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-empty-lease-span-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{BootID: "boot-rev9-old-1", PID: 94021, Created: testDeadBootToken(), AttemptStart: start, SpanID: "", Phase: "running", UpdatedAt: start},
		})

		extraLeaseSpanW := makeUncertainWorker(t, "neg-extra-lease-span-w", start, "")
		writeDeadSupervisorRecord(t, extraLeaseSpanW, 94022)
		_ = saveRecoveryRecord(extraLeaseSpanW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-extra-lease-span-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{BootID: "boot-rev9-old-1", PID: 94022, Created: testDeadBootToken(), AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start},
		})

		nonEmptyOrchSpan := makeRunningOrch(t, "neg-orch-with-span", start, 1)
		writeDeadSupervisorRecord(t, nonEmptyOrchSpan, 94023)
		_ = saveRecoveryRecord(nonEmptyOrchSpan, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "neg-orch-with-span", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{BootID: "boot-rev9-old-1", PID: 94023, Created: testDeadBootToken(), AttemptStart: start, SpanID: "1111111111111111", Phase: "running", Round: 1, UpdatedAt: start},
		})

		// Negative 5: Failed startup after commitRecoveryAttemptBeforeLaunch where supervisor.exited.json appears before recordRecoveryActive.
		failStartW := makeUncertainWorker(t, "neg-fail-startup-commit-w", start, "1111111111111111")
		writeDeadSupervisorRecord(t, failStartW, 94024)
		_ = os.WriteFile(filepath.Join(failStartW, supervisorExitFile), []byte(`{"code":2,"error":"startup failed"}`), 0600)
		_ = saveRecoveryRecord(failStartW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-fail-startup-commit-w", Status: "recovered", Attempts: 1,
			LastInterruptionKey: "prior-key", FirstSeenAt: start,
			PendingLaunch: &RecoveryPendingLaunch{
				BootID: "boot-rev9-old-1", AttemptStart: start, SpanID: "1111111111111111", Phase: "running", CommittedAt: start,
			},
		})
		finalizeRecoveryAttemptAfterLaunch(failStartW)
		if rec, ok := LoadRecoveryRecord(failStartW); !ok || rec.Active != nil || rec.PendingLaunch == nil {
			t.Fatalf("finalizeRecoveryAttemptAfterLaunch promoted failed-startup supervisor.exited.json to Active: %+v", rec)
		}

		// Positive controls:
		// 1. Pre-upgrade worker & orchestrator enrolled WHILE LIVE, then interrupted!
		posEnrolledW := makeUncertainWorker(t, "pos-enrolled-live-w", start, "1111111111111111")
		if err := writeProcessRecord(filepath.Join(posEnrolledW, "supervisor.json"), os.Getpid()); err != nil {
			t.Fatal(err)
		}
		posEnrolledO := makeRunningOrch(t, "pos-enrolled-live-o", start, 1)
		if err := writeProcessRecord(filepath.Join(posEnrolledO, "supervisor.json"), os.Getpid()); err != nil {
			t.Fatal(err)
		}
		repEnroll, err := SweepRecovery(context.Background())
		if err != nil || repEnroll.Enrolled != 2 || repEnroll.Recovered != 0 {
			t.Fatalf("expected ONLY 2 live items to enroll, got err=%v rep=%+v", err, repEnroll)
		}
		writeDeadSupervisorRecord(t, posEnrolledW, 94101)
		_, _ = updateRecoveryRecord(posEnrolledW, func(rec *RecoveryRecord, _ bool) bool {
			rec.Active.PID, rec.Active.Created = 94101, testDeadBootToken()
			return true
		})
		writeDeadSupervisorRecord(t, posEnrolledO, 94102)
		_, _ = updateRecoveryRecord(posEnrolledO, func(rec *RecoveryRecord, _ bool) bool {
			rec.Active.PID, rec.Active.Created = 94102, testDeadBootToken()
			return true
		})

		// 2. Post-upgrade matching leased workers (both non-empty SpanID and empty SpanID) & orchestrator.
		posSpanW := makeUncertainWorker(t, "pos-matching-span-w", start, "1111111111111111")
		writeDeadSupervisorRecord(t, posSpanW, 94103)
		_ = saveRecoveryRecord(posSpanW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "pos-matching-span-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{BootID: "boot-rev9-old-1", PID: 94103, Created: testDeadBootToken(), AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start},
		})

		posEmptySpanW := makeUncertainWorker(t, "pos-matching-emptyspan-w", start, "")
		writeDeadSupervisorRecord(t, posEmptySpanW, 94104)
		_ = saveRecoveryRecord(posEmptySpanW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "pos-matching-emptyspan-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{BootID: "boot-rev9-old-1", PID: 94104, Created: testDeadBootToken(), AttemptStart: start, SpanID: "", Phase: "running", UpdatedAt: start},
		})

		posMatchO := makeRunningOrch(t, "pos-matching-lease-o", start, 1)
		writeDeadSupervisorRecord(t, posMatchO, 94105)
		_ = saveRecoveryRecord(posMatchO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "pos-matching-lease-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{BootID: "boot-rev9-old-1", PID: 94105, Created: testDeadBootToken(), AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start},
		})

		setBoot("boot-rev9-old-2")
		setNow(start.Add(10 * time.Minute))

		var workerLaunches, orchLaunches []string
		runLauncher = func(d, name string) error {
			workerLaunches = append(workerLaunches, name)
			return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
		}
		recoveryOrchestratorLauncher = func(name string) error {
			orchLaunches = append(orchLaunches, name)
			return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
		}

		rep1, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		wantW := "pos-enrolled-live-w,pos-matching-emptyspan-w,pos-matching-span-w"
		wantO := "pos-enrolled-live-o,pos-matching-lease-o"
		if rep1.Recovered != 5 ||
			strings.Join(workerLaunches, ",") != wantW ||
			strings.Join(orchLaunches, ",") != wantO {
			t.Fatalf("expected ONLY confirmed leased controls (%s / %s), got rep=%+v w=%v o=%v",
				wantW, wantO, rep1, workerLaunches, orchLaunches)
		}

		// Sweep 2 launches nothing.
		setNow(start.Add(11 * time.Minute))
		if rep2, err := SweepRecovery(context.Background()); err != nil || rep2.Recovered != 0 || len(workerLaunches) != 3 || len(orchLaunches) != 2 {
			t.Fatalf("sweep 2 duplicated or launched refused item: err=%v rep=%+v w=%v o=%v",
				err, rep2, workerLaunches, orchLaunches)
		}
	})
}

func TestWindowsRecoverySupervisorEvidenceAndCompleteLease(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 16\n")
	setBoot("boot-xplat-1")
	start := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	setNow(start.Add(2 * time.Minute))

	selfPID, selfCreated, err := currentProcessIdentity()
	if err != nil {
		t.Fatal(err)
	}
	// Construct a platform-native dead pidRecord (string Created on Unix, uint64 FILETIME on Windows).
	probePath := filepath.Join(t.TempDir(), "self-pid.json")
	if err := writeProcessRecord(probePath, selfPID); err != nil {
		t.Fatal(err)
	}
	var deadRec pidRecord
	if err := readJSON(probePath, &deadRec); err != nil {
		t.Fatal(err)
	}
	deadPID := 999991
	for deadPID == selfPID || inspectProcessIdentity(deadPID, selfCreated) != processRecordDead {
		deadPID++
	}
	deadRec.PID = deadPID

	// 1. Same-boot live leased PID with deleted supervisor.json -> 0 launches.
	liveNoSupW := createInterruptedWorkerFixture(t, "xplat-neg-live-nosup-w", start, true)
	_ = os.Remove(filepath.Join(liveNoSupW, "supervisor.json"))
	_ = saveRecoveryRecord(liveNoSupW, &RecoveryRecord{
		Version: 1, Kind: "run", Name: "xplat-neg-live-nosup-w", Status: "active", FirstSeenAt: start,
		Active: &RecoveryLease{
			BootID: "boot-xplat-1", PID: selfPID, Created: selfCreated,
			AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
		},
	})

	// 2. Incomplete lease without PID/Created/BootID -> 0 launches.
	partW := createInterruptedWorkerFixture(t, "xplat-neg-partial-w", start, true)
	_ = os.Remove(filepath.Join(partW, "supervisor.json"))
	_ = os.Remove(filepath.Join(partW, "result.json"))
	ts, _ := json.Marshal(start)
	_ = os.WriteFile(filepath.Join(partW, "recovery.json"),
		[]byte(`{"version":1,"kind":"run","status":"active","active":{"attempt_start":`+string(ts)+`,"span_id":"1111111111111111","phase":"running"}}`), 0600)

	// 3. Unenrolled dead supervisor.json predating meta.json -> 0 launches.
	oldSupW := createInterruptedWorkerFixture(t, "xplat-neg-oldsup-w", start, true)
	_ = os.Remove(filepath.Join(oldSupW, "result.json"))
	if err := WriteJSON(filepath.Join(oldSupW, "supervisor.json"), deadRec); err != nil {
		t.Fatal(err)
	}
	oldTime := start.Add(-24 * time.Hour)
	_ = os.Chtimes(filepath.Join(oldSupW, "supervisor.json"), oldTime, oldTime)

	// 4. Positive control: complete dead-PID lease matching dead supervisor.json -> launches once!
	posW := createInterruptedWorkerFixture(t, "xplat-pos-complete-w", start, true)
	_ = os.Remove(filepath.Join(posW, "result.json"))
	if err := WriteJSON(filepath.Join(posW, "supervisor.json"), deadRec); err != nil {
		t.Fatal(err)
	}
	_ = saveRecoveryRecord(posW, &RecoveryRecord{
		Version: 1, Kind: "run", Name: "xplat-pos-complete-w", Status: "active", FirstSeenAt: start,
		Active: &RecoveryLease{
			BootID: "boot-xplat-0", PID: deadPID, Created: selfCreated,
			AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
		},
	})

	var launched []string
	runLauncher = func(d, name string) error {
		launched = append(launched, name)
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}

	rep1, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep1.Recovered != 1 || strings.Join(launched, ",") != "xplat-pos-complete-w" {
		t.Fatalf("expected ONLY xplat-pos-complete-w to recover, got rep=%+v launched=%v", rep1, launched)
	}
	setNow(start.Add(5 * time.Minute))
	if rep2, err := SweepRecovery(context.Background()); err != nil || rep2.Recovered != 0 || len(launched) != 1 {
		t.Fatalf("second sweep duplicated recovery: err=%v rep=%+v launched=%v", err, rep2, launched)
	}
}

func TestLiveIdentityConflictMalformedTokenAndCrossBootPIDReuse(t *testing.T) {
	t.Run("per_platform_created_token_validation_fail_closed", func(t *testing.T) {
		selfPID, selfCreated, err := currentProcessIdentity()
		if err != nil {
			t.Fatal(err)
		}
		if selfPID <= 0 || !validProcessCreatedToken(selfCreated) {
			t.Fatalf("host OS token %q for pid %d rejected by validProcessCreatedToken", selfCreated, selfPID)
		}
		if inspectProcessIdentity(selfPID, selfCreated) != processRecordLiveNow {
			t.Fatalf("host OS live identity (%d, %q) not recognized as live", selfPID, selfCreated)
		}

		universalBad := []string{
			"",
			" ",
			"!",
			"?",
			"0",
			"null",
			"-1",
			"+12345",
			"012345",
			"12345!",
			"dead-boot-token",
			"stale-token",
			"99999999999999999999999999999",
			" 12345",
			"12345 ",
			"12345\n",
			" " + selfCreated,
			selfCreated + " ",
			selfCreated + "!",
		}
		for _, goos := range []string{"linux", "darwin", "windows"} {
			for _, bad := range universalBad {
				if validProcessCreatedTokenForGOOS(goos, bad) {
					t.Fatalf("expected goos=%s to reject malformed token %q", goos, bad)
				}
			}
		}

		// Linux & Windows require positive canonical uint64 decimal tokens and reject Darwin tagged UTC and legacy lstart strings.
		for _, goos := range []string{"linux", "windows"} {
			for _, good := range []string{"1", "17", "3733531", "134101920000000000", "18446744073709551615"} {
				if !validProcessCreatedTokenForGOOS(goos, good) || !isAuthoritativeProcessCreatedTokenForGOOS(goos, good) {
					t.Fatalf("expected goos=%s to accept authoritative uint64 token %q", goos, good)
				}
			}
			for _, wrongOS := range []string{
				"utc:2026-12-14T13:23:56.482917Z",
				"utc:2026-12-14T13:23:56Z",
				"Mon Dec 14 13:23:56 2026",
				"Fri Dec  4 09:05:06 2026",
				"Fri Jan  2 00:00:01 1970",
			} {
				if validProcessCreatedTokenForGOOS(goos, wrongOS) || isAuthoritativeProcessCreatedTokenForGOOS(goos, wrongOS) {
					t.Fatalf("expected goos=%s to reject darwin token %q", goos, wrongOS)
				}
			}
		}

		// Darwin / non-Linux Unix distinguishes:
		// 1) Authoritative tagged absolute UTC tokens (utc:YYYY-MM-DDTHH:MM:SS.UUUUUUZ and utc:YYYY-MM-DDTHH:MM:SSZ).
		// 2) Non-authoritative canonical 24-char time.ANSIC untagged legacy civil-time tokens.
		// 3) Malformed tokens (rejected everywhere).
		for _, tagged := range []string{
			"utc:2026-12-14T13:23:56.482917Z",
			"utc:2026-12-14T13:23:56.000000Z",
			"utc:2026-12-14T13:23:56Z",
			"utc:1970-01-02T00:00:01.000001Z",
			"utc:1970-01-01T00:00:01Z",
		} {
			if !validProcessCreatedTokenForGOOS("darwin", tagged) || !isAuthoritativeProcessCreatedTokenForGOOS("darwin", tagged) {
				t.Fatalf("expected goos=darwin to accept authoritative tagged UTC token %q", tagged)
			}
			if !processCreatedTokensEqualForGOOS("darwin", tagged, tagged) {
				t.Fatalf("expected tagged darwin token %q to equal itself", tagged)
			}
		}
		for _, legacy := range []string{
			"Mon Dec 14 13:23:56 2026",
			"Fri Dec  4 09:05:06 2026",
			"Fri Jan  2 00:00:01 1970",
			"Thu Jan  1 00:00:01 1970",
		} {
			if !validProcessCreatedTokenForGOOS("darwin", legacy) {
				t.Fatalf("expected goos=darwin to accept structural legacy lstart token %q", legacy)
			}
			if isAuthoritativeProcessCreatedTokenForGOOS("darwin", legacy) {
				t.Fatalf("expected goos=darwin to withhold authoritative provenance from untagged legacy token %q", legacy)
			}
			if !processCreatedTokensEqualForGOOS("darwin", legacy, legacy) {
				t.Fatalf("expected legacy darwin token %q to equal itself", legacy)
			}
		}
		if processCreatedTokensEqualForGOOS("darwin", "utc:2026-12-14T13:23:56Z", "Mon Dec 14 13:23:56 2026") {
			t.Fatal("tagged UTC token must never compare equal to untagged legacy token")
		}
		if processCreatedTokensEqualForGOOS("darwin", "utc:2026-12-14T13:23:56.000000Z", "utc:2026-12-14T13:23:56Z") {
			t.Fatal("microsecond and whole-second tagged UTC tokens must not compare strictly equal")
		}
		if processCreatedTokensEqualForGOOS("darwin", "Mon Dec 14 13:23:56 2026", "Fri Jan  2 00:00:01 1970") {
			t.Fatal("distinct darwin timestamps must not compare equal")
		}
		for _, badDarwin := range []string{
			"1",
			"3733531",
			"134101920000000000",
			"utc:",
			"utc:!",
			"UTC:2026-12-14T13:23:56Z",
			"UTC:2026-12-14T13:23:56.482917Z",
			"utc:2026-12-14 13:23:56Z",
			"utc:2026-12-14T13:23:56.12Z",
			"utc:2026-12-14T13:23:56.1234567Z",
			"utc:2026-12-14T13:23:56+00:00",
			"utc:2026-12-14T13:23:56-07:00",
			"utc:2026-12-14T25:00:00Z",
			"utc:1969-12-31T23:59:59Z",
			"utc:1970-01-01T00:00:00Z",
			"stale-utc:2026-12-14T13:23:56.482917Z",
			"stale-Mon Dec 14 13:23:56 2026",
			"Mon Dec 14 13:23:56 2026!",
			"Mon Foo 14 13:23:56 2026",
			"Mon Dec 14 25:00:00 2026",
			"Mon Dec 14 13:23:56 1969",
			" Mon Dec 14 13:23:56 2026",
			"Mon Dec 14 13:23:56 2026 ",
			"Mon  Dec 14 13:23:56 2026",
			"Mon Dec  14 13:23:56 2026",
			"Fri Jan 2 00:00:01 1970",
			"Fri Jan   2 00:00:01 1970",
			"Fri Jan 02 00:00:01 1970",
			"Tue Dec 14 13:23:56 2026",
			"Mon Dec  4 09:05:06 2026",
			"mon dec 14 13:23:56 2026",
			"Mon Dec 14 01:23:56 PM 2026",
			"Mon Dec 14 13:23:56 UTC 2026",
			"Mon Dec 14 13:23:56 EST 2026",
			"Mon Dec 14 13:23:56 MST 2026",
			"Mon 14 Dec 13:23:56 2026",
		} {
			if validProcessCreatedTokenForGOOS("darwin", badDarwin) || isAuthoritativeProcessCreatedTokenForGOOS("darwin", badDarwin) {
				t.Fatalf("expected goos=darwin to reject noncanonical/malformed token %q", badDarwin)
			}
			if processCreatedTokensEqualForGOOS("darwin", "utc:2026-12-14T13:23:56.482917Z", badDarwin) ||
				processCreatedTokensEqualForGOOS("darwin", "Mon Dec 14 13:23:56 2026", badDarwin) {
				t.Fatalf("expected processCreatedTokensEqualForGOOS to reject noncanonical token %q", badDarwin)
			}
		}

		if inspectProcessIdentity(selfPID, "!") != processRecordMalformed {
			t.Fatal("inspectProcessIdentity must classify '!' as processRecordMalformed, never processRecordDead")
		}
		badPIDs := []int{0, -1, -selfPID}
		if ^uint(0)>>63 == 1 {
			shift31, shift32 := 31, 32
			badPIDs = append(badPIDs, 1<<shift31, 1<<shift32, (1<<shift32)+selfPID)
		}
		for _, badPID := range badPIDs {
			if validProcessPID(badPID) {
				t.Fatalf("expected validProcessPID(%d) == false", badPID)
			}
			if got := inspectProcessIdentity(badPID, selfCreated); got != processRecordMalformed {
				t.Fatalf("expected out-of-range PID %d to classify as Malformed, got %v", badPID, got)
			}
		}
	})

	t.Run("exact_TestReviewLiveConflict_plus_admission_bindings_process_files_rechecks_and_orphans", func(t *testing.T) {
		setNow, setBoot := setupRecoveryEnv(t, "cap = 64\n")
		setBoot("boot-conflict-current")
		start := time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC)
		now := start.Add(2 * time.Minute)
		setNow(now)

		selfPID, selfCreated, err := currentProcessIdentity()
		if err != nil {
			t.Fatal(err)
		}
		deadPID := 999991
		for deadPID == selfPID || inspectProcessIdentity(deadPID, selfCreated) != processRecordDead {
			deadPID++
		}
		reusedOldToken := testAltDeadBootToken()
		if reusedOldToken == selfCreated {
			reusedOldToken = testDeadBootToken()
		}
		wrongOSToken := "Mon Dec 14 13:23:56 2026"
		if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
			wrongOSToken = "3733531"
		}

		makeWorkerNoSup := func(name string) string {
			dir := createInterruptedWorkerFixture(t, name, start, true)
			_ = os.Remove(filepath.Join(dir, "supervisor.json"))
			_ = os.Remove(filepath.Join(dir, "recovery.json"))
			return dir
		}
		makeOrchNoSup := func(name string) string {
			specText := strings.Replace(orchestratorExample, "name: release-train", "name: "+name, 1)
			if _, err := ApplyOrchestrator(specText, false); err != nil {
				t.Fatal(err)
			}
			dir := OrchestratorDir(name)
			st, err := orchestratorState(name)
			if err != nil {
				t.Fatal(err)
			}
			st.Start = start
			st.Rounds = 1
			st.State = "running"
			st.Next = start.Add(20 * time.Minute)
			if err := WriteJSON(filepath.Join(dir, "state.json"), st); err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(filepath.Join(dir, "supervisor.json"))
			_ = os.Remove(filepath.Join(dir, "recovery.json"))
			return dir
		}

		// 1. Same-boot live (selfPID, selfCreated) with supervisor.json removed -> 0 launches.
		sameLiveW := makeWorkerNoSup("neg-sameboot-live-w")
		_ = saveRecoveryRecord(sameLiveW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-sameboot-live-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-current", PID: selfPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		sameLiveO := makeOrchNoSup("neg-sameboot-live-o")
		_ = saveRecoveryRecord(sameLiveO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "neg-sameboot-live-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-current", PID: selfPID, Created: selfCreated,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		// 2. Malformed creation tokens ("!", wrong-OS token, whitespace-padded real token) on live selfPID
		// with supervisor.json removed across Active, LastEnded, and Bound -> 0 launches!
		for i, badTok := range []string{"!", wrongOSToken, " " + selfCreated, "dead-boot-token"} {
			tag := itoaTest(i)
			malActW := makeWorkerNoSup("neg-maltok-act-w-" + tag)
			_ = saveRecoveryRecord(malActW, &RecoveryRecord{
				Version: 1, Kind: "run", Name: "neg-maltok-act-w-" + tag, Status: "active", FirstSeenAt: start,
				Active: &RecoveryLease{
					BootID: "boot-conflict-current", PID: selfPID, Created: badTok,
					AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
				},
			})
			malActO := makeOrchNoSup("neg-maltok-act-o-" + tag)
			_ = saveRecoveryRecord(malActO, &RecoveryRecord{
				Version: 1, Kind: "orch", Name: "neg-maltok-act-o-" + tag, Status: "active", FirstSeenAt: start,
				Active: &RecoveryLease{
					BootID: "boot-conflict-current", PID: selfPID, Created: badTok,
					AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
				},
			})
			malEndW := makeWorkerNoSup("neg-maltok-end-w-" + tag)
			_ = WriteJSON(filepath.Join(malEndW, "result.json"), Result{
				Start: start, End: start.Add(time.Minute), ExitCode: 143, Branch: "d/neg-maltok-end-w-" + tag,
				TraceID: "0123456789abcdef0123456789abcdef", SpanID: "1111111111111111",
			})
			_ = saveRecoveryRecord(malEndW, &RecoveryRecord{
				Version: 1, Kind: "run", Name: "neg-maltok-end-w-" + tag, Status: "active", FirstSeenAt: start,
				LastEnded: &RecoveryLease{
					BootID: "boot-conflict-prior", PID: selfPID, Created: badTok,
					AttemptStart: start, SpanID: "1111111111111111", Phase: "running",
					ChildSignaled: true, Signal: "terminated", UpdatedAt: start.Add(time.Minute),
				},
			})
			malEndO := makeOrchNoSup("neg-maltok-end-o-" + tag)
			_ = saveRecoveryRecord(malEndO, &RecoveryRecord{
				Version: 1, Kind: "orch", Name: "neg-maltok-end-o-" + tag, Status: "active", FirstSeenAt: start,
				LastEnded: &RecoveryLease{
					BootID: "boot-conflict-prior", PID: selfPID, Created: badTok,
					AttemptStart: start, Phase: "running", Round: 1,
					ChildSignaled: true, Signal: "terminated", UpdatedAt: start.Add(time.Minute),
				},
			})
		}

		// Malformed Bound token ("!") on valid dead Active lease -> 0 launches.
		malBoundW := makeWorkerNoSup("neg-maltok-bound-w")
		_ = saveRecoveryRecord(malBoundW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-maltok-bound-w", Status: "held", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: deadPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
			Bound: &RecoveryEvidence{
				Source: "active", InterruptionKey: "mal-bound-w", ObservedBootID: "boot-conflict-current", ObservedAt: now,
				MetaStart: start, AttemptStart: start, SpanID: "1111111111111111",
				LeaseBootID: "boot-conflict-prior", LeasePID: selfPID, LeaseCreated: "!",
			},
		})
		malBoundO := makeOrchNoSup("neg-maltok-bound-o")
		_ = saveRecoveryRecord(malBoundO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "neg-maltok-bound-o", Status: "held", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: deadPID, Created: selfCreated,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
			Bound: &RecoveryEvidence{
				Source: "active", InterruptionKey: "mal-bound-o", ObservedBootID: "boot-conflict-current", ObservedAt: now,
				MetaStart: start, AttemptStart: start, Round: 1,
				LeaseBootID: "boot-conflict-prior", LeasePID: selfPID, LeaseCreated: "!",
			},
		})

		// Malformed "!" token in process files (supervisor.json, admission.json, harness.json) on dead-lease items -> 0 launches!
		malSupFileW := makeWorkerNoSup("neg-malsupfile-w")
		_ = os.WriteFile(filepath.Join(malSupFileW, "supervisor.json"), []byte(`{"pid":`+itoaTest(selfPID)+`,"created":"!"}`+"\n"), 0600)
		_ = saveRecoveryRecord(malSupFileW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-malsupfile-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: deadPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		malSupFileO := makeOrchNoSup("neg-malsupfile-o")
		_ = os.WriteFile(filepath.Join(malSupFileO, "supervisor.json"), []byte(`{"pid":`+itoaTest(selfPID)+`,"created":"!"}`+"\n"), 0600)
		_ = saveRecoveryRecord(malSupFileO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "neg-malsupfile-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: deadPID, Created: selfCreated,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})
		malAdmFileW := makeWorkerNoSup("neg-maladmfile-w")
		_ = os.WriteFile(filepath.Join(malAdmFileW, "admission.json"), []byte(`{"pid":`+itoaTest(selfPID)+`,"created":"!"}`+"\n"), 0600)
		_ = saveRecoveryRecord(malAdmFileW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-maladmfile-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: deadPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		malHarFileW := makeWorkerNoSup("neg-malharfile-w")
		writeDeadProcessFileWithToken(t, filepath.Join(malHarFileW, "supervisor.json"), deadPID, selfCreated)
		_ = os.WriteFile(filepath.Join(malHarFileW, "harness.json"), []byte(`{"pid":`+itoaTest(selfPID)+`,"created":"!"}`+"\n"), 0600)
		_ = saveRecoveryRecord(malHarFileW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-malharfile-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: deadPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		malHarFileO := makeOrchNoSup("neg-malharfile-o")
		writeDeadProcessFileWithToken(t, filepath.Join(malHarFileO, "supervisor.json"), deadPID, selfCreated)
		_ = os.WriteFile(filepath.Join(malHarFileO, "harness.json"), []byte(`{"pid":`+itoaTest(selfPID)+`,"created":"!"}`+"\n"), 0600)
		_ = saveRecoveryRecord(malHarFileO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "neg-malharfile-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: deadPID, Created: selfCreated,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		// 3. Contradictory prior BootID with exact live (selfPID, selfCreated) and supervisor.json removed
		// across Active, LastEnded, and Bound -> MUST block launch for BOTH worker and orchestrator!
		wrongBootActW := makeWorkerNoSup("neg-wrongboot-act-w")
		_ = saveRecoveryRecord(wrongBootActW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-wrongboot-act-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: selfPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		wrongBootActO := makeOrchNoSup("neg-wrongboot-act-o")
		_ = saveRecoveryRecord(wrongBootActO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "neg-wrongboot-act-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: selfPID, Created: selfCreated,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		wrongBootEndW := makeWorkerNoSup("neg-wrongboot-end-w")
		_ = WriteJSON(filepath.Join(wrongBootEndW, "result.json"), Result{
			Start: start, End: start.Add(time.Minute), ExitCode: 143, Branch: "d/neg-wrongboot-end-w",
			TraceID: "0123456789abcdef0123456789abcdef", SpanID: "1111111111111111",
		})
		_ = saveRecoveryRecord(wrongBootEndW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-wrongboot-end-w", Status: "active", FirstSeenAt: start,
			LastEnded: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: selfPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running",
				ChildSignaled: true, Signal: "terminated", UpdatedAt: start.Add(time.Minute),
			},
		})
		wrongBootEndO := makeOrchNoSup("neg-wrongboot-end-o")
		_ = saveRecoveryRecord(wrongBootEndO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "neg-wrongboot-end-o", Status: "active", FirstSeenAt: start,
			LastEnded: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: selfPID, Created: selfCreated,
				AttemptStart: start, Phase: "running", Round: 1,
				ChildSignaled: true, Signal: "terminated", UpdatedAt: start.Add(time.Minute),
			},
		})

		wrongBootBoundW := makeWorkerNoSup("neg-wrongboot-bound-w")
		_ = saveRecoveryRecord(wrongBootBoundW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-wrongboot-bound-w", Status: "held", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: deadPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
			Bound: &RecoveryEvidence{
				Source: "active", InterruptionKey: "wb-bound-w", ObservedBootID: "boot-conflict-current", ObservedAt: now,
				MetaStart: start, AttemptStart: start, SpanID: "1111111111111111",
				LeaseBootID: "boot-conflict-prior", LeasePID: selfPID, LeaseCreated: selfCreated,
			},
		})
		wrongBootBoundO := makeOrchNoSup("neg-wrongboot-bound-o")
		_ = saveRecoveryRecord(wrongBootBoundO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "neg-wrongboot-bound-o", Status: "held", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: deadPID, Created: selfCreated,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
			Bound: &RecoveryEvidence{
				Source: "active", InterruptionKey: "wb-bound-o", ObservedBootID: "boot-conflict-current", ObservedAt: now,
				MetaStart: start, AttemptStart: start, Round: 1,
				LeaseBootID: "boot-conflict-prior", LeasePID: selfPID, LeaseCreated: selfCreated,
			},
		})

		// 4. Positive controls:
		// (a) Verified dead PID with actual OS token (selfCreated) across boot, supervisor.json removed.
		posDeadW := makeWorkerNoSup("pos-dead-ostok-w")
		_ = saveRecoveryRecord(posDeadW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "pos-dead-ostok-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: deadPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		posDeadO := makeOrchNoSup("pos-dead-ostok-o")
		_ = saveRecoveryRecord(posDeadO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "pos-dead-ostok-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: deadPID, Created: selfCreated,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		// (b) Genuine new-boot PID reuse: PID == selfPID (currently LIVE!) with a verifiably
		// different valid platform token (reusedOldToken != selfCreated), both without supervisor.json
		// and with matching dead supervisor.json!
		posReuseNoSupW := makeWorkerNoSup("pos-reuse-nosup-w")
		_ = saveRecoveryRecord(posReuseNoSupW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "pos-reuse-nosup-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: selfPID, Created: reusedOldToken,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		posReuseNoSupO := makeOrchNoSup("pos-reuse-nosup-o")
		_ = saveRecoveryRecord(posReuseNoSupO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "pos-reuse-nosup-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: selfPID, Created: reusedOldToken,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		posReuseSupW := makeWorkerNoSup("pos-reuse-withsup-w")
		writeDeadProcessFileWithToken(t, filepath.Join(posReuseSupW, "supervisor.json"), selfPID, reusedOldToken)
		_ = saveRecoveryRecord(posReuseSupW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "pos-reuse-withsup-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: selfPID, Created: reusedOldToken,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		posReuseSupO := makeOrchNoSup("pos-reuse-withsup-o")
		writeDeadProcessFileWithToken(t, filepath.Join(posReuseSupO, "supervisor.json"), selfPID, reusedOldToken)
		_ = saveRecoveryRecord(posReuseSupO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "pos-reuse-withsup-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: selfPID, Created: reusedOldToken,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		// Attach live harness.json AFTER all ApplyOrchestrator calls so we also prove
		// reapOrphanedHarness and SweepQueue never touch harness.json on conflicting/malformed items.
		_ = writeProcessRecord(filepath.Join(wrongBootActW, "harness.json"), selfPID)
		_ = writeProcessRecord(filepath.Join(wrongBootActO, "harness.json"), selfPID)

		var workerLaunches, orchLaunches []string
		runLauncher = func(d, name string) error {
			workerLaunches = append(workerLaunches, name)
			return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
		}
		recoveryOrchestratorLauncher = func(name string) error {
			orchLaunches = append(orchLaunches, name)
			return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
		}

		// Verify direct recoverWorkerLocked launch recheck & reapOrphanedHarness also refuse wrong-boot live collision and malformed tokens.
		policy, err := recoveryPolicy()
		if err != nil {
			t.Fatal(err)
		}
		for _, negW := range []struct {
			name string
			dir  string
		}{
			{"neg-wrongboot-act-w", wrongBootActW},
			{"neg-wrongboot-end-w", wrongBootEndW},
			{"neg-wrongboot-bound-w", wrongBootBoundW},
			{"neg-maltok-act-w-0", filepath.Join(Root(), "neg-maltok-act-w-0")},
			{"neg-maladmfile-w", malAdmFileW},
			{"neg-malsupfile-w", malSupFileW},
		} {
			if out, lerr := recoverWorkerLocked(negW.name, negW.dir, "direct-recheck", "boot-conflict-current", false, policy, now); lerr != nil || out.skippedReason == "" || len(workerLaunches) != 0 {
				t.Fatalf("recoverWorkerLocked must refuse %s, got out=%+v err=%v launches=%v", negW.name, out, lerr, workerLaunches)
			}
		}
		if reaped, rerr := reapOrphanedHarness(context.Background(), wrongBootActW, &RecoveryLease{
			BootID: "boot-conflict-prior", PID: selfPID, Created: selfCreated,
			AttemptStart: start, SpanID: "1111111111111111",
		}, "boot-conflict-current"); reaped || rerr == nil {
			t.Fatalf("reapOrphanedHarness must refuse wrong-boot live collision, got reaped=%v err=%v", reaped, rerr)
		}

		// Verify ControlItemRecovery treats wrong-boot live collision as blocked (not healthy live).
		if ctl := inspectItemForControl(wrongBootActW, "run", "neg-wrongboot-act-w", RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-wrongboot-act-w",
			Active: &RecoveryLease{
				BootID: "boot-conflict-prior", PID: selfPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		}, true, "boot-conflict-current", now); ctl.isLive || !ctl.blockedProcessRecord {
			t.Fatalf("inspectItemForControl must classify wrong-boot live collision as blocked, got %+v", ctl)
		}

		// Verify SweepDiedRuns sends zero false died notices for wrong-boot live collision or malformed records.
		if err := sweepDiedRuns(context.Background(), start.Add(-time.Minute), func(context.Context, []string, Meta, Result) error { return nil }); err != nil {
			t.Fatal(err)
		}
		falseDied := 0
		if err := sweepDiedRuns(context.Background(), now, func(_ context.Context, _ []string, m Meta, _ Result) error {
			if strings.HasPrefix(m.Name, "neg-") {
				falseDied++
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if falseDied != 0 {
			t.Fatalf("SweepDiedRuns sent %d false notices for live-conflict/malformed runs", falseDied)
		}

		// Sweep 1: ONLY the 6 genuine dead / PID-reused controls recover!
		rep1, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		wantW := "pos-dead-ostok-w,pos-reuse-nosup-w,pos-reuse-withsup-w"
		wantO := "pos-dead-ostok-o,pos-reuse-nosup-o,pos-reuse-withsup-o"
		if rep1.Recovered != 6 ||
			strings.Join(workerLaunches, ",") != wantW ||
			strings.Join(orchLaunches, ",") != wantO {
			t.Fatalf("expected ONLY dead & genuine PID-reuse controls (%s / %s), got rep=%+v w=%v o=%v",
				wantW, wantO, rep1, workerLaunches, orchLaunches)
		}

		// Live harness.json and active leases on wrong-boot live-collision items stayed untouched!
		for _, d := range []string{wrongBootActW, wrongBootActO} {
			if !exists(filepath.Join(d, "harness.json")) {
				t.Fatalf("harness.json in %s was improperly removed", filepath.Base(d))
			}
			rec, ok := LoadRecoveryRecord(d)
			if !ok || rec.Active == nil || rec.Active.PID != selfPID {
				t.Fatalf("rec.Active in %s was clobbered: %+v", filepath.Base(d), rec)
			}
		}

		// Sweep 2: zero additional launches.
		setNow(now.Add(2 * time.Minute))
		if rep2, err := SweepRecovery(context.Background()); err != nil || rep2.Recovered != 0 || len(workerLaunches) != 3 || len(orchLaunches) != 3 {
			t.Fatalf("sweep 2 duplicated or launched conflicting item: err=%v rep=%+v w=%v o=%v",
				err, rep2, workerLaunches, orchLaunches)
		}
	})
}

func TestWindowsRecoveryLiveIdentityConflictAndMalformedToken(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 16\n")
	setBoot("boot-win-conflict-2")
	start := time.Date(2026, 12, 14, 13, 15, 0, 0, time.UTC)
	setNow(start.Add(2 * time.Minute))

	selfPID, selfCreated, err := currentProcessIdentity()
	if err != nil {
		t.Fatal(err)
	}
	deadPID := 999991
	for deadPID == selfPID || inspectProcessIdentity(deadPID, selfCreated) != processRecordDead {
		deadPID++
	}
	reusedOldToken := testAltDeadBootToken()
	if reusedOldToken == selfCreated {
		reusedOldToken = testDeadBootToken()
	}

	// 1. Malformed token "!" on live selfPID without supervisor.json -> 0 launches.
	malW := createInterruptedWorkerFixture(t, "win-neg-maltok-w", start, true)
	_ = os.Remove(filepath.Join(malW, "supervisor.json"))
	_ = saveRecoveryRecord(malW, &RecoveryRecord{
		Version: 1, Kind: "run", Name: "win-neg-maltok-w", Status: "active", FirstSeenAt: start,
		Active: &RecoveryLease{
			BootID: "boot-win-conflict-2", PID: selfPID, Created: "!",
			AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
		},
	})

	// 2. Wrong/prior BootID on live (selfPID, selfCreated) without supervisor.json -> 0 launches.
	wrongBootW := createInterruptedWorkerFixture(t, "win-neg-wrongboot-w", start, true)
	_ = os.Remove(filepath.Join(wrongBootW, "supervisor.json"))
	_ = saveRecoveryRecord(wrongBootW, &RecoveryRecord{
		Version: 1, Kind: "run", Name: "win-neg-wrongboot-w", Status: "active", FirstSeenAt: start,
		Active: &RecoveryLease{
			BootID: "boot-win-conflict-1", PID: selfPID, Created: selfCreated,
			AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
		},
	})

	// 3. Genuine PID reuse across boot (PID: selfPID, verifiably different valid token) + dead PID control -> both launch once!
	posReuseW := createInterruptedWorkerFixture(t, "win-pos-reuse-w", start, true)
	_ = os.Remove(filepath.Join(posReuseW, "supervisor.json"))
	_ = saveRecoveryRecord(posReuseW, &RecoveryRecord{
		Version: 1, Kind: "run", Name: "win-pos-reuse-w", Status: "active", FirstSeenAt: start,
		Active: &RecoveryLease{
			BootID: "boot-win-conflict-1", PID: selfPID, Created: reusedOldToken,
			AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
		},
	})
	posDeadW := createInterruptedWorkerFixture(t, "win-pos-dead-w", start, true)
	_ = os.Remove(filepath.Join(posDeadW, "supervisor.json"))
	_ = saveRecoveryRecord(posDeadW, &RecoveryRecord{
		Version: 1, Kind: "run", Name: "win-pos-dead-w", Status: "active", FirstSeenAt: start,
		Active: &RecoveryLease{
			BootID: "boot-win-conflict-1", PID: deadPID, Created: selfCreated,
			AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
		},
	})

	var launched []string
	runLauncher = func(d, name string) error {
		launched = append(launched, name)
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}

	rep1, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep1.Recovered != 2 || strings.Join(launched, ",") != "win-pos-dead-w,win-pos-reuse-w" {
		t.Fatalf("expected ONLY win-pos-dead-w and win-pos-reuse-w, got rep=%+v launched=%v", rep1, launched)
	}
	setNow(start.Add(5 * time.Minute))
	if rep2, err := SweepRecovery(context.Background()); err != nil || rep2.Recovered != 0 || len(launched) != 2 {
		t.Fatalf("second sweep duplicated recovery: err=%v rep=%+v launched=%v", err, rep2, launched)
	}
}

func TestWindowsRecoveryEquivalentCreationTimeAndQueueDiedChain(t *testing.T) {
	t.Run("equivalent_creation_time_and_noncanonical_spacing_fail_closed", func(t *testing.T) {
		setNow, setBoot := setupRecoveryEnv(t, "cap = 32\n")
		setBoot("boot-eqtime-current")
		start := time.Date(2026, 12, 14, 13, 30, 0, 0, time.UTC)
		now := start.Add(2 * time.Minute)
		setNow(now)

		selfPID, selfCreated, err := currentProcessIdentity()
		if err != nil {
			t.Fatal(err)
		}
		deadPID := 999991
		for deadPID == selfPID || inspectProcessIdentity(deadPID, selfCreated) != processRecordDead {
			deadPID++
		}
		reusedOldToken := testAltDeadBootToken()
		if processCreatedTokensEqual(reusedOldToken, selfCreated) {
			reusedOldToken = testDeadBootToken()
		}

		// Re-spell the live process's creation token without changing the instant:
		// e.g. "Mon Dec ..." -> "Mon  Dec ..." on macOS/BSD, or leading zero / space on Linux & Windows.
		altSpelling := "0" + selfCreated
		if idx := strings.IndexByte(selfCreated, ' '); idx > 0 {
			altSpelling = selfCreated[:idx] + "  " + selfCreated[idx+1:]
		}
		if inspectProcessIdentity(selfPID, altSpelling) != processRecordMalformed {
			t.Fatalf("expected noncanonical spelling %q of live token %q to classify as processRecordMalformed, got %v",
				altSpelling, selfCreated, inspectProcessIdentity(selfPID, altSpelling))
		}

		// 1. Exact live identity on prior boot without supervisor.json -> blocks both launches.
		exactLiveW := createInterruptedWorkerFixture(t, "eq-neg-exact-w", start, true)
		_ = os.Remove(filepath.Join(exactLiveW, "supervisor.json"))
		_ = saveRecoveryRecord(exactLiveW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "eq-neg-exact-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-eqtime-prior", PID: selfPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		exactLiveO := createInterruptedOrchestratorFixture(t, "eq-neg-exact-o", start, deadPID)
		_ = os.Remove(filepath.Join(exactLiveO, "supervisor.json"))
		_ = saveRecoveryRecord(exactLiveO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "eq-neg-exact-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-eqtime-prior", PID: selfPID, Created: selfCreated,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		// 2. Noncanonical spacing/spelling of the live creation timestamp on prior boot without supervisor.json ->
		// MUST fail closed (0 launches), never misclassified as PID reuse!
		spacedLiveW := createInterruptedWorkerFixture(t, "eq-neg-spaced-w", start, true)
		_ = os.Remove(filepath.Join(spacedLiveW, "supervisor.json"))
		_ = saveRecoveryRecord(spacedLiveW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "eq-neg-spaced-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-eqtime-prior", PID: selfPID, Created: altSpelling,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		spacedLiveO := createInterruptedOrchestratorFixture(t, "eq-neg-spaced-o", start, deadPID+1)
		_ = os.Remove(filepath.Join(spacedLiveO, "supervisor.json"))
		_ = saveRecoveryRecord(spacedLiveO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "eq-neg-spaced-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-eqtime-prior", PID: selfPID, Created: altSpelling,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		// 3. Two eligible dead controls (verified dead PID with selfCreated) -> launch once!
		deadCtrlW := createInterruptedWorkerFixture(t, "eq-pos-dead-w", start, true)
		_ = os.Remove(filepath.Join(deadCtrlW, "supervisor.json"))
		_ = saveRecoveryRecord(deadCtrlW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "eq-pos-dead-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-eqtime-prior", PID: deadPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		deadCtrlO := createInterruptedOrchestratorFixture(t, "eq-pos-dead-o", start, deadPID+2)
		_ = os.Remove(filepath.Join(deadCtrlO, "supervisor.json"))
		_ = saveRecoveryRecord(deadCtrlO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "eq-pos-dead-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-eqtime-prior", PID: deadPID + 2, Created: selfCreated,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		var workerLaunches, orchLaunches []string
		runLauncher = func(d, name string) error {
			workerLaunches = append(workerLaunches, name)
			return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
		}
		recoveryOrchestratorLauncher = func(name string) error {
			orchLaunches = append(orchLaunches, name)
			return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
		}

		rep1, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if rep1.Recovered != 2 ||
			strings.Join(workerLaunches, ",") != "eq-pos-dead-w" ||
			strings.Join(orchLaunches, ",") != "eq-pos-dead-o" {
			t.Fatalf("expected ONLY eq-pos-dead-w and eq-pos-dead-o, got rep=%+v w=%v o=%v",
				rep1, workerLaunches, orchLaunches)
		}
		setNow(now.Add(2 * time.Minute))
		if rep2, err := SweepRecovery(context.Background()); err != nil || rep2.Recovered != 0 || len(workerLaunches) != 1 || len(orchLaunches) != 1 {
			t.Fatalf("second sweep duplicated or launched noncanonical live conflict: err=%v rep=%+v w=%v o=%v",
				err, rep2, workerLaunches, orchLaunches)
		}
	})

	t.Run("integrated_recovery_queue_died_recovery_chain_both_kinds", func(t *testing.T) {
		setNow, setBoot := setupRecoveryEnv(t, "cap = 16\n")
		setBoot("boot-chain-current")
		start := time.Date(2026, 12, 14, 13, 40, 0, 0, time.UTC)
		now := start.Add(2 * time.Minute)
		setNow(now)

		selfPID, selfCreated, err := currentProcessIdentity()
		if err != nil {
			t.Fatal(err)
		}
		deadPID := 999991
		for deadPID == selfPID || inspectProcessIdentity(deadPID, selfCreated) != processRecordDead {
			deadPID++
		}
		reusedOldToken := testAltDeadBootToken()
		if processCreatedTokensEqual(reusedOldToken, selfCreated) {
			reusedOldToken = testDeadBootToken()
		}

		// Create orchestrators FIRST before attaching selfPID to any harness.json (ApplyOrchestrator parent-round check).
		truncO := createInterruptedOrchestratorFixture(t, "chain-trunc-o", start, deadPID)
		_ = os.Remove(filepath.Join(truncO, "supervisor.json"))

		malTokO := createInterruptedOrchestratorFixture(t, "chain-maltok-o", start, deadPID+1)
		_ = os.Remove(filepath.Join(malTokO, "supervisor.json"))

		unexpLiveO := createInterruptedOrchestratorFixture(t, "chain-unexplive-o", start, deadPID+2)
		_ = os.Remove(filepath.Join(unexpLiveO, "supervisor.json"))

		disLiveO := createInterruptedOrchestratorFixture(t, "chain-dislive-o", start, deadPID+3)
		if _, err := ControlItemRecovery("o-chain-dislive-o", true, false, "operator disabled"); err != nil {
			t.Fatal(err)
		}

		// Create workers (enrolled / recovery-tracked: preUpgrade=false):
		truncW := createInterruptedWorkerFixture(t, "chain-trunc-w", start, false)
		_ = os.Remove(filepath.Join(truncW, "supervisor.json"))

		malTokW := createInterruptedWorkerFixture(t, "chain-maltok-w", start, false)
		_ = os.Remove(filepath.Join(malTokW, "supervisor.json"))

		unexpLiveW := createInterruptedWorkerFixture(t, "chain-unexplive-w", start, false)
		_ = os.Remove(filepath.Join(unexpLiveW, "supervisor.json"))

		disLiveW := createInterruptedWorkerFixture(t, "chain-dislive-w", start, false)
		if _, err := ControlItemRecovery("chain-dislive-w", true, false, "operator disabled"); err != nil {
			t.Fatal(err)
		}

		// Worker with a leftover duplicate .queue entry on top of active recovery state:
		// SweepQueue must clean up the stale .queue entry WITHOUT overwriting result.json with AdmissionFailed,
		// allowing the subsequent SweepRecovery tick to recover it once!
		staleQueueRecW := createInterruptedWorkerFixture(t, "chain-staleq-pos-w", start, false)

		// Legacy non-recovery directory with stale PID-reused harness.json (valid mismatching token on selfPID):
		// SweepQueue MUST unlink harness.json without harming selfPID.
		staleReuseLegacy := filepath.Join(Root(), "chain-legacy-reuse")
		if err := os.MkdirAll(staleReuseLegacy, 0o700); err != nil {
			t.Fatal(err)
		}
		writeDeadProcessFileWithToken(t, filepath.Join(staleReuseLegacy, "harness.json"), selfPID, reusedOldToken)

		child := exec.Command(os.Args[0], "-test.run=^TestQueueSupervisorHelper$")
		child.Env = append(os.Environ(), "DISPATCH_SIGNAL_HELPER=1", "QUEUE_SUPERVISOR_HELPER=1")
		startTestChild(t, child)
		liveChildPID := child.Process.Pid

		// Attach truncated, malformed-token, and live harness.json files:
		if err := os.WriteFile(filepath.Join(truncW, "harness.json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(truncO, "harness.json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(malTokW, "harness.json"), []byte(`{"pid":`+itoaTest(liveChildPID)+`,"created":"!"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(malTokO, "harness.json"), []byte(`{"pid":`+itoaTest(liveChildPID)+`,"created":"stale-identity"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, liveDir := range []string{unexpLiveW, unexpLiveO, disLiveW, disLiveO} {
			if err := writeProcessRecord(filepath.Join(liveDir, "harness.json"), liveChildPID); err != nil {
				t.Fatal(err)
			}
		}

		// Populate .queue with BOTH a stale duplicate queue file for chain-staleq-pos-w AND a real waiting FIFO order!
		source := filepath.Join(t.TempDir(), "q-source")
		initGitWorktreeFixture(t, source, "main")
		repo := filepath.Join(t.TempDir(), "q-repo")
		if _, err := command("", "git", "clone", source, repo); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(Root(), ".queue"), 0o700); err != nil {
			t.Fatal(err)
		}
		staleReq := queueRequest("chain-staleq-pos-w")
		staleReq.Order = strings.Replace(staleReq.Order, "repo: kit", "repo: "+filepath.ToSlash(repo), 1)
		staleReq.Meta.Order, _ = Parse(staleReq.Order)
		if err := WriteJSON(queuePath("chain-staleq-pos-w"), queueEntry{Request: staleReq, Enqueued: start}); err != nil {
			t.Fatal(err)
		}
		fifoReq := queueRequest("chain-fifo-next")
		fifoReq.Order = strings.Replace(fifoReq.Order, "repo: kit", "repo: "+filepath.ToSlash(repo), 1)
		fifoReq.Meta.Order, _ = Parse(fifoReq.Order)
		fifoReq.Meta.Start = start.Add(time.Second)
		if err := WriteJSON(queuePath("chain-fifo-next"), queueEntry{Request: fifoReq, Enqueued: start.Add(time.Second)}); err != nil {
			t.Fatal(err)
		}

		// Prime died-sweep cutoff before start.
		if err := sweepDiedRuns(context.Background(), start.Add(-time.Minute), func(context.Context, []string, Meta, Result) error { return nil }); err != nil {
			t.Fatal(err)
		}

		var workerLaunches, orchLaunches []string
		runLauncher = func(d, name string) error {
			workerLaunches = append(workerLaunches, name)
			return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
		}
		recoveryOrchestratorLauncher = func(name string) error {
			orchLaunches = append(orchLaunches, name)
			return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
		}

		// Step 1: SweepRecovery tick 1 -> 0 recoveries (staleq-pos-w is still in .queue; all others blocked/disabled).
		rep1, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if rep1.Recovered != 0 || len(workerLaunches) != 0 || len(orchLaunches) != 0 {
			t.Fatalf("tick 1 SweepRecovery must launch 0 items, got rep=%+v w=%v o=%v", rep1, workerLaunches, orchLaunches)
		}

		// Step 2: SweepQueue -> must unlink ONLY chain-legacy-reuse/harness.json, preserve ALL truncated/malformed/unexplained/disabled
		// harness.json files, clear stale .queue/chain-staleq-pos-w.json WITHOUT writing AdmissionFailed, and launch chain-fifo-next!
		if err := SweepQueue(); err != nil {
			t.Fatal(err)
		}
		if exists(filepath.Join(staleReuseLegacy, "harness.json")) {
			t.Fatal("SweepQueue failed to unlink proven dead PID-reused legacy harness.json")
		}
		if strings.Join(workerLaunches, ",") != "chain-fifo-next" {
			t.Fatalf("expected FIFO queue order chain-fifo-next to launch during SweepQueue, got %v", workerLaunches)
		}
		for _, keepDir := range []string{truncW, truncO, malTokW, malTokO, unexpLiveW, unexpLiveO, disLiveW, disLiveO} {
			if !exists(filepath.Join(keepDir, "harness.json")) {
				t.Fatalf("SweepQueue deleted protected harness.json in %s", filepath.Base(keepDir))
			}
		}
		var staleQRes Result
		if err := readJSON(filepath.Join(staleQueueRecW, "result.json"), &staleQRes); err != nil || staleQRes.AdmissionFailed {
			t.Fatalf("SweepQueue damaged recovery-owned result.json with AdmissionFailed: %+v err=%v", staleQRes, err)
		}

		// Step 3: SweepDiedRuns -> must emit 0 false died notices for all truncated/malformed/unexplained/pending-recovery items!
		var diedNotified []string
		if err := sweepDiedRuns(context.Background(), now, func(_ context.Context, _ []string, m Meta, _ Result) error {
			diedNotified = append(diedNotified, m.Name)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, n := range diedNotified {
			if n != "chain-dislive-w" {
				t.Fatalf("SweepDiedRuns sent false died notice for %q (all=%v)", n, diedNotified)
			}
		}
		if len(diedNotified) != 0 {
			t.Fatalf("SweepDiedRuns sent died notice while live harness present: %v", diedNotified)
		}

		// Step 4: SweepRecovery tick 2 -> recovers ONLY chain-staleq-pos-w (now that its duplicate .queue entry was cleaned up),
		// and launches ZERO duplicates for truncated, malformed-token, unexplained-live, or disabled items!
		setNow(now.Add(30 * time.Second))
		rep2, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if rep2.Recovered != 1 ||
			strings.Join(workerLaunches, ",") != "chain-fifo-next,chain-staleq-pos-w" ||
			len(orchLaunches) != 0 {
			t.Fatalf("tick 2 SweepRecovery expected ONLY chain-staleq-pos-w recovery, got rep=%+v w=%v o=%v",
				rep2, workerLaunches, orchLaunches)
		}
		for _, keepDir := range []string{truncW, truncO, malTokW, malTokO, unexpLiveW, unexpLiveO, disLiveW, disLiveO} {
			if !exists(filepath.Join(keepDir, "harness.json")) {
				t.Fatalf("harness.json disappeared after tick 2 SweepRecovery in %s", filepath.Base(keepDir))
			}
		}
	})
}

// TestWindowsRecoveryTaggedUTCProvenanceAndLegacyPOSIXRules verifies the general
// process-identity provenance rules across Darwin/BSD, Linux, and Windows:
//  1. Unzoned legacy civil-time tokens on a present Darwin/BSD PID NEVER infer
//     death (processRecordDead) and NEVER grant live/kill authority
//     (processRecordLiveNow), regardless of apparent offset (including arbitrary
//     POSIX hour/minute/second offsets like TZ=XST5:20 or TZ=FOO3:17:49,
//     midnight/weekday crossings, or multi-day deltas).
//  2. Tagged absolute UTC identities on Darwin/BSD confirm live ownership on
//     exact match, prove PID reuse across distinct timestamps (including
//     same-second distinct microseconds), and classify same-second
//     mixed-precision (whole-second UTC vs microsecond UTC) conservatively as
//     ambiguous.
//  3. Malformed or noncanonical data fails closed as processRecordMalformed on
//     every OS.
//  4. Genuinely dead (ESRCH) PIDs carrying valid tagged or legacy tokens
//     classify as processRecordDead and recover once.
func TestWindowsRecoveryTaggedUTCProvenanceAndLegacyPOSIXRules(t *testing.T) {
	t.Run("provenance_rule_for_arbitrary_POSIX_offsets_same_second_reuse_and_malformed_data", func(t *testing.T) {
		utcBase := time.Date(2026, 12, 14, 15, 45, 30, 482917000, time.UTC)
		actualMicro, ok := formatTaggedUTCProcessIdentityMicro(utcBase.Unix(), int64(utcBase.Nanosecond()/1000))
		if !ok {
			t.Fatal("formatTaggedUTCProcessIdentityMicro failed")
		}
		actualSec, ok := formatTaggedUTCProcessIdentitySec(utcBase)
		if !ok {
			t.Fatal("formatTaggedUTCProcessIdentitySec failed")
		}

		// Rule 1: ANY unzoned legacy civil-time token on a present Darwin/BSD PID
		// MUST classify as processRecordAmbiguous (never Dead, never LiveNow),
		// regardless of apparent delta (0s, 15m, 5h20m, 3h17m49s, date crossings, or years).
		for _, off := range []struct {
			name  string
			delta time.Duration
		}{
			{"UTC_Zero_Offset", 0},
			{"Posix_XST5_20", -5*time.Hour - 20*time.Minute},
			{"Posix_FOO3_17_49_With_Seconds", -3*time.Hour - 17*time.Minute - 49*time.Second},
			{"Posix_LMT_0_19_32_Seconds", -19*time.Minute - 32*time.Second},
			{"Posix_East_13_47_29_Next_Weekday", 13*time.Hour + 47*time.Minute + 29*time.Second},
			{"Posix_West_23_59_59_Prev_Weekday", -23*time.Hour - 59*time.Minute - 59*time.Second},
			{"Denver_MST", -7 * time.Hour},
			{"Kathmandu_NPT", 5*time.Hour + 45*time.Minute},
			{"Arbitrary_37m_13s", -37*time.Minute - 13*time.Second},
			{"Arbitrary_MultiYear_1970", time.Date(1970, 1, 2, 0, 0, 1, 0, time.UTC).Sub(utcBase.Truncate(time.Second))},
		} {
			legacyTok := utcBase.Truncate(time.Second).Add(off.delta).Format(time.ANSIC)
			for _, actual := range []string{actualMicro, actualSec} {
				got := classifyObservedProcessIdentityForGOOS("darwin", actual, legacyTok)
				if got != processRecordAmbiguous {
					t.Fatalf("legacy offset %s (%q vs %q): got %v, want processRecordAmbiguous (never Dead or LiveNow)",
						off.name, legacyTok, actual, got)
				}
			}
		}

		// Rule 2: Tagged UTC identities prove exact liveness, proven PID reuse
		// (including subsecond reuse within the same second), and conservative
		// ambiguity when whole-second and microsecond tokens share the same second.
		if got := classifyObservedProcessIdentityForGOOS("darwin", actualMicro, actualMicro); got != processRecordLiveNow {
			t.Fatalf("exact microsecond tagged UTC match: got %v, want LiveNow", got)
		}
		if got := classifyObservedProcessIdentityForGOOS("darwin", actualSec, actualSec); got != processRecordLiveNow {
			t.Fatalf("exact whole-second tagged UTC match: got %v, want LiveNow", got)
		}
		// Same-second distinct microsecond -> proven PID reuse (Dead).
		sameSecEarlierMicro, _ := formatTaggedUTCProcessIdentityMicro(utcBase.Unix(), 100000)
		if got := classifyObservedProcessIdentityForGOOS("darwin", actualMicro, sameSecEarlierMicro); got != processRecordDead {
			t.Fatalf("same-second distinct microsecond tagged UTC (%q vs %q): got %v, want Dead",
				sameSecEarlierMicro, actualMicro, got)
		}
		// Different-second tagged UTC -> proven PID reuse (Dead) across both micro and whole-second formats.
		prevSecMicro, _ := formatTaggedUTCProcessIdentityMicro(utcBase.Unix()-1, int64(utcBase.Nanosecond()/1000))
		prevSecWhole, _ := formatTaggedUTCProcessIdentitySec(utcBase.Add(-time.Second))
		for _, oldTagged := range []string{prevSecMicro, prevSecWhole} {
			for _, curTagged := range []string{actualMicro, actualSec} {
				if got := classifyObservedProcessIdentityForGOOS("darwin", curTagged, oldTagged); got != processRecordDead {
					t.Fatalf("distinct-second tagged UTC (%q vs %q): got %v, want Dead", oldTagged, curTagged, got)
				}
			}
		}
		// Same-second mixed precision (whole-second vs microsecond in the same UTC second) -> conservative Ambiguous!
		if got := classifyObservedProcessIdentityForGOOS("darwin", actualMicro, actualSec); got != processRecordAmbiguous {
			t.Fatalf("same-second mixed precision (actual micro vs stored sec): got %v, want Ambiguous", got)
		}
		if got := classifyObservedProcessIdentityForGOOS("darwin", actualSec, actualMicro); got != processRecordAmbiguous {
			t.Fatalf("same-second mixed precision (actual sec vs stored micro): got %v, want Ambiguous", got)
		}

		// Rule 3: Malformed / noncanonical / localized / zoned untagged strings classify as Malformed (never Dead or LiveNow).
		for _, mal := range []string{
			"",
			"!",
			"0",
			"3733531",
			"utc:bad",
			"UTC:2026-12-14T15:45:30Z",
			"utc:2026-12-14T15:45:30.12Z",
			"Mon  Dec 14 10:25:30 2026",
			"Tue Dec 14 10:25:30 2026",
			"Lun 14 déc 10:25:30 2026",
			"Mon Dec 14 10:25:30 EST 2026",
			"Mon Dec 14 10:25:30 PM 2026",
		} {
			if got := classifyObservedProcessIdentityForGOOS("darwin", actualMicro, mal); got != processRecordMalformed {
				t.Fatalf("malformed darwin token %q: got %v, want Malformed", mal, got)
			}
		}

		// Linux & Windows keep exact uint64 equality vs proven reuse vs malformed behavior.
		for _, goos := range []string{"linux", "windows"} {
			if got := classifyObservedProcessIdentityForGOOS(goos, "100000", "100000"); got != processRecordLiveNow {
				t.Fatalf("%s equal uint64: got %v, want LiveNow", goos, got)
			}
			if got := classifyObservedProcessIdentityForGOOS(goos, "100000", "200000"); got != processRecordDead {
				t.Fatalf("%s distinct uint64: got %v, want Dead", goos, got)
			}
			if got := classifyObservedProcessIdentityForGOOS(goos, "100000", "!"); got != processRecordMalformed {
				t.Fatalf("%s malformed token: got %v, want Malformed", goos, got)
			}
		}
	})

	t.Run("exact_TestReviewLiveTZ_and_TestReviewLegacyPOSIX_across_UTC_Denver_Kathmandu_XST520_and_seconds", func(t *testing.T) {
		setNow, setBoot := setupRecoveryEnv(t, "cap = 32\n")
		setBoot("boot-livetz-1")
		start := time.Date(2026, 12, 14, 14, 20, 0, 0, time.UTC)
		now := start.Add(6 * time.Minute)
		setNow(now)

		t.Setenv("TZ", "UTC")
		selfPID, selfCreated, err := currentProcessIdentity()
		if err != nil {
			t.Fatal(err)
		}
		deadPID := 999991
		for deadPID == selfPID || inspectProcessIdentity(deadPID, selfCreated) != processRecordDead {
			deadPID++
		}
		reusedTaggedTok := testAltDeadBootToken()
		if processCreatedTokensEqual(reusedTaggedTok, selfCreated) {
			reusedTaggedTok = testDeadBootToken()
		}

		// Same-boot live worker + orchestrator with authoritative creation identity recorded under TZ=UTC.
		liveW := createInterruptedWorkerFixture(t, "tz-live-w", start, true)
		_ = os.Remove(filepath.Join(liveW, "result.json"))
		if err := writeProcessRecord(filepath.Join(liveW, "supervisor.json"), selfPID); err != nil {
			t.Fatal(err)
		}
		_ = saveRecoveryRecord(liveW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "tz-live-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-livetz-1", PID: selfPID, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})

		liveO := createInterruptedOrchestratorFixture(t, "tz-live-o", start, deadPID)
		if err := writeProcessRecord(filepath.Join(liveO, "supervisor.json"), selfPID); err != nil {
			t.Fatal(err)
		}
		_ = saveRecoveryRecord(liveO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "tz-live-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-livetz-1", PID: selfPID, Created: selfCreated,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		// 2 valid dead controls + 2 proven PID-reuse controls on live selfPID.
		deadW := createInterruptedWorkerFixture(t, "tz-dead-w", start, false)
		writeDeadProcessFileWithToken(t, filepath.Join(deadW, "supervisor.json"), deadPID+1, selfCreated)
		_ = saveRecoveryRecord(deadW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "tz-dead-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-livetz-0", PID: deadPID + 1, Created: selfCreated,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})

		deadO := createInterruptedOrchestratorFixture(t, "tz-dead-o", start, deadPID+2)
		writeDeadProcessFileWithToken(t, filepath.Join(deadO, "supervisor.json"), deadPID+2, selfCreated)
		_ = saveRecoveryRecord(deadO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "tz-dead-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-livetz-0", PID: deadPID + 2, Created: selfCreated,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		reuseW := createInterruptedWorkerFixture(t, "tz-reuse-w", start, false)
		writeDeadProcessFileWithToken(t, filepath.Join(reuseW, "supervisor.json"), selfPID, reusedTaggedTok)
		_ = saveRecoveryRecord(reuseW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "tz-reuse-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-livetz-0", PID: selfPID, Created: reusedTaggedTok,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})

		reuseO := createInterruptedOrchestratorFixture(t, "tz-reuse-o", start, deadPID+3)
		writeDeadProcessFileWithToken(t, filepath.Join(reuseO, "supervisor.json"), selfPID, reusedTaggedTok)
		_ = saveRecoveryRecord(reuseO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "tz-reuse-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-livetz-0", PID: selfPID, Created: reusedTaggedTok,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		var workerLaunches, orchLaunches []string
		runLauncher = func(d, name string) error {
			workerLaunches = append(workerLaunches, name)
			return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
		}
		recoveryOrchestratorLauncher = func(name string) error {
			orchLaunches = append(orchLaunches, name)
			return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
		}

		// Sweep 1 under TZ=UTC -> recovers ONLY the 4 dead / proven-reuse controls!
		repUTC, err := SweepRecovery(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if repUTC.Recovered != 4 ||
			strings.Join(workerLaunches, ",") != "tz-dead-w,tz-reuse-w" ||
			strings.Join(orchLaunches, ",") != "tz-dead-o,tz-reuse-o" {
			t.Fatalf("UTC sweep expected only dead and proven-reuse controls, got rep=%+v w=%v o=%v", repUTC, workerLaunches, orchLaunches)
		}

		// Switch TZ across America/Denver, Asia/Kathmandu, XST5:20, and FOO3:17:49 -> MUST observe 0 additional launches!
		for i, tz := range []string{"America/Denver", "America/Denver", "Asia/Kathmandu", "XST5:20", "FOO3:17:49"} {
			t.Setenv("TZ", tz)
			if gotPID, gotCreated, idErr := currentProcessIdentity(); idErr != nil || gotPID != selfPID || gotCreated != selfCreated {
				t.Fatalf("TZ=%s changed currentProcessIdentity: got (%d, %q, %v), want (%d, %q)",
					tz, gotPID, gotCreated, idErr, selfPID, selfCreated)
			}
			if inspectProcessIdentity(selfPID, selfCreated) != processRecordLiveNow {
				t.Fatalf("TZ=%s failed to recognize live identity (%d, %q) as live", tz, selfPID, selfCreated)
			}
			setNow(now.Add(time.Duration(i+1) * time.Minute))
			rep, err := SweepRecovery(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if rep.Recovered != 0 || len(workerLaunches) != 2 || len(orchLaunches) != 2 {
				t.Fatalf("TZ=%s sweep #%d fired launcher for live process: rep=%+v w=%v o=%v",
					tz, i+1, rep, workerLaunches, orchLaunches)
			}
		}
	})
}
