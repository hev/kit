//go:build !windows

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type trackedSleeper struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func spawnDetachedSleeper(t *testing.T, recordPath string) trackedSleeper {
	t.Helper()
	cmd := exec.Command("sh", "-c", "exec sleep 60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if err := writeProcessRecord(recordPath, cmd.Process.Pid); err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Process.Kill()
			<-done
		}
	})
	return trackedSleeper{cmd: cmd, done: done}
}

// TestRecoverySupervisorEntryPoint lets isolated tests spawn a real detached
// worker or orchestrator supervisor process from the test binary itself.
func TestRecoverySupervisorEntryPoint(t *testing.T) {
	mode := os.Getenv("HEV_TEST_RECOVERY_MODE")
	if mode == "" {
		return
	}
	if h := os.Getenv("HEV_TEST_RECOVERY_HOME"); h != "" {
		t.Setenv("HOME", h)
		t.Setenv("USERPROFILE", h)
	}
	if b := os.Getenv("HEV_TEST_BOOT_ID"); b != "" {
		hostBootID = func() string { return b }
	}
	switch mode {
	case "worker":
		if err := Supervise(os.Getenv("HEV_TEST_RECOVERY_NAME")); err != nil {
			os.Stderr.WriteString("Supervise error: " + err.Error() + "\n")
			os.Exit(2)
		}
	case "orch":
		d := DefaultOrchestratorDriver()
		d.Gather = func(context.Context, OrchestratorSpec) ([]OrchestratorEvidence, error) { return nil, nil }
		d.Notify = func(context.Context, OrchestratorNotice) error { return nil }
		if err := SuperviseOrchestratorProcess(context.Background(), os.Getenv("HEV_TEST_RECOVERY_NAME"), d); err != nil {
			os.Stderr.WriteString("SuperviseOrchestratorProcess error: " + err.Error() + "\n")
			os.Exit(2)
		}
	}
	os.Exit(0)
}

func startTestSupervisorProcess(t *testing.T, mode, name, dir, bootID string, extraEnv ...string) *exec.Cmd {
	t.Helper()
	unlock, err := lockDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestRecoverySupervisorEntryPoint$")
	cmd.Dir = dir
	if mode == "worker" && exists(filepath.Join(dir, "wt")) {
		cmd.Dir = filepath.Join(dir, "wt")
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	env := append(withoutTerminalEnv(os.Environ()),
		"HEV_TEST_RECOVERY_MODE="+mode,
		"HEV_TEST_RECOVERY_NAME="+name,
		"HEV_TEST_RECOVERY_HOME="+os.Getenv("HOME"),
		"HEV_TEST_BOOT_ID="+bootID,
	)
	env = append(env, extraEnv...)
	cmd.Env = env
	logFile, err := os.OpenFile(filepath.Join(dir, "supervisor.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		unlock()
		t.Fatal(err)
	}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		unlock()
		t.Fatal(err)
	}
	_ = logFile.Close()
	if err := writeProcessRecord(filepath.Join(dir, "supervisor.json"), cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		unlock()
		t.Fatal(err)
	}
	unlock()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = syscall.Kill(cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		}
		if mode == "worker" || mode == "orch" {
			_ = stopHarness(dir)
		}
	})
	return cmd
}

func waitForCondition(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	entries, _ := os.ReadDir(Root())
	var diag strings.Builder
	for _, e := range entries {
		d := filepath.Join(Root(), e.Name())
		for _, f := range []string{"supervisor.log", "log", "result.json", "state.json", "recovery.json"} {
			if b, err := os.ReadFile(filepath.Join(d, f)); err == nil && len(b) > 0 {
				diag.WriteString("\n=== " + e.Name() + "/" + f + " ===\n" + string(b))
			}
		}
	}
	t.Fatalf("timed out waiting for %s%s", desc, diag.String())
}

