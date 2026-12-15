package dispatch

import (
	"context"
	"errors"
	"golang.org/x/sys/windows"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestWindowsContainmentFlags(t *testing.T) {
	if windowsHarnessFlags()&windows.CREATE_SUSPENDED == 0 {
		t.Fatal("harness must not execute before job assignment")
	}
}

func TestWindowsWrappedHarnessCommandLine(t *testing.T) {
	c := harnessCommand([]string{`C:\Program Files\launcher.exe`, "-File", `C:\tools\with creds.ps1`, "-FilePath"}, `C:\Program Files\codex.exe`, []string{"exec", `say "hello"`, `C:\path with spaces\`})
	configureHarnessCommandLine(c)
	got := c.SysProcAttr.CmdLine
	want := `"C:\Program Files\launcher.exe" -File "C:\tools\with creds.ps1" -FilePath -- "C:\Program Files\codex.exe" exec "say \"hello\"" "C:\path with spaces\\"`
	if got != want {
		t.Fatalf("command line:\n%s\nwant:\n%s", got, want)
	}
}

func TestPowerShellFileSentinel(t *testing.T) {
	pwsh, err := exec.LookPath("pwsh.exe")
	if err != nil {
		t.Skip("PowerShell 7 not installed")
	}
	script := filepath.Join(t.TempDir(), "args.ps1")
	os.WriteFile(script, []byte(`if ($args.Count -ne 3 -or $args[0] -cne '--' -or $args[1] -cne 'codex' -or $args[2] -cne 'two words') { exit 3 }`), 0600)
	c := exec.Command(pwsh, "-NoProfile", "-File", script, "--", "codex", "two words")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("sentinel lost: %v %s", err, out)
	}
}

func TestWindowsAmendStopTerminatesHarnessTree(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(Root(), "example")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	child := exec.Command("cmd.exe", "/c", "ping -n 60 127.0.0.1 >NUL")
	startTestChild(t, child)
	// Admitting this child must not permit probes of other live processes.
	if _, err := created(os.Getppid()); err == nil {
		t.Fatal("foreign process probe accepted while child is owned")
	}
	if err := recordHarness(dir, child); err != nil {
		t.Fatal(err)
	}
	if err := stopAttempt(dir, "example"); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil {
		t.Fatal("harness exited successfully instead of being terminated")
	}
	if _, err := os.Stat(filepath.Join(dir, "stop")); err != nil {
		t.Fatal(err)
	}
}

// m1: closing the notification job terminates a descendant the sender left
// behind, whether the sender exits zero or runs past its deadline.
func TestWindowsNotificationReapsDescendant(t *testing.T) {
	if _, err := exec.LookPath("powershell.exe"); err != nil {
		t.Skip("Windows PowerShell not installed")
	}
	for name, tc := range map[string]struct {
		tail    string
		timeout time.Duration
		fails   bool
	}{
		"success": {"exit 0", orchestratorNoticeTimeout, false},
		"timeout": {"Start-Sleep 600", 10 * time.Second, true},
	} {
		t.Run(name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "descendant.pid")
			script := "$p = Start-Process -FilePath ping.exe -ArgumentList '-n','600','127.0.0.1' -NoNewWindow -PassThru; " +
				"Set-Content -Path '" + pidFile + "' -Value $p.Id; " + tc.tail
			done := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
				defer cancel()
				done <- executeNotification(ctx, []string{"powershell.exe", "-NoProfile", "-Command", script}, true)
			}()
			select {
			case err := <-done:
				if (err != nil) != tc.fails {
					t.Fatalf("error %v, want failure %v", err, tc.fails)
				}
			case <-time.After(40 * time.Second):
				t.Fatal("notice send hung")
			}
			b, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil || pid <= 0 {
				t.Fatalf("descendant pid %q", b)
			}
			for i := 0; ; i++ {
				if _, err := processCreated(pid); err != nil {
					return
				}
				if i == 40 {
					_ = exec.Command("taskkill", "/PID", strconv.Itoa(pid), "/F").Run()
					t.Fatalf("sender returned but descendant %d remains alive", pid)
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
	}
}

func TestWindowsProcessQueryErrorsFailClosedAsAmbiguous(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 16\n")
	setBoot("boot-win-query-2")
	start := time.Date(2026, 12, 14, 13, 50, 0, 0, time.UTC)
	now := start.Add(2 * time.Minute)
	setNow(now)

	prevCreated := created
	prevImage := processImage
	t.Cleanup(func() {
		created = prevCreated
		processImage = prevImage
	})

	queryErrByPID := map[int]error{
		51001: windows.ERROR_INVALID_HANDLE,
		51002: windows.ERROR_NOT_ENOUGH_MEMORY,
		51003: windows.ERROR_GEN_FAILURE,
		51004: errors.New("GetExitCodeProcess failed"),
		51005: errors.New("GetProcessTimes failed"),
		51007: windows.ERROR_FILE_NOT_FOUND,
		51008: windows.ERROR_PATH_NOT_FOUND,
	}
	zeroTimestampPID := 51006
	deadParamPID := 51011
	deadExitedPID := 51012

	created = func(pid int) (uint64, error) {
		if err, ok := queryErrByPID[pid]; ok {
			return 0, err
		}
		if pid == zeroTimestampPID {
			return 0, nil
		}
		if pid == deadParamPID {
			return 0, windows.ERROR_INVALID_PARAMETER
		}
		if pid == deadExitedPID {
			return 0, errWindowsProcessExited
		}
		return prevCreated(pid)
	}

	const validTok = "134101920000000000"
	const validTokNum = 134101920000000000

	for pid, qerr := range queryErrByPID {
		if got := inspectProcessIdentity(pid, validTok); got != processRecordAmbiguous {
			t.Fatalf("PID %d with unexpected query error %v classified as %v, want processRecordAmbiguous", pid, qerr, got)
		}
		recPath := filepath.Join(t.TempDir(), "probe-"+strconv.Itoa(pid)+".json")
		if err := WriteJSON(recPath, pidRecord{PID: pid, Created: validTokNum}); err != nil {
			t.Fatal(err)
		}
		if !processRecordMayBeLive(recPath) || !processRecordBlocksLaunch(recPath) || !processRecordUnknownOrMalformed(recPath) {
			t.Fatalf("PID %d with unexpected query error %v must be treated as may-be-live and block launch", pid, qerr)
		}
	}
	if got := inspectProcessIdentity(zeroTimestampPID, validTok); got != processRecordAmbiguous {
		t.Fatalf("zero timestamp query classified as %v, want processRecordAmbiguous", got)
	}
	for _, pid := range []int{deadParamPID, deadExitedPID} {
		if got := inspectProcessIdentity(pid, validTok); got != processRecordDead {
			t.Fatalf("proven gone PID %d classified as %v, want processRecordDead", pid, got)
		}
	}

	// Negative worker & orchestrator leases whose PID encounters unexpected query errors (without supervisor.json) -> 0 launches!
	negW := createInterruptedWorkerFixture(t, "win-qerr-neg-w", start, true)
	_ = os.Remove(filepath.Join(negW, "supervisor.json"))
	_ = saveRecoveryRecord(negW, &RecoveryRecord{
		Version: 1, Kind: "run", Name: "win-qerr-neg-w", Status: "active", FirstSeenAt: start,
		Active: &RecoveryLease{
			BootID: "boot-win-query-1", PID: 51004, Created: validTok,
			AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
		},
	})
	negO := createInterruptedOrchestratorFixture(t, "win-qerr-neg-o", start, deadParamPID)
	_ = os.Remove(filepath.Join(negO, "supervisor.json"))
	_ = saveRecoveryRecord(negO, &RecoveryRecord{
		Version: 1, Kind: "orch", Name: "win-qerr-neg-o", Status: "active", FirstSeenAt: start,
		Active: &RecoveryLease{
			BootID: "boot-win-query-1", PID: 51005, Created: validTok,
			AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
		},
	})

	// Negative worker with dead lease but harness.json encountering unexpected query error -> SweepQueue must NOT unlink, 0 launches!
	negHarW := createInterruptedWorkerFixture(t, "win-qerr-har-w", start, true)
	_ = os.Remove(filepath.Join(negHarW, "supervisor.json"))
	_ = saveRecoveryRecord(negHarW, &RecoveryRecord{
		Version: 1, Kind: "run", Name: "win-qerr-har-w", Status: "active", FirstSeenAt: start,
		Active: &RecoveryLease{
			BootID: "boot-win-query-1", PID: deadParamPID, Created: validTok,
			AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
		},
	})
	if err := WriteJSON(filepath.Join(negHarW, "harness.json"), pidRecord{PID: 51001, Created: validTokNum}); err != nil {
		t.Fatal(err)
	}

	// Positive controls with proven dead PIDs (ERROR_INVALID_PARAMETER and errWindowsProcessExited) -> both recover once!
	posW := createInterruptedWorkerFixture(t, "win-qerr-pos-w", start, true)
	_ = os.Remove(filepath.Join(posW, "supervisor.json"))
	_ = saveRecoveryRecord(posW, &RecoveryRecord{
		Version: 1, Kind: "run", Name: "win-qerr-pos-w", Status: "active", FirstSeenAt: start,
		Active: &RecoveryLease{
			BootID: "boot-win-query-1", PID: deadParamPID, Created: validTok,
			AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
		},
	})
	posO := createInterruptedOrchestratorFixture(t, "win-qerr-pos-o", start, deadExitedPID)
	_ = os.Remove(filepath.Join(posO, "supervisor.json"))
	_ = saveRecoveryRecord(posO, &RecoveryRecord{
		Version: 1, Kind: "orch", Name: "win-qerr-pos-o", Status: "active", FirstSeenAt: start,
		Active: &RecoveryLease{
			BootID: "boot-win-query-1", PID: deadExitedPID, Created: validTok,
			AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
		},
	})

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

	rep1, err := SweepRecovery(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := SweepQueue(); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(negHarW, "harness.json")) {
		t.Fatal("SweepQueue unlinked harness.json whose Windows query failed with ERROR_INVALID_HANDLE")
	}
	if rep1.Recovered != 2 ||
		strings.Join(workerLaunches, ",") != "win-qerr-pos-w" ||
		strings.Join(orchLaunches, ",") != "win-qerr-pos-o" {
		t.Fatalf("expected ONLY proven-dead controls to recover, got rep=%+v w=%v o=%v", rep1, workerLaunches, orchLaunches)
	}
	setNow(now.Add(time.Minute))
	if rep2, err := SweepRecovery(context.Background()); err != nil || rep2.Recovered != 0 || len(workerLaunches) != 1 || len(orchLaunches) != 1 {
		t.Fatalf("second sweep after SweepQueue launched ambiguous Windows item: err=%v rep=%+v w=%v o=%v",
			err, rep2, workerLaunches, orchLaunches)
	}
}

func TestWindowsOccupiedSlotAmbiguousAndLeaseCapacity(t *testing.T) {
	setNow, setBoot := setupRecoveryEnv(t, "cap = 1\n[classes]\ngpu = 1\n[recovery]\nenabled = true\nmax_attempts = 3\n")
	setBoot("boot-win-occ-1")
	start := time.Date(2026, 12, 14, 17, 25, 0, 0, time.UTC)
	now := start.Add(2 * time.Minute)
	setNow(now)

	prevCreated := created
	prevImage := processImage
	t.Cleanup(func() {
		created = prevCreated
		processImage = prevImage
	})

	const occPID = 61001
	const deadWaitPID = 61002
	const validTok = "134101920000000000"
	const validTokNum = 134101920000000000

	occErr := error(windows.ERROR_FILE_NOT_FOUND)
	created = func(pid int) (uint64, error) {
		if pid == occPID {
			return 0, occErr
		}
		if pid == deadWaitPID {
			return 0, windows.ERROR_INVALID_PARAMETER
		}
		return prevCreated(pid)
	}

	// Missing supervisor.json with ambiguous Active lease in recovery.json holds the single cap=1 / gpu=1 slot once.
	occDir := createInterruptedWorkerFixture(t, "win-occ-lease", start, true)
	var occMeta Meta
	_ = readJSON(filepath.Join(occDir, "meta.json"), &occMeta)
	occMeta.Class = "gpu"
	_ = WriteJSON(filepath.Join(occDir, "meta.json"), occMeta)
	_ = WriteJSON(filepath.Join(occDir, "result.json"), Result{
		Start: start, End: start.Add(time.Minute), ExitCode: 0, Outcome: OutcomeDone,
		Branch: "d/win-occ-lease", SpanID: "1111111111111111",
	})
	_ = os.Remove(filepath.Join(occDir, "supervisor.json"))
	_ = saveRecoveryRecord(occDir, &RecoveryRecord{
		Version: 1, Kind: "run", Name: "win-occ-lease", Status: "active", FirstSeenAt: start,
		Active: &RecoveryLease{
			BootID: "boot-win-occ-1", PID: occPID, Created: validTok,
			AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
		},
	})

	waitDir := createInterruptedWorkerFixture(t, "win-occ-wait", start, false)
	var waitMeta Meta
	_ = readJSON(filepath.Join(waitDir, "meta.json"), &waitMeta)
	waitMeta.Class = "gpu"
	_ = WriteJSON(filepath.Join(waitDir, "meta.json"), waitMeta)
	_ = WriteJSON(filepath.Join(waitDir, "supervisor.json"), pidRecord{PID: deadWaitPID, Created: validTokNum})
	_ = saveRecoveryRecord(waitDir, &RecoveryRecord{
		Version: 1, Kind: "run", Name: "win-occ-wait", Status: "active", FirstSeenAt: start,
		Active: &RecoveryLease{
			BootID: "boot-win-occ-0", PID: deadWaitPID, Created: validTok,
			AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
		},
	})

	var launches []string
	runLauncher = func(d, name string) error {
		launches = append(launches, name)
		return writeProcessRecord(filepath.Join(d, "supervisor.json"), os.Getpid())
	}

	ls, err := Handle(Request{Action: "list"})
	if err != nil || ls.Running != 1 || ls.Free != 0 {
		t.Fatalf("expected Running=1 Free=0 under ambiguous Windows lease, got running=%d free=%d err=%v", ls.Running, ls.Free, err)
	}
	rep1, err := SweepRecovery(context.Background())
	if err != nil || rep1.Recovered != 0 || rep1.Deferred != 1 || len(launches) != 0 {
		t.Fatalf("expected win-occ-wait deferred while ambiguous Windows lease occupied slot, got rep=%+v err=%v launches=%v", rep1, err, launches)
	}

	// Once occPID exits (ERROR_INVALID_PARAMETER), the slot frees and win-occ-wait recovers once.
	occErr = windows.ERROR_INVALID_PARAMETER
	setNow(now.Add(time.Minute))
	rep2, err := SweepRecovery(context.Background())
	if err != nil || rep2.Recovered != 1 || strings.Join(launches, ",") != "win-occ-wait" {
		t.Fatalf("expected win-occ-wait to recover once after occPID exited, got rep=%+v err=%v launches=%v", rep2, err, launches)
	}

	// Surviving harness.json (only record remaining) also reserves the cap=1 slot until exited.
	harAlive := true
	const harPID = 61003
	created = func(pid int) (uint64, error) {
		if pid == occPID || pid == deadWaitPID {
			return 0, windows.ERROR_INVALID_PARAMETER
		}
		if pid == harPID {
			if harAlive {
				return validTokNum, nil
			}
			return 0, windows.ERROR_INVALID_PARAMETER
		}
		return prevCreated(pid)
	}
	harOnlyDir := createInterruptedWorkerFixture(t, "win-har-only", start, true)
	_ = os.Remove(filepath.Join(harOnlyDir, "supervisor.json"))
	_ = os.Remove(filepath.Join(harOnlyDir, "recovery.json"))
	_ = WriteJSON(filepath.Join(harOnlyDir, "harness.json"), pidRecord{PID: harPID, Created: validTokNum})
	_ = os.Remove(filepath.Join(waitDir, "supervisor.json"))

	lsHar, err := Handle(Request{Action: "list"})
	if err != nil || lsHar.Running != 2 || lsHar.Free != 0 {
		t.Fatalf("expected win-har-only + recovered win-occ-wait Running=2 Free=0, got running=%d free=%d err=%v", lsHar.Running, lsHar.Free, err)
	}
	harAlive = false
	lsHarDead, err := Handle(Request{Action: "list"})
	if err != nil || lsHarDead.Running != 1 {
		t.Fatalf("expected exited win-har-only to release slot (Running=1), got running=%d err=%v", lsHarDead.Running, err)
	}
}