func installFakeCodexAndGH(t *testing.T, binDir, codexBody string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(binDir, "codex"), []byte(codexBody), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "gh"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestOrderlyOSShutdownSIGTERMVsExplicitStopAndCrossBootChildSignal(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 6\n")
	bin := t.TempDir()
	// Ensure peers state is completely empty so absence from peers never implies death.
	t.Setenv("HEV_PEERS_STATE", t.TempDir())

	// Fake codex writes harness.ready, sleeps until release marker exists, then writes done to status.md.
	codexScript := `#!/bin/sh
echo $$ > ../child.pid
touch ../child.ready
trap 'exit 143' TERM HUP INT
while [ ! -f ../finish.allow ]; do
  sleep 0.05
done
printf 'Completed after recovery.\ndone\n' > ../status.md
exit 0
`
	installFakeCodexAndGH(t, bin, codexScript)

	start := time.Now().UTC().Add(-2 * time.Minute)
	setNow(time.Now().UTC())
	setBoot("boot-os-1")

	makeRealWorker := func(name string) string {
		dir := createInterruptedWorkerFixture(t, name, start, true)
		_ = os.Remove(filepath.Join(dir, "supervisor.json"))
		_ = os.Remove(filepath.Join(dir, "result.json"))
		var m Meta
		_ = readJSON(filepath.Join(dir, "meta.json"), &m)
		m.LaunchEnv = []string{"PATH", "HOME", "HEV_DISPATCH_CONFIG", "HEV_PEERS_STATE"}
		m.LaunchResolved = true
		_ = WriteJSON(filepath.Join(dir, "meta.json"), m)
		return dir
	}

	// Wire runLauncher to spawn our real supervisor test entrypoint.
	runLauncher = func(d, name string) error {
		_ = startTestSupervisorProcess(t, "worker", name, d, hostBootID())
		return nil
	}

	// Case A: Explicit Kit stop (stop file) -> sets r.Stopped = true -> NEVER recovered even across reboot!
	explicitDir := makeRealWorker("explicit-stop-worker")
	explicitCmd := startTestSupervisorProcess(t, "worker", "explicit-stop-worker", explicitDir, "boot-os-1")
	waitForCondition(t, "explicit worker child ready", func() bool {
		return exists(filepath.Join(explicitDir, "child.ready")) && exists(filepath.Join(explicitDir, "harness.json"))
	})
	if _, err := Handle(Request{Action: "stop", Name: "explicit-stop-worker"}); err != nil {
		t.Fatal(err)
	}
	_ = explicitCmd.Wait()
	var explicitRes Result
	if err := readJSON(filepath.Join(explicitDir, "result.json"), &explicitRes); err != nil {
		t.Fatal(err)
	}
	if !explicitRes.Stopped || explicitRes.Interrupted {
		t.Fatalf("explicit stop must set Stopped and not Interrupted: %+v", explicitRes)
	}

	// Case B: Orderly OS shutdown sends SIGTERM directly to supervisor (no stop file!).
	shutdownDir := makeRealWorker("sigterm-shutdown-worker")
	shutdownCmd := startTestSupervisorProcess(t, "worker", "sigterm-shutdown-worker", shutdownDir, "boot-os-1")
	waitForCondition(t, "shutdown worker child ready", func() bool {
		return exists(filepath.Join(shutdownDir, "child.ready")) && exists(filepath.Join(shutdownDir, "harness.json"))
	})
	if err := shutdownCmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = shutdownCmd.Wait()
	var shutdownRes Result
	if err := readJSON(filepath.Join(shutdownDir, "result.json"), &shutdownRes); err != nil {
		t.Fatal(err)
	}
	if shutdownRes.Stopped || !shutdownRes.Interrupted || shutdownRes.ExitCode != 143 {
		t.Fatalf("SIGTERM without stop file must set Interrupted=true and Stopped=false: %+v", shutdownRes)
	}

	// Case C: OS shutdown race where SIGTERM hits ONLY the harness child before supervisor sees SIGTERM.
	raceDir := makeRealWorker("child-sigterm-race")
	raceCmd := startTestSupervisorProcess(t, "worker", "child-sigterm-race", raceDir, "boot-os-1")
	waitForCondition(t, "race worker child ready", func() bool {
		return exists(filepath.Join(raceDir, "child.ready")) && exists(filepath.Join(raceDir, "harness.json"))
	})
	pidBytes, err := os.ReadFile(filepath.Join(raceDir, "child.pid"))
	if err != nil {
		t.Fatal(err)
	}
	childPID, _ := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err := syscall.Kill(childPID, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = raceCmd.Wait()

	// On the SAME boot ("boot-os-1"), Case C must NOT be recovered (no blanket retry of same-boot child failures!),
	// while a live worker absent from peers must NOT be disturbed!
	liveNoPeersDir := makeRealWorker("live-absent-from-peers")
	_ = startTestSupervisorProcess(t, "worker", "live-absent-from-peers", liveNoPeersDir, "boot-os-1")
	waitForCondition(t, "live-absent-from-peers ready", func() bool {
		return exists(filepath.Join(liveNoPeersDir, "child.ready")) && supervisorLive(liveNoPeersDir)
	})

	// Hold sigterm-shutdown-worker temporarily to verify same-boot check on child-sigterm-race alone.
	if _, err := ControlItemRecovery("sigterm-shutdown-worker", true, false, "test same-boot isolation"); err != nil {
		t.Fatal(err)
	}
	setNow(time.Now().UTC())
	sameBootRep, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if sameBootRep.Recovered != 0 {
		t.Fatalf("same-boot child failure or explicit stop must not recover: %+v", sameBootRep)
	}

	// Now re-enable sigterm-shutdown-worker and simulate host reboot to "boot-os-2"!
	if _, err := ControlItemRecovery("sigterm-shutdown-worker", false, false, ""); err != nil {
		t.Fatal(err)
	}
	setBoot("boot-os-2")
	setNow(time.Now().UTC().Add(10 * time.Second))
	// Allow recovered workers to finish cleanly once relaunched.
	_ = os.WriteFile(filepath.Join(shutdownDir, "finish.allow"), []byte("ok"), 0600)
	_ = os.WriteFile(filepath.Join(raceDir, "finish.allow"), []byte("ok"), 0600)

	rebootRep, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Exactly sigterm-shutdown-worker and child-sigterm-race recover; explicit-stop-worker and live-absent-from-peers do NOT!
	if rebootRep.Recovered != 2 {
		t.Fatalf("expected 2 cross-boot OS shutdown recoveries, got %+v", rebootRep)
	}
	if supervisorLive(explicitDir) {
		t.Fatal("explicitly stopped worker was revived across boot!")
	}

	// Wait for both recovered supervisors to finish and reach State == "done".
	for _, d := range []string{shutdownDir, raceDir} {
		waitForCondition(t, "recovered worker done "+filepath.Base(d), func() bool {
			var r Result
			return !supervisorLive(d) && readJSON(filepath.Join(d, "result.json"), &r) == nil && State(&r, false) == "done"
		})
	}
	// Cleanly stop live-absent-from-peers.
	_, _ = Handle(Request{Action: "stop", Name: "live-absent-from-peers"})
}

func TestHardPowerLossReapsOrphanedLiveHarnessAndRecoversRepeatingAndOrchestratorProcess(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 6\n")
	bin := t.TempDir()
	// Harness records each invocation PID so we can prove the orphaned harness
	// is terminated BEFORE the recovered attempt launches its replacement.
	codexScript := `#!/bin/sh
echo $$ >> ../invocations.pids
echo $$ > ../current.pid
touch ../harness.started
while [ ! -f ../allow.exit ]; do
  sleep 0.05
done
if [ -n "$HEV_ORCHESTRATOR" ] || [ -f packet.json ]; then
  printf 'Goal: recovered orchestrator checkpoint\n' > checkpoint.md
  printf '{"met":true}\n' > goal-met.json
fi
exit 0
`
	installFakeCodexAndGH(t, bin, codexScript)

	start := time.Now().UTC().Add(-2 * time.Minute)
	setNow(time.Now().UTC())
	setBoot("boot-p1")

	// 1. One-shot worker whose supervisor suffers hard power loss (SIGKILL), leaving an ORPHANED LIVE HARNESS!
	orphanDir := createInterruptedWorkerFixture(t, "orphan-harness-worker", start, true)
	_ = os.Remove(filepath.Join(orphanDir, "supervisor.json"))
	_ = os.Remove(filepath.Join(orphanDir, "result.json"))
	var m Meta
	_ = readJSON(filepath.Join(orphanDir, "meta.json"), &m)
	m.LaunchEnv = []string{"PATH", "HOME", "HEV_DISPATCH_CONFIG"}
	m.LaunchResolved = true
	_ = WriteJSON(filepath.Join(orphanDir, "meta.json"), m)

	runLauncher = func(d, name string) error {
		_ = startTestSupervisorProcess(t, "worker", name, d, hostBootID())
		return nil
	}
	recoveryOrchestratorLauncher = func(name string) error {
		d := OrchestratorDir(name)
		_ = startTestSupervisorProcess(t, "orch", name, d, hostBootID())
		return nil
	}

	supCmd := startTestSupervisorProcess(t, "worker", "orphan-harness-worker", orphanDir, "boot-p1")
	waitForCondition(t, "orphan worker harness live", func() bool {
		return exists(filepath.Join(orphanDir, "harness.started")) && processRecordLive(filepath.Join(orphanDir, "harness.json"))
	})
	rawPID, err := os.ReadFile(filepath.Join(orphanDir, "current.pid"))
	if err != nil {
		t.Fatal(err)
	}
	orphanPID, _ := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	t.Cleanup(func() { _ = syscall.Kill(-orphanPID, syscall.SIGKILL) })

	// Hard kill ONLY the supervisor (SIGKILL), leaving the detached harness child alive!
	if err := syscall.Kill(supCmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = supCmd.Wait()
	if !processRecordLive(filepath.Join(orphanDir, "harness.json")) {
		t.Fatal("expected harness child to still be orphaned and live after supervisor SIGKILL")
	}

	// 2. Repeating worker interrupted while ASLEEP by orderly SIGTERM -> preserves Next schedule!
	repDir := createInterruptedWorkerFixture(t, "repeating-asleep", start, true)
	_ = os.Remove(filepath.Join(repDir, "supervisor.json"))
	var repMeta Meta
	_ = readJSON(filepath.Join(repDir, "meta.json"), &repMeta)
	repMeta.Every = "30m"
	repMeta.MaxLifetime = "4h"
	repMeta.Until = "goal met"
	repMeta.LaunchEnv = []string{"PATH", "HOME", "HEV_DISPATCH_CONFIG"}
	repMeta.LaunchResolved = true
	_ = WriteJSON(filepath.Join(repDir, "meta.json"), repMeta)
	futureNext := time.Now().UTC().Add(25 * time.Minute).Truncate(time.Second)
	_ = WriteJSON(filepath.Join(repDir, "schedule.json"), Schedule{
		Start:     start,
		Rounds:    1,
		Last:      futureNext.Add(-30 * time.Minute),
		Completed: futureNext.Add(-29 * time.Minute),
		Next:      futureNext,
	})
	repSup := startTestSupervisorProcess(t, "worker", "repeating-asleep", repDir, "boot-p1")
	waitForCondition(t, "repeating supervisor enrolled asleep", func() bool {
		rec, ok := LoadRecoveryRecord(repDir)
		return ok && rec.Active != nil && rec.Active.Phase == "asleep"
	})
	if err := repSup.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = repSup.Wait()
	if sched := loadSchedule(repDir); !sched.End.IsZero() || !sched.Next.Equal(futureNext) {
		t.Fatalf("SIGTERM while asleep corrupted repeating schedule: %+v", sched)
	}

	// 3. Real detached SuperviseOrchestratorProcess interrupted mid-round by SIGTERM -> resumes and completes!
	orchSpec := strings.Replace(strings.Replace(orchestratorExample, "name: release-train", "name: proc-orch", 1), "harness: claude", "harness: codex\nmodel: gpt-5.4", 1)
	if _, err := ApplyOrchestrator(orchSpec, false); err != nil {
		t.Fatal(err)
	}
	orchDir := OrchestratorDir("proc-orch")
	orchSup := startTestSupervisorProcess(t, "orch", "proc-orch", orchDir, "boot-p1")
	waitForCondition(t, "orchestrator round harness live", func() bool {
		st, err := orchestratorState("proc-orch")
		return err == nil && st.State == "running" && processRecordLive(filepath.Join(orchDir, "harness.json"))
	})
	if err := orchSup.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = orchSup.Wait()
	if st, err := orchestratorState("proc-orch"); err != nil || st.State == "stopped" || st.ConsecutiveFailures != 0 {
		t.Fatalf("SIGTERM on detached orchestrator process should not mark stopped or increment failures: %+v %v", st, err)
	}

	// Dry-run preview must NOT kill the orphaned harness!
	setNow(time.Now().UTC().Add(10 * time.Second))
	if _, err := PreviewRecovery(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !processRecordLive(filepath.Join(orphanDir, "harness.json")) {
		t.Fatal("PreviewRecovery killed orphaned harness during dry-run")
	}

	// Live recovery sweep reaps the orphaned harness, relaunches orphan-harness-worker,
	// resumes repeating-asleep WITHOUT resetting futureNext, and resumes proc-orch!
	_ = os.Remove(filepath.Join(orphanDir, "harness.started"))
	_ = os.WriteFile(filepath.Join(orchDir, "rounds", "allow.exit"), []byte("ok"), 0600)
	// Note: orchestrator round runs with cwd = orchDir/rounds/NNN, so ../allow.exit is orchDir/rounds/allow.exit!

	rep, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 3 {
		t.Fatalf("expected 3 recovered supervisors (orphan worker, repeating worker, detached orchestrator), got %+v", rep)
	}

	// Verify old orphanPID is dead and replacement harness started with a different PID.
	if syscall.Kill(orphanPID, 0) == nil {
		b, _ := os.ReadFile(filepath.Join("/proc", strconv.Itoa(orphanPID), "stat"))
		if !strings.Contains(string(b), ") Z ") {
			t.Fatalf("orphaned harness PID %d still alive after recovery", orphanPID)
		}
	}
	waitForCondition(t, "replacement worker harness started", func() bool {
		return exists(filepath.Join(orphanDir, "harness.started"))
	})
	_ = os.WriteFile(filepath.Join(orphanDir, "allow.exit"), []byte("ok"), 0600)
	waitForCondition(t, "replacement worker finished", func() bool {
		return !supervisorLive(orphanDir)
	})

	// Verify repeating worker is back up and still sleeping until futureNext (no round 2 launched early!).
	waitForCondition(t, "repeating worker live", func() bool {
		return supervisorLive(repDir)
	})
	if sched := loadSchedule(repDir); sched.Rounds != 1 || !sched.Next.Equal(futureNext) {
		t.Fatalf("recovered repeating worker did not preserve asleep schedule: %+v", sched)
	}

	// Verify detached orchestrator resumed its interrupted round and reached complete!
	waitForCondition(t, "recovered orchestrator complete", func() bool {
		st, err := orchestratorState("proc-orch")
		return err == nil && st.State == "complete"
	})

	// Cleanly stop repeating-asleep before test exits.
	_, _ = Handle(Request{Action: "stop", Name: "repeating-asleep"})
	waitForCondition(t, "repeating worker stopped", func() bool {
		return !supervisorLive(repDir)
	})
}

func TestAmbiguousLivenessNeverDuplicatesOrReapsUnownedProcess(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires non-root UID so PID 1 triggers EPERM ambiguous liveness")
	}
	setNow, _ := setupRecoveryEnv(t, "cap = 4\n")
	start := time.Date(2026, 12, 13, 17, 0, 0, 0, time.UTC)
	setNow(start.Add(10 * time.Minute))

	// Verify PID 1 exhibits real kernel EPERM ambiguous liveness on this host.
	probe := filepath.Join(t.TempDir(), "pid1.json")
	if err := writeProcessRecord(probe, 1); err != nil {
		t.Skipf("PID 1 stat unavailable in this sandbox: %v", err)
	}
	if processRecordLive(probe) || !processRecordMayBeLive(probe) {
		t.Skip("PID 1 does not produce EPERM ambiguous liveness in this environment")
	}

	// 1. Worker with ambiguous supervisor.json -> refused, never duplicated.
	wSupDir := createInterruptedWorkerFixture(t, "ambig-worker-sup", start, false)
	if err := writeProcessRecord(filepath.Join(wSupDir, "supervisor.json"), 1); err != nil {
		t.Fatal(err)
	}

	// 2. Worker with dead supervisor.json and ambiguous harness.json -> refused, never reaped or duplicated.
	wHarDir := createInterruptedWorkerFixture(t, "ambig-worker-harness", start, false)
	if err := writeProcessRecord(filepath.Join(wHarDir, "harness.json"), 1); err != nil {
		t.Fatal(err)
	}

	// 3. Orchestrator with ambiguous supervisor.json -> refused, never duplicated.
	specText := strings.Replace(orchestratorExample, "name: release-train", "name: ambig-orch", 1)
	if _, err := ApplyOrchestrator(specText, false); err != nil {
		t.Fatal(err)
	}
	oDir := OrchestratorDir("ambig-orch")
	st, _ := orchestratorState("ambig-orch")
	st.Start = start
	st.State = "running"
	_ = WriteJSON(filepath.Join(oDir, "state.json"), st)
	if err := writeProcessRecord(filepath.Join(oDir, "supervisor.json"), 1); err != nil {
		t.Fatal(err)
	}

	runLauncher = func(_, name string) error {
		t.Fatalf("unexpected duplicate launch on ambiguous liveness: %s", name)
		return nil
	}
	recoveryOrchestratorLauncher = func(name string) error {
		t.Fatalf("unexpected duplicate orchestrator launch on ambiguous liveness: %s", name)
		return nil
	}

	rep, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Recovered != 0 || rep.Enrolled != 0 {
		t.Fatalf("ambiguous liveness should neither recover nor enroll: %+v", rep)
	}
	// harness.json for PID 1 must remain untouched (not removed).
	if !exists(filepath.Join(wHarDir, "harness.json")) {
		t.Fatal("ambiguous harness.json was removed")
	}
}

func TestSubprocessOperatorSIGINTStaysTerminalForWorkerRepeaterChildAndOrchestrator(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 8\n")
	bin := t.TempDir()
	codexScript := `#!/bin/sh
echo $$ > ../child.pid
touch ../child.ready
trap 'exit 130' INT
trap 'exit 143' TERM HUP
while [ ! -f ../finish.allow ]; do
  sleep 0.05
done
exit 0
`
	installFakeCodexAndGH(t, bin, codexScript)

	start := time.Now().UTC().Add(-2 * time.Minute)
	setNow(time.Now().UTC())
	setBoot("boot-int-1")

	makeWorker := func(name string) string {
		dir := createInterruptedWorkerFixture(t, name, start, true)
		_ = os.Remove(filepath.Join(dir, "supervisor.json"))
		_ = os.Remove(filepath.Join(dir, "result.json"))
		var m Meta
		_ = readJSON(filepath.Join(dir, "meta.json"), &m)
		m.LaunchEnv = []string{"PATH", "HOME", "HEV_DISPATCH_CONFIG"}
		m.LaunchResolved = true
		_ = WriteJSON(filepath.Join(dir, "meta.json"), m)
		return dir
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

	// 1. Live one-shot worker supervisor receives SIGINT -> Stopped=true, Interrupted=false, never recovered.
	wIntDir := makeWorker("sigint-oneshot-worker")
	wIntCmd := startTestSupervisorProcess(t, "worker", "sigint-oneshot-worker", wIntDir, "boot-int-1")
	waitForCondition(t, "sigint oneshot ready", func() bool {
		return exists(filepath.Join(wIntDir, "child.ready")) && exists(filepath.Join(wIntDir, "harness.json"))
	})
	if err := wIntCmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	_ = wIntCmd.Wait()
	var wIntRes Result
	if err := readJSON(filepath.Join(wIntDir, "result.json"), &wIntRes); err != nil {
		t.Fatal(err)
	}
	if !wIntRes.Stopped || wIntRes.Interrupted || wIntRes.Signal != "interrupt" {
		t.Fatalf("expected SIGINT on worker supervisor to record Stopped=true, Interrupted=false, Signal=interrupt; got %+v", wIntRes)
	}

	// 2. Live harness child receives SIGINT (exit 130) -> must NOT record ChildSignaled shutdown evidence.
	cIntDir := makeWorker("sigint-child-worker")
	cIntCmd := startTestSupervisorProcess(t, "worker", "sigint-child-worker", cIntDir, "boot-int-1")
	waitForCondition(t, "sigint child ready", func() bool {
		return exists(filepath.Join(cIntDir, "child.ready")) && exists(filepath.Join(cIntDir, "harness.json"))
	})
	childPIDBytes, err := os.ReadFile(filepath.Join(cIntDir, "child.pid"))
	if err != nil {
		t.Fatal(err)
	}
	childPID, _ := strconv.Atoi(strings.TrimSpace(string(childPIDBytes)))
	if err := syscall.Kill(childPID, syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	_ = cIntCmd.Wait()
	if rec, ok := LoadRecoveryRecord(cIntDir); ok && rec.LastEnded != nil {
		t.Fatalf("child SIGINT exit 130 must not record LastEnded shutdown evidence: %+v", rec)
	}

	// 3. Sleeping repeating worker supervisor receives SIGINT -> finishes as stopped, never recovered.
	repIntDir := makeWorker("sigint-repeater-worker")
	var repMeta Meta
	_ = readJSON(filepath.Join(repIntDir, "meta.json"), &repMeta)
	repMeta.Every = "30m"
	repMeta.MaxLifetime = "4h"
	repMeta.Until = "goal met"
	_ = WriteJSON(filepath.Join(repIntDir, "meta.json"), repMeta)
	futureNext := time.Now().UTC().Add(25 * time.Minute).Truncate(time.Second)
	_ = WriteJSON(filepath.Join(repIntDir, "schedule.json"), Schedule{
		Start:     start,
		Rounds:    1,
		Last:      futureNext.Add(-30 * time.Minute),
		Completed: futureNext.Add(-29 * time.Minute),
		Next:      futureNext,
	})
	repIntCmd := startTestSupervisorProcess(t, "worker", "sigint-repeater-worker", repIntDir, "boot-int-1")
	waitForCondition(t, "sigint repeater asleep", func() bool {
		rec, ok := LoadRecoveryRecord(repIntDir)
		return ok && rec.Active != nil && rec.Active.Phase == "asleep"
	})
	if err := repIntCmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	_ = repIntCmd.Wait()
	if sched := loadSchedule(repIntDir); sched.Reason != "stopped" || sched.End.IsZero() {
		t.Fatalf("expected SIGINT on sleeping repeater to finish stopped, got %+v", sched)
	}

	// 4. Live detached orchestrator supervisor receives SIGINT -> marks state="stopped", never recovered.
	orchSpec := strings.Replace(strings.Replace(orchestratorExample, "name: release-train", "name: sigint-proc-orch", 1), "harness: claude", "harness: codex\nmodel: gpt-5.4", 1)
	if _, err := ApplyOrchestrator(orchSpec, false); err != nil {
		t.Fatal(err)
	}
	orchIntDir := OrchestratorDir("sigint-proc-orch")
	orchIntCmd := startTestSupervisorProcess(t, "orch", "sigint-proc-orch", orchIntDir, "boot-int-1")
	waitForCondition(t, "sigint orchestrator running", func() bool {
		st, err := orchestratorState("sigint-proc-orch")
		return err == nil && st.State == "running" && processRecordLive(filepath.Join(orchIntDir, "harness.json"))
	})
	if err := orchIntCmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	_ = orchIntCmd.Wait()
	if st, err := orchestratorState("sigint-proc-orch"); err != nil || st.State != "stopped" {
		t.Fatalf("expected SIGINT on detached orchestrator process to mark stopped, got %+v %v", st, err)
	}

	// Sweep on same boot AND across reboot to boot-int-2: ZERO recoveries for any SIGINT item!
	setNow(time.Now().UTC().Add(5 * time.Second))
	repSame, err := SweepRecovery(context.Background())
	if err != nil || repSame.Recovered != 0 || len(workerLaunches) != 0 || len(orchLaunches) != 0 {
		t.Fatalf("same-boot sweep recovered SIGINT item: err=%v rep=%+v workers=%v orchs=%v", err, repSame, workerLaunches, orchLaunches)
	}
	setBoot("boot-int-2")
	setNow(time.Now().UTC().Add(30 * time.Second))
	repReboot, err := SweepRecovery(context.Background())
	if err != nil || repReboot.Recovered != 0 || len(workerLaunches) != 0 || len(orchLaunches) != 0 {
		t.Fatalf("cross-boot sweep recovered SIGINT item: err=%v rep=%+v workers=%v orchs=%v", err, repReboot, workerLaunches, orchLaunches)
	}
}

func TestSubprocessFallbackAfterChildSIGTERMNeverReplaysCompletedOrNonSignalFallbackAcrossReboot(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 8\n")
	bin := t.TempDir()

	// Primary codex kills itself with SIGTERM (real signal termination, exit 143).
	codexPrimary := `#!/bin/sh
kill -TERM $$
sleep 2
exit 143
`
	installFakeCodexAndGH(t, bin, codexPrimary)
	// Fallback claude either succeeds (exit 0) or fails with exit 2 depending on ../fail.fallback marker.
	claudeFallback := `#!/bin/sh
if [ -f ../fail.fallback ]; then
  exit 2
fi
printf 'Fallback completed cleanly.\ndone\n' > ../status.md
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(claudeFallback), 0700); err != nil {
		t.Fatal(err)
	}

	start := time.Now().UTC().Add(-time.Minute)
	setNow(time.Now().UTC())
	setBoot("boot-fb-1")

	makeFallbackWorker := func(name string, failFallback bool) string {
		dir := createInterruptedWorkerFixture(t, name, start, true)
		_ = os.Remove(filepath.Join(dir, "supervisor.json"))
		_ = os.Remove(filepath.Join(dir, "result.json"))
		var m Meta
		_ = readJSON(filepath.Join(dir, "meta.json"), &m)
		m.LaunchEnv = []string{"PATH", "HOME", "HEV_DISPATCH_CONFIG"}
		m.LaunchResolved = true
		m.Fallbacks = FallbackChain{{Harness: "claude", Model: "sonnet"}}
		_ = WriteJSON(filepath.Join(dir, "meta.json"), m)
		if failFallback {
			_ = os.WriteFile(filepath.Join(dir, "fail.fallback"), []byte("1"), 0600)
		}
		return dir
	}

	okDir := makeFallbackWorker("subproc-fb-ok", false)
	failDir := makeFallbackWorker("subproc-fb-exit2", true)

	okCmd := startTestSupervisorProcess(t, "worker", "subproc-fb-ok", okDir, "boot-fb-1")
	failCmd := startTestSupervisorProcess(t, "worker", "subproc-fb-exit2", failDir, "boot-fb-1")
	_ = okCmd.Wait()
	_ = failCmd.Wait()

	var okRes, failRes Result
	if err := readJSON(filepath.Join(okDir, "result.json"), &okRes); err != nil {
		t.Fatal(err)
	}
	if okRes.ExitCode != 0 || len(okRes.Attempts) != 2 || okRes.Attempts[0].Status != "failed" || okRes.Attempts[1].Status != "succeeded" {
		t.Fatalf("unexpected fallback-success result: %+v", okRes)
	}
	if rec, ok := LoadRecoveryRecord(okDir); ok && (rec.Active != nil || rec.LastEnded != nil) {
		t.Fatalf("fallback success must clear prior ChildSignaled evidence: %+v", rec)
	}

	if err := readJSON(filepath.Join(failDir, "result.json"), &failRes); err != nil {
		t.Fatal(err)
	}
	if failRes.ExitCode != 2 || len(failRes.Attempts) != 2 || failRes.Attempts[1].Status != "failed" {
		t.Fatalf("unexpected fallback-exit2 result: %+v", failRes)
	}
	if rec, ok := LoadRecoveryRecord(failDir); ok && (rec.Active != nil || rec.LastEnded != nil) {
		t.Fatalf("non-signal fallback failure must not retain primary's ChildSignaled evidence: %+v", rec)
	}

	// Reboot 1 minute later onto boot-fb-2: ZERO launches!
	setBoot("boot-fb-2")
	setNow(time.Now().UTC().Add(time.Minute))
	var launches []string
	runLauncher = func(d, name string) error {
		launches = append(launches, name)
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}
	rep, err := SweepRecovery(context.Background())
	if err != nil || rep.Recovered != 0 || len(launches) != 0 {
		t.Fatalf("fallback runs replayed after reboot: err=%v rep=%+v launches=%v", err, rep, launches)
	}
}

func TestSubprocessMultiMoveRepeatingWorkerAndOrchestratorLifecycleExhaustionAndOperatorReset(t *testing.T) {
	// Keep default bounds (max_attempts = 3, backoff = 30s); do NOT raise cap!
	setNow, setBoot := setupRecoveryEnv(t, "cap = 8\n\n[recovery]\nenabled = true\nmax_attempts = 3\nbackoff = \"30s\"\nmax_backoff = \"10m\"\n")
	bin := t.TempDir()
	t.Setenv("HEV_PEERS_STATE", t.TempDir())

	codexScript := `#!/bin/sh
trap 'exit 143' TERM HUP INT
if [ -f packet.json ]; then
  echo $$ > ../orch-child.pid
  touch ../harness.live
  while [ -f ../hold.round ]; do
    sleep 0.03
  done
  count=0
  if [ -f ../../orch.execs ]; then
    count=$(cat ../../orch.execs)
  fi
  count=$((count + 1))
  echo "$count" > ../../orch.execs
  printf 'Goal: orch-exec-%s\n' "$count" > checkpoint.md
  if [ -f ../allow.goal ]; then
    printf '{"met":true}\n' > goal-met.json
  fi
  rm -f ../harness.live
  exit 0
fi

echo $$ > ../current.pid
touch ../harness.live
while [ -f ../hold.round ]; do
  sleep 0.03
done
printf 'worker-round\n' >> move-progress.txt
if [ -f ../allow.until ]; then
  printf '{"met":true,"reason":"all 4 moves verified"}\n' > ../until-met.json
fi
rm -f ../harness.live
exit 0
`
	installFakeCodexAndGH(t, bin, codexScript)

	baseNow := time.Now().UTC()
	origStart := baseNow.Add(-2 * time.Minute).Truncate(time.Second)
	setNow(baseNow)
	setBoot("boot-real-0")

	// 1. Real repeating worker with uncommitted worktree file and 4h max_lifetime.
	repDir := createInterruptedWorkerFixture(t, "real-move-repeater", origStart, true)
	_ = os.Remove(filepath.Join(repDir, "supervisor.json"))
	_ = os.Remove(filepath.Join(repDir, "result.json"))
	var repMeta Meta
	if err := readJSON(filepath.Join(repDir, "meta.json"), &repMeta); err != nil {
		t.Fatal(err)
	}
	repMeta.Every = "30m"
	repMeta.MaxLifetime = "4h"
	repMeta.Until = "all 4 moves verified"
	repMeta.LaunchEnv = []string{"PATH", "HOME", "HEV_DISPATCH_CONFIG", "HEV_PEERS_STATE"}
	repMeta.LaunchResolved = true
	if err := WriteJSON(filepath.Join(repDir, "meta.json"), repMeta); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repDir, "wt", "move-progress.txt"), []byte("init\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// 2. Real detached loop orchestrator with 20m cadence and max_lifetime from orchestratorExample.
	orchSpec := strings.Replace(
		strings.Replace(orchestratorExample, "name: release-train", "name: real-move-orch", 1),
		"harness: claude", "harness: codex\nmodel: gpt-5.4", 1,
	)
	if _, err := ApplyOrchestrator(orchSpec, false); err != nil {
		t.Fatal(err)
	}
	orchDir := OrchestratorDir("real-move-orch")
	_ = os.MkdirAll(filepath.Join(orchDir, "rounds"), 0700)

	// 3. Explicit stopped worker control (must NEVER launch across any move or after enable --reset).
	stopDir := createInterruptedWorkerFixture(t, "real-stopped-worker", origStart, true)
	_ = os.Remove(filepath.Join(stopDir, "supervisor.json"))
	_ = os.Remove(filepath.Join(stopDir, "result.json"))
	var stopMeta Meta
	_ = readJSON(filepath.Join(stopDir, "meta.json"), &stopMeta)
	stopMeta.LaunchEnv = []string{"PATH", "HOME", "HEV_DISPATCH_CONFIG", "HEV_PEERS_STATE"}
	stopMeta.LaunchResolved = true
	_ = WriteJSON(filepath.Join(stopDir, "meta.json"), stopMeta)
	_ = os.WriteFile(filepath.Join(stopDir, "hold.round"), []byte("1"), 0600)
	stopCmd := startTestSupervisorProcess(t, "worker", "real-stopped-worker", stopDir, "boot-real-0")
	waitForCondition(t, "stopped worker live before stop", func() bool {
		return exists(filepath.Join(stopDir, "harness.live")) && processRecordLive(filepath.Join(stopDir, "harness.json"))
	})
	if _, err := Handle(Request{Action: "stop", Name: "real-stopped-worker"}); err != nil {
		t.Fatal(err)
	}
	_ = stopCmd.Wait()

	var currentWorkerCmd, currentOrchCmd *exec.Cmd
	var workerLaunches, orchLaunches int
	var unexpectedLaunches []string
	runLauncher = func(d, name string) error {
		if name != "real-move-repeater" {
			unexpectedLaunches = append(unexpectedLaunches, name)
		} else {
			workerLaunches++
		}
		_ = os.Remove(filepath.Join(d, "hold.round"))
		currentWorkerCmd = startTestSupervisorProcess(t, "worker", name, d, hostBootID())
		return nil
	}
	recoveryOrchestratorLauncher = func(name string) error {
		if name != "real-move-orch" {
			unexpectedLaunches = append(unexpectedLaunches, "o-"+name)
		} else {
			orchLaunches++
		}
		d := OrchestratorDir(name)
		_ = os.Remove(filepath.Join(d, "rounds", "hold.round"))
		currentOrchCmd = startTestSupervisorProcess(t, "orch", name, d, hostBootID())
		return nil
	}

	// Start initial supervisors on boot-real-0; wait for both to complete Round 1 and sleep.
	currentWorkerCmd = startTestSupervisorProcess(t, "worker", "real-move-repeater", repDir, "boot-real-0")
	currentOrchCmd = startTestSupervisorProcess(t, "orch", "real-move-orch", orchDir, "boot-real-0")

	waitForCondition(t, "boot-0 repeater round 1 asleep", func() bool {
		rec, ok := LoadRecoveryRecord(repDir)
		sched := loadSchedule(repDir)
		return ok && rec.Active != nil && rec.Active.Phase == "asleep" && sched.Rounds == 1
	})
	waitForCondition(t, "boot-0 orchestrator round 1 waiting", func() bool {
		rec, ok := LoadRecoveryRecord(orchDir)
		st, err := orchestratorState("real-move-orch")
		return err == nil && ok && rec.Active != nil && rec.Active.Phase == "waiting" && st.Rounds == 1 && st.State == "waiting"
	})
	origOrchStart := func() time.Time {
		st, _ := orchestratorState("real-move-orch")
		return st.Start
	}()

	// === MOVE 1 (boot-real-1): Hard power loss (SIGKILL) while both are asleep ===
	if err := syscall.Kill(currentWorkerCmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = currentWorkerCmd.Wait()
	if err := syscall.Kill(currentOrchCmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = currentOrchCmd.Wait()

	setBoot("boot-real-1")
	setNow(baseNow.Add(10 * time.Minute))
	rep1, err := SweepRecovery(context.Background())
	if err != nil || rep1.Recovered != 2 || workerLaunches != 1 || orchLaunches != 1 || len(unexpectedLaunches) != 0 {
		t.Fatalf("move 1 expected 2 recoveries, got err=%v rep=%+v w=%d o=%d unexp=%v",
			err, rep1, workerLaunches, orchLaunches, unexpectedLaunches)
	}
	waitForCondition(t, "move 1 supervisors back asleep", func() bool {
		wRec, wok := LoadRecoveryRecord(repDir)
		oRec, ook := LoadRecoveryRecord(orchDir)
		return wok && wRec.Active != nil && wRec.Active.BootID == "boot-real-1" && wRec.Active.Phase == "asleep" &&
			ook && oRec.Active != nil && oRec.Active.BootID == "boot-real-1" && oRec.Active.Phase == "waiting"
	})
	// Extra sweep on boot-real-1 while live must launch 0 duplicates.
	setNow(baseNow.Add(11 * time.Minute))
	if extra1, err := SweepRecovery(context.Background()); err != nil || extra1.Recovered != 0 || workerLaunches != 1 || orchLaunches != 1 {
		t.Fatalf("move 1 extra sweep duplicated live supervisors: err=%v rep=%+v", err, extra1)
	}

	// === MOVE 2 (boot-real-2): Advance both into active Round 2 and interrupt MID-ROUND ===
	_ = os.WriteFile(filepath.Join(repDir, "hold.round"), []byte("1"), 0600)
	_ = os.WriteFile(filepath.Join(orchDir, "rounds", "hold.round"), []byte("1"), 0600)

	// Trigger Round 2 on repeater by setting Every=50ms briefly; restore Every=30m once Round 2 harness is live.
	var curM Meta
	_ = readJSON(filepath.Join(repDir, "meta.json"), &curM)
	curM.Every = "50ms"
	_ = WriteJSON(filepath.Join(repDir, "meta.json"), curM)

	// Write unconsumed inbox.md note so idle="skip" runs Round 2 AND proves unconsumed inbox.md survives mid-round Move 2!
	_ = os.WriteFile(filepath.Join(orchDir, "inbox.md"), []byte("Move 2 active round check\n"), 0600)
	if err := OrchestratorControl("real-move-orch", "wake", ""); err != nil {
		t.Fatal(err)
	}

	waitForCondition(t, "repeater mid-round 2 harness live", func() bool {
		return exists(filepath.Join(repDir, "harness.live")) && processRecordLive(filepath.Join(repDir, "harness.json"))
	})
	_ = readJSON(filepath.Join(repDir, "meta.json"), &curM)
	curM.Every = "30m"
	_ = WriteJSON(filepath.Join(repDir, "meta.json"), curM)

	waitForCondition(t, "orchestrator mid-round 2 harness live", func() bool {
		st, err := orchestratorState("real-move-orch")
		return err == nil && st.State == "running" && exists(filepath.Join(orchDir, "rounds", "harness.live")) && processRecordLive(filepath.Join(orchDir, "harness.json"))
	})

	// Capture orphaned worker harness PID, SIGKILL worker supervisor (leaving orphan alive!), and SIGTERM orchestrator supervisor.
	rawOrphanPID, err := os.ReadFile(filepath.Join(repDir, "current.pid"))
	if err != nil {
		t.Fatal(err)
	}
	orphanPID, _ := strconv.Atoi(strings.TrimSpace(string(rawOrphanPID)))
	t.Cleanup(func() { _ = syscall.Kill(-orphanPID, syscall.SIGKILL) })

	if err := syscall.Kill(currentWorkerCmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = currentWorkerCmd.Wait()
	if !processRecordLive(filepath.Join(repDir, "harness.json")) {
		t.Fatal("expected worker harness to remain orphaned and live after supervisor SIGKILL on move 2")
	}

	if err := currentOrchCmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = currentOrchCmd.Wait()

	setBoot("boot-real-2")
	setNow(baseNow.Add(25 * time.Minute))
	rep2, err := SweepRecovery(context.Background())
	if err != nil || rep2.Recovered != 2 || workerLaunches != 2 || orchLaunches != 2 {
		t.Fatalf("move 2 expected 2 mid-round recoveries, got err=%v rep=%+v w=%d o=%d",
			err, rep2, workerLaunches, orchLaunches)
	}

	// Wait for both recovered supervisors to finish their resumed round and return to sleep.
	waitForCondition(t, "move 2 repeater resumed round complete and asleep", func() bool {
		wRec, ok := LoadRecoveryRecord(repDir)
		sched := loadSchedule(repDir)
		return ok && wRec.Active != nil && wRec.Active.BootID == "boot-real-2" && wRec.Active.Phase == "asleep" && sched.Rounds >= 2
	})
	waitForCondition(t, "move 2 orchestrator resumed round complete and waiting", func() bool {
		oRec, ok := LoadRecoveryRecord(orchDir)
		st, err := orchestratorState("real-move-orch")
		return err == nil && ok && oRec.Active != nil && oRec.Active.BootID == "boot-real-2" && oRec.Active.Phase == "waiting" && st.Rounds >= 3
	})
	// Extra sweep on boot-real-2 while live launches 0.
	setNow(baseNow.Add(26 * time.Minute))
	if extra2, err := SweepRecovery(context.Background()); err != nil || extra2.Recovered != 0 || workerLaunches != 2 || orchLaunches != 2 {
		t.Fatalf("move 2 extra sweep duplicated live supervisors: err=%v rep=%+v", err, extra2)
	}

	// === MOVE 3 (boot-real-3): Orderly OS shutdown (SIGTERM without stop file) while asleep ===
	if err := currentWorkerCmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = currentWorkerCmd.Wait()
	if err := currentOrchCmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = currentOrchCmd.Wait()

	setBoot("boot-real-3")
	setNow(baseNow.Add(40 * time.Minute))
	rep3, err := SweepRecovery(context.Background())
	if err != nil || rep3.Recovered != 2 || workerLaunches != 3 || orchLaunches != 3 {
		t.Fatalf("move 3 expected 2 recoveries (attempt 3/3), got err=%v rep=%+v w=%d o=%d",
			err, rep3, workerLaunches, orchLaunches)
	}
	waitForCondition(t, "move 3 supervisors enrolled live on boot-real-3", func() bool {
		wRec, wok := LoadRecoveryRecord(repDir)
		oRec, ook := LoadRecoveryRecord(orchDir)
		return wok && wRec.Active != nil && wRec.Active.BootID == "boot-real-3" && wRec.Attempts == 3 &&
			ook && oRec.Active != nil && oRec.Active.BootID == "boot-real-3" && oRec.Attempts == 3
	})
	setNow(baseNow.Add(41 * time.Minute))
	if extra3, err := SweepRecovery(context.Background()); err != nil || extra3.Recovered != 0 || workerLaunches != 3 || orchLaunches != 3 {
		t.Fatalf("move 3 extra sweep duplicated live supervisors: err=%v rep=%+v", err, extra3)
	}

	// === MOVE 4 (boot-real-4): 4th interruption hits max_attempts=3 -> exhausted -> operator enable --reset ===
	if err := syscall.Kill(currentWorkerCmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = currentWorkerCmd.Wait()
	if err := syscall.Kill(currentOrchCmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = currentOrchCmd.Wait()

	// Also add an exhausted worker whose attempt metadata is replaced after exhaustion (must be refused even after --reset).
	replacedDir := createInterruptedWorkerFixture(t, "real-replaced-worker", origStart, false)
	_, _ = updateRecoveryRecord(replacedDir, func(rec *RecoveryRecord, _ bool) bool {
		rec.Attempts, rec.Status = 3, "exhausted"
		rec.Bound = &RecoveryEvidence{
			Source: "active", InterruptionKey: "real-replaced-key", MetaStart: origStart, AttemptStart: origStart,
			SpanID: "1111111111111111", LeaseBootID: "boot-real-0", LeasePID: 424240, LeaseCreated: testDeadBootToken(),
			SupervisorPresent: true, SupervisorPID: 424240, SupervisorCreated: testDeadBootToken(),
		}
		return true
	})
	var repNegM Meta
	_ = readJSON(filepath.Join(replacedDir, "meta.json"), &repNegM)
	repNegM.Start = baseNow.Add(50 * time.Minute)
	repNegM.SpanID = "deadbeefcafef00d"
	_ = WriteJSON(filepath.Join(replacedDir, "meta.json"), repNegM)

	setBoot("boot-real-4")
	setNow(baseNow.Add(55 * time.Minute))

	// Sweep 1 on boot-real-4 exhausts both real items at 3/3 with 0 launches and preserves bound evidence.
	rep4Ex, err := SweepRecovery(context.Background())
	if err != nil || rep4Ex.Recovered != 0 || rep4Ex.Exhausted != 2 || workerLaunches != 3 || orchLaunches != 3 {
		t.Fatalf("move 4 sweep 1 expected 2 exhausted and 0 launches, got err=%v rep=%+v", err, rep4Ex)
	}
	// Sweep 2 while exhausted preserves bound evidence and launches 0.
	setNow(baseNow.Add(56 * time.Minute))
	rep4Ex2, err := SweepRecovery(context.Background())
	if err != nil || rep4Ex2.Recovered != 0 || rep4Ex2.Exhausted != 0 || workerLaunches != 3 || orchLaunches != 3 {
		t.Fatalf("move 4 sweep 2 while exhausted unexpected report: err=%v rep=%+v", err, rep4Ex2)
	}
	for _, d := range []string{repDir, orchDir} {
		rec, ok := LoadRecoveryRecord(d)
		if !ok || rec.Status != "exhausted" || rec.Attempts != 3 || rec.Active == nil || rec.Bound == nil {
			t.Fatalf("exhausted item %s did not preserve active+bound evidence across sweeps: ok=%v rec=%+v",
				filepath.Base(d), ok, rec)
		}
	}

	// Operator runs explicit reset (`hev dispatch recover enable <name> --reset`) on genuine AND terminal/replaced controls.
	for _, target := range []string{"real-move-repeater", "o-real-move-orch", "real-stopped-worker", "real-replaced-worker"} {
		if _, err := ControlItemRecovery(target, false, true, ""); err != nil {
			t.Fatal(err)
		}
	}

	// Allow both genuine items to run a final round after Move 4 recovery and complete cleanly via until/goal-met!
	_ = os.WriteFile(filepath.Join(repDir, "allow.until"), []byte("1"), 0600)
	_ = readJSON(filepath.Join(repDir, "meta.json"), &curM)
	curM.Every = "50ms"
	_ = WriteJSON(filepath.Join(repDir, "meta.json"), curM)
	_ = os.WriteFile(filepath.Join(orchDir, "rounds", "allow.goal"), []byte("1"), 0600)
	_ = os.WriteFile(filepath.Join(orchDir, "inbox.md"), []byte("Move 4 final completion check\n"), 0600)
	_ = os.WriteFile(filepath.Join(orchDir, "wake"), []byte("final"), 0600)

	setNow(baseNow.Add(58 * time.Minute))
	rep4Resume, err := SweepRecovery(context.Background())
	if err != nil || rep4Resume.Recovered != 2 || workerLaunches != 4 || orchLaunches != 4 || len(unexpectedLaunches) != 0 {
		t.Fatalf("move 4 post-reset sweep expected ONLY repeater & orch (4th launch each), got err=%v rep=%+v w=%d o=%d unexp=%v",
			err, rep4Resume, workerLaunches, orchLaunches, unexpectedLaunches)
	}

	// Wait for both real subprocesses to execute their final round and finish cleanly!
	waitForCondition(t, "repeater finished cleanly via until-met", func() bool {
		sched := loadSchedule(repDir)
		return !supervisorLive(repDir) && sched.Reason == "until" && !sched.End.IsZero()
	})
	waitForCondition(t, "orchestrator finished cleanly via goal-met", func() bool {
		st, err := orchestratorState("real-move-orch")
		return err == nil && !supervisorLive(orchDir) && st.State == "complete"
	})

	// Verify preserved identity, original Start/max_lifetime, and accumulated uncommitted progress across all 4 moves!
	var finalMeta Meta
	_ = readJSON(filepath.Join(repDir, "meta.json"), &finalMeta)
	finalSched := loadSchedule(repDir)
	if !finalMeta.Start.Equal(origStart) || !finalSched.Start.Equal(origStart) || finalMeta.MaxLifetime != "4h" || finalSched.Rounds < 3 {
		t.Fatalf("repeater Start/MaxLifetime/Rounds not preserved across 4 moves: meta=%+v sched=%+v", finalMeta, finalSched)
	}
	progBytes, err := os.ReadFile(filepath.Join(repDir, "wt", "move-progress.txt"))
	if err != nil || !strings.HasPrefix(string(progBytes), "init\nworker-round\n") || strings.Count(string(progBytes), "worker-round\n") < 3 {
		t.Fatalf("repeater uncommitted worktree progress not preserved across 4 moves: err=%v content=%q", err, string(progBytes))
	}
	finalSt, _ := orchestratorState("real-move-orch")
	if !finalSt.Start.Equal(origOrchStart) || finalSt.Rounds < 3 {
		t.Fatalf("orchestrator Start/Rounds not preserved across 4 moves: %+v (want Start=%v)", finalSt, origOrchStart)
	}

	// Even after another reboot (boot-real-5) and operator enable --reset on completed items -> ZERO launches!
	setBoot("boot-real-5")
	setNow(baseNow.Add(70 * time.Minute))
	_, _ = ControlItemRecovery("real-move-repeater", false, true, "")
	_, _ = ControlItemRecovery("o-real-move-orch", false, true, "")
	if rep5, err := SweepRecovery(context.Background()); err != nil || rep5.Recovered != 0 || workerLaunches != 4 || orchLaunches != 4 {
		t.Fatalf("completed work revived on boot-real-5 after reset: err=%v rep=%+v", err, rep5)
	}
}

func TestSubprocessAmbiguousLeaseLivenessUnexplainedLiveHarnessAndFailedStartupRefused(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 24\n")
	bin := t.TempDir()
	installFakeCodexAndGH(t, bin, "#!/bin/sh\nexit 2\n")

	start := time.Date(2026, 12, 14, 6, 0, 0, 0, time.UTC)
	tReboot := start.Add(3 * time.Minute)
	setBoot("boot-rev9-unix-1")
	setNow(start)

	// 1. Ambiguous kernel lease liveness (PID 1 real creation token when non-root) with supervisor.json DELETED.
	hasAmbigPID1 := false
	var pid1Token string
	if os.Geteuid() != 0 {
		probe := filepath.Join(t.TempDir(), "pid1-lease.json")
		if writeProcessRecord(probe, 1) == nil && !processRecordLive(probe) && processRecordMayBeLive(probe) {
			_, _, tok := inspectProcessRecord(probe)
			if validProcessCreatedToken(tok) && inspectProcessIdentity(1, tok) == processRecordAmbiguous {
				hasAmbigPID1 = true
				pid1Token = tok
			}
		}
	}
	var ambigDirs []string
	if hasAmbigPID1 {
		// Same-boot ambiguous kernel lease liveness (BootID == "boot-rev9-unix-2" at sweep time) with supervisor.json deleted.
		ambigActW := createInterruptedWorkerFixture(t, "neg-ambig-lease-act-w", start, true)
		_ = os.Remove(filepath.Join(ambigActW, "supervisor.json"))
		_ = saveRecoveryRecord(ambigActW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-ambig-lease-act-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-rev9-unix-2", PID: 1, Created: pid1Token,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		ambigEndW := createInterruptedWorkerFixture(t, "neg-ambig-lease-end-w", start, true)
		_ = os.Remove(filepath.Join(ambigEndW, "supervisor.json"))
		_ = WriteJSON(filepath.Join(ambigEndW, "result.json"), Result{
			Start: start, End: start.Add(time.Minute), ExitCode: 143, Branch: "d/neg-ambig-lease-end-w",
			TraceID: "0123456789abcdef0123456789abcdef", SpanID: "1111111111111111",
		})
		_ = saveRecoveryRecord(ambigEndW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "neg-ambig-lease-end-w", Status: "active", FirstSeenAt: start,
			LastEnded: &RecoveryLease{
				BootID: "boot-rev9-unix-2", PID: 1, Created: pid1Token,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running",
				ChildSignaled: true, Signal: "terminated", UpdatedAt: start.Add(time.Minute),
			},
		})

		ambigActO := createInterruptedOrchestratorFixture(t, "neg-ambig-lease-act-o", start, 73001)
		_ = os.Remove(filepath.Join(ambigActO, "supervisor.json"))
		_ = saveRecoveryRecord(ambigActO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "neg-ambig-lease-act-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-rev9-unix-2", PID: 1, Created: pid1Token,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})
		ambigEndO := createInterruptedOrchestratorFixture(t, "neg-ambig-lease-end-o", start, 73002)
		_ = os.Remove(filepath.Join(ambigEndO, "supervisor.json"))
		_ = saveRecoveryRecord(ambigEndO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "neg-ambig-lease-end-o", Status: "active", FirstSeenAt: start,
			LastEnded: &RecoveryLease{
				BootID: "boot-rev9-unix-2", PID: 1, Created: pid1Token,
				AttemptStart: start, Phase: "running", Round: 1,
				ChildSignaled: true, Signal: "terminated", UpdatedAt: start.Add(time.Minute),
			},
		})
		ambigDirs = []string{ambigActW, ambigEndW, ambigActO, ambigEndO}
	}

	// 2. Unexplained live harness.json cases (must NOT launch and must NOT kill the unexplained live harness!).
	var unexplainedCmds []trackedSleeper

	// (a) Worker & orchestrator with dead rec.Active, DELETED supervisor.json, and live harness.json.
	unexpNoSupW := createInterruptedWorkerFixture(t, "neg-unexp-nosup-w", start, false)
	_ = os.Remove(filepath.Join(unexpNoSupW, "supervisor.json"))
	unexplainedCmds = append(unexplainedCmds, spawnDetachedSleeper(t, filepath.Join(unexpNoSupW, "harness.json")))

	unexpNoSupO := createInterruptedOrchestratorFixture(t, "neg-unexp-nosup-o", start, 73101)
	_ = os.Remove(filepath.Join(unexpNoSupO, "supervisor.json"))
	unexplainedCmds = append(unexplainedCmds, spawnDetachedSleeper(t, filepath.Join(unexpNoSupO, "harness.json")))

	// (b) Asleep repeating worker & waiting orchestrator with dead matching supervisor.json + unexpected live harness.json.
	unexpAsleepW := createInterruptedWorkerFixture(t, "neg-unexp-asleep-w", start, false)
	var asleepM Meta
	_ = readJSON(filepath.Join(unexpAsleepW, "meta.json"), &asleepM)
	asleepM.Every, asleepM.MaxLifetime = "30m", "4h"
	_ = WriteJSON(filepath.Join(unexpAsleepW, "meta.json"), asleepM)
	_ = WriteJSON(filepath.Join(unexpAsleepW, "schedule.json"), Schedule{
		Start: start, Rounds: 1, Last: start, Completed: start.Add(10 * time.Second), Next: start.Add(30 * time.Minute),
	})
	writeDeadSupervisorRecord(t, unexpAsleepW, 73102)
	_ = saveRecoveryRecord(unexpAsleepW, &RecoveryRecord{
		Version: 1, Kind: "run", Name: "neg-unexp-asleep-w", Status: "active", FirstSeenAt: start,
		Active: &RecoveryLease{
			BootID: "boot-rev9-unix-1", PID: 73102, Created: testDeadBootToken(),
			AttemptStart: start, SpanID: asleepM.SpanID, Phase: "asleep", Round: 1, UpdatedAt: start,
		},
	})
	unexplainedCmds = append(unexplainedCmds, spawnDetachedSleeper(t, filepath.Join(unexpAsleepW, "harness.json")))

	unexpWaitO := createInterruptedOrchestratorFixture(t, "neg-unexp-wait-o", start, 73103)
	waitSt, _ := orchestratorState("neg-unexp-wait-o")
	waitSt.Start, waitSt.Rounds, waitSt.State = start, 1, "waiting"
	_ = WriteJSON(filepath.Join(unexpWaitO, "state.json"), waitSt)
	_ = saveRecoveryRecord(unexpWaitO, &RecoveryRecord{
		Version: 1, Kind: "orch", Name: "neg-unexp-wait-o", Status: "active", FirstSeenAt: start,
		Active: &RecoveryLease{
			BootID: "boot-rev9-unix-1", PID: 73103, Created: testDeadBootToken(),
			AttemptStart: start, Phase: "waiting", Round: 1, UpdatedAt: start,
		},
	})
	unexplainedCmds = append(unexplainedCmds, spawnDetachedSleeper(t, filepath.Join(unexpWaitO, "harness.json")))

	// (c) Cross-boot LastEnded child-signal worker & orchestrator with unexpected live harness.json.
	unexpChildW := createInterruptedWorkerFixture(t, "neg-unexp-child-w", start, true)
	writeDeadSupervisorRecord(t, unexpChildW, 73104)
	_ = WriteJSON(filepath.Join(unexpChildW, "result.json"), Result{
		Start: start, End: start.Add(time.Minute), ExitCode: 143, Branch: "d/neg-unexp-child-w",
		TraceID: "0123456789abcdef0123456789abcdef", SpanID: "1111111111111111",
	})
	_ = saveRecoveryRecord(unexpChildW, &RecoveryRecord{
		Version: 1, Kind: "run", Name: "neg-unexp-child-w", Status: "active", FirstSeenAt: start,
		LastEnded: &RecoveryLease{
			BootID: "boot-rev9-unix-1", PID: 73104, Created: testDeadBootToken(),
			AttemptStart: start, SpanID: "1111111111111111", Phase: "running",
			ChildSignaled: true, Signal: "terminated", UpdatedAt: start.Add(time.Minute),
		},
	})
	unexplainedCmds = append(unexplainedCmds, spawnDetachedSleeper(t, filepath.Join(unexpChildW, "harness.json")))

	unexpChildO := createInterruptedOrchestratorFixture(t, "neg-unexp-child-o", start, 73105)
	_ = saveRecoveryRecord(unexpChildO, &RecoveryRecord{
		Version: 1, Kind: "orch", Name: "neg-unexp-child-o", Status: "active", FirstSeenAt: start,
		LastEnded: &RecoveryLease{
			BootID: "boot-rev9-unix-1", PID: 73105, Created: testDeadBootToken(),
			AttemptStart: start, Phase: "running", Round: 1,
			ChildSignaled: true, Signal: "terminated", UpdatedAt: start.Add(time.Minute),
		},
	})
	unexplainedCmds = append(unexplainedCmds, spawnDetachedSleeper(t, filepath.Join(unexpChildO, "harness.json")))

	// 3. Real subprocess failed startup (non-interrupted exit 2): Supervise retires rec.Active before unlinking supervisor.json.
	failStartupW := createInterruptedWorkerFixture(t, "neg-failed-startup-w", start, true)
	_ = os.Remove(filepath.Join(failStartupW, "supervisor.json"))
	_ = os.Remove(filepath.Join(failStartupW, "result.json"))
	var failM Meta
	_ = readJSON(filepath.Join(failStartupW, "meta.json"), &failM)
	failM.LaunchEnv = []string{"PATH", "HOME", "HEV_DISPATCH_CONFIG"}
	failM.LaunchResolved = true
	_ = WriteJSON(filepath.Join(failStartupW, "meta.json"), failM)
	failCmd := startTestSupervisorProcess(t, "worker", "neg-failed-startup-w", failStartupW, "boot-rev9-unix-1")
	_ = failCmd.Wait()
	if rec, ok := LoadRecoveryRecord(failStartupW); ok && (rec.Active != nil || rec.LastEnded != nil || rec.PendingLaunch != nil) {
		t.Fatalf("failed startup supervisor left active/ended/pending lease behind: %+v", rec)
	}

	// 4. Positive controls: mid-round worker & orchestrator with dead matching supervisor.json, dead rec.Active, and explained orphaned live harness.json.
	posOrphanW := createInterruptedWorkerFixture(t, "pos-explained-orphan-w", start, false)
	posWOrphanCmd := spawnDetachedSleeper(t, filepath.Join(posOrphanW, "harness.json"))

	posOrphanO := createInterruptedOrchestratorFixture(t, "pos-explained-orphan-o", start, 73201)
	posOOrphanCmd := spawnDetachedSleeper(t, filepath.Join(posOrphanO, "harness.json"))

	setBoot("boot-rev9-unix-2")
	setNow(tReboot)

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
		strings.Join(workerLaunches, ",") != "pos-explained-orphan-w" ||
		strings.Join(orchLaunches, ",") != "pos-explained-orphan-o" {
		t.Fatalf("expected ONLY explained mid-round orphan controls to recover, got rep=%+v workers=%v orchs=%v",
			rep, workerLaunches, orchLaunches)
	}

	// Explained orphaned harnesses were reaped, whereas EVERY unexplained live harness remained alive and untouched!
	select {
	case <-posWOrphanCmd.done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for explained worker orphan exit confirmation")
	}
	select {
	case <-posOOrphanCmd.done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for explained orchestrator orphan exit confirmation")
	}
	if exists(filepath.Join(posOrphanW, "harness.json")) || exists(filepath.Join(posOrphanO, "harness.json")) {
		t.Fatal("explained orphaned harness.json was not cleaned up after reaping")
	}
	for i, ts := range unexplainedCmds {
		select {
		case <-ts.done:
			t.Fatalf("unexplained live harness #%d (pid %d) exited unexpectedly", i, ts.cmd.Process.Pid)
		default:
		}
		if err := syscall.Kill(ts.cmd.Process.Pid, 0); err != nil {
			t.Fatalf("unexplained live harness #%d (pid %d) was improperly killed: %v", i, ts.cmd.Process.Pid, err)
		}
	}
	for _, d := range ambigDirs {
		rec, ok := LoadRecoveryRecord(d)
		if !ok || (rec.Active == nil && rec.LastEnded == nil) {
			t.Fatalf("ambiguous lease record in %s was clobbered on disk: %+v", filepath.Base(d), rec)
		}
	}

	// Second sweep launches nothing.
	setNow(tReboot.Add(time.Minute))
	if rep2, err := SweepRecovery(context.Background()); err != nil || rep2.Recovered != 0 || len(workerLaunches) != 1 || len(orchLaunches) != 1 {
		t.Fatalf("second sweep duplicated or revived refused items: err=%v rep=%+v w=%v o=%v", err, rep2, workerLaunches, orchLaunches)
	}
}

func TestSubprocessOrphanReapWaitDefersWithoutPrematureRetryAndRecoversAfterObservedExit(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 8\n")
	savedReapWait := orphanHarnessReapWait
	orphanHarnessReapWait = 60 * time.Millisecond
	t.Cleanup(func() { orphanHarnessReapWait = savedReapWait })

	start := time.Date(2026, 12, 14, 6, 30, 0, 0, time.UTC)
	tReboot := start.Add(2 * time.Minute)
	setBoot("boot-reapwait-1")
	setNow(start)

	// Start a separate group leader so the child placed into its group is not its
	// own pgid leader: stopHarness(-pid, SIGKILL) returns ESRCH without harming
	// the test process, keeping the child genuinely live/unreaped across Sweep 1
	// until we explicitly terminate and Wait() it before Sweep 2.
	spawnUnreapedMember := func(t *testing.T, recordPath string) (killAndReap func()) {
		t.Helper()
		leader := exec.Command("sh", "-c", "exec sleep 60")
		leader.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := leader.Start(); err != nil {
			t.Fatal(err)
		}
		member := exec.Command("sh", "-c", "exec sleep 60")
		member.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: leader.Process.Pid}
		if err := member.Start(); err != nil {
			_ = syscall.Kill(-leader.Process.Pid, syscall.SIGKILL)
			_ = leader.Wait()
			t.Fatal(err)
		}
		if err := writeProcessRecord(recordPath, member.Process.Pid); err != nil {
			_ = syscall.Kill(-leader.Process.Pid, syscall.SIGKILL)
			_ = member.Wait()
			_ = leader.Wait()
			t.Fatal(err)
		}
		reaped := false
		cleanup := func() {
			if reaped {
				return
			}
			reaped = true
			_ = syscall.Kill(-leader.Process.Pid, syscall.SIGKILL)
			_ = member.Process.Kill()
			_ = leader.Process.Kill()
			_ = member.Wait()
			_ = leader.Wait()
		}
		t.Cleanup(cleanup)
		return cleanup
	}

	wDir := createInterruptedWorkerFixture(t, "eventual-orphan-w", start, false)
	reapW := spawnUnreapedMember(t, filepath.Join(wDir, "harness.json"))

	oDir := createInterruptedOrchestratorFixture(t, "eventual-orphan-o", start, 74201)
	reapO := spawnUnreapedMember(t, filepath.Join(oDir, "harness.json"))

	setBoot("boot-reapwait-2")
	setNow(tReboot)

	var workerLaunches, orchLaunches []string
	runLauncher = func(d, name string) error {
		workerLaunches = append(workerLaunches, name)
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}
	recoveryOrchestratorLauncher = func(name string) error {
		orchLaunches = append(orchLaunches, name)
		return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
	}

	// Sweep 1: harness processes have not exited/reaped within orphanHarnessReapWait ->
	// MUST defer with bound evidence preserved and ZERO premature launches!
	rep1, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep1.Recovered != 0 || rep1.Deferred != 2 || len(workerLaunches) != 0 || len(orchLaunches) != 0 {
		t.Fatalf("sweep 1 must defer without premature launch while orphan harness is still unreaped: rep=%+v w=%v o=%v",
			rep1, workerLaunches, orchLaunches)
	}
	for _, d := range []string{wDir, oDir} {
		rec, ok := LoadRecoveryRecord(d)
		if !ok || rec.Status != "deferred" || rec.Bound == nil || rec.Attempts != 0 {
			t.Fatalf("sweep 1 did not persist bound deferred state without consuming attempt in %s: %+v", filepath.Base(d), rec)
		}
	}

	// Terminate and Wait() both lingering children so kernel exit/reap is observable.
	reapW()
	reapO()

	// Sweep 2: observes exit/reap, removes harness.json, and eventually recovers both items once!
	setNow(tReboot.Add(10 * time.Second))
	rep2, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep2.Recovered != 2 ||
		strings.Join(workerLaunches, ",") != "eventual-orphan-w" ||
		strings.Join(orchLaunches, ",") != "eventual-orphan-o" {
		t.Fatalf("sweep 2 after observed exit/reap expected both items to recover once, got rep=%+v w=%v o=%v",
			rep2, workerLaunches, orchLaunches)
	}
	if exists(filepath.Join(wDir, "harness.json")) || exists(filepath.Join(oDir, "harness.json")) {
		t.Fatal("harness.json remained after observed exit/reap recovery")
	}

	// Sweep 3: zero duplicate launches.
	setNow(tReboot.Add(time.Minute))
	if rep3, err := SweepRecovery(context.Background()); err != nil || rep3.Recovered != 0 || len(workerLaunches) != 1 || len(orchLaunches) != 1 {
		t.Fatalf("sweep 3 duplicated launch: err=%v rep=%+v w=%v o=%v", err, rep3, workerLaunches, orchLaunches)
	}
}

func TestSubprocessQueueDiedRecoveryChainSafetyAcrossOpenHeldDisabled(t *testing.T) {
	for _, reverseOrder := range []bool{false, true} {
		orderName := "recovery_queue_died_recovery"
		if reverseOrder {
			orderName = "queue_died_recovery_recovery"
		}
		for _, mode := range []string{"open", "held", "disabled"} {
			t.Run(orderName+"_"+mode, func(t *testing.T) {
				setNow, setBoot := setupRecoveryEnv(t, "cap = 32\n")
				setBoot("boot-qchain-1")
				start := time.Date(2026, 12, 14, 13, 45, 0, 0, time.UTC)
				tReboot := start.Add(2 * time.Minute)
				setNow(start)

				// Check whether PID 1 provides a live-ambiguous EPERM process record on this Unix host.
				hasAmbigPID1 := false
				if os.Geteuid() != 0 {
					probe := filepath.Join(t.TempDir(), "pid1-probe.json")
					if writeProcessRecord(probe, 1) == nil && !processRecordLive(probe) && processRecordMayBeLive(probe) &&
						processRecordUnknownOrMalformed(probe) {
						hasAmbigPID1 = true
					}
				}

				// Build orchestrator fixtures first (before spawning any harness.json sleeper).
				truncO := createInterruptedOrchestratorFixture(t, "qc-trunc-o", start, 81001)
				_ = os.Remove(filepath.Join(truncO, "supervisor.json"))

				malTokO := createInterruptedOrchestratorFixture(t, "qc-maltok-o", start, 81002)
				_ = os.Remove(filepath.Join(malTokO, "supervisor.json"))

				var ambigO string
				if hasAmbigPID1 {
					ambigO = createInterruptedOrchestratorFixture(t, "qc-ambig-o", start, 81003)
					_ = os.Remove(filepath.Join(ambigO, "supervisor.json"))
				}

				unexpNoSupO := createInterruptedOrchestratorFixture(t, "qc-unexp-nosup-o", start, 81004)
				_ = os.Remove(filepath.Join(unexpNoSupO, "supervisor.json"))

				unexpWaitO := createInterruptedOrchestratorFixture(t, "qc-unexp-wait-o", start, 81005)
				waitSt, _ := orchestratorState("qc-unexp-wait-o")
				waitSt.Start, waitSt.Rounds, waitSt.State = start, 1, "waiting"
				_ = WriteJSON(filepath.Join(unexpWaitO, "state.json"), waitSt)
				_ = saveRecoveryRecord(unexpWaitO, &RecoveryRecord{
					Version: 1, Kind: "orch", Name: "qc-unexp-wait-o", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-qchain-1", PID: 81005, Created: testDeadBootToken(),
						AttemptStart: start, Phase: "waiting", Round: 1, UpdatedAt: start,
					},
				})

				explainedOrphanO := createInterruptedOrchestratorFixture(t, "qc-exp-orphan-o", start, 81006)

				// Build worker fixtures:
				truncW := createInterruptedWorkerFixture(t, "qc-trunc-w", start, false)
				_ = os.Remove(filepath.Join(truncW, "supervisor.json"))

				malTokW := createInterruptedWorkerFixture(t, "qc-maltok-w", start, false)
				_ = os.Remove(filepath.Join(malTokW, "supervisor.json"))

				var ambigW string
				if hasAmbigPID1 {
					ambigW = createInterruptedWorkerFixture(t, "qc-ambig-w", start, false)
					_ = os.Remove(filepath.Join(ambigW, "supervisor.json"))
				}

				unexpNoSupW := createInterruptedWorkerFixture(t, "qc-unexp-nosup-w", start, false)
				_ = os.Remove(filepath.Join(unexpNoSupW, "supervisor.json"))

				unexpAsleepW := createInterruptedWorkerFixture(t, "qc-unexp-asleep-w", start, false)
				var asleepM Meta
				_ = readJSON(filepath.Join(unexpAsleepW, "meta.json"), &asleepM)
				asleepM.Every, asleepM.MaxLifetime = "30m", "4h"
				_ = WriteJSON(filepath.Join(unexpAsleepW, "meta.json"), asleepM)
				_ = WriteJSON(filepath.Join(unexpAsleepW, "schedule.json"), Schedule{
					Start: start, Rounds: 1, Last: start, Completed: start.Add(10 * time.Second), Next: start.Add(30 * time.Minute),
				})
				writeDeadSupervisorRecord(t, unexpAsleepW, 81007)
				_ = saveRecoveryRecord(unexpAsleepW, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "qc-unexp-asleep-w", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-qchain-1", PID: 81007, Created: testDeadBootToken(),
						AttemptStart: start, SpanID: asleepM.SpanID, Phase: "asleep", Round: 1, UpdatedAt: start,
					},
				})

				explainedOrphanW := createInterruptedWorkerFixture(t, "qc-exp-orphan-w", start, false)

				// Normal legacy (no recovery.json) cases:
				// (a) Legacy directory with live orphaned harness.json and dead supervisor.json -> SweepQueue MUST reap & unlink!
				legacyOrphanDir := filepath.Join(Root(), "qc-legacy-orphan")
				if err := os.MkdirAll(legacyOrphanDir, 0o700); err != nil {
					t.Fatal(err)
				}
				writeDeadSupervisorRecord(t, legacyOrphanDir, 81008)

				// (b) Legacy directory with stale PID-reused harness.json (valid mismatching token on live private group) ->
				// SweepQueue MUST unlink harness.json WITHOUT killing the unrelated live process group!
				legacyReuseDir := filepath.Join(Root(), "qc-legacy-reuse")
				if err := os.MkdirAll(legacyReuseDir, 0o700); err != nil {
					t.Fatal(err)
				}

				// Spawn private live sleeper process groups with concurrent Wait() tracking:
				var mustStayAlive []trackedSleeper
				var protectedHarnessDirs []string

				// 1. Truncated JSON harness.json
				_ = os.WriteFile(filepath.Join(truncW, "harness.json"), []byte("{"), 0o600)
				_ = os.WriteFile(filepath.Join(truncO, "harness.json"), []byte("{"), 0o600)
				protectedHarnessDirs = append(protectedHarnessDirs, truncW, truncO)

				// 2. Live private process group with malformed token in harness.json ("!" and "stale-identity")
				malSleeperW := spawnDetachedSleeper(t, filepath.Join(t.TempDir(), "mal-w.json"))
				_ = os.WriteFile(filepath.Join(malTokW, "harness.json"), []byte(`{"pid":`+itoaTest(malSleeperW.cmd.Process.Pid)+`,"created":"!"}`+"\n"), 0o600)
				malSleeperO := spawnDetachedSleeper(t, filepath.Join(t.TempDir(), "mal-o.json"))
				_ = os.WriteFile(filepath.Join(malTokO, "harness.json"), []byte(`{"pid":`+itoaTest(malSleeperO.cmd.Process.Pid)+`,"created":"stale-identity"}`+"\n"), 0o600)
				mustStayAlive = append(mustStayAlive, malSleeperW, malSleeperO)
				protectedHarnessDirs = append(protectedHarnessDirs, malTokW, malTokO)

				// 3. Ambiguous PID 1 harness.json
				if hasAmbigPID1 {
					if err := writeProcessRecord(filepath.Join(ambigW, "harness.json"), 1); err != nil {
						t.Fatal(err)
					}
					if err := writeProcessRecord(filepath.Join(ambigO, "harness.json"), 1); err != nil {
						t.Fatal(err)
					}
					protectedHarnessDirs = append(protectedHarnessDirs, ambigW, ambigO)
				}

				// 4. Unexplained live harness.json private process groups
				for _, unexpDir := range []string{unexpNoSupW, unexpNoSupO, unexpAsleepW, unexpWaitO} {
					mustStayAlive = append(mustStayAlive, spawnDetachedSleeper(t, filepath.Join(unexpDir, "harness.json")))
					protectedHarnessDirs = append(protectedHarnessDirs, unexpDir)
				}

				// 5. Explained mid-round orphan live harness.json private process groups:
				// - In "open" mode: reaped and recovered once!
				// - In "held" and "disabled" modes: MUST NOT be killed or unlinked by SweepRecovery OR SweepQueue!
				expSleeperW := spawnDetachedSleeper(t, filepath.Join(explainedOrphanW, "harness.json"))
				expSleeperO := spawnDetachedSleeper(t, filepath.Join(explainedOrphanO, "harness.json"))
				if mode != "open" {
					mustStayAlive = append(mustStayAlive, expSleeperW, expSleeperO)
					protectedHarnessDirs = append(protectedHarnessDirs, explainedOrphanW, explainedOrphanO)
				}

				// 6. Legacy genuine orphan & legacy PID-reused unrelated group
				legacyOrphanSleeper := spawnDetachedSleeper(t, filepath.Join(legacyOrphanDir, "harness.json"))
				reuseSleeper := spawnDetachedSleeper(t, filepath.Join(t.TempDir(), "reuse.json"))
				reuseActualTok, err := processIdentity(reuseSleeper.cmd.Process.Pid)
				if err != nil {
					t.Fatal(err)
				}
				mismatchTok := testDeadBootToken()
				if processCreatedTokensEqual(mismatchTok, reuseActualTok) {
					mismatchTok = testAltDeadBootToken()
				}
				_ = WriteJSON(filepath.Join(legacyReuseDir, "harness.json"), pidRecord{PID: reuseSleeper.cmd.Process.Pid, Created: mismatchTok})
				mustStayAlive = append(mustStayAlive, reuseSleeper)

				// Apply mode controls BEFORE transitioning to post-reboot sweeps:
				switch mode {
				case "held":
					setNow(tReboot)
					if _, err := SetRecoveryHold(time.Hour, "rollout hold check", "adam"); err != nil {
						t.Fatal(err)
					}
				case "disabled":
					for _, target := range []string{
						"qc-trunc-w", "o-qc-trunc-o",
						"qc-maltok-w", "o-qc-maltok-o",
						"qc-unexp-nosup-w", "o-qc-unexp-nosup-o",
						"qc-unexp-asleep-w", "o-qc-unexp-wait-o",
						"qc-exp-orphan-w", "o-qc-exp-orphan-o",
					} {
						if _, err := ControlItemRecovery(target, true, false, "operator disabled"); err != nil {
							t.Fatal(err)
						}
					}
					if hasAmbigPID1 {
						for _, target := range []string{"qc-ambig-w", "o-qc-ambig-o"} {
							if _, err := ControlItemRecovery(target, true, false, "operator disabled"); err != nil {
								t.Fatal(err)
							}
						}
					}
				}

				// Enqueue a real FIFO waiting order in .queue to verify FIFO progress alongside SweepQueue.
				source := filepath.Join(t.TempDir(), "fifo-src")
				initGitWorktreeFixture(t, source, "main")
				repo := filepath.Join(t.TempDir(), "fifo-repo")
				if _, err := command("", "git", "clone", source, repo); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(Root(), ".queue"), 0o700); err != nil {
					t.Fatal(err)
				}
				qReq := queueRequest("qc-fifo-head")
				qReq.Order = strings.Replace(qReq.Order, "repo: kit", "repo: "+filepath.ToSlash(repo), 1)
				qReq.Meta.Order, _ = Parse(qReq.Order)
				qReq.Meta.Start = start.Add(time.Second)
				if err := WriteJSON(queuePath("qc-fifo-head"), queueEntry{Request: qReq, Enqueued: start.Add(time.Second)}); err != nil {
					t.Fatal(err)
				}

				if err := sweepDiedRuns(context.Background(), start.Add(-time.Minute), func(context.Context, []string, Meta, Result) error { return nil }); err != nil {
					t.Fatal(err)
				}

				setBoot("boot-qchain-2")
				setNow(tReboot)

				var workerLaunches, orchLaunches []string
				runLauncher = func(d, name string) error {
					workerLaunches = append(workerLaunches, name)
					return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
				}
				recoveryOrchestratorLauncher = func(name string) error {
					orchLaunches = append(orchLaunches, name)
					return writeProcessRecord(filepath.Join(OrchestratorDir(name), "supervisor.json"), os.Getpid())
				}

				var diedNotified []string
				runDiedSweep := func(at time.Time) {
					t.Helper()
					if err := sweepDiedRuns(context.Background(), at, func(_ context.Context, _ []string, m Meta, _ Result) error {
						diedNotified = append(diedNotified, m.Name)
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}

				if !reverseOrder {
					if _, err := SweepRecovery(context.Background()); err != nil {
						t.Fatal(err)
					}
					if err := SweepQueue(); err != nil {
						t.Fatal(err)
					}
					runDiedSweep(tReboot)
				} else {
					if err := SweepQueue(); err != nil {
						t.Fatal(err)
					}
					runDiedSweep(tReboot)
					if _, err := SweepRecovery(context.Background()); err != nil {
						t.Fatal(err)
					}
				}

				// Second SweepRecovery tick after SweepQueue + SweepDiedRuns:
				setNow(tReboot.Add(30 * time.Second))
				rep2, err := SweepRecovery(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if rep2.Recovered != 0 {
					t.Fatalf("second SweepRecovery tick must launch 0 additional items, got rep=%+v w=%v o=%v",
						rep2, workerLaunches, orchLaunches)
				}

				// Verify expected launches per mode:
				if mode == "open" {
					gotW := slices.Sorted(slices.Values(workerLaunches))
					if !slices.Equal(gotW, []string{"qc-exp-orphan-w", "qc-fifo-head"}) ||
						strings.Join(orchLaunches, ",") != "qc-exp-orphan-o" {
						t.Fatalf("open mode expected ONLY qc-exp-orphan-w + qc-fifo-head and qc-exp-orphan-o, got w=%v o=%v",
							workerLaunches, orchLaunches)
					}
					select {
					case <-expSleeperW.done:
					case <-time.After(5 * time.Second):
						t.Fatal("open mode did not reap explained worker orphan")
					}
					select {
					case <-expSleeperO.done:
					case <-time.After(5 * time.Second):
						t.Fatal("open mode did not reap explained orchestrator orphan")
					}
				} else {
					if strings.Join(workerLaunches, ",") != "qc-fifo-head" || len(orchLaunches) != 0 {
						t.Fatalf("%s mode expected ONLY FIFO queue head qc-fifo-head (0 recovery launches), got w=%v o=%v",
							mode, workerLaunches, orchLaunches)
					}
				}

				// Verify legacy genuine orphan WAS reaped & unlinked, and legacy PID-reused harness.json WAS unlinked without killing reuseSleeper:
				select {
				case <-legacyOrphanSleeper.done:
				case <-time.After(5 * time.Second):
					t.Fatal("SweepQueue did not reap genuine legacy orphan harness")
				}
				if exists(filepath.Join(legacyOrphanDir, "harness.json")) {
					t.Fatal("genuine legacy orphan harness.json remained on disk")
				}
				if exists(filepath.Join(legacyReuseDir, "harness.json")) {
					t.Fatal("stale PID-reused legacy harness.json remained on disk")
				}

				// Verify ZERO protected harness.json files were deleted, ZERO protected live process groups were killed,
				// and ZERO false died notices were emitted!
				for _, pDir := range protectedHarnessDirs {
					if !exists(filepath.Join(pDir, "harness.json")) {
						t.Fatalf("protected harness.json was deleted in %s (mode=%s order=%s)", filepath.Base(pDir), mode, orderName)
					}
				}
				for i, ts := range mustStayAlive {
					select {
					case werr := <-ts.done:
						t.Fatalf("protected live process group #%d (pid %d) was killed (mode=%s order=%s): %v",
							i, ts.cmd.Process.Pid, mode, orderName, werr)
					default:
					}
					if err := syscall.Kill(ts.cmd.Process.Pid, 0); err != nil {
						t.Fatalf("protected live process group #%d (pid %d) is no longer alive: %v", i, ts.cmd.Process.Pid, err)
					}
				}
				if len(diedNotified) != 0 {
					t.Fatalf("SweepDiedRuns emitted unexpected died notices: %v", diedNotified)
				}

				// In held mode, release the hold and verify ONLY the two explained orphans now reap & recover once,
				// while every truncated/malformed/ambiguous/unexplained item STILL stays untouched and unkilled!
				if mode == "held" {
					if err := ReleaseRecoveryHold(); err != nil {
						t.Fatal(err)
					}
					setNow(tReboot.Add(time.Minute))
					repRel, err := SweepRecovery(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					if repRel.Recovered != 2 ||
						strings.Join(workerLaunches, ",") != "qc-fifo-head,qc-exp-orphan-w" ||
						strings.Join(orchLaunches, ",") != "qc-exp-orphan-o" {
						t.Fatalf("after hold release expected ONLY explained orphans to recover once, got rep=%+v w=%v o=%v",
							repRel, workerLaunches, orchLaunches)
					}
					select {
					case <-expSleeperW.done:
					case <-time.After(5 * time.Second):
						t.Fatal("post-release did not reap explained worker orphan")
					}
					select {
					case <-expSleeperO.done:
					case <-time.After(5 * time.Second):
						t.Fatal("post-release did not reap explained orchestrator orphan")
					}
					// All malformed & unexplained sleepers MUST still be alive!
					for i, ts := range []trackedSleeper{malSleeperW, malSleeperO, reuseSleeper} {
						if err := syscall.Kill(ts.cmd.Process.Pid, 0); err != nil {
							t.Fatalf("post-release killed protected sleeper #%d (pid %d): %v", i, ts.cmd.Process.Pid, err)
						}
					}
				}
			})
		}
	}
}

func TestSubprocessDarwinLiveTZAndLegacyTimezoneSwitch12Variants(t *testing.T) {
	rawLegacyPS := func(t *testing.T, pid int, tz string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "ps", "-p", itoaTest(pid), "-o", "lstart=")
		env := make([]string, 0, len(os.Environ())+3)
		for _, e := range os.Environ() {
			k, _, _ := strings.Cut(e, "=")
			if !strings.EqualFold(k, "TZ") && !strings.EqualFold(k, "LC_ALL") && !strings.EqualFold(k, "LC_TIME") && !strings.EqualFold(k, "LANG") {
				env = append(env, e)
			}
		}
		cmd.Env = append(env, "LC_ALL=C", "LANG=C", "TZ="+tz)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("raw ps under TZ=%s failed: %v", tz, err)
		}
		return strings.TrimSpace(string(out))
	}

	t.Run("psTaggedUTCIdentityContext_is_invariant_across_POSIX_TZ_offsets_and_locale_env", func(t *testing.T) {
		t.Setenv("TZ", "UTC")
		t.Setenv("LC_ALL", "C")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		baseTok, err := psTaggedUTCIdentityContext(ctx, os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		parsedBase := parseDarwinProcessCreatedToken(baseTok)
		if parsedBase.kind != darwinTokenTaggedUTC || parsedBase.hasSubsec {
			t.Fatalf("psTaggedUTCIdentityContext returned unexpected token %q (%+v)", baseTok, parsedBase)
		}

		for _, tz := range []string{"UTC", "America/Denver", "Asia/Kathmandu", "Pacific/Kiritimati", "Etc/GMT+12", "XST5:20", "FOO3:17:49"} {
			t.Setenv("TZ", tz)
			t.Setenv("LC_ALL", "en_US.UTF-8")
			t.Setenv("LANG", "en_US.UTF-8")
			got, err := psTaggedUTCIdentityContext(ctx, os.Getpid())
			if err != nil {
				t.Fatalf("TZ=%s psTaggedUTCIdentityContext failed: %v", tz, err)
			}
			if got != baseTok {
				t.Fatalf("TZ=%s psTaggedUTCIdentityContext=%q, want invariant tagged UTC %q", tz, got, baseTok)
			}
		}

		// Verify raw legacy ps outputs across arbitrary POSIX offsets (including seconds) classify as ambiguous on present PIDs.
		for _, tz := range []string{"UTC", "America/Denver", "Asia/Kathmandu", "XST5:20", "FOO3:17:49"} {
			localTok := rawLegacyPS(t, os.Getpid(), tz)
			if classifyObservedProcessIdentityForGOOS("darwin", baseTok, localTok) != processRecordAmbiguous {
				t.Fatalf("raw legacy ps token %q under TZ=%s must classify as processRecordAmbiguous against %q",
					localTok, tz, baseTok)
			}
		}
	})

	t.Run("darwin_live_legacy_POSIX_and_tagged_UTC_variants_lifecycle_queue_and_no_signal", func(t *testing.T) {
		prevGOOS := processIdentityGOOS
		if processIdentityGOOS == "linux" {
			processIdentityGOOS = "darwin"
		}
		t.Cleanup(func() { processIdentityGOOS = prevGOOS })

		setNow, setBoot := setupRecoveryEnv(t, "cap = 64\n")
		setBoot("boot-legtz-1")
		start := time.Date(2026, 12, 14, 14, 15, 0, 0, time.UTC)
		now := start.Add(5 * time.Minute)
		setNow(now)

		t.Setenv("TZ", "UTC")
		// Spawn real private process-group sleepers so any unsafe signal (stopHarness / interruptHarness / queue reap)
		// immediately terminates them and fails the test without touching the test runner itself!
		liveSup := spawnDetachedSleeper(t, filepath.Join(t.TempDir(), "live-sup.json"))
		livePID := liveSup.cmd.Process.Pid
		taggedSupTok, err := processIdentity(livePID)
		if err != nil {
			t.Fatal(err)
		}
		parsedSup := parseDarwinProcessCreatedToken(taggedSupTok)
		if parsedSup.kind != darwinTokenTaggedUTC {
			t.Fatalf("expected tagged UTC supervisor token, got %q", taggedSupTok)
		}

		liveHar := spawnDetachedSleeper(t, filepath.Join(t.TempDir(), "live-har.json"))
		harPID := liveHar.cmd.Process.Pid
		taggedHarTok, err := processIdentity(harPID)
		if err != nil {
			t.Fatal(err)
		}
		if parseDarwinProcessCreatedToken(taggedHarTok).kind != darwinTokenTaggedUTC {
			t.Fatalf("expected tagged UTC harness token, got %q", taggedHarTok)
		}

		supXSTTok := rawLegacyPS(t, livePID, "XST5:20")
		harXSTTok := rawLegacyPS(t, harPID, "XST5:20")
		supSecTok := rawLegacyPS(t, livePID, "FOO3:17:49")
		harSecTok := rawLegacyPS(t, harPID, "FOO3:17:49")
		supDenverTok := rawLegacyPS(t, livePID, "America/Denver")
		harDenverTok := rawLegacyPS(t, harPID, "America/Denver")
		supKathmanduTok := rawLegacyPS(t, livePID, "Asia/Kathmandu")
		harKathmanduTok := rawLegacyPS(t, harPID, "Asia/Kathmandu")
		supUntaggedUTCTok := rawLegacyPS(t, livePID, "UTC")
		harUntaggedUTCTok := rawLegacyPS(t, harPID, "UTC")

		deadPID := 999991
		for deadPID == livePID || deadPID == harPID || deadPID == os.Getpid() || inspectProcessIdentity(deadPID, taggedSupTok) != processRecordDead {
			deadPID++
		}
		var reusedTaggedTok string
		if parsedSup.hasSubsec {
			reusedTaggedTok, _ = formatTaggedUTCProcessIdentityMicro(parsedSup.instant.Add(-37*time.Minute-13*time.Second).Unix(), parsedSup.usec)
		} else {
			reusedTaggedTok, _ = formatTaggedUTCProcessIdentitySec(parsedSup.instant.Add(-37*time.Minute - 13*time.Second))
		}

		type tzCase struct {
			tag    string
			tagged bool
			supTok string
			harTok string
		}
		tzCases := []tzCase{
			{"taggedutc", true, taggedSupTok, taggedHarTok},
			{"xst520", false, supXSTTok, harXSTTok},
			{"foo31749", false, supSecTok, harSecTok},
			{"denver", false, supDenverTok, harDenverTok},
			{"untaggedutc", false, supUntaggedUTCTok, harUntaggedUTCTok},
			{"kathmandu", false, supKathmanduTok, harKathmanduTok},
		}

		// Create all orchestrators FIRST (before writing any harness.json) so ApplyOrchestrator sees clean state.
		type variantDirs struct {
			oEnrolledSup   string
			oEnrolledNoSup string
			oBareSup       string
			oBareHarOnly   string
		}
		variants := make([]variantDirs, len(tzCases))
		for i, tc := range tzCases {
			variants[i].oEnrolledSup = createInterruptedOrchestratorFixture(t, "ltz-enrsup-o-"+tc.tag, start, deadPID+i*10+1)
			variants[i].oEnrolledNoSup = createInterruptedOrchestratorFixture(t, "ltz-enrnosup-o-"+tc.tag, start, deadPID+i*10+2)
			variants[i].oBareSup = createInterruptedOrchestratorFixture(t, "ltz-baresup-o-"+tc.tag, start, deadPID+i*10+3)
			variants[i].oBareHarOnly = createInterruptedOrchestratorFixture(t, "ltz-barehar-o-"+tc.tag, start, deadPID+i*10+4)
		}
		deadXSTOrch := createInterruptedOrchestratorFixture(t, "ltz-pos-dead-xst-o", start, deadPID+100)
		deadSecOrch := createInterruptedOrchestratorFixture(t, "ltz-pos-dead-sec-o", start, deadPID+101)
		reuseOrch := createInterruptedOrchestratorFixture(t, "ltz-pos-reuse-o", start, deadPID+102)

		var protectedFiles []string
		var checkNoSignalDirs []string

		for i, tc := range tzCases {
			// 1. EnrolledLegacy WITH supervisor.json (worker + orchestrator)
			w1 := createInterruptedWorkerFixture(t, "ltz-enrsup-w-"+tc.tag, start, true)
			_ = os.Remove(filepath.Join(w1, "result.json"))
			writeDeadProcessFileWithToken(t, filepath.Join(w1, "supervisor.json"), livePID, tc.supTok)
			writeDeadProcessFileWithToken(t, filepath.Join(w1, "harness.json"), harPID, tc.harTok)
			_ = saveRecoveryRecord(w1, &RecoveryRecord{
				Version: 1, Kind: "run", Name: "ltz-enrsup-w-" + tc.tag, Status: "active", FirstSeenAt: start,
				Active: &RecoveryLease{
					BootID: "boot-legtz-1", PID: livePID, Created: tc.supTok, EnrolledLegacy: true,
					AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
				},
			})
			protectedFiles = append(protectedFiles, filepath.Join(w1, "supervisor.json"), filepath.Join(w1, "harness.json"), filepath.Join(w1, "recovery.json"))

			o1 := variants[i].oEnrolledSup
			writeDeadProcessFileWithToken(t, filepath.Join(o1, "supervisor.json"), livePID, tc.supTok)
			writeDeadProcessFileWithToken(t, filepath.Join(o1, "harness.json"), harPID, tc.harTok)
			_ = saveRecoveryRecord(o1, &RecoveryRecord{
				Version: 1, Kind: "orch", Name: "ltz-enrsup-o-" + tc.tag, Status: "active", FirstSeenAt: start,
				Active: &RecoveryLease{
					BootID: "boot-legtz-1", PID: livePID, Created: tc.supTok, EnrolledLegacy: true,
					AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
				},
			})
			protectedFiles = append(protectedFiles, filepath.Join(o1, "supervisor.json"), filepath.Join(o1, "harness.json"), filepath.Join(o1, "recovery.json"))

			// 2. EnrolledLegacy WITHOUT supervisor.json (worker + orchestrator)
			w2 := createInterruptedWorkerFixture(t, "ltz-enrnosup-w-"+tc.tag, start, true)
			_ = os.Remove(filepath.Join(w2, "result.json"))
			_ = os.Remove(filepath.Join(w2, "supervisor.json"))
			writeDeadProcessFileWithToken(t, filepath.Join(w2, "harness.json"), harPID, tc.harTok)
			_ = saveRecoveryRecord(w2, &RecoveryRecord{
				Version: 1, Kind: "run", Name: "ltz-enrnosup-w-" + tc.tag, Status: "active", FirstSeenAt: start,
				Active: &RecoveryLease{
					BootID: "boot-legtz-1", PID: livePID, Created: tc.supTok, EnrolledLegacy: true,
					AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
				},
			})
			protectedFiles = append(protectedFiles, filepath.Join(w2, "harness.json"), filepath.Join(w2, "recovery.json"))

			o2 := variants[i].oEnrolledNoSup
			_ = os.Remove(filepath.Join(o2, "supervisor.json"))
			writeDeadProcessFileWithToken(t, filepath.Join(o2, "harness.json"), harPID, tc.harTok)
			_ = saveRecoveryRecord(o2, &RecoveryRecord{
				Version: 1, Kind: "orch", Name: "ltz-enrnosup-o-" + tc.tag, Status: "active", FirstSeenAt: start,
				Active: &RecoveryLease{
					BootID: "boot-legtz-1", PID: livePID, Created: tc.supTok, EnrolledLegacy: true,
					AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
				},
			})
			protectedFiles = append(protectedFiles, filepath.Join(o2, "harness.json"), filepath.Join(o2, "recovery.json"))

			// 3. Bare records BEFORE enrollment (no recovery.json! supervisor.json + harness.json)
			w3 := createInterruptedWorkerFixture(t, "ltz-baresup-w-"+tc.tag, start, true)
			_ = os.Remove(filepath.Join(w3, "result.json"))
			_ = os.Remove(filepath.Join(w3, "recovery.json"))
			writeDeadProcessFileWithToken(t, filepath.Join(w3, "supervisor.json"), livePID, tc.supTok)
			writeDeadProcessFileWithToken(t, filepath.Join(w3, "harness.json"), harPID, tc.harTok)
			protectedFiles = append(protectedFiles, filepath.Join(w3, "supervisor.json"), filepath.Join(w3, "harness.json"))

			o3 := variants[i].oBareSup
			_ = os.Remove(filepath.Join(o3, "recovery.json"))
			writeDeadProcessFileWithToken(t, filepath.Join(o3, "supervisor.json"), livePID, tc.supTok)
			writeDeadProcessFileWithToken(t, filepath.Join(o3, "harness.json"), harPID, tc.harTok)
			protectedFiles = append(protectedFiles, filepath.Join(o3, "supervisor.json"), filepath.Join(o3, "harness.json"))

			// 4. Bare harness.json-only BEFORE enrollment (no recovery.json, no supervisor.json) for ALL untagged legacy tokens:
			w4 := createInterruptedWorkerFixture(t, "ltz-barehar-w-"+tc.tag, start, true)
			_ = os.Remove(filepath.Join(w4, "result.json"))
			_ = os.Remove(filepath.Join(w4, "recovery.json"))
			_ = os.Remove(filepath.Join(w4, "supervisor.json"))
			writeDeadProcessFileWithToken(t, filepath.Join(w4, "harness.json"), harPID, tc.harTok)
			if !tc.tagged {
				// Every unzoned legacy harness.json (including 0s UTC, XST5:20, FOO3:17:49, Denver, Kathmandu)
				// MUST remain protected and never be signalled or unlinked!
				protectedFiles = append(protectedFiles, filepath.Join(w4, "harness.json"))
				checkNoSignalDirs = append(checkNoSignalDirs, w4)
			} else {
				// For authoritative tagged UTC live harness without supervisor.json or recovery.json, remove w4 so SweepQueue's legacy-orphan reaper does not target shared harPID.
				_ = os.RemoveAll(w4)
			}

			o4 := variants[i].oBareHarOnly
			_ = os.Remove(filepath.Join(o4, "recovery.json"))
			_ = os.Remove(filepath.Join(o4, "supervisor.json"))
			writeDeadProcessFileWithToken(t, filepath.Join(o4, "harness.json"), harPID, tc.harTok)
			if !tc.tagged {
				protectedFiles = append(protectedFiles, filepath.Join(o4, "harness.json"))
				checkNoSignalDirs = append(checkNoSignalDirs, o4)
			} else {
				_ = os.RemoveAll(filepath.Join(OrchestratorConfigDir(), "ltz-barehar-o-taggedutc.md"))
				_ = os.RemoveAll(o4)
			}
		}

		// Verify lifecycle guards on bare live untagged XST5:20 records:
		// close, rework, clean, orchestratorBusy, and LaunchOrchestrator all refuse to overwrite/duplicate!
		if _, err := Handle(Request{Action: "close", Name: "ltz-baresup-w-xst520", Note: "test"}); err == nil || !strings.Contains(err.Error(), "stop running order before close") {
			t.Fatalf("expected close to refuse live legacy XST5:20 worker, got %v", err)
		}
		if _, err := Handle(Request{Action: "rework", Name: "ltz-baresup-w-xst520", Note: "test"}); err == nil || !strings.Contains(err.Error(), "stop running order before rework") {
			t.Fatalf("expected rework to refuse live legacy XST5:20 worker, got %v", err)
		}
		if _, err := Handle(Request{Action: "clean", Name: "ltz-baresup-w-xst520"}); err == nil || !strings.Contains(err.Error(), "stop running order before clean") {
			t.Fatalf("expected clean to refuse live legacy XST5:20 worker, got %v", err)
		}
		if err := orchestratorBusy("ltz-baresup-o-xst520"); err == nil {
			t.Fatal("expected orchestratorBusy to refuse live legacy XST5:20 orchestrator")
		}
		if err := LaunchOrchestrator("ltz-baresup-o-xst520"); err == nil {
			t.Fatal("expected LaunchOrchestrator to refuse second supervisor on live legacy XST5:20 orchestrator")
		}

		// Verify writePID refreshes a same-PID untagged legacy supervisor.json in place to an authoritative tagged UTC identity!
		refreshDir := t.TempDir()
		selfLegacyXST := rawLegacyPS(t, os.Getpid(), "XST5:20")
		writeDeadProcessFileWithToken(t, filepath.Join(refreshDir, "supervisor.json"), os.Getpid(), selfLegacyXST)
		if supervisorLive(refreshDir) {
			t.Fatal("untagged legacy supervisor.json must not report authoritative supervisorLive before writePID refresh")
		}
		if err := writePID(refreshDir); err != nil {
			t.Fatalf("writePID refresh failed: %v", err)
		}
		if !supervisorLive(refreshDir) {
			t.Fatal("writePID failed to upgrade supervisor.json to authoritative tagged UTC identity")
		}

		// Directly verify stopHarness and interruptHarness refuse to signal EVERY untagged legacy TZ harness.json
		// AND out-of-range 64-bit wrapping PIDs (1<<32, (1<<32)+harPID)!
		if ^uint(0)>>63 == 1 {
			shift32 := 32
			for _, wrapPID := range []int{1 << shift32, (1 << shift32) + harPID} {
				wrapDir := t.TempDir()
				writeDeadProcessFileWithToken(t, filepath.Join(wrapDir, "harness.json"), wrapPID, taggedHarTok)
				if err := stopHarness(wrapDir); err != nil {
					t.Fatalf("stopHarness returned error on out-of-range wrapped PID %d: %v", wrapPID, err)
				}
				if err := interruptHarness(wrapDir); err == nil {
					t.Fatalf("interruptHarness must refuse out-of-range wrapped PID %d", wrapPID)
				}
				if err := syscall.Kill(harPID, 0); err != nil {
					t.Fatalf("live harness PID %d was killed by wrapped PID %d!", harPID, wrapPID)
				}
			}
		}
		for _, ambigDir := range checkNoSignalDirs {
			if err := stopHarness(ambigDir); err != nil {
				t.Fatalf("stopHarness returned error on untagged legacy TZ record %s: %v", filepath.Base(ambigDir), err)
			}
			if err := interruptHarness(ambigDir); err == nil {
				t.Fatalf("interruptHarness must refuse untagged legacy TZ record %s", filepath.Base(ambigDir))
			}
			if err := syscall.Kill(harPID, 0); err != nil {
				t.Fatalf("live harness PID %d was killed by stopHarness/interruptHarness!", harPID)
			}
		}

		// Legacy non-recovery directory with stale tagged-UTC PID-reused harness.json on live harPID:
		// SweepQueue MUST unlink harness.json without harming harPID!
		staleTaggedHarDir := filepath.Join(Root(), "ltz-legacy-tagged-reuse-har")
		if err := os.MkdirAll(staleTaggedHarDir, 0o700); err != nil {
			t.Fatal(err)
		}
		writeDeadProcessFileWithToken(t, filepath.Join(staleTaggedHarDir, "harness.json"), harPID, reusedTaggedTok)

		// Positive controls:
		// (a) Genuinely dead PIDs (ESRCH) carrying legacy XST5:20 and FOO3:17:49 timestamps across boot -> recover once!
		deadXSTW := createInterruptedWorkerFixture(t, "ltz-pos-dead-xst-w", start, false)
		writeDeadProcessFileWithToken(t, filepath.Join(deadXSTW, "supervisor.json"), deadPID+98, supXSTTok)
		_ = saveRecoveryRecord(deadXSTW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "ltz-pos-dead-xst-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-legtz-0", PID: deadPID + 98, Created: supXSTTok, EnrolledLegacy: true,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		writeDeadProcessFileWithToken(t, filepath.Join(deadXSTOrch, "supervisor.json"), deadPID+100, supXSTTok)
		_ = saveRecoveryRecord(deadXSTOrch, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "ltz-pos-dead-xst-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-legtz-0", PID: deadPID + 100, Created: supXSTTok, EnrolledLegacy: true,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		deadSecW := createInterruptedWorkerFixture(t, "ltz-pos-dead-sec-w", start, false)
		writeDeadProcessFileWithToken(t, filepath.Join(deadSecW, "supervisor.json"), deadPID+99, supSecTok)
		_ = saveRecoveryRecord(deadSecW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "ltz-pos-dead-sec-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-legtz-0", PID: deadPID + 99, Created: supSecTok, EnrolledLegacy: true,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		writeDeadProcessFileWithToken(t, filepath.Join(deadSecOrch, "supervisor.json"), deadPID+101, supSecTok)
		_ = saveRecoveryRecord(deadSecOrch, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "ltz-pos-dead-sec-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-legtz-0", PID: deadPID + 101, Created: supSecTok, EnrolledLegacy: true,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		// (b) Proven PID reuse on livePID via distinct tagged UTC identities across boot -> recovers once without signalling livePID!
		reuseW := createInterruptedWorkerFixture(t, "ltz-pos-reuse-w", start, false)
		writeDeadProcessFileWithToken(t, filepath.Join(reuseW, "supervisor.json"), livePID, reusedTaggedTok)
		_ = saveRecoveryRecord(reuseW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "ltz-pos-reuse-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-legtz-0", PID: livePID, Created: reusedTaggedTok,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		writeDeadProcessFileWithToken(t, filepath.Join(reuseOrch, "supervisor.json"), livePID, reusedTaggedTok)
		_ = saveRecoveryRecord(reuseOrch, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "ltz-pos-reuse-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-legtz-0", PID: livePID, Created: reusedTaggedTok,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		// Create .queue directory so SweepQueue executes its full orphan scan loop!
		if err := os.MkdirAll(filepath.Join(Root(), ".queue"), 0o700); err != nil {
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

		// Sweep across XST5:20 -> FOO3:17:49 -> America/Denver -> UTC -> Asia/Kathmandu through SweepRecovery -> SweepQueue -> SweepDiedRuns!
		if err := sweepDiedRuns(context.Background(), start.Add(-time.Minute), func(context.Context, []string, Meta, Result) error { return nil }); err != nil {
			t.Fatal(err)
		}
		var diedNotices []string
		for step, tz := range []string{"XST5:20", "FOO3:17:49", "America/Denver", "UTC", "Asia/Kathmandu"} {
			t.Setenv("TZ", tz)
			stepTime := now.Add(time.Duration(step) * time.Minute)
			setNow(stepTime)
			if _, err := SweepRecovery(context.Background()); err != nil {
				t.Fatalf("TZ=%s SweepRecovery failed: %v", tz, err)
			}
			if err := SweepQueue(); err != nil {
				t.Fatalf("TZ=%s SweepQueue failed: %v", tz, err)
			}
			if err := sweepDiedRuns(context.Background(), stepTime, func(_ context.Context, _ []string, m Meta, _ Result) error {
				diedNotices = append(diedNotices, m.Name)
				return nil
			}); err != nil {
				t.Fatalf("TZ=%s SweepDiedRuns failed: %v", tz, err)
			}
		}

		// ONLY the 6 positive controls (genuinely dead legacy XST5:20 + FOO3:17:49 + proven tagged-UTC PID reuse) must have launched once!
		wantW := "ltz-pos-dead-sec-w,ltz-pos-dead-xst-w,ltz-pos-reuse-w"
		wantO := "ltz-pos-dead-sec-o,ltz-pos-dead-xst-o,ltz-pos-reuse-o"
		if strings.Join(workerLaunches, ",") != wantW || strings.Join(orchLaunches, ",") != wantO {
			t.Fatalf("expected ONLY positive controls (%s / %s), got w=%v o=%v", wantW, wantO, workerLaunches, orchLaunches)
		}
		if exists(filepath.Join(staleTaggedHarDir, "harness.json")) {
			t.Fatal("SweepQueue failed to unlink proven dead tagged-UTC PID-reused harness.json")
		}
		if len(diedNotices) != 0 {
			t.Fatalf("unexpected died notices emitted: %v", diedNotices)
		}

		// Verify BOTH live sleeper process groups are still alive and every protected process/recovery file remained on disk!
		for _, s := range []trackedSleeper{liveSup, liveHar} {
			if err := syscall.Kill(s.cmd.Process.Pid, 0); err != nil {
				t.Fatalf("live sleeper PID %d was killed during TZ switch sweeps: %v", s.cmd.Process.Pid, err)
			}
		}
		for _, pf := range protectedFiles {
			if !exists(pf) {
				t.Fatalf("protected file was deleted during TZ switch sweeps: %s", pf)
			}
		}
	})
}

func TestSubprocessUnixQueryFailuresSentinelOnlyAndQueueSweep(t *testing.T) {
	// Rule: on every Unix backend (Linux /proc/<pid>/stat and BSD/fallback ps),
	// only sentinel errProcessExited (confirmed ESRCH from kill(pid, 0) or
	// governed zombie state) classifies a process as gone. Injected ESRCH,
	// ENOENT, EIO, and EPERM query failures must never leak raw errnos through
	// any consumer, must classify live (kill == nil) and permission (kill ==
	// EPERM) PIDs as Ambiguous (processRecordMayBeLive == true,
	// processRecordLive == false), must keep genuinely gone PIDs and governed
	// zombies Dead, and must never cause duplicate recovery launches or
	// SweepQueue kills/unlinks on live child processes.
	t.Run("sentinel_only_and_matrix_across_linux_proc_and_bsd_ps", func(t *testing.T) {
		for _, rawErr := range []error{
			syscall.ESRCH,
			syscall.ENOENT, os.ErrNotExist, &os.PathError{Op: "open", Path: "/proc/1/stat", Err: syscall.ENOENT},
			syscall.EIO,
			syscall.EPERM, os.ErrPermission,
			errors.New("process exited"),
		} {
			if isUnixProcessGoneError(rawErr) {
				t.Fatalf("isUnixProcessGoneError accepted non-sentinel error %T (%v)", rawErr, rawErr)
			}
		}
		if !isUnixProcessGoneError(errProcessExited) || !isUnixProcessGoneError(fmt.Errorf("wrapped: %w", errProcessExited)) {
			t.Fatal("isUnixProcessGoneError rejected sentinel errProcessExited")
		}

		origGOOS := processIdentityGOOS
		origKill := unixKillProbe
		origLinuxRead := linuxReadProcStat
		origPS := psLstartOutput
		origDarwinErrHook := darwinSysctlQueryErrorHook
		t.Cleanup(func() {
			processIdentityGOOS = origGOOS
			unixKillProbe = origKill
			linuxReadProcStat = origLinuxRead
			psLstartOutput = origPS
			darwinSysctlQueryErrorHook = origDarwinErrHook
		})

		childDir := t.TempDir()
		liveChild := spawnDetachedSleeper(t, filepath.Join(childDir, "harness.json"))
		liveChildPID := liveChild.cmd.Process.Pid

		exitedCmd := exec.Command("/bin/sh", "-c", "exit 0")
		if err := exitedCmd.Start(); err != nil {
			t.Fatal(err)
		}
		gonePID := exitedCmd.Process.Pid
		_ = exitedCmd.Wait()
		if kerr := syscall.Kill(gonePID, 0); !errors.Is(kerr, syscall.ESRCH) {
			gonePID = 99991
			for gonePID == os.Getpid() || gonePID == liveChildPID || !errors.Is(syscall.Kill(gonePID, 0), syscall.ESRCH) {
				gonePID--
			}
		}
		permPID := gonePID - 20
		for permPID == os.Getpid() || permPID == liveChildPID || !errors.Is(syscall.Kill(permPID, 0), syscall.ESRCH) {
			permPID--
		}

		assertNoErrnoLeak := func(label string, qerr error) {
			t.Helper()
			if qerr == nil {
				t.Fatalf("%s: expected non-nil error", label)
			}
			for _, target := range []error{
				errProcessExited,
				syscall.ESRCH,
				syscall.ENOENT, os.ErrNotExist,
				syscall.EIO,
				syscall.EPERM, os.ErrPermission,
			} {
				if errors.Is(qerr, target) {
					t.Fatalf("%s: error %v leaked target %v", label, qerr, target)
				}
			}
		}

		injectedErrs := []struct {
			name string
			err  error
		}{
			{"ESRCH", syscall.ESRCH},
			{"ENOENT", syscall.ENOENT},
			{"PathError_ENOENT", &os.PathError{Op: "open", Path: "/proc/stat", Err: syscall.ENOENT}},
			{"EIO", syscall.EIO},
			{"EPERM", syscall.EPERM},
		}

		backends := []struct {
			goos string
			tok  string
		}{
			{"linux", "987654321"},
			{"freebsd", "utc:2026-12-14T16:00:00Z"},
		}
		if darwinKernelNative {
			backends = append(backends, struct {
				goos string
				tok  string
			}{"darwin", "utc:2026-12-14T16:00:00.123456Z"})
		}

		for _, b := range backends {
			processIdentityGOOS = b.goos
			probeDir := t.TempDir()
			liveSelfFile := filepath.Join(probeDir, "self.json")
			liveChildFile := filepath.Join(probeDir, "child.json")
			permFile := filepath.Join(probeDir, "perm.json")
			goneFile := filepath.Join(probeDir, "gone.json")
			writeDeadProcessFileWithToken(t, liveSelfFile, os.Getpid(), b.tok)
			writeDeadProcessFileWithToken(t, liveChildFile, liveChildPID, b.tok)
			writeDeadProcessFileWithToken(t, permFile, permPID, b.tok)
			writeDeadProcessFileWithToken(t, goneFile, gonePID, b.tok)

			for _, inj := range injectedErrs {
				unixKillProbe = func(pid int, sig syscall.Signal) error {
					if pid == permPID {
						return syscall.EPERM
					}
					return origKill(pid, sig)
				}
				linuxReadProcStat = func(int) ([]byte, error) { return nil, inj.err }
				psLstartOutput = func(context.Context, int) ([]byte, error) { return nil, inj.err }
				darwinSysctlQueryErrorHook = func(int) error { return inj.err }

				// Live (self + child) -> Ambiguous, MayBeLive=true, Live=false, no errno leak.
				for _, tc := range []struct {
					label string
					pid   int
					file  string
				}{
					{"self", os.Getpid(), liveSelfFile},
					{"child", liveChildPID, liveChildFile},
				} {
					_, perr := processIdentity(tc.pid)
					assertNoErrnoLeak(b.goos+"/"+inj.name+"/"+tc.label, perr)
					if got := inspectProcessIdentity(tc.pid, b.tok); got != processRecordAmbiguous {
						t.Fatalf("%s/%s/%s: inspectProcessIdentity=%v, want Ambiguous", b.goos, inj.name, tc.label, got)
					}
					if !processRecordMayBeLive(tc.file) || processRecordLive(tc.file) || !processRecordBlocksLaunch(tc.file) || !processRecordUnknownOrMalformed(tc.file) {
						t.Fatalf("%s/%s/%s: unexpected predicates mayBeLive=%v live=%v", b.goos, inj.name, tc.label, processRecordMayBeLive(tc.file), processRecordLive(tc.file))
					}
				}

				// Permission (EPERM) -> Ambiguous, MayBeLive=true, Live=false, no errno leak.
				_, pperr := processIdentity(permPID)
				assertNoErrnoLeak(b.goos+"/"+inj.name+"/perm", pperr)
				if got := inspectProcessIdentity(permPID, b.tok); got != processRecordAmbiguous {
					t.Fatalf("%s/%s/perm: inspectProcessIdentity=%v, want Ambiguous", b.goos, inj.name, got)
				}
				if !processRecordMayBeLive(permFile) || processRecordLive(permFile) {
					t.Fatalf("%s/%s/perm: unexpected predicates mayBeLive=%v live=%v", b.goos, inj.name, processRecordMayBeLive(permFile), processRecordLive(permFile))
				}

				// Genuinely gone (ESRCH) -> errProcessExited sentinel, Dead, MayBeLive=false.
				_, gperr := processIdentity(gonePID)
				if !errors.Is(gperr, errProcessExited) {
					t.Fatalf("%s/%s/gone: processIdentity err=%v, want sentinel errProcessExited", b.goos, inj.name, gperr)
				}
				if got := inspectProcessIdentity(gonePID, b.tok); got != processRecordDead {
					t.Fatalf("%s/%s/gone: inspectProcessIdentity=%v, want Dead", b.goos, inj.name, got)
				}
				if processRecordMayBeLive(goneFile) || processRecordLive(goneFile) {
					t.Fatalf("%s/%s/gone: genuinely gone PID treated as live/mayBeLive", b.goos, inj.name)
				}
			}

			// Also verify empty ps output while PID is present/EPERM fails closed as Ambiguous rather than Dead.
			if b.goos == "freebsd" {
				linuxReadProcStat = origLinuxRead
				psLstartOutput = func(context.Context, int) ([]byte, error) { return []byte("   \n"), nil }
				if got := inspectProcessIdentity(os.Getpid(), b.tok); got != processRecordAmbiguous {
					t.Fatalf("empty ps output on live PID: got %v, want Ambiguous", got)
				}
				if got := inspectProcessIdentity(permPID, b.tok); got != processRecordAmbiguous {
					t.Fatalf("empty ps output on EPERM PID: got %v, want Ambiguous", got)
				}
				if got := inspectProcessIdentity(gonePID, b.tok); got != processRecordDead {
					t.Fatalf("empty ps output on gone PID: got %v, want Dead", got)
				}
			}
		}
	})

	t.Run("child_query_sweep_across_recovery_queue_and_died", func(t *testing.T) {
		for _, inj := range []struct {
			name string
			err  error
		}{
			{"ESRCH", syscall.ESRCH},
			{"ENOENT", syscall.ENOENT},
			{"EIO", syscall.EIO},
			{"EPERM", syscall.EPERM},
		} {
			t.Run(inj.name, func(t *testing.T) {
				setNow, setBoot := setupRecoveryEnv(t, "cap = 32\n")
				setBoot("boot-unix-qfail-1")
				start := time.Date(2026, 12, 14, 16, 25, 0, 0, time.UTC)
				now := start.Add(2 * time.Minute)
				setNow(now)

				origKill := unixKillProbe
				origLinuxRead := linuxReadProcStat
				origPS := psLstartOutput
				origDarwinErrHook := darwinSysctlQueryErrorHook
				t.Cleanup(func() {
					unixKillProbe = origKill
					linuxReadProcStat = origLinuxRead
					psLstartOutput = origPS
					darwinSysctlQueryErrorHook = origDarwinErrHook
				})

				selfPID, selfCreated, err := currentProcessIdentity()
				if err != nil {
					t.Fatal(err)
				}

				scratch := t.TempDir()
				liveSupChild := spawnDetachedSleeper(t, filepath.Join(scratch, "sup.json"))
				liveSupPID := liveSupChild.cmd.Process.Pid
				liveSupTok, err := processIdentity(liveSupPID)
				if err != nil {
					t.Fatal(err)
				}
				liveHarChild := spawnDetachedSleeper(t, filepath.Join(scratch, "har.json"))
				liveHarPID := liveHarChild.cmd.Process.Pid
				liveHarTok, err := processIdentity(liveHarPID)
				if err != nil {
					t.Fatal(err)
				}

				deadPID := 99991
				for deadPID == selfPID || deadPID == liveSupPID || deadPID == liveHarPID || !errors.Is(syscall.Kill(deadPID, 0), syscall.ESRCH) {
					deadPID--
				}
				permPID := deadPID - 40
				for permPID == selfPID || permPID == liveSupPID || permPID == liveHarPID || !errors.Is(syscall.Kill(permPID, 0), syscall.ESRCH) {
					permPID--
				}

				liveSelfO := createInterruptedOrchestratorFixture(t, "uqf-self-o", start, deadPID-1)
				liveChildO := createInterruptedOrchestratorFixture(t, "uqf-child-o", start, deadPID-2)
				permO := createInterruptedOrchestratorFixture(t, "uqf-perm-o", start, deadPID-3)
				deadO := createInterruptedOrchestratorFixture(t, "uqf-dead-o", start, deadPID-4)

				// 1. Live selfPID lease-only worker & orchestrator.
				liveSelfW := createInterruptedWorkerFixture(t, "uqf-self-w", start, true)
				_ = os.Remove(filepath.Join(liveSelfW, "result.json"))
				_ = os.Remove(filepath.Join(liveSelfW, "supervisor.json"))
				_ = saveRecoveryRecord(liveSelfW, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "uqf-self-w", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-unix-qfail-1", PID: selfPID, Created: selfCreated,
						AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
					},
				})
				_ = os.Remove(filepath.Join(liveSelfO, "supervisor.json"))
				_ = saveRecoveryRecord(liveSelfO, &RecoveryRecord{
					Version: 1, Kind: "orch", Name: "uqf-self-o", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-unix-qfail-1", PID: selfPID, Created: selfCreated,
						AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
					},
				})

				// 2. Live child supervisor + live child harness worker & orchestrator.
				liveChildW := createInterruptedWorkerFixture(t, "uqf-child-w", start, true)
				_ = os.Remove(filepath.Join(liveChildW, "result.json"))
				writeDeadProcessFileWithToken(t, filepath.Join(liveChildW, "supervisor.json"), liveSupPID, liveSupTok)
				writeDeadProcessFileWithToken(t, filepath.Join(liveChildW, "harness.json"), liveHarPID, liveHarTok)
				_ = saveRecoveryRecord(liveChildW, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "uqf-child-w", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-unix-qfail-1", PID: liveSupPID, Created: liveSupTok,
						AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
					},
				})
				writeDeadProcessFileWithToken(t, filepath.Join(liveChildO, "supervisor.json"), liveSupPID, liveSupTok)
				writeDeadProcessFileWithToken(t, filepath.Join(liveChildO, "harness.json"), liveHarPID, liveHarTok)
				_ = saveRecoveryRecord(liveChildO, &RecoveryRecord{
					Version: 1, Kind: "orch", Name: "uqf-child-o", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-unix-qfail-1", PID: liveSupPID, Created: liveSupTok,
						AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
					},
				})

				// 3. Dead-supervisor worker whose harness.json is a live child encountering query failure -> SweepQueue MUST NOT unlink or kill!
				liveHarOnlyW := createInterruptedWorkerFixture(t, "uqf-haronly-w", start, false)
				writeDeadProcessFileWithToken(t, filepath.Join(liveHarOnlyW, "supervisor.json"), deadPID-5, selfCreated)
				writeDeadProcessFileWithToken(t, filepath.Join(liveHarOnlyW, "harness.json"), liveHarPID, liveHarTok)
				_ = saveRecoveryRecord(liveHarOnlyW, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "uqf-haronly-w", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-unix-qfail-0", PID: deadPID - 5, Created: selfCreated,
						AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
					},
				})

				// 4. Permission (EPERM) worker & orchestrator -> 0 launches.
				permW := createInterruptedWorkerFixture(t, "uqf-perm-w", start, true)
				_ = os.Remove(filepath.Join(permW, "result.json"))
				writeDeadProcessFileWithToken(t, filepath.Join(permW, "supervisor.json"), permPID, selfCreated)
				_ = saveRecoveryRecord(permW, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "uqf-perm-w", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-unix-qfail-0", PID: permPID, Created: selfCreated,
						AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
					},
				})
				writeDeadProcessFileWithToken(t, filepath.Join(permO, "supervisor.json"), permPID, selfCreated)
				_ = saveRecoveryRecord(permO, &RecoveryRecord{
					Version: 1, Kind: "orch", Name: "uqf-perm-o", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-unix-qfail-0", PID: permPID, Created: selfCreated,
						AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
					},
				})

				// 5. Positive genuinely gone controls + stale dead harness.json.
				deadW := createInterruptedWorkerFixture(t, "uqf-dead-w", start, false)
				writeDeadProcessFileWithToken(t, filepath.Join(deadW, "supervisor.json"), deadPID, selfCreated)
				_ = saveRecoveryRecord(deadW, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "uqf-dead-w", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-unix-qfail-0", PID: deadPID, Created: selfCreated,
						AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
					},
				})
				writeDeadProcessFileWithToken(t, filepath.Join(deadO, "supervisor.json"), deadPID-4, selfCreated)
				_ = saveRecoveryRecord(deadO, &RecoveryRecord{
					Version: 1, Kind: "orch", Name: "uqf-dead-o", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-unix-qfail-0", PID: deadPID - 4, Created: selfCreated,
						AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
					},
				})
				staleDeadHarW := createInterruptedWorkerFixture(t, "uqf-deadhar-w", start, false)
				_ = WriteJSON(filepath.Join(staleDeadHarW, "result.json"), Result{Start: start, End: start.Add(time.Minute), ExitCode: 0})
				writeDeadProcessFileWithToken(t, filepath.Join(staleDeadHarW, "harness.json"), deadPID-6, selfCreated)

				if err := os.MkdirAll(filepath.Join(Root(), ".queue"), 0o700); err != nil {
					t.Fatal(err)
				}

				unixKillProbe = func(pid int, sig syscall.Signal) error {
					if pid == permPID {
						return syscall.EPERM
					}
					return origKill(pid, sig)
				}
				var workerLaunches, orchLaunches []string
				runLauncher = func(d, name string) error {
					workerLaunches = append(workerLaunches, name)
					writeDeadProcessFileWithToken(t, filepath.Join(d, "supervisor.json"), selfPID, selfCreated)
					return nil
				}
				recoveryOrchestratorLauncher = func(name string) error {
					orchLaunches = append(orchLaunches, name)
					writeDeadProcessFileWithToken(t, filepath.Join(OrchestratorDir(name), "supervisor.json"), selfPID, selfCreated)
					return nil
				}

				failSelf := true
				linuxReadProcStat = func(pid int) ([]byte, error) {
					if pid == selfPID && !failSelf {
						return origLinuxRead(pid)
					}
					return nil, inj.err
				}
				psLstartOutput = func(ctx context.Context, pid int) ([]byte, error) {
					if pid == selfPID && !failSelf {
						return origPS(ctx, pid)
					}
					return nil, inj.err
				}
				darwinSysctlQueryErrorHook = func(pid int) error {
					if pid == selfPID && !failSelf {
						return nil
					}
					return inj.err
				}

				// Case A: Global failure (including selfPID!) with dead controls temporarily disabled -> SweepRecovery returns err==nil and 0 launches for uqf-self-w, uqf-self-o, uqf-child-w, uqf-child-o, uqf-perm-w, uqf-perm-o!
				if _, cerr := ControlItemRecovery("uqf-dead-w", true, false, "pause dead worker for global-self check"); cerr != nil {
					t.Fatal(cerr)
				}
				if _, cerr := ControlItemRecovery("o-uqf-dead-o", true, false, "pause dead orch for global-self check"); cerr != nil {
					t.Fatal(cerr)
				}
				repGlobal, err := SweepRecovery(context.Background())
				if err != nil || repGlobal.Recovered != 0 || len(workerLaunches) != 0 || len(orchLaunches) != 0 {
					t.Fatalf("%s: global query failure (including selfPID) launched live item: err=%v rep=%+v w=%v o=%v",
						inj.name, err, repGlobal, workerLaunches, orchLaunches)
				}
				if err := SweepQueue(); err != nil {
					t.Fatal(err)
				}
				if !exists(filepath.Join(liveHarOnlyW, "harness.json")) || !exists(filepath.Join(liveChildW, "harness.json")) {
					t.Fatalf("%s: SweepQueue unlinked live child harness.json under global query failure", inj.name)
				}
				if exists(filepath.Join(staleDeadHarW, "harness.json")) {
					t.Fatalf("%s: SweepQueue failed to unlink genuinely gone harness.json under global query failure", inj.name)
				}

				// Case B: Re-enable dead controls and allow sweeper selfPID to reserve admission.json while EVERY target PID (liveSupPID, liveHarPID, permPID, deadPID, deadPID-4, deadPID-5, deadPID-6) fails query with inj.err!
				failSelf = false
				writeDeadProcessFileWithToken(t, filepath.Join(staleDeadHarW, "harness.json"), deadPID-6, selfCreated)
				if _, cerr := ControlItemRecovery("uqf-dead-w", false, false, ""); cerr != nil {
					t.Fatal(cerr)
				}
				if _, cerr := ControlItemRecovery("o-uqf-dead-o", false, false, ""); cerr != nil {
					t.Fatal(cerr)
				}

				if err := sweepDiedRuns(context.Background(), start.Add(-time.Minute), func(context.Context, []string, Meta, Result) error { return nil }); err != nil {
					t.Fatal(err)
				}
				rep1, err := SweepRecovery(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if err := SweepQueue(); err != nil {
					t.Fatal(err)
				}
				var diedNotices []string
				if err := sweepDiedRuns(context.Background(), now, func(_ context.Context, _ []string, m Meta, _ Result) error {
					diedNotices = append(diedNotices, m.Name)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				setNow(now.Add(2 * time.Minute))
				rep2, err := SweepRecovery(context.Background())
				if err != nil {
					t.Fatal(err)
				}

				if rep1.Recovered != 2 || rep2.Recovered != 0 ||
					strings.Join(workerLaunches, ",") != "uqf-dead-w" ||
					strings.Join(orchLaunches, ",") != "uqf-dead-o" {
					t.Fatalf("%s: expected ONLY dead controls to recover once, got rep1=%+v rep2=%+v w=%v o=%v",
						inj.name, rep1, rep2, workerLaunches, orchLaunches)
				}
				if len(diedNotices) != 0 {
					t.Fatalf("%s: unexpected died notices: %v", inj.name, diedNotices)
				}
				for _, childPID := range []int{liveSupPID, liveHarPID} {
					if kerr := origKill(childPID, 0); kerr != nil {
						t.Fatalf("%s: live child PID %d was killed: %v", inj.name, childPID, kerr)
					}
				}
				for _, keepPath := range []string{
					filepath.Join(liveChildW, "supervisor.json"),
					filepath.Join(liveChildW, "harness.json"),
					filepath.Join(liveChildO, "supervisor.json"),
					filepath.Join(liveChildO, "harness.json"),
					filepath.Join(liveHarOnlyW, "harness.json"),
				} {
					if !exists(keepPath) {
						t.Fatalf("%s: protected process record deleted: %s", inj.name, keepPath)
					}
				}
				if exists(filepath.Join(staleDeadHarW, "harness.json")) {
					t.Fatalf("%s: SweepQueue failed to unlink genuinely gone harness.json", inj.name)
				}
			})
		}
	})
}

func spawnDisposableSleeperPID(t *testing.T) (pid int, reap func()) {
	t.Helper()
	cmd := exec.Command("sh", "-c", "exec sleep 60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	stop := func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Process.Kill()
			<-done
		}
	}
	t.Cleanup(stop)
	return cmd.Process.Pid, func() {
		stop()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if errors.Is(syscall.Kill(cmd.Process.Pid, 0), syscall.ESRCH) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestSubprocessOccupiedSlotConservativeCapacityAcrossAllPaths(t *testing.T) {
	// Rule: Every live or ambiguously potentially-live worker (via supervisor.json,
	// admission.json, or an active recovery.json lease when supervisor.json is
	// absent — including legacy unzoned ps -o lstart= tokens under arbitrary
	// POSIX TZ offsets like XST5:20:19 and kernel process-query failures such as
	// ESRCH/ENOENT/EIO/EPERM while kill(pid, 0) confirms the PID is still
	// present or EPERM) must conservatively hold its single slot across host cap,
	// class cap, managing-orchestrator concurrent_runs, normal admission, FIFO
	// queue draining, recovery sweeps/previews, and host capacity reports,
	// without granting signal authority or double-counting. Reaped/exited PIDs,
	// proven authoritative PID reuse, malformed records, and settled historical
	// terminal items must never hold a slot.
	t.Run("host_cap_and_fifo_across_tagged_legacy_query_and_missing_supervisor_leases", func(t *testing.T) {
		type occupiedMode struct {
			name       string
			darwinMode bool
			legacyTZ   bool
			queryErr   error
			noSupFile  bool
			wrongBoot  bool
			admOnly    bool
		}
		modes := []occupiedMode{
			{name: "current_authoritative"},
			{name: "legacy_ps_lstart_TZ_XST5_20_19", darwinMode: true, legacyTZ: true},
			{name: "query_failure_ESRCH", queryErr: syscall.ESRCH},
			{name: "query_failure_ENOENT", queryErr: syscall.ENOENT},
			{name: "query_failure_EIO", queryErr: syscall.EIO},
			{name: "query_failure_EPERM", queryErr: syscall.EPERM},
			{name: "missing_supervisor_lease_authoritative", noSupFile: true},
			{name: "missing_supervisor_lease_contradictory_boot", noSupFile: true, wrongBoot: true},
			{name: "missing_supervisor_lease_legacy_TZ_XST5_20_19", darwinMode: true, legacyTZ: true, noSupFile: true},
			{name: "missing_supervisor_lease_query_ESRCH", queryErr: syscall.ESRCH, noSupFile: true},
			{name: "ambiguous_admission_only", queryErr: syscall.ESRCH, admOnly: true},
		}

		for _, tc := range modes {
			t.Run(tc.name, func(t *testing.T) {
				setNow, setBoot := setupRecoveryEnv(t, "cap = 1\n[recovery]\nenabled = true\nmax_attempts = 3\n")
				setBoot("boot-occ-1")
				start := time.Date(2026, 12, 14, 17, 0, 0, 0, time.UTC)
				now := start.Add(3 * time.Minute)
				setNow(now)

				origGOOS := processIdentityGOOS
				origLinuxRead := linuxReadProcStat
				origPS := psLstartOutput
				origDarwinHook := darwinSysctlQueryErrorHook
				t.Cleanup(func() {
					processIdentityGOOS = origGOOS
					linuxReadProcStat = origLinuxRead
					psLstartOutput = origPS
					darwinSysctlQueryErrorHook = origDarwinHook
				})

				sleeperPID, reapSleeper := spawnDisposableSleeperPID(t)
				var occToken, selfToken string
				selfPID := os.Getpid()

				if tc.darwinMode {
					processIdentityGOOS = "darwin"
					// Switch Linux test binary to ps-backed tagged UTC for current identity and XST5:20:19 for legacy lstart.
					linuxReadProcStat = func(pid int) ([]byte, error) {
						return origLinuxRead(pid)
					}
					cmdPS := exec.Command("ps", "-p", strconv.Itoa(sleeperPID), "-o", "lstart=")
					cmdPS.Env = append(withoutTerminalEnv(os.Environ()), "LC_ALL=C", "LANG=C", "TZ=XST5:20:19")
					rawLegacy, err := cmdPS.Output()
					if err == nil {
						trimmed := strings.TrimSpace(string(rawLegacy))
						if _, canon, ok := parseCanonicalLstartProcessCreatedToken(trimmed); ok {
							occToken = canon
						}
					}
					if occToken == "" {
						occToken = "Mon Dec 14 11:40:19 2026"
					}
					var errSelf error
					_, selfToken, errSelf = currentProcessIdentity()
					if errSelf != nil {
						t.Fatal(errSelf)
					}
				} else {
					var err error
					occToken, err = processIdentity(sleeperPID)
					if err != nil {
						t.Fatal(err)
					}
					_, selfToken, err = currentProcessIdentity()
					if err != nil {
						t.Fatal(err)
					}
				}

				occDir := createInterruptedWorkerFixture(t, "occ-holder", start, true)
				_ = WriteJSON(filepath.Join(occDir, "result.json"), Result{
					Start: start, End: start.Add(time.Minute), ExitCode: 0, Outcome: OutcomeDone,
					Branch: "d/occ-holder", SpanID: "1111111111111111",
				})
				_ = os.Remove(filepath.Join(occDir, "supervisor.json"))
				_ = os.Remove(filepath.Join(occDir, "recovery.json"))

				leaseBoot := "boot-occ-1"
				if tc.wrongBoot {
					leaseBoot = "boot-occ-0"
				}
				switch {
				case tc.admOnly:
					writeDeadProcessFileWithToken(t, filepath.Join(occDir, "admission.json"), sleeperPID, occToken)
				case tc.noSupFile:
					_ = saveRecoveryRecord(occDir, &RecoveryRecord{
						Version: 1, Kind: "run", Name: "occ-holder", Status: "active", FirstSeenAt: start,
						Active: &RecoveryLease{
							BootID: leaseBoot, PID: sleeperPID, Created: occToken,
							AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
						},
					})
				default:
					writeDeadProcessFileWithToken(t, filepath.Join(occDir, "supervisor.json"), sleeperPID, occToken)
				}

				waitingDir := createInterruptedWorkerFixture(t, "occ-waiting", start, false)
				// Ensure waitingDir's dead PID token matches the active processIdentityGOOS.
				deadWaitPID := 99991
				for deadWaitPID == selfPID || deadWaitPID == sleeperPID || !errors.Is(syscall.Kill(deadWaitPID, 0), syscall.ESRCH) {
					deadWaitPID--
				}
				deadTok := testDeadBootToken()
				writeDeadProcessFileWithToken(t, filepath.Join(waitingDir, "supervisor.json"), deadWaitPID, deadTok)
				_ = saveRecoveryRecord(waitingDir, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "occ-waiting", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-occ-0", PID: deadWaitPID, Created: deadTok,
						AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
					},
				})

				if tc.queryErr != nil {
					linuxReadProcStat = func(pid int) ([]byte, error) {
						if pid == sleeperPID {
							return nil, tc.queryErr
						}
						return origLinuxRead(pid)
					}
					psLstartOutput = func(ctx context.Context, pid int) ([]byte, error) {
						if pid == sleeperPID {
							return nil, tc.queryErr
						}
						return origPS(ctx, pid)
					}
					darwinSysctlQueryErrorHook = func(pid int) error {
						if pid == sleeperPID {
							return tc.queryErr
						}
						return nil
					}
				}

				// Verify ambiguous variants withhold signal authority and never kill sleeperPID.
				if tc.legacyTZ || tc.queryErr != nil {
					if !tc.noSupFile && !tc.admOnly {
						supFile := filepath.Join(occDir, "supervisor.json")
						if processRecordLive(supFile) || !processRecordMayBeLive(supFile) {
							t.Fatalf("expected ambiguous mayBeLive=true live=false, got live=%v may=%v", processRecordLive(supFile), processRecordMayBeLive(supFile))
						}
					}
					writeDeadProcessFileWithToken(t, filepath.Join(occDir, "harness.json"), sleeperPID, occToken)
					_ = stopHarness(occDir)
					_ = interruptHarness(occDir)
					if err := syscall.Kill(sleeperPID, 0); err != nil {
						t.Fatalf("signal authority leaked to ambiguous PID %d: %v", sleeperPID, err)
					}
					_ = os.Remove(filepath.Join(occDir, "harness.json"))
				}

				var launches []string
				runLauncher = func(d, name string) error {
					launches = append(launches, name)
					writeDeadProcessFileWithToken(t, filepath.Join(d, "supervisor.json"), selfPID, selfToken)
					return nil
				}

				// 1. Host report, SelectHost, show, and LocalActivity all reflect 1 occupied slot, 0 free.
				lsFull, err := Handle(Request{Action: "list"})
				if err != nil {
					t.Fatal(err)
				}
				if lsFull.Cap != 1 || lsFull.Running != 1 || lsFull.Free != 0 {
					t.Fatalf("list expected cap=1 running=1 free=0, got cap=%d running=%d free=%d", lsFull.Cap, lsFull.Running, lsFull.Free)
				}
				if _, selErr := SelectHost(Config{Hosts: map[string]Host{"local": {Local: true, Cap: 1}}}, map[string]Response{"local": lsFull}); selErr == nil {
					t.Fatal("SelectHost selected a full host whose slot is occupied")
				}
				showOcc, err := Handle(Request{Action: "show", Name: "occ-holder"})
				if err != nil || !showOcc.Active {
					t.Fatalf("show occ-holder expected Active=true, got active=%v err=%v", showOcc.Active, err)
				}
				actFull, err := LocalActivity()
				if err != nil || actFull.HeadlessRuns != 1 {
					t.Fatalf("LocalActivity expected 1 headless run, got %+v err=%v", actFull, err)
				}

				// 2. PreviewRecovery and repeated SweepRecovery sweeps defer occ-waiting as host full (0 launches).
				prev, err := PreviewRecovery(context.Background())
				if err != nil || prev.Recovered != 0 || prev.Deferred != 1 || len(launches) != 0 {
					t.Fatalf("PreviewRecovery expected 1 deferred and 0 launches, got prev=%+v err=%v launches=%v", prev, err, launches)
				}
				rep1, err := SweepRecovery(context.Background())
				if err != nil || rep1.Recovered != 0 || rep1.Deferred != 1 || len(launches) != 0 {
					t.Fatalf("sweep 1 launched waiting despite occupied slot: rep=%+v err=%v launches=%v", rep1, err, launches)
				}
				setNow(now.Add(time.Minute))
				rep2, err := SweepRecovery(context.Background())
				if err != nil || rep2.Recovered != 0 || rep2.Deferred != 1 || len(launches) != 0 {
					t.Fatalf("sweep 2 launched waiting despite occupied slot: rep=%+v err=%v launches=%v", rep2, err, launches)
				}

				// 3. Normal start enqueues into .queue, SweepQueue keeps it waiting, and validator/rework refuse as host full.
				qOrder := "---\nname: occ-queued\nhost: local\nrepo: kit\nbase: main\nharness: codex\n---\nQueued work.\n## Acceptance\n- ok\n"
				qParsed, qParseErr := Parse(qOrder)
				if qParseErr != nil {
					t.Fatal(qParseErr)
				}
				qResp, err := Handle(Request{Action: "start", Name: "occ-queued", Order: qOrder, Meta: Meta{Order: qParsed}})
				if err != nil || !strings.Contains(qResp.Message, "queued occ-queued") || len(launches) != 0 {
					t.Fatalf("normal start did not enqueue while slot occupied: resp=%+v err=%v launches=%v", qResp, err, launches)
				}
				if err := SweepQueue(); err != nil {
					t.Fatal(err)
				}
				qEntries, err := queueEntries()
				if err != nil || len(qEntries) != 1 || !strings.Contains(qEntries[0].Waiting, "host full") || len(launches) != 0 {
					t.Fatalf("SweepQueue drained FIFO despite occupied slot: entries=%+v err=%v launches=%v", qEntries, err, launches)
				}
				valOrder := qParsed
				valOrder.Name = "occ-waiting-v1"
				valReq := Request{
					Action: "start", Name: "occ-waiting-v1", Order: qOrder,
					Meta: Meta{Order: valOrder, Parent: "occ-waiting", ParentHostName: "local", Revision: "abc"},
				}
				if _, verr := Handle(valReq); verr == nil || !strings.Contains(verr.Error(), "host full") {
					t.Fatalf("validator start bypassed occupied slot: %v", verr)
				}

				// Remove queued entry so recovery alone claims the single slot once sleeper is reaped.
				_ = os.Remove(queuePath("occ-queued"))

				// 4. Reap the disposable sleep child -> slot frees immediately, waiting recovers ONCE, second sweep adds 0 launches.
				reapSleeper()
				lsFree, err := Handle(Request{Action: "list"})
				if err != nil || lsFree.Running != 0 || lsFree.Free != 1 {
					t.Fatalf("reaped sleeper did not free slot: running=%d free=%d err=%v", lsFree.Running, lsFree.Free, err)
				}
				setNow(now.Add(2 * time.Minute))
				repFree, err := SweepRecovery(context.Background())
				if err != nil || repFree.Recovered != 1 || strings.Join(launches, ",") != "occ-waiting" {
					t.Fatalf("expected occ-waiting to recover once after child reaped, got rep=%+v err=%v launches=%v", repFree, err, launches)
				}
				setNow(now.Add(3 * time.Minute))
				repAfter, err := SweepRecovery(context.Background())
				if err != nil || repAfter.Recovered != 0 || len(launches) != 1 {
					t.Fatalf("post-recovery sweep added duplicate launch: rep=%+v err=%v launches=%v", repAfter, err, launches)
				}
			})
		}
	})

	t.Run("class_cap_orchestrator_concurrency_count_once_and_live_orchestrators", func(t *testing.T) {
		cfg := "cap = 4\n[classes]\ngpu = 1\n[recovery]\nenabled = true\nmax_attempts = 3\n"
		setNow, setBoot := setupRecoveryEnv(t, cfg)
		setBoot("boot-occ-shared-1")
		start := time.Date(2026, 12, 14, 17, 15, 0, 0, time.UTC)
		now := start.Add(2 * time.Minute)
		setNow(now)

		origLinuxRead := linuxReadProcStat
		origPS := psLstartOutput
		origDarwinHook := darwinSysctlQueryErrorHook
		origSender := orchestratorNoticeSender
		orchestratorNoticeSender = func(context.Context, OrchestratorNotice) error { return nil }
		t.Cleanup(func() {
			linuxReadProcStat = origLinuxRead
			psLstartOutput = origPS
			darwinSysctlQueryErrorHook = origDarwinHook
			orchestratorNoticeSender = origSender
		})

		sleeperPID, reapSleeper := spawnDisposableSleeperPID(t)
		occTok, err := processIdentity(sleeperPID)
		if err != nil {
			t.Fatal(err)
		}
		orchSleeperPID, _ := spawnDisposableSleeperPID(t)
		orchTok, err := processIdentity(orchSleeperPID)
		if err != nil {
			t.Fatal(err)
		}
		selfPID, selfTok, err := currentProcessIdentity()
		if err != nil {
			t.Fatal(err)
		}

		// Apply managing orchestrator with concurrent_runs: 1 covering mgd-occ and mgd-wait.
		orchSpec := "---\nkind: orchestrator\nname: cap-mgr\ngoal: Manage bounded runs\nmode: loop\nevery: 20m\nuntil: goal\nmax_lifetime: 24h\nharness: codex\nreply: owner\nmanages:\n  runs: {names: [mgd-occ, mgd-wait, mgd-new]}\n  repos: [kit]\nauthority: [dispatch, rework, retry, say]\nbudget: {concurrent_runs: 1, runs_per_day: 10}\n---\nManage.\n"
		if _, err := ApplyOrchestrator(orchSpec, false); err != nil {
			t.Fatal(err)
		}
		orchDir := OrchestratorDir("cap-mgr")
		_ = os.Remove(filepath.Join(orchDir, "supervisor.json"))
		_ = saveRecoveryRecord(orchDir, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "cap-mgr", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-occ-shared-1", PID: orchSleeperPID, Created: orchTok,
				AttemptStart: start, Phase: "waiting", Round: 1, UpdatedAt: start,
			},
		})

		// Occupied run mgd-occ in class gpu with BOTH supervisor.json, admission.json, AND Active lease (tests count-once too!).
		occDir := createInterruptedWorkerFixture(t, "mgd-occ", start, true)
		var occMeta Meta
		_ = readJSON(filepath.Join(occDir, "meta.json"), &occMeta)
		occMeta.Class = "gpu"
		_ = WriteJSON(filepath.Join(occDir, "meta.json"), occMeta)
		_ = WriteJSON(filepath.Join(occDir, "result.json"), Result{
			Start: start, End: start.Add(time.Minute), ExitCode: 0, Outcome: OutcomeDone,
			Branch: "d/mgd-occ", SpanID: "1111111111111111",
		})
		writeDeadProcessFileWithToken(t, filepath.Join(occDir, "supervisor.json"), sleeperPID, occTok)
		writeDeadProcessFileWithToken(t, filepath.Join(occDir, "admission.json"), sleeperPID, occTok)
		_ = saveRecoveryRecord(occDir, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "mgd-occ", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-occ-shared-1", PID: sleeperPID, Created: occTok,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})

		// Waiting gpu worker (unmanaged) + waiting cpu worker (managed by cap-mgr).
		gpuWaitDir := createInterruptedWorkerFixture(t, "gpu-wait", start, false)
		var gwMeta Meta
		_ = readJSON(filepath.Join(gpuWaitDir, "meta.json"), &gwMeta)
		gwMeta.Class = "gpu"
		_ = WriteJSON(filepath.Join(gpuWaitDir, "meta.json"), gwMeta)

		mgdWaitDir := createInterruptedWorkerFixture(t, "mgd-wait", start, false)
		_ = mgdWaitDir

		// Inject ESRCH query failure on both live sleeper PIDs while kill(pid, 0) succeeds.
		linuxReadProcStat = func(pid int) ([]byte, error) {
			if pid == sleeperPID || pid == orchSleeperPID {
				return nil, syscall.ESRCH
			}
			return origLinuxRead(pid)
		}
		psLstartOutput = func(ctx context.Context, pid int) ([]byte, error) {
			if pid == sleeperPID || pid == orchSleeperPID {
				return nil, syscall.ESRCH
			}
			return origPS(ctx, pid)
		}
		darwinSysctlQueryErrorHook = func(pid int) error {
			if pid == sleeperPID || pid == orchSleeperPID {
				return syscall.ESRCH
			}
			return nil
		}

		// Verify count-once: mgd-occ has 3 ambiguous records + orchestrator has 1 ambiguous lease -> Running == 1, Orchestrators == 1.
		occMap, err := occupiedRuns()
		if err != nil || len(occMap) != 1 || !occMap["mgd-occ"] {
			t.Fatalf("expected mgd-occ counted exactly once in occupiedRuns, got %v err=%v", occMap, err)
		}
		ls, err := Handle(Request{Action: "list"})
		if err != nil || ls.Running != 1 || ls.Free != 3 || ls.Orchestrators != 1 {
			t.Fatalf("expected running=1 free=3 orchestrators=1, got running=%d free=%d orch=%d err=%v", ls.Running, ls.Free, ls.Orchestrators, err)
		}

		// Class reservation probe and orchestrator concurrent_runs admission both refuse while mgd-occ occupies the slot.
		gpuProbeOrder := "---\nname: probe-gpu\nhost: local\nrepo: kit\nclass: gpu\nharness: codex\n---\nProbe.\n## Acceptance\n- ok\n"
		if _, cerr := Handle(Request{Action: "start", Name: "probe-gpu", Order: gpuProbeOrder, AdmissionOnly: true, ReserveClass: true}); !errors.Is(cerr, errClassFull) {
			t.Fatalf("reserveClassSlot bypassed ambiguous occupied class slot: %v", cerr)
		}
		mgdNewOrder := "---\nname: mgd-new\nhost: local\nrepo: kit\nharness: codex\n---\nManaged new.\n## Acceptance\n- ok\n"
		mgdParsed, mgdParseErr := Parse(mgdNewOrder)
		if mgdParseErr != nil {
			t.Fatal(mgdParseErr)
		}
		if _, merr := Handle(Request{Action: "start", Name: "mgd-new", Order: mgdNewOrder, Meta: Meta{Order: mgdParsed}, Orchestrator: "cap-mgr"}); merr == nil || !strings.Contains(merr.Error(), "concurrent_runs budget exhausted") {
			t.Fatalf("orchestrator admission bypassed ambiguous occupied concurrent_runs slot: %v", merr)
		}
		inv := map[string]Response{"local": ls}
		loadedSpec, _ := LoadOrchestrator("cap-mgr")
		if oerr := reserveOrchestratorInventoryCounts(loadedSpec, inv); oerr == nil || !strings.Contains(oerr.Error(), "concurrent_runs budget exhausted") {
			t.Fatalf("owner inventory concurrent_runs bypassed ambiguous occupied worker: %v", oerr)
		}

		var launches []string
		runLauncher = func(d, name string) error {
			launches = append(launches, name)
			writeDeadProcessFileWithToken(t, filepath.Join(d, "supervisor.json"), selfPID, selfTok)
			return nil
		}

		// SweepRecovery defers BOTH gpu-wait (class gpu full) and mgd-wait (managing orchestrator concurrent_runs full)!
		rep1, err := SweepRecovery(context.Background())
		if err != nil || rep1.Recovered != 0 || rep1.Deferred != 2 || len(launches) != 0 {
			t.Fatalf("expected both gpu-wait and mgd-wait deferred while mgd-occ occupied, got rep=%+v err=%v launches=%v", rep1, err, launches)
		}

		// Reaping sleeperPID frees BOTH the gpu class slot and cap-mgr's concurrent_runs slot -> both recover once!
		reapSleeper()
		setNow(now.Add(time.Minute))
		rep2, err := SweepRecovery(context.Background())
		if err != nil || rep2.Recovered != 2 || len(launches) != 2 {
			t.Fatalf("expected gpu-wait and mgd-wait to recover once after slot freed, got rep=%+v err=%v launches=%v", rep2, err, launches)
		}
	})

	t.Run("genuine_pid_reuse_dead_malformed_and_settled_historical_items_never_occupy_slot", func(t *testing.T) {
		setNow, setBoot := setupRecoveryEnv(t, "cap = 1\n[recovery]\nenabled = true\nmax_attempts = 3\n")
		setBoot("boot-occ-clean-1")
		start := time.Date(2026, 12, 14, 17, 30, 0, 0, time.UTC)
		now := start.Add(5 * time.Minute)
		setNow(now)

		sleeperPID, _ := spawnDisposableSleeperPID(t)
		actualSleeperTok, err := processIdentity(sleeperPID)
		if err != nil {
			t.Fatal(err)
		}
		reusedTok := testDeadBootToken()
		if processCreatedTokensEqual(reusedTok, actualSleeperTok) {
			reusedTok = testAltDeadBootToken()
		}
		selfPID, selfTok, err := currentProcessIdentity()
		if err != nil {
			t.Fatal(err)
		}
		deadPID := 99991
		for deadPID == selfPID || deadPID == sleeperPID || !errors.Is(syscall.Kill(deadPID, 0), syscall.ESRCH) {
			deadPID--
		}

		// 1. Genuine PID reuse on live sleeperPID (with supervisor.json AND with missing supervisor.json + Active lease).
		reuseSup := createInterruptedWorkerFixture(t, "hist-reuse-sup", start, true)
		_ = WriteJSON(filepath.Join(reuseSup, "result.json"), Result{Start: start, End: start.Add(time.Minute), ExitCode: 1, Branch: "d/hist-reuse-sup", SpanID: "1111111111111111"})
		writeDeadProcessFileWithToken(t, filepath.Join(reuseSup, "supervisor.json"), sleeperPID, reusedTok)

		reuseLease := createInterruptedWorkerFixture(t, "hist-reuse-lease", start, true)
		_ = os.Remove(filepath.Join(reuseLease, "supervisor.json"))
		_ = WriteJSON(filepath.Join(reuseLease, "result.json"), Result{Start: start, End: start.Add(time.Minute), ExitCode: 1, Branch: "d/hist-reuse-lease", SpanID: "1111111111111111"})
		_ = saveRecoveryRecord(reuseLease, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "hist-reuse-lease", Status: "skipped", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-occ-clean-0", PID: sleeperPID, Created: reusedTok,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})

		// 2. Dead reaped child control.
		reapedChildPID, reapNow := spawnDisposableSleeperPID(t)
		reapedTok, err := processIdentity(reapedChildPID)
		if err != nil {
			t.Fatal(err)
		}
		reapNow()
		deadCtrl := createInterruptedWorkerFixture(t, "hist-dead-ctrl", start, true)
		_ = WriteJSON(filepath.Join(deadCtrl, "result.json"), Result{Start: start, End: start.Add(time.Minute), ExitCode: 1, Branch: "d/hist-dead-ctrl", SpanID: "1111111111111111"})
		writeDeadProcessFileWithToken(t, filepath.Join(deadCtrl, "supervisor.json"), reapedChildPID, reapedTok)

		// 3. Malformed records without a valid live PID (truncated JSON, dead PID with malformed token)
		// and settled historical skipped/closed items with malformed token on live sleeperPID:
		// blocks self launch, MUST NOT steal global capacity slot!
		malSup := createInterruptedWorkerFixture(t, "hist-mal-sup", start, true)
		_ = os.WriteFile(filepath.Join(malSup, "supervisor.json"), []byte("{\n"), 0600)

		malDeadHar := createInterruptedWorkerFixture(t, "hist-mal-dead-har", start, true)
		_ = os.Remove(filepath.Join(malDeadHar, "supervisor.json"))
		writeDeadProcessFileWithToken(t, filepath.Join(malDeadHar, "harness.json"), deadPID, "!")

		malSettledLease := createInterruptedWorkerFixture(t, "hist-mal-lease", start, true)
		_ = os.Remove(filepath.Join(malSettledLease, "supervisor.json"))
		_ = WriteJSON(filepath.Join(malSettledLease, "result.json"), Result{
			Start: start, End: start.Add(time.Minute), ExitCode: 1, Branch: "d/hist-mal-lease", SpanID: "1111111111111111",
		})
		_ = saveRecoveryRecord(malSettledLease, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "hist-mal-lease", Status: "skipped", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-occ-clean-1", PID: sleeperPID, Created: "!",
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})

		// 4. Settled historical closed & stopped+ended items even if an ambiguous query failure hits sleeperPID.
		closedHist := createInterruptedWorkerFixture(t, "hist-closed", start, true)
		_ = WriteJSON(filepath.Join(closedHist, "result.json"), Result{
			Start: start, End: start.Add(time.Minute), ExitCode: 1, Branch: "d/hist-closed", SpanID: "1111111111111111",
			ClosedAt: start.Add(2 * time.Minute), ClosedBy: "local:hev", ClosedReason: "historical",
		})
		writeDeadProcessFileWithToken(t, filepath.Join(closedHist, "supervisor.json"), deadPID, reusedTok)

		// 5. One eligible interrupted waiting worker -> MUST get the single cap=1 slot and launch once!
		eligible := createInterruptedWorkerFixture(t, "eligible-waiter", start, false)
		writeDeadProcessFileWithToken(t, filepath.Join(eligible, "supervisor.json"), deadPID, reusedTok)
		_ = saveRecoveryRecord(eligible, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "eligible-waiter", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-occ-clean-0", PID: deadPID, Created: reusedTok,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})

		occ, err := occupiedRuns()
		if err != nil || len(occ) != 0 {
			t.Fatalf("expected 0 occupied slots from reused/dead/malformed/closed items, got %v err=%v", occ, err)
		}

		var launches []string
		runLauncher = func(d, name string) error {
			launches = append(launches, name)
			writeDeadProcessFileWithToken(t, filepath.Join(d, "supervisor.json"), selfPID, selfTok)
			return nil
		}

		rep1, err := SweepRecovery(context.Background())
		if err != nil || rep1.Recovered != 1 || strings.Join(launches, ",") != "eligible-waiter" {
			t.Fatalf("expected eligible-waiter to recover once with cap=1, got rep=%+v err=%v launches=%v", rep1, err, launches)
		}
		if err := syscall.Kill(sleeperPID, 0); err != nil {
			t.Fatalf("reused live sleeperPID %d was harmed: %v", sleeperPID, err)
		}
	})
}

func TestWorkerHarnessAndCrossRecordOccupancyProbes(t *testing.T) {
	findDeadPID := func(t *testing.T, avoid ...int) int {
		t.Helper()
		avoidSet := map[int]bool{os.Getpid(): true}
		for _, p := range avoid {
			avoidSet[p] = true
		}
		cand := 99991
		for avoidSet[cand] || !errors.Is(syscall.Kill(cand, 0), syscall.ESRCH) {
			cand--
		}
		return cand
	}

	// 1. Exact regression for TestIndependentDisabledLeaseCapacity + re-enable justified orphan cleanup without self-blocking.
	t.Run("disabled_lease_with_dead_supervisor_and_live_harness_blocks_cap_until_reenabled_cleanup", func(t *testing.T) {
		cfg := "cap = 1\n[classes]\ngpu = 1\n[recovery]\nenabled = true\nmax_attempts = 3\n"
		setNow, setBoot := setupRecoveryEnv(t, cfg)
		setBoot("boot-v16-dis-1")
		start := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
		now := start.Add(2 * time.Minute)
		setNow(now)

		origSender := orchestratorNoticeSender
		orchestratorNoticeSender = func(context.Context, OrchestratorNotice) error { return nil }
		t.Cleanup(func() { orchestratorNoticeSender = origSender })

		sleeperPID, _ := spawnDisposableSleeperPID(t)
		harTok, err := processIdentity(sleeperPID)
		if err != nil {
			t.Fatal(err)
		}
		selfPID, selfTok, err := currentProcessIdentity()
		if err != nil {
			t.Fatal(err)
		}
		deadSupPID := findDeadPID(t, sleeperPID)
		deadTok := testDeadBootToken()

		orchSpec := "---\nkind: orchestrator\nname: v16-mgr\ngoal: Manage bounded runs\nmode: loop\nevery: 20m\nuntil: goal\nmax_lifetime: 24h\nharness: codex\nreply: owner\nmanages:\n  runs: {names: [a-disabled, b-ready, c-new]}\n  repos: [kit]\nauthority: [dispatch, rework, retry, say]\nbudget: {concurrent_runs: 1, runs_per_day: 10}\n---\nManage.\n"
		if _, err := ApplyOrchestrator(orchSpec, false); err != nil {
			t.Fatal(err)
		}

		aDir := createInterruptedWorkerFixture(t, "a-disabled", start, false)
		var aMeta Meta
		_ = readJSON(filepath.Join(aDir, "meta.json"), &aMeta)
		aMeta.Class = "gpu"
		_ = WriteJSON(filepath.Join(aDir, "meta.json"), aMeta)
		writeDeadProcessFileWithToken(t, filepath.Join(aDir, "supervisor.json"), deadSupPID, deadTok)
		writeDeadProcessFileWithToken(t, filepath.Join(aDir, "harness.json"), sleeperPID, harTok)
		_ = saveRecoveryRecord(aDir, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "a-disabled", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-v16-dis-1", PID: deadSupPID, Created: deadTok,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		if _, err := ControlItemRecovery("a-disabled", true, false, "operator hold"); err != nil {
			t.Fatal(err)
		}

		bDir := createInterruptedWorkerFixture(t, "b-ready", start, false)
		var bMeta Meta
		_ = readJSON(filepath.Join(bDir, "meta.json"), &bMeta)
		bMeta.Class = "gpu"
		_ = WriteJSON(filepath.Join(bDir, "meta.json"), bMeta)
		deadBPID := findDeadPID(t, sleeperPID, deadSupPID)
		writeDeadProcessFileWithToken(t, filepath.Join(bDir, "supervisor.json"), deadBPID, deadTok)
		_ = saveRecoveryRecord(bDir, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "b-ready", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-v16-dis-0", PID: deadBPID, Created: deadTok,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})

		var launches []string
		runLauncher = func(d, name string) error {
			if name == "b-ready" && syscall.Kill(sleeperPID, 0) == nil {
				t.Fatalf("admitted b-ready while a-disabled harness PID %d was still live", sleeperPID)
			}
			launches = append(launches, name)
			writeDeadProcessFileWithToken(t, filepath.Join(d, "supervisor.json"), selfPID, selfTok)
			return nil
		}

		// Host report, show, LocalActivity, class reservation, orchestrator concurrency, queue, launch recheck, and SweepRecovery all see Running=1 Free=0.
		ls, err := Handle(Request{Action: "list"})
		if err != nil || ls.Cap != 1 || ls.Running != 1 || ls.Free != 0 {
			t.Fatalf("expected cap=1 running=1 free=0, got cap=%d running=%d free=%d err=%v", ls.Cap, ls.Running, ls.Free, err)
		}
		showA, err := Handle(Request{Action: "show", Name: "a-disabled"})
		if err != nil || !showA.Active {
			t.Fatalf("expected show a-disabled Active=true, got active=%v err=%v", showA.Active, err)
		}
		if act, err := LocalActivity(); err != nil || act.HeadlessRuns != 1 {
			t.Fatalf("expected LocalActivity HeadlessRuns=1, got %+v err=%v", act, err)
		}
		gpuProbe := "---\nname: probe-gpu\nhost: local\nrepo: kit\nclass: gpu\nharness: codex\n---\nProbe.\n## Acceptance\n- ok\n"
		if _, cerr := Handle(Request{Action: "start", Name: "probe-gpu", Order: gpuProbe, AdmissionOnly: true, ReserveClass: true}); !errors.Is(cerr, errClassFull) {
			t.Fatalf("expected errClassFull while disabled run's harness is alive, got %v", cerr)
		}
		cOrder := "---\nname: c-new\nhost: local\nrepo: kit\nharness: codex\n---\nNew.\n## Acceptance\n- ok\n"
		cParsed, _ := Parse(cOrder)
		qResp, err := Handle(Request{Action: "start", Name: "c-new", Order: cOrder, Meta: Meta{Order: cParsed}, Orchestrator: "v16-mgr"})
		if err != nil || !strings.Contains(qResp.Message, "queued c-new") {
			t.Fatalf("expected c-new queued while slot occupied by harness, got resp=%+v err=%v", qResp, err)
		}
		if err := SweepQueue(); err != nil {
			t.Fatal(err)
		}
		if entries, err := queueEntries(); err != nil || len(entries) != 1 || !strings.Contains(entries[0].Waiting, "host full") {
			t.Fatalf("SweepQueue drained c-new over live disabled harness: %+v err=%v", entries, err)
		}
		_ = os.Remove(queuePath("c-new"))
		if _, closeErr := Handle(Request{Action: "close", Name: "a-disabled", Note: "attempt close"}); closeErr == nil || !strings.Contains(closeErr.Error(), "stop running order before close") {
			t.Fatalf("expected close to refuse while harness is alive, got %v", closeErr)
		}

		// Direct launch recheck on b-ready must defer on host capacity.
		recheckOut, err := recoverWorkerLocked("b-ready", bDir, "", "boot-v16-dis-1", false, Config{Cap: 1}, now)
		if err != nil || !strings.Contains(recheckOut.deferredReason, "host full") || len(launches) != 0 {
			t.Fatalf("direct launch recheck failed to defer b-ready: out=%+v err=%v launches=%v", recheckOut, err, launches)
		}

		prev1, err := PreviewRecovery(context.Background())
		if err != nil || prev1.Recovered != 0 || prev1.Deferred != 1 || len(launches) != 0 {
			t.Fatalf("PreviewRecovery expected 0 recovered 1 deferred, got %+v err=%v", prev1, err)
		}
		rep1, err := SweepRecovery(context.Background())
		if err != nil || rep1.Recovered != 0 || rep1.Deferred != 1 || len(launches) != 0 {
			t.Fatalf("SweepRecovery 1 admitted b-ready while disabled worker harness alive: rep=%+v err=%v launches=%v", rep1, err, launches)
		}
		setNow(now.Add(time.Minute))
		rep2, err := SweepRecovery(context.Background())
		if err != nil || rep2.Recovered != 0 || rep2.Deferred != 1 || len(launches) != 0 {
			t.Fatalf("SweepRecovery 2 admitted b-ready while disabled worker harness alive: rep=%+v err=%v launches=%v", rep2, err, launches)
		}
		if err := syscall.Kill(sleeperPID, 0); err != nil {
			t.Fatalf("disabled worker's live harness PID %d was killed: %v", sleeperPID, err)
		}

		// Re-enable a-disabled -> PreviewRecovery does NOT self-block a-disabled, and SweepRecovery reaps orphan then launches a-disabled once (keeping b-ready deferred at cap=1).
		if _, err := ControlItemRecovery("a-disabled", false, false, "resume"); err != nil {
			t.Fatal(err)
		}
		setNow(now.Add(2 * time.Minute))
		prev2, err := PreviewRecovery(context.Background())
		if err != nil || prev2.Recovered != 1 || prev2.Deferred != 1 {
			t.Fatalf("PreviewRecovery after re-enable self-blocked a-disabled or failed to defer b-ready: %+v err=%v", prev2, err)
		}
		rep3, err := SweepRecovery(context.Background())
		if err != nil || rep3.Recovered != 1 || rep3.Deferred != 1 || strings.Join(launches, ",") != "a-disabled" {
			t.Fatalf("expected justified orphan cleanup then a-disabled recovery once with b-ready deferred, got rep=%+v err=%v launches=%v", rep3, err, launches)
		}
		if !errors.Is(syscall.Kill(sleeperPID, 0), syscall.ESRCH) {
			t.Fatalf("expected re-enabled eligible worker's orphaned harness PID %d to be reaped", sleeperPID)
		}
		setNow(now.Add(3 * time.Minute))
		rep4, err := SweepRecovery(context.Background())
		if err != nil || rep4.Recovered != 0 || len(launches) != 1 {
			t.Fatalf("repeated sweep duplicated launch: rep=%+v err=%v launches=%v", rep4, err, launches)
		}
	})

	// 2. Table-driven cross-record probes across Linux & simulated Darwin, covering harness-only, ambiguous,
	// malformed-identity with live PID, cross-record dead+live, count-once across all 4 records, live supervisor control,
	// empty-slot/dead/reused/orchestrator-separation zero-slot controls, and legacy FIFO orphan cleanup.
	type probeCase struct {
		name           string
		darwinMode     bool
		legacyTZ       bool
		queryErr       error
		malformedLive  bool
		setupOccupied  func(t *testing.T, occDir string, start time.Time, livePID, deadPID int, liveTok, deadTok string)
		expectOccupied bool
	}
	probes := []probeCase{
		{
			name:           "harness_only_live",
			expectOccupied: true,
			setupOccupied: func(t *testing.T, occDir string, _ time.Time, livePID, _ int, liveTok, _ string) {
				_ = os.Remove(filepath.Join(occDir, "supervisor.json"))
				_ = os.Remove(filepath.Join(occDir, "recovery.json"))
				_ = os.Remove(filepath.Join(occDir, "result.json"))
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "harness.json"), livePID, liveTok)
			},
		},
		{
			name:           "harness_only_darwin_legacy_XST5_20_19",
			darwinMode:     true,
			legacyTZ:       true,
			expectOccupied: true,
			setupOccupied: func(t *testing.T, occDir string, _ time.Time, livePID, _ int, liveTok, _ string) {
				_ = os.Remove(filepath.Join(occDir, "supervisor.json"))
				_ = os.Remove(filepath.Join(occDir, "recovery.json"))
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "harness.json"), livePID, liveTok)
			},
		},
		{
			name:           "harness_only_query_ESRCH_on_live_pid",
			queryErr:       syscall.ESRCH,
			expectOccupied: true,
			setupOccupied: func(t *testing.T, occDir string, _ time.Time, livePID, _ int, liveTok, _ string) {
				_ = os.Remove(filepath.Join(occDir, "supervisor.json"))
				_ = os.Remove(filepath.Join(occDir, "recovery.json"))
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "harness.json"), livePID, liveTok)
			},
		},
		{
			name:           "harness_malformed_identity_with_live_pid",
			malformedLive:  true,
			expectOccupied: true,
			setupOccupied: func(t *testing.T, occDir string, _ time.Time, livePID, _ int, _, _ string) {
				_ = os.Remove(filepath.Join(occDir, "supervisor.json"))
				_ = os.Remove(filepath.Join(occDir, "recovery.json"))
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "harness.json"), livePID, "!")
			},
		},
		{
			name:           "supervisor_malformed_identity_with_live_pid",
			malformedLive:  true,
			expectOccupied: true,
			setupOccupied: func(t *testing.T, occDir string, _ time.Time, livePID, _ int, _, _ string) {
				_ = os.Remove(filepath.Join(occDir, "recovery.json"))
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "supervisor.json"), livePID, "!")
			},
		},
		{
			name:           "admission_malformed_identity_with_live_pid",
			malformedLive:  true,
			expectOccupied: true,
			setupOccupied: func(t *testing.T, occDir string, _ time.Time, livePID, _ int, _, _ string) {
				_ = os.Remove(filepath.Join(occDir, "supervisor.json"))
				_ = os.Remove(filepath.Join(occDir, "recovery.json"))
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "admission.json"), livePID, "!")
			},
		},
		{
			name:           "active_lease_malformed_identity_with_live_pid",
			malformedLive:  true,
			expectOccupied: true,
			setupOccupied: func(t *testing.T, occDir string, start time.Time, livePID, _ int, _, _ string) {
				_ = os.Remove(filepath.Join(occDir, "supervisor.json"))
				_ = saveRecoveryRecord(occDir, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "a-holder", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-v16-probe-1", PID: livePID, Created: "!",
						AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
					},
				})
			},
		},
		{
			name:           "cross_dead_supervisor_dead_lease_live_unexplained_harness",
			expectOccupied: true,
			setupOccupied: func(t *testing.T, occDir string, start time.Time, livePID, deadPID int, liveTok, deadTok string) {
				// Mismatched dead supervisor vs dead lease -> unexplained live harness; recovery skips without killing, slot MUST stay reserved!
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "supervisor.json"), deadPID, deadTok)
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "harness.json"), livePID, liveTok)
				_ = saveRecoveryRecord(occDir, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "a-holder", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-v16-probe-0", PID: deadPID - 1, Created: deadTok,
						AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
					},
				})
			},
		},
		{
			name:           "live_supervisor_control_with_dead_harness",
			expectOccupied: true,
			setupOccupied: func(t *testing.T, occDir string, _ time.Time, livePID, deadPID int, liveTok, deadTok string) {
				_ = os.Remove(filepath.Join(occDir, "recovery.json"))
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "supervisor.json"), livePID, liveTok)
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "harness.json"), deadPID, deadTok)
			},
		},
		{
			name:           "all_four_records_live_counts_exactly_once",
			expectOccupied: true,
			setupOccupied: func(t *testing.T, occDir string, start time.Time, livePID, _ int, liveTok, _ string) {
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "admission.json"), livePID, liveTok)
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "supervisor.json"), livePID, liveTok)
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "harness.json"), livePID, liveTok)
				_ = saveRecoveryRecord(occDir, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "a-holder", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-v16-probe-1", PID: livePID, Created: liveTok,
						AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
					},
				})
			},
		},
		{
			name:           "empty_slot_control",
			expectOccupied: false,
			setupOccupied: func(t *testing.T, occDir string, _ time.Time, _, _ int, _, _ string) {
				_ = os.RemoveAll(occDir)
			},
		},
		{
			name:           "dead_and_reused_harness_supervisor_lease_plus_live_orchestrator_zero_worker_slots",
			expectOccupied: false,
			setupOccupied: func(t *testing.T, occDir string, start time.Time, livePID, deadPID int, _, deadTok string) {
				// Proved PID reuse on livePID in harness.json + dead PID in supervisor.json + live mid-round orchestrator with its own harness.json!
				_ = WriteJSON(filepath.Join(occDir, "result.json"), Result{
					Start: start, End: start.Add(time.Minute), ExitCode: 0, Outcome: OutcomeDone,
					Branch: "d/a-holder", SpanID: "1111111111111111",
				})
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "supervisor.json"), deadPID, deadTok)
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "harness.json"), livePID, deadTok)
				_ = os.Remove(filepath.Join(occDir, "recovery.json"))

				orchSpec := "---\nkind: orchestrator\nname: sep-orch\ngoal: Separate from worker slots\nmode: loop\nevery: 20m\nuntil: goal\nmax_lifetime: 24h\nharness: codex\nreply: owner\nmanages:\n  runs: {names: [other]}\n  repos: [kit]\nauthority: [dispatch]\n---\nLoop.\n"
				if _, err := ApplyOrchestrator(orchSpec, false); err != nil {
					t.Fatal(err)
				}
				orchDir := OrchestratorDir("sep-orch")
				actualLiveTok, err := processIdentity(livePID)
				if err != nil {
					t.Fatal(err)
				}
				writeDeadProcessFileWithToken(t, filepath.Join(orchDir, "supervisor.json"), livePID, actualLiveTok)
				writeDeadProcessFileWithToken(t, filepath.Join(orchDir, "harness.json"), livePID, actualLiveTok)
			},
		},
	}

	for _, tc := range probes {
		t.Run(tc.name, func(t *testing.T) {
			setNow, setBoot := setupRecoveryEnv(t, "cap = 1\n[classes]\ngpu = 1\n[recovery]\nenabled = true\nmax_attempts = 3\n")
			setBoot("boot-v16-probe-1")
			start := time.Date(2026, 12, 14, 18, 10, 0, 0, time.UTC)
			now := start.Add(2 * time.Minute)
			setNow(now)

			origGOOS := processIdentityGOOS
			origLinuxRead := linuxReadProcStat
			origPS := psLstartOutput
			origDarwinHook := darwinSysctlQueryErrorHook
			t.Cleanup(func() {
				processIdentityGOOS = origGOOS
				linuxReadProcStat = origLinuxRead
				psLstartOutput = origPS
				darwinSysctlQueryErrorHook = origDarwinHook
			})

			sleeperPID, reapSleeper := spawnDisposableSleeperPID(t)
			deadPID := findDeadPID(t, sleeperPID)

			var liveTok, selfTok, deadTok string
			selfPID := os.Getpid()
			if tc.darwinMode {
				processIdentityGOOS = "darwin"
				cmdPS := exec.Command("ps", "-p", strconv.Itoa(sleeperPID), "-o", "lstart=")
				cmdPS.Env = append(withoutTerminalEnv(os.Environ()), "LC_ALL=C", "LANG=C", "TZ=XST5:20:19")
				if rawLegacy, err := cmdPS.Output(); err == nil {
					if _, canon, ok := parseCanonicalLstartProcessCreatedToken(strings.TrimSpace(string(rawLegacy))); ok {
						liveTok = canon
					}
				}
				if liveTok == "" {
					liveTok = "Mon Dec 14 12:50:19 2026"
				}
				var err error
				_, selfTok, err = currentProcessIdentity()
				if err != nil {
					t.Fatal(err)
				}
				deadTok = "utc:2025-01-02T03:04:05.000000Z"
			} else {
				var err error
				liveTok, err = processIdentity(sleeperPID)
				if err != nil {
					t.Fatal(err)
				}
				_, selfTok, err = currentProcessIdentity()
				if err != nil {
					t.Fatal(err)
				}
				deadTok = testDeadBootToken()
				if processCreatedTokensEqual(deadTok, liveTok) {
					deadTok = testAltDeadBootToken()
				}
			}

			occDir := createInterruptedWorkerFixture(t, "a-holder", start, true)
			var occMeta Meta
			_ = readJSON(filepath.Join(occDir, "meta.json"), &occMeta)
			occMeta.Class = "gpu"
			_ = WriteJSON(filepath.Join(occDir, "meta.json"), occMeta)
			_ = WriteJSON(filepath.Join(occDir, "result.json"), Result{
				Start: start, End: start.Add(time.Minute), ExitCode: 0, Outcome: OutcomeDone,
				Branch: "d/a-holder", SpanID: "1111111111111111",
			})
			tc.setupOccupied(t, occDir, start, sleeperPID, deadPID, liveTok, deadTok)

			bDir := createInterruptedWorkerFixture(t, "b-waiting", start, false)
			var bMeta Meta
			_ = readJSON(filepath.Join(bDir, "meta.json"), &bMeta)
			bMeta.Class = "gpu"
			_ = WriteJSON(filepath.Join(bDir, "meta.json"), bMeta)
			deadBPID := findDeadPID(t, sleeperPID, deadPID)
			writeDeadProcessFileWithToken(t, filepath.Join(bDir, "supervisor.json"), deadBPID, deadTok)
			_ = saveRecoveryRecord(bDir, &RecoveryRecord{
				Version: 1, Kind: "run", Name: "b-waiting", Status: "active", FirstSeenAt: start,
				Active: &RecoveryLease{
					BootID: "boot-v16-probe-0", PID: deadBPID, Created: deadTok,
					AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
				},
			})

			if tc.queryErr != nil {
				linuxReadProcStat = func(pid int) ([]byte, error) {
					if pid == sleeperPID {
						return nil, tc.queryErr
					}
					return origLinuxRead(pid)
				}
				psLstartOutput = func(ctx context.Context, pid int) ([]byte, error) {
					if pid == sleeperPID {
						return nil, tc.queryErr
					}
					return origPS(ctx, pid)
				}
				darwinSysctlQueryErrorHook = func(pid int) error {
					if pid == sleeperPID {
						return tc.queryErr
					}
					return nil
				}
			}

			var launches []string
			runLauncher = func(d, name string) error {
				launches = append(launches, name)
				writeDeadProcessFileWithToken(t, filepath.Join(d, "supervisor.json"), selfPID, selfTok)
				return nil
			}

			ls, err := Handle(Request{Action: "list"})
			if err != nil {
				t.Fatal(err)
			}
			if !tc.expectOccupied {
				if ls.Running != 0 || ls.Free != 1 {
					t.Fatalf("expected Running=0 Free=1, got running=%d free=%d orch=%d", ls.Running, ls.Free, ls.Orchestrators)
				}
				if tc.name == "dead_and_reused_harness_supervisor_lease_plus_live_orchestrator_zero_worker_slots" && ls.Orchestrators != 1 {
					t.Fatalf("expected LiveOrchestrators=1 while worker Running=0, got %+v", ls)
				}
				rep1, err := SweepRecovery(context.Background())
				if err != nil || rep1.Recovered != 1 || strings.Join(launches, ",") != "b-waiting" {
					t.Fatalf("expected b-waiting to recover once, got rep=%+v err=%v launches=%v", rep1, err, launches)
				}
				setNow(now.Add(time.Minute))
				rep2, err := SweepRecovery(context.Background())
				if err != nil || rep2.Recovered != 0 || len(launches) != 1 {
					t.Fatalf("expected 0 launches on second sweep, got rep=%+v err=%v launches=%v", rep2, err, launches)
				}
				return
			}

			if ls.Running != 1 || ls.Free != 0 {
				t.Fatalf("expected Running=1 Free=0, got running=%d free=%d", ls.Running, ls.Free)
			}
			// Sweep 1, Sweep 2, and direct launch recheck must all defer b-waiting without killing sleeperPID.
			rep1, err := SweepRecovery(context.Background())
			if err != nil || rep1.Recovered != 0 || rep1.Deferred != 1 || len(launches) != 0 {
				t.Fatalf("sweep 1 launched b-waiting over occupied slot: rep=%+v err=%v launches=%v", rep1, err, launches)
			}
			setNow(now.Add(time.Minute))
			rep2, err := SweepRecovery(context.Background())
			if err != nil || rep2.Recovered != 0 || rep2.Deferred != 1 || len(launches) != 0 {
				t.Fatalf("sweep 2 launched b-waiting over occupied slot: rep=%+v err=%v launches=%v", rep2, err, launches)
			}
			recheckOut, err := recoverWorkerLocked("b-waiting", bDir, "", "boot-v16-probe-1", false, Config{Cap: 1}, now.Add(time.Minute))
			if err != nil || !strings.Contains(recheckOut.deferredReason, "host full") || len(launches) != 0 {
				t.Fatalf("launch recheck failed to defer b-waiting: out=%+v err=%v launches=%v", recheckOut, err, launches)
			}
			if err := syscall.Kill(sleeperPID, 0); err != nil {
				t.Fatalf("sleeperPID %d was killed without authority: %v", sleeperPID, err)
			}

			// Reap sleeperPID -> slot frees immediately, b-waiting recovers once, next sweep adds 0 launches.
			reapSleeper()
			lsFree, err := Handle(Request{Action: "list"})
			if err != nil || lsFree.Running != 0 || lsFree.Free != 1 {
				t.Fatalf("reaping sleeperPID did not free slot: running=%d free=%d err=%v", lsFree.Running, lsFree.Free, err)
			}
			setNow(now.Add(2 * time.Minute))
			rep3, err := SweepRecovery(context.Background())
			if err != nil || rep3.Recovered != 1 || strings.Join(launches, ",") != "b-waiting" {
				t.Fatalf("expected b-waiting to recover once after reap, got rep=%+v err=%v launches=%v", rep3, err, launches)
			}
			setNow(now.Add(3 * time.Minute))
			rep4, err := SweepRecovery(context.Background())
			if err != nil || rep4.Recovered != 0 || len(launches) != 1 {
				t.Fatalf("post-recovery sweep added duplicate launch: rep=%+v err=%v launches=%v", rep4, err, launches)
			}
		})
	}

	// 3. Justified legacy FIFO queue orphan cleanup does not self-block when owner is unenrolled legacy.
	t.Run("legacy_orphan_harness_reserves_slot_until_justified_sweep_queue_cleanup_admits_fifo", func(t *testing.T) {
		setNow, setBoot := setupRecoveryEnv(t, "cap = 1\n[recovery]\nenabled = true\nmax_attempts = 3\n")
		setBoot("boot-v16-fifo-1")
		start := time.Date(2026, 12, 14, 18, 15, 0, 0, time.UTC)
		setNow(start.Add(2 * time.Minute))

		sleeperPID, _ := spawnDisposableSleeperPID(t)
		harTok, err := processIdentity(sleeperPID)
		if err != nil {
			t.Fatal(err)
		}
		selfPID, selfTok, err := currentProcessIdentity()
		if err != nil {
			t.Fatal(err)
		}

		legDir := createInterruptedWorkerFixture(t, "legacy-orphan", start, true)
		_ = WriteJSON(filepath.Join(legDir, "result.json"), Result{
			Start: start, End: start.Add(time.Minute), ExitCode: 1, Branch: "d/legacy-orphan", SpanID: "1111111111111111",
		})
		_ = os.Remove(filepath.Join(legDir, "supervisor.json"))
		_ = os.Remove(filepath.Join(legDir, "recovery.json"))
		writeDeadProcessFileWithToken(t, filepath.Join(legDir, "harness.json"), sleeperPID, harTok)

		var launches []string
		runLauncher = func(d, name string) error {
			launches = append(launches, name)
			writeDeadProcessFileWithToken(t, filepath.Join(d, "supervisor.json"), selfPID, selfTok)
			return nil
		}

		source := filepath.Join(t.TempDir(), "fifo-src")
		initGitWorktreeFixture(t, source, "main")
		repo := filepath.Join(t.TempDir(), "fifo-repo")
		if _, err := command("", "git", "clone", source, repo); err != nil {
			t.Fatal(err)
		}

		// Direct start sees Running=1 from legacy-orphan's live harness.json and enqueues into .queue.
		qOrder := "---\nname: fifo-next\nhost: local\nrepo: " + filepath.ToSlash(repo) + "\nbase: main\nharness: codex\n---\nNext.\n## Acceptance\n- ok\n"
		qParsed, _ := Parse(qOrder)
		qResp, err := Handle(Request{Action: "start", Name: "fifo-next", Order: qOrder, Meta: Meta{Order: qParsed}})
		if err != nil || !strings.Contains(qResp.Message, "queued fifo-next") || len(launches) != 0 {
			t.Fatalf("expected fifo-next queued while legacy-orphan harness alive, got resp=%+v err=%v launches=%v", qResp, err, launches)
		}
		// SweepQueue performs justified legacy orphan cleanup (reaps & unlinks harness.json) and admits fifo-next!
		if err := SweepQueue(); err != nil {
			t.Fatal(err)
		}
		if !errors.Is(syscall.Kill(sleeperPID, 0), syscall.ESRCH) {
			t.Fatalf("expected SweepQueue to reap legacy orphan harness PID %d", sleeperPID)
		}
		if strings.Join(launches, ",") != "fifo-next" {
			t.Fatalf("expected fifo-next admitted after justified orphan cleanup, got launches=%v", launches)
		}
	})
}
