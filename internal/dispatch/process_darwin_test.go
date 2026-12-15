//go:build darwin

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hev/kit/internal/testenv"
	"golang.org/x/sys/unix"
)

func TestDarwinNativeKernelProcessIdentityAndReviewLegacyPOSIX(t *testing.T) {
	t.Run("darwin_sysctl_zero_results_wrong_pid_invalid_stat_out_of_range_pid_and_zombie", func(t *testing.T) {
		selfPID, selfCreated, err := currentProcessIdentity()
		if err != nil {
			t.Fatal(err)
		}
		origSlice := darwinSysctlKinfoProcSlice
		origKill := darwinKillProbe
		t.Cleanup(func() {
			darwinSysctlKinfoProcSlice = origSlice
			darwinKillProbe = origKill
		})

		realProcs, err := origSlice("kern.proc.pid", selfPID)
		if err != nil || len(realProcs) != 1 {
			t.Fatalf("origSlice(selfPID): len=%d err=%v", len(realProcs), err)
		}

		// 1. Zero results while kill(pid, 0) says present (nil) or EPERM -> MUST be Ambiguous, never Dead!
		darwinSysctlKinfoProcSlice = func(string, ...int) ([]unix.KinfoProc, error) { return nil, nil }
		for _, kerr := range []error{nil, syscall.EPERM} {
			darwinKillProbe = func(int, syscall.Signal) error { return kerr }
			if got := inspectProcessIdentity(selfPID, selfCreated); got != processRecordAmbiguous {
				t.Fatalf("zero sysctl results with kill=%v: got %v, want Ambiguous", kerr, got)
			}
		}
		// Zero results when kill(pid, 0) returns ESRCH -> genuinely Dead!
		darwinKillProbe = func(int, syscall.Signal) error { return syscall.ESRCH }
		if _, alive, serr := darwinKernelProcessStat(selfPID); !isUnixProcessGoneError(serr) || alive {
			t.Fatalf("zero sysctl results with ESRCH: alive=%v err=%v, want errProcessExited", alive, serr)
		}

		// 2. Wrong PID in returned KinfoProc while process is present -> Ambiguous, never Dead!
		darwinKillProbe = origKill
		darwinSysctlKinfoProcSlice = func(string, ...int) ([]unix.KinfoProc, error) {
			cp := realProcs[0]
			cp.Proc.P_pid = int32(selfPID + 1)
			return []unix.KinfoProc{cp}, nil
		}
		if got := inspectProcessIdentity(selfPID, selfCreated); got != processRecordAmbiguous {
			t.Fatalf("wrong P_pid while live: got %v, want Ambiguous", got)
		}

		// 3. Invalid P_stat == 0 while process is present -> Ambiguous, never Dead!
		darwinSysctlKinfoProcSlice = func(string, ...int) ([]unix.KinfoProc, error) {
			cp := realProcs[0]
			cp.Proc.P_stat = 0
			return []unix.KinfoProc{cp}, nil
		}
		if got := inspectProcessIdentity(selfPID, selfCreated); got != processRecordAmbiguous {
			t.Fatalf("P_stat == 0 while live: got %v, want Ambiguous", got)
		}

		// 4. Zombie P_stat == 5 (SZOMB) with matching P_pid and valid P_starttime -> Dead (preserves zombie semantics even when kill(pid,0)==nil)!
		darwinSysctlKinfoProcSlice = func(string, ...int) ([]unix.KinfoProc, error) {
			cp := realProcs[0]
			cp.Proc.P_stat = 5
			return []unix.KinfoProc{cp}, nil
		}
		if got := inspectProcessIdentity(selfPID, selfCreated); got != processRecordDead {
			t.Fatalf("SZOMB P_stat == 5: got %v, want Dead", got)
		}

		darwinSysctlKinfoProcSlice = origSlice
		darwinKillProbe = origKill

		// 5. Out-of-range 64-bit wrapping PIDs fail closed as Malformed without wrapping pid_t signals.
		sleeperDir := t.TempDir()
		sleeper := spawnDetachedSleeper(t, filepath.Join(sleeperDir, "harness.json"))
		sleeperTok, err := processIdentity(sleeper.cmd.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		shift32 := 32
		wrappedPID := (1 << shift32) + sleeper.cmd.Process.Pid
		if wrappedPID > sleeper.cmd.Process.Pid {
			writeDeadProcessFileWithToken(t, filepath.Join(sleeperDir, "harness.json"), wrappedPID, sleeperTok)
			if got := inspectProcessIdentity(wrappedPID, sleeperTok); got != processRecordMalformed {
				t.Fatalf("wrapped 64-bit PID %d: got %v, want Malformed", wrappedPID, got)
			}
			_ = stopHarness(sleeperDir)
			_ = interruptHarness(sleeperDir)
			if err := syscall.Kill(sleeper.cmd.Process.Pid, 0); err != nil {
				t.Fatalf("wrapped 64-bit PID signalled real sleeper pid %d: %v", sleeper.cmd.Process.Pid, err)
			}
		}
	})
	t.Run("producers_emit_subsecond_tagged_UTC_invariant_across_POSIX_timezones", func(t *testing.T) {
		queueTestHome(t)
		t.Setenv("TZ", "UTC")
		baseID, err := processIdentity(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		parsed := parseDarwinProcessCreatedToken(baseID)
		if parsed.kind != darwinTokenTaggedUTC || !parsed.hasSubsec {
			t.Fatalf("expected Darwin kernel subsecond tagged UTC identity, got %q (%+v)", baseID, parsed)
		}

		for _, tz := range []string{"UTC", "America/Denver", "Asia/Kathmandu", "XST5:20", "FOO3:17:49", "BAR-13:47:29"} {
			t.Setenv("TZ", tz)
			t.Setenv("LC_ALL", "C")
			got, err := processIdentity(os.Getpid())
			if err != nil || got != baseID {
				t.Fatalf("TZ=%s processIdentity=%q err=%v, want invariant %q", tz, got, err, baseID)
			}
			_, curTok, err := currentProcessIdentity()
			if err != nil || curTok != baseID {
				t.Fatalf("TZ=%s currentProcessIdentity=%q err=%v, want %q", tz, curTok, err, baseID)
			}
			supDir := t.TempDir()
			testenv.LiveSupervisor(t, supDir)
			var rec pidRecord
			if err := readJSON(filepath.Join(supDir, "supervisor.json"), &rec); err != nil {
				t.Fatal(err)
			}
			if rec.PID != os.Getpid() || rec.Created != baseID || !supervisorLive(supDir) {
				t.Fatalf("TZ=%s testenv.LiveSupervisor wrote %+v (live=%v), want (%d, %q)", tz, rec, supervisorLive(supDir), os.Getpid(), baseID)
			}
		}
	})

	t.Run("recordHarness_preserves_exit_of_fast_zombie_child_on_darwin", func(t *testing.T) {
		dir := t.TempDir()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		child := exec.CommandContext(ctx, "/bin/sh", "-c", "exit 7")
		setupChild(child)
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = child.Process.Kill()
			if child.ProcessState == nil {
				_ = child.Wait()
			}
		}()
		pid := child.Process.Pid
		for {
			_, alive, err := darwinKernelProcessStat(pid)
			if err != nil {
				t.Fatal(err)
			}
			if !alive {
				break
			}
			select {
			case <-ctx.Done():
				t.Fatal("harness did not exit into zombie state")
			case <-time.After(time.Millisecond):
			}
		}
		if err := recordHarness(dir, child); err != nil {
			t.Fatalf("recordHarness failed on fast-exited Darwin child: %v", err)
		}
		hPath := filepath.Join(dir, "harness.json")
		if processRecordLive(hPath) || processRecordMayBeLive(hPath) {
			t.Fatal("an exited Darwin zombie harness must not count as live")
		}
		if st, _, _ := inspectProcessRecord(hPath); st != processRecordDead {
			t.Fatalf("expected exited Darwin zombie harness to inspect as dead, got %v", st)
		}
		if err := child.Wait(); err == nil || child.ProcessState.ExitCode() != 7 {
			t.Fatalf("harness lost its exit status: %v", err)
		}
	})

	t.Run("exact_TestReviewLegacyPOSIX_and_arbitrary_seconds_offsets_plus_same_second_reuse", func(t *testing.T) {
		setNow, setBoot := setupRecoveryEnv(t, "cap = 32\n")
		setBoot("boot-darwin-posix-1")
		start := time.Date(2026, 12, 14, 15, 45, 0, 0, time.UTC)
		now := start.Add(2 * time.Minute)
		setNow(now)

		selfPID, selfCreated, err := currentProcessIdentity()
		if err != nil {
			t.Fatal(err)
		}
		parsedSelf := parseDarwinProcessCreatedToken(selfCreated)
		if parsedSelf.kind != darwinTokenTaggedUTC || !parsedSelf.hasSubsec {
			t.Fatalf("expected subsecond tagged UTC selfCreated, got %q", selfCreated)
		}

		rawPS := func(tz string) string {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/bin/ps", "-p", strconv.Itoa(selfPID), "-o", "lstart=")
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
				t.Fatalf("raw /bin/ps under TZ=%s failed: %v", tz, err)
			}
			return strings.TrimSpace(string(out))
		}

		xstTok := rawPS("XST5:20")
		secOffTok := rawPS("FOO3:17:49")
		crossDayTok := rawPS("BAR-13:47:29")

		deadPID := 99991
		for deadPID == selfPID || inspectProcessIdentity(deadPID, selfCreated) != processRecordDead {
			deadPID--
			if deadPID <= 100 {
				t.Fatal("could not find unused Darwin PID")
			}
		}

		// Create all orchestrator fixtures BEFORE writing any harness.json naming selfPID.
		liveXSTO := createInterruptedOrchestratorFixture(t, "tz-live-o", start, deadPID-10)
		liveSecO := createInterruptedOrchestratorFixture(t, "tz-livesec-o", start, deadPID-11)
		liveMixO := createInterruptedOrchestratorFixture(t, "tz-livemix-o", start, deadPID-12)
		deadXSTO := createInterruptedOrchestratorFixture(t, "tz-dead-o", start, deadPID-13)
		deadCrossO := createInterruptedOrchestratorFixture(t, "tz-deadcross-o", start, deadPID-14)
		sameSecReuseO := createInterruptedOrchestratorFixture(t, "tz-samesec-reuse-o", start, deadPID-15)

		// 1. Live worker & orchestrator with real /bin/ps TZ=XST5:20 legacy token -> MUST NOT launch!
		liveXSTW := createInterruptedWorkerFixture(t, "tz-live-w", start, true)
		_ = os.Remove(filepath.Join(liveXSTW, "result.json"))
		writeDeadProcessFileWithToken(t, filepath.Join(liveXSTW, "supervisor.json"), selfPID, xstTok)
		_ = saveRecoveryRecord(liveXSTW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "tz-live-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-darwin-posix-1", PID: selfPID, Created: xstTok,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		writeDeadProcessFileWithToken(t, filepath.Join(liveXSTO, "supervisor.json"), selfPID, xstTok)
		_ = saveRecoveryRecord(liveXSTO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "tz-live-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-darwin-posix-1", PID: selfPID, Created: xstTok,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		// 2. Live worker & orchestrator with real /bin/ps TZ=FOO3:17:49 (seconds offset!) -> MUST NOT launch!
		liveSecW := createInterruptedWorkerFixture(t, "tz-livesec-w", start, true)
		_ = os.Remove(filepath.Join(liveSecW, "result.json"))
		writeDeadProcessFileWithToken(t, filepath.Join(liveSecW, "supervisor.json"), selfPID, secOffTok)
		_ = saveRecoveryRecord(liveSecW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "tz-livesec-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-darwin-posix-1", PID: selfPID, Created: secOffTok,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		writeDeadProcessFileWithToken(t, filepath.Join(liveSecO, "supervisor.json"), selfPID, secOffTok)
		_ = saveRecoveryRecord(liveSecO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "tz-livesec-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-darwin-posix-1", PID: selfPID, Created: secOffTok,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		// 3. Conservative same-second mixed-precision tagged UTC (whole-second UTC == selfPID's second vs subsecond kernel identity) -> MUST NOT launch!
		sameWholeSecTok, ok := formatTaggedUTCProcessIdentitySec(parsedSelf.instant)
		if !ok {
			t.Fatal("formatTaggedUTCProcessIdentitySec failed")
		}
		liveMixW := createInterruptedWorkerFixture(t, "tz-livemix-w", start, true)
		_ = os.Remove(filepath.Join(liveMixW, "result.json"))
		writeDeadProcessFileWithToken(t, filepath.Join(liveMixW, "supervisor.json"), selfPID, sameWholeSecTok)
		_ = saveRecoveryRecord(liveMixW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "tz-livemix-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-darwin-posix-1", PID: selfPID, Created: sameWholeSecTok,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		writeDeadProcessFileWithToken(t, filepath.Join(liveMixO, "supervisor.json"), selfPID, sameWholeSecTok)
		_ = saveRecoveryRecord(liveMixO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "tz-livemix-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-darwin-posix-1", PID: selfPID, Created: sameWholeSecTok,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		// 4. Positive dead controls (ESRCH) carrying untagged legacy TZ=XST5:20 and TZ=BAR-13:47:29 tokens -> recover once!
		deadXSTW := createInterruptedWorkerFixture(t, "tz-dead-w", start, false)
		writeDeadProcessFileWithToken(t, filepath.Join(deadXSTW, "supervisor.json"), deadPID, xstTok)
		_ = saveRecoveryRecord(deadXSTW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "tz-dead-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-darwin-posix-0", PID: deadPID, Created: xstTok, EnrolledLegacy: true,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		writeDeadProcessFileWithToken(t, filepath.Join(deadXSTO, "supervisor.json"), deadPID-1, xstTok)
		_ = saveRecoveryRecord(deadXSTO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "tz-dead-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-darwin-posix-0", PID: deadPID - 1, Created: xstTok, EnrolledLegacy: true,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})
		deadCrossW := createInterruptedWorkerFixture(t, "tz-deadcross-w", start, false)
		writeDeadProcessFileWithToken(t, filepath.Join(deadCrossW, "supervisor.json"), deadPID-2, crossDayTok)
		_ = saveRecoveryRecord(deadCrossW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "tz-deadcross-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-darwin-posix-0", PID: deadPID - 2, Created: crossDayTok, EnrolledLegacy: true,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		writeDeadProcessFileWithToken(t, filepath.Join(deadCrossO, "supervisor.json"), deadPID-3, crossDayTok)
		_ = saveRecoveryRecord(deadCrossO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "tz-deadcross-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-darwin-posix-0", PID: deadPID - 3, Created: crossDayTok, EnrolledLegacy: true,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		// 5. Proven subsecond tagged-UTC PID reuse on live selfPID in the SAME second (different microsecond!) -> recovers once without harming selfPID!
		otherUsec := (parsedSelf.usec + 500000) % 1000000
		sameSecOtherMicro, ok := formatTaggedUTCProcessIdentityMicro(parsedSelf.sec, otherUsec)
		if !ok || sameSecOtherMicro == selfCreated {
			t.Fatalf("unexpected same-second micro token %q vs %q", sameSecOtherMicro, selfCreated)
		}
		sameSecReuseW := createInterruptedWorkerFixture(t, "tz-samesec-reuse-w", start, false)
		writeDeadProcessFileWithToken(t, filepath.Join(sameSecReuseW, "supervisor.json"), selfPID, sameSecOtherMicro)
		_ = saveRecoveryRecord(sameSecReuseW, &RecoveryRecord{
			Version: 1, Kind: "run", Name: "tz-samesec-reuse-w", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-darwin-posix-0", PID: selfPID, Created: sameSecOtherMicro,
				AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
			},
		})
		writeDeadProcessFileWithToken(t, filepath.Join(sameSecReuseO, "supervisor.json"), selfPID, sameSecOtherMicro)
		_ = saveRecoveryRecord(sameSecReuseO, &RecoveryRecord{
			Version: 1, Kind: "orch", Name: "tz-samesec-reuse-o", Status: "active", FirstSeenAt: start,
			Active: &RecoveryLease{
				BootID: "boot-darwin-posix-0", PID: selfPID, Created: sameSecOtherMicro,
				AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
			},
		})

		// Verify real private sleeper with untagged XST5:20 harness.json is never killed by stopHarness or interruptHarness.
		sleeperDir := t.TempDir()
		sleeper := spawnDetachedSleeper(t, filepath.Join(sleeperDir, "harness.json"))
		writeDeadProcessFileWithToken(t, filepath.Join(sleeperDir, "harness.json"), sleeper.cmd.Process.Pid, xstTok)
		if err := stopHarness(sleeperDir); err != nil {
			t.Fatalf("stopHarness returned error on untagged legacy record: %v", err)
		}
		if err := interruptHarness(sleeperDir); err == nil {
			t.Fatal("interruptHarness must refuse untagged legacy record")
		}
		if err := syscall.Kill(sleeper.cmd.Process.Pid, 0); err != nil {
			t.Fatalf("sleeper PID %d was signalled via untagged legacy record: %v", sleeper.cmd.Process.Pid, err)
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
		wantW := "tz-dead-w,tz-deadcross-w,tz-samesec-reuse-w"
		wantO := "tz-dead-o,tz-deadcross-o,tz-samesec-reuse-o"
		if rep1.Recovered != 6 || strings.Join(workerLaunches, ",") != wantW || strings.Join(orchLaunches, ",") != wantO {
			t.Fatalf("expected ONLY dead & subsecond-reuse controls (%s / %s), got rep=%+v w=%v o=%v",
				wantW, wantO, rep1, workerLaunches, orchLaunches)
		}

		setNow(now.Add(2 * time.Minute))
		rep2, err := SweepRecovery(context.Background())
		if err != nil || rep2.Recovered != 0 || len(workerLaunches) != 3 || len(orchLaunches) != 3 {
			t.Fatalf("second sweep duplicated or launched live legacy POSIX item: err=%v rep=%+v w=%v o=%v",
				err, rep2, workerLaunches, orchLaunches)
		}
	})
}

func TestDarwinQueryFailuresAndChildQuerySweep(t *testing.T) {
	// Rule: only sentinel errProcessExited (confirmed ESRCH from kill(pid, 0) or
	// governed SZOMB P_stat == 5) classifies a Darwin process as gone. Injected
	// sysctl errors (ESRCH, ENOENT, EIO, EPERM — bare or wrapped) must never
	// leak raw errnos through any consumer, must classify live (kill == nil) and
	// permission (kill == EPERM) PIDs as Ambiguous (processRecordMayBeLive ==
	// true, processRecordLive == false), must keep genuinely gone PIDs (kill ==
	// ESRCH) and governed zombies (SZOMB) Dead, and must never trigger duplicate
	// launches or SweepQueue harness kills/unlinks on live work.
	t.Run("matrix_ESRCH_ENOENT_EIO_EPERM_vs_live_permission_and_gone_no_raw_errno_leakage", func(t *testing.T) {
		selfPID, selfCreated, err := currentProcessIdentity()
		if err != nil {
			t.Fatal(err)
		}
		origSlice := darwinSysctlKinfoProcSlice
		origKill := darwinKillProbe
		t.Cleanup(func() {
			darwinSysctlKinfoProcSlice = origSlice
			darwinKillProbe = origKill
		})

		realProcs, err := origSlice("kern.proc.pid", selfPID)
		if err != nil || len(realProcs) != 1 {
			t.Fatalf("origSlice(selfPID): len=%d err=%v", len(realProcs), err)
		}

		// Spawn a real live child and a real exited+waited child to verify real OS PIDs.
		liveChildDir := t.TempDir()
		liveChild := spawnDetachedSleeper(t, filepath.Join(liveChildDir, "harness.json"))
		liveChildPID := liveChild.cmd.Process.Pid
		liveChildTok, err := processIdentity(liveChildPID)
		if err != nil {
			t.Fatal(err)
		}

		exitedCmd := exec.Command("/bin/sh", "-c", "exit 0")
		if err := exitedCmd.Start(); err != nil {
			t.Fatal(err)
		}
		gonePID := exitedCmd.Process.Pid
		_ = exitedCmd.Wait()
		if kerr := syscall.Kill(gonePID, 0); !errors.Is(kerr, syscall.ESRCH) {
			// Fallback to an unused PID if the OS recycled gonePID immediately.
			gonePID = 99991
			for gonePID == selfPID || gonePID == liveChildPID || !errors.Is(syscall.Kill(gonePID, 0), syscall.ESRCH) {
				gonePID--
			}
		}

		permPID := 1
		useMockPerm := !errors.Is(syscall.Kill(permPID, 0), syscall.EPERM)
		if useMockPerm {
			permPID = 99989
			for permPID == selfPID || permPID == liveChildPID || permPID == gonePID {
				permPID--
			}
		}

		// Verify isUnixProcessGoneError accepts ONLY sentinel errProcessExited.
		for _, rawErr := range []error{
			unix.ESRCH, syscall.ESRCH,
			unix.ENOENT, syscall.ENOENT, os.ErrNotExist,
			unix.EIO, syscall.EIO,
			unix.EPERM, syscall.EPERM, os.ErrPermission,
			errors.New("process exited"),
		} {
			if isUnixProcessGoneError(rawErr) {
				t.Fatalf("isUnixProcessGoneError accepted non-sentinel error %T (%v)", rawErr, rawErr)
			}
		}
		if !isUnixProcessGoneError(errProcessExited) || !isUnixProcessGoneError(fmt.Errorf("wrapped: %w", errProcessExited)) {
			t.Fatal("isUnixProcessGoneError rejected sentinel errProcessExited")
		}

		assertNoErrnoLeak := func(label string, qerr error) {
			t.Helper()
			if qerr == nil {
				t.Fatalf("%s: expected non-nil error", label)
			}
			for _, target := range []error{
				errProcessExited,
				unix.ESRCH, syscall.ESRCH,
				unix.ENOENT, syscall.ENOENT, os.ErrNotExist,
				unix.EIO, syscall.EIO,
				unix.EPERM, syscall.EPERM, os.ErrPermission,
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
			{"ESRCH", unix.ESRCH},
			{"ENOENT", unix.ENOENT},
			{"EIO", unix.EIO},
			{"EPERM", unix.EPERM},
			{"wrapped_ESRCH", fmt.Errorf("sysctl: %w", unix.ESRCH)},
			{"wrapped_ENOENT", fmt.Errorf("sysctl: %w", unix.ENOENT)},
		}

		probeDir := t.TempDir()
		writeRec := func(name string, pid int, tok string) string {
			p := filepath.Join(probeDir, name+".json")
			writeDeadProcessFileWithToken(t, p, pid, tok)
			return p
		}
		liveSelfFile := writeRec("live-self", selfPID, selfCreated)
		liveChildFile := writeRec("live-child", liveChildPID, liveChildTok)
		permFile := writeRec("perm", permPID, selfCreated)
		goneFile := writeRec("gone", gonePID, selfCreated)

		for _, inj := range injectedErrs {
			darwinKillProbe = func(pid int, sig syscall.Signal) error {
				if useMockPerm && pid == permPID {
					return syscall.EPERM
				}
				return origKill(pid, sig)
			}
			darwinSysctlKinfoProcSlice = func(string, ...int) ([]unix.KinfoProc, error) {
				return nil, inj.err
			}

			// 1. Live PIDs (selfPID and real live child, kill(pid, 0) == nil) -> Ambiguous, MayBeLive=true, Live=false, no errno leak.
			for _, tc := range []struct {
				label string
				pid   int
				tok   string
				file  string
			}{
				{"live_self", selfPID, selfCreated, liveSelfFile},
				{"live_child", liveChildPID, liveChildTok, liveChildFile},
			} {
				_, alive, serr := darwinKernelProcessStat(tc.pid)
				if alive {
					t.Fatalf("%s/%s: expected alive=false on error", inj.name, tc.label)
				}
				assertNoErrnoLeak(inj.name+"/"+tc.label+"/stat", serr)
				_, perr := processIdentity(tc.pid)
				assertNoErrnoLeak(inj.name+"/"+tc.label+"/processIdentity", perr)
				if got := inspectProcessIdentity(tc.pid, tc.tok); got != processRecordAmbiguous {
					t.Fatalf("%s/%s: inspectProcessIdentity=%v, want Ambiguous", inj.name, tc.label, got)
				}
				if !processRecordMayBeLive(tc.file) || processRecordLive(tc.file) || !processRecordBlocksLaunch(tc.file) || !processRecordUnknownOrMalformed(tc.file) {
					t.Fatalf("%s/%s: unexpected record predicates mayBeLive=%v live=%v blocks=%v unknown=%v",
						inj.name, tc.label, processRecordMayBeLive(tc.file), processRecordLive(tc.file), processRecordBlocksLaunch(tc.file), processRecordUnknownOrMalformed(tc.file))
				}
			}

			// 2. Permission PID (kill(pid, 0) == EPERM) -> Ambiguous, MayBeLive=true, Live=false, no errno leak.
			_, palive, pserr := darwinKernelProcessStat(permPID)
			if palive {
				t.Fatalf("%s/perm: expected alive=false on error", inj.name)
			}
			assertNoErrnoLeak(inj.name+"/perm/stat", pserr)
			_, pperr := processIdentity(permPID)
			assertNoErrnoLeak(inj.name+"/perm/processIdentity", pperr)
			if got := inspectProcessIdentity(permPID, selfCreated); got != processRecordAmbiguous {
				t.Fatalf("%s/perm: inspectProcessIdentity=%v, want Ambiguous", inj.name, got)
			}
			if !processRecordMayBeLive(permFile) || processRecordLive(permFile) || !processRecordBlocksLaunch(permFile) || !processRecordUnknownOrMalformed(permFile) {
				t.Fatalf("%s/perm: unexpected record predicates mayBeLive=%v live=%v", inj.name, processRecordMayBeLive(permFile), processRecordLive(permFile))
			}

			// 3. Genuinely gone PID (kill(pid, 0) == ESRCH) -> errProcessExited sentinel, Dead, MayBeLive=false.
			_, galive, gserr := darwinKernelProcessStat(gonePID)
			if galive || !errors.Is(gserr, errProcessExited) {
				t.Fatalf("%s/gone: alive=%v err=%v, want sentinel errProcessExited", inj.name, galive, gserr)
			}
			_, gperr := processIdentity(gonePID)
			if !errors.Is(gperr, errProcessExited) {
				t.Fatalf("%s/gone: processIdentity err=%v, want sentinel errProcessExited", inj.name, gperr)
			}
			if got := inspectProcessIdentity(gonePID, selfCreated); got != processRecordDead {
				t.Fatalf("%s/gone: inspectProcessIdentity=%v, want Dead", inj.name, got)
			}
			if processRecordMayBeLive(goneFile) || processRecordLive(goneFile) || processRecordBlocksLaunch(goneFile) || processRecordUnknownOrMalformed(goneFile) {
				t.Fatalf("%s/gone: genuinely gone PID treated as live/ambiguous", inj.name)
			}
		}

		// 4. Governed zombie (SZOMB P_stat == 5, both with P_starttime and zero P_starttime) stays Dead even while kill(pid,0)==nil.
		darwinKillProbe = origKill
		for _, withStart := range []bool{true, false} {
			darwinSysctlKinfoProcSlice = func(string, ...int) ([]unix.KinfoProc, error) {
				cp := realProcs[0]
				cp.Proc.P_stat = 5
				if !withStart {
					cp.Proc.P_starttime = unix.Timeval{}
				}
				return []unix.KinfoProc{cp}, nil
			}
			if got := inspectProcessIdentity(selfPID, selfCreated); got != processRecordDead {
				t.Fatalf("governed zombie (withStart=%v): inspectProcessIdentity=%v, want Dead", withStart, got)
			}
			if processRecordMayBeLive(liveSelfFile) || processRecordLive(liveSelfFile) {
				t.Fatalf("governed zombie (withStart=%v): counted as live/mayBeLive", withStart)
			}
		}
	})

	t.Run("independent_query_failure_and_child_query_sweep_across_recovery_queue_and_died", func(t *testing.T) {
		for _, inj := range []struct {
			name string
			err  error
		}{
			{"ESRCH", unix.ESRCH},
			{"ENOENT", unix.ENOENT},
			{"EIO", unix.EIO},
			{"EPERM", unix.EPERM},
		} {
			t.Run(inj.name, func(t *testing.T) {
				setNow, setBoot := setupRecoveryEnv(t, "cap = 32\n")
				setBoot("boot-darwin-qfail-1")
				start := time.Date(2026, 12, 14, 16, 20, 0, 0, time.UTC)
				now := start.Add(2 * time.Minute)
				setNow(now)

				origSlice := darwinSysctlKinfoProcSlice
				origKill := darwinKillProbe
				t.Cleanup(func() {
					darwinSysctlKinfoProcSlice = origSlice
					darwinKillProbe = origKill
				})

				selfPID, selfCreated, err := currentProcessIdentity()
				if err != nil {
					t.Fatal(err)
				}

				// Real live child sleepers for supervisor and harness records.
				childScratch := t.TempDir()
				liveSupChild := spawnDetachedSleeper(t, filepath.Join(childScratch, "sup.json"))
				liveSupPID := liveSupChild.cmd.Process.Pid
				liveSupTok, err := processIdentity(liveSupPID)
				if err != nil {
					t.Fatal(err)
				}
				liveHarChild := spawnDetachedSleeper(t, filepath.Join(childScratch, "har.json"))
				liveHarPID := liveHarChild.cmd.Process.Pid
				liveHarTok, err := processIdentity(liveHarPID)
				if err != nil {
					t.Fatal(err)
				}

				deadPID := 99991
				for deadPID == selfPID || deadPID == liveSupPID || deadPID == liveHarPID || !errors.Is(syscall.Kill(deadPID, 0), syscall.ESRCH) {
					deadPID--
				}
				permPID := deadPID - 50
				for permPID == selfPID || permPID == liveSupPID || permPID == liveHarPID || !errors.Is(syscall.Kill(permPID, 0), syscall.ESRCH) {
					permPID--
				}

				// Create all orchestrator fixtures before writing any harness.json naming selfPID.
				liveSelfO := createInterruptedOrchestratorFixture(t, "qf-self-o", start, deadPID-1)
				liveChildO := createInterruptedOrchestratorFixture(t, "qf-child-o", start, deadPID-2)
				permO := createInterruptedOrchestratorFixture(t, "qf-perm-o", start, deadPID-3)
				deadO := createInterruptedOrchestratorFixture(t, "qf-dead-o", start, deadPID-4)

				// 1. Live selfPID worker & orchestrator (including absent supervisor.json lease-only check).
				liveSelfW := createInterruptedWorkerFixture(t, "qf-self-w", start, true)
				_ = os.Remove(filepath.Join(liveSelfW, "result.json"))
				_ = os.Remove(filepath.Join(liveSelfW, "supervisor.json"))
				_ = saveRecoveryRecord(liveSelfW, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "qf-self-w", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-darwin-qfail-1", PID: selfPID, Created: selfCreated,
						AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
					},
				})
				_ = os.Remove(filepath.Join(liveSelfO, "supervisor.json"))
				_ = saveRecoveryRecord(liveSelfO, &RecoveryRecord{
					Version: 1, Kind: "orch", Name: "qf-self-o", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-darwin-qfail-1", PID: selfPID, Created: selfCreated,
						AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
					},
				})

				// 2. Real live child supervisor + live child harness worker & orchestrator.
				liveChildW := createInterruptedWorkerFixture(t, "qf-child-w", start, true)
				_ = os.Remove(filepath.Join(liveChildW, "result.json"))
				writeDeadProcessFileWithToken(t, filepath.Join(liveChildW, "supervisor.json"), liveSupPID, liveSupTok)
				writeDeadProcessFileWithToken(t, filepath.Join(liveChildW, "harness.json"), liveHarPID, liveHarTok)
				_ = saveRecoveryRecord(liveChildW, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "qf-child-w", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-darwin-qfail-1", PID: liveSupPID, Created: liveSupTok,
						AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
					},
				})
				writeDeadProcessFileWithToken(t, filepath.Join(liveChildO, "supervisor.json"), liveSupPID, liveSupTok)
				writeDeadProcessFileWithToken(t, filepath.Join(liveChildO, "harness.json"), liveHarPID, liveHarTok)
				_ = saveRecoveryRecord(liveChildO, &RecoveryRecord{
					Version: 1, Kind: "orch", Name: "qf-child-o", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-darwin-qfail-1", PID: liveSupPID, Created: liveSupTok,
						AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
					},
				})

				// 3. Dead-supervisor worker whose harness.json is a live child encountering sysctl query failure -> SweepQueue MUST NOT unlink or kill, SweepRecovery MUST NOT launch!
				liveHarOnlyW := createInterruptedWorkerFixture(t, "qf-haronly-w", start, false)
				writeDeadProcessFileWithToken(t, filepath.Join(liveHarOnlyW, "supervisor.json"), deadPID-5, selfCreated)
				writeDeadProcessFileWithToken(t, filepath.Join(liveHarOnlyW, "harness.json"), liveHarPID, liveHarTok)
				_ = saveRecoveryRecord(liveHarOnlyW, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "qf-haronly-w", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-darwin-qfail-0", PID: deadPID - 5, Created: selfCreated,
						AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
					},
				})

				// 4. Permission (EPERM) worker & orchestrator -> 0 launches.
				permW := createInterruptedWorkerFixture(t, "qf-perm-w", start, true)
				_ = os.Remove(filepath.Join(permW, "result.json"))
				writeDeadProcessFileWithToken(t, filepath.Join(permW, "supervisor.json"), permPID, selfCreated)
				_ = saveRecoveryRecord(permW, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "qf-perm-w", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-darwin-qfail-0", PID: permPID, Created: selfCreated,
						AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
					},
				})
				writeDeadProcessFileWithToken(t, filepath.Join(permO, "supervisor.json"), permPID, selfCreated)
				_ = saveRecoveryRecord(permO, &RecoveryRecord{
					Version: 1, Kind: "orch", Name: "qf-perm-o", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-darwin-qfail-0", PID: permPID, Created: selfCreated,
						AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
					},
				})

				// 5. Positive controls: genuinely gone worker & orchestrator + genuinely gone stale harness.json -> recover once and unlink dead harness.json!
				deadW := createInterruptedWorkerFixture(t, "qf-dead-w", start, false)
				writeDeadProcessFileWithToken(t, filepath.Join(deadW, "supervisor.json"), deadPID, selfCreated)
				_ = saveRecoveryRecord(deadW, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "qf-dead-w", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-darwin-qfail-0", PID: deadPID, Created: selfCreated,
						AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
					},
				})
				writeDeadProcessFileWithToken(t, filepath.Join(deadO, "supervisor.json"), deadPID-4, selfCreated)
				_ = saveRecoveryRecord(deadO, &RecoveryRecord{
					Version: 1, Kind: "orch", Name: "qf-dead-o", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-darwin-qfail-0", PID: deadPID - 4, Created: selfCreated,
						AttemptStart: start, Phase: "running", Round: 1, UpdatedAt: start,
					},
				})
				staleDeadHarW := createInterruptedWorkerFixture(t, "qf-deadhar-w", start, false)
				_ = WriteJSON(filepath.Join(staleDeadHarW, "result.json"), Result{Start: start, End: start.Add(time.Minute), ExitCode: 0})
				writeDeadProcessFileWithToken(t, filepath.Join(staleDeadHarW, "harness.json"), deadPID-6, selfCreated)

				if err := os.MkdirAll(filepath.Join(Root(), ".queue"), 0o700); err != nil {
					t.Fatal(err)
				}

				// Case A: Global sysctl failure (including selfPID) must never launch live selfPID or live child items, and SweepQueue must not kill or unlink live children.
				darwinKillProbe = func(pid int, sig syscall.Signal) error {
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

				// Inject sysctl failure for all target PIDs (live children, permission PID, and dead controls; selfPID stays queryable when reserving admission.json for deadW, and we also test selfPID query failure directly).
				failSelf := true
				darwinSysctlKinfoProcSlice = func(name string, args ...int) ([]unix.KinfoProc, error) {
					if len(args) > 0 && args[0] == selfPID && !failSelf {
						return origSlice(name, args...)
					}
					return nil, inj.err
				}
				// Verify live selfPID worker & orchestrator inspect as Ambiguous under selfPID query failure, and global failure (including selfPID!) with dead controls temporarily disabled returns err==nil and 0 launches for qf-self-w, qf-self-o, qf-child-w, qf-child-o, qf-perm-w, qf-perm-o!
				if got := inspectProcessIdentity(selfPID, selfCreated); got != processRecordAmbiguous {
					t.Fatalf("%s: selfPID under global sysctl failure got %v, want Ambiguous", inj.name, got)
				}
				if _, cerr := ControlItemRecovery("qf-dead-w", true, false, "pause dead worker for global-self check"); cerr != nil {
					t.Fatal(cerr)
				}
				if _, cerr := ControlItemRecovery("o-qf-dead-o", true, false, "pause dead orch for global-self check"); cerr != nil {
					t.Fatal(cerr)
				}
				repGlobal, err := SweepRecovery(context.Background())
				if err != nil || repGlobal.Recovered != 0 || len(workerLaunches) != 0 || len(orchLaunches) != 0 {
					t.Fatalf("%s: global sysctl failure (including selfPID) launched live item: err=%v rep=%+v w=%v o=%v",
						inj.name, err, repGlobal, workerLaunches, orchLaunches)
				}
				if err := SweepQueue(); err != nil {
					t.Fatal(err)
				}
				if !exists(filepath.Join(liveHarOnlyW, "harness.json")) || !exists(filepath.Join(liveChildW, "harness.json")) {
					t.Fatalf("%s: SweepQueue unlinked live child harness.json under global sysctl failure", inj.name)
				}
				if exists(filepath.Join(staleDeadHarW, "harness.json")) {
					t.Fatalf("%s: SweepQueue failed to unlink genuinely gone harness.json under global sysctl failure", inj.name)
				}

				// Case B: Re-enable deadW/deadO and allow selfPID (the sweeper process itself) to reserve admission.json while EVERY target PID (liveSupPID, liveHarPID, permPID, deadPID, deadPID-4, deadPID-5) fails sysctl with inj.err!
				failSelf = false
				writeDeadProcessFileWithToken(t, filepath.Join(staleDeadHarW, "harness.json"), deadPID-6, selfCreated)
				if _, cerr := ControlItemRecovery("qf-dead-w", false, false, ""); cerr != nil {
					t.Fatal(cerr)
				}
				if _, cerr := ControlItemRecovery("o-qf-dead-o", false, false, ""); cerr != nil {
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
					strings.Join(workerLaunches, ",") != "qf-dead-w" ||
					strings.Join(orchLaunches, ",") != "qf-dead-o" {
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

func TestDarwinOccupiedSlotReviewLegacyAndSysctlQueryAcrossAllCapacityPaths(t *testing.T) {
	// Native Darwin regression coverage for TestReviewOccupiedSlot/legacy,
	// TestReviewOccupiedSlot/query, missing-supervisor active leases, class &
	// orchestrator concurrency caps, FIFO queue draining, count-once, and
	// release upon child reap / genuine subsecond tagged-UTC PID reuse.
	realLegacyToken := func(t *testing.T, pid int, tz string) string {
		t.Helper()
		cmd := exec.Command("/bin/ps", "-p", strconv.Itoa(pid), "-o", "lstart=")
		cmd.Env = append(withoutTerminalEnv(os.Environ()), "LC_ALL=C", "LANG=C", "TZ="+tz)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("/bin/ps lstart for pid %d TZ=%s failed: %v", pid, tz, err)
		}
		raw := strings.TrimSpace(string(out))
		_, canon, ok := parseCanonicalLstartProcessCreatedToken(raw)
		if !ok {
			t.Fatalf("unexpected /bin/ps lstart format %q under TZ=%s", raw, tz)
		}
		return canon
	}

	for _, variant := range []struct {
		name      string
		legacyTZ  string
		sysctlErr error
		noSupFile bool
	}{
		{name: "current_tagged_control"},
		{name: "legacy_XST5_20_19", legacyTZ: "XST5:20:19"},
		{name: "query_ESRCH", sysctlErr: unix.ESRCH},
		{name: "query_ENOENT", sysctlErr: unix.ENOENT},
		{name: "query_EIO", sysctlErr: unix.EIO},
		{name: "query_EPERM", sysctlErr: unix.EPERM},
		{name: "missing_sup_legacy_XST5_20_19", legacyTZ: "XST5:20:19", noSupFile: true},
		{name: "missing_sup_query_ESRCH", sysctlErr: unix.ESRCH, noSupFile: true},
	} {
		t.Run(variant.name, func(t *testing.T) {
			setNow, setBoot := setupRecoveryEnv(t, "cap = 1\n[classes]\ngpu = 1\n[recovery]\nenabled = true\nmax_attempts = 3\n")
			setBoot("boot-darwin-occ-1")
			start := time.Date(2026, 12, 14, 17, 10, 0, 0, time.UTC)
			now := start.Add(2 * time.Minute)
			setNow(now)

			origSlice := darwinSysctlKinfoProcSlice
			t.Cleanup(func() { darwinSysctlKinfoProcSlice = origSlice })

			sleeperPID, reapSleeper := spawnDisposableSleeperPID(t)
			taggedTok, err := processIdentity(sleeperPID)
			if err != nil {
				t.Fatal(err)
			}
			selfPID, selfTok, err := currentProcessIdentity()
			if err != nil {
				t.Fatal(err)
			}

			occTok := taggedTok
			if variant.legacyTZ != "" {
				occTok = realLegacyToken(t, sleeperPID, variant.legacyTZ)
			}

			occDir := createInterruptedWorkerFixture(t, "darwin-occupied", start, true)
			var occMeta Meta
			_ = readJSON(filepath.Join(occDir, "meta.json"), &occMeta)
			occMeta.Class = "gpu"
			_ = WriteJSON(filepath.Join(occDir, "meta.json"), occMeta)
			_ = WriteJSON(filepath.Join(occDir, "result.json"), Result{
				Start: start, End: start.Add(time.Minute), ExitCode: 0, Outcome: OutcomeDone,
				Branch: "d/darwin-occupied", SpanID: "1111111111111111",
			})
			_ = os.Remove(filepath.Join(occDir, "supervisor.json"))
			_ = os.Remove(filepath.Join(occDir, "recovery.json"))
			if variant.noSupFile {
				_ = saveRecoveryRecord(occDir, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "darwin-occupied", Status: "active", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-darwin-occ-1", PID: sleeperPID, Created: occTok,
						AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
					},
				})
			} else {
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "supervisor.json"), sleeperPID, occTok)
			}

			waitDir := createInterruptedWorkerFixture(t, "darwin-waiting", start, false)
			var waitMeta Meta
			_ = readJSON(filepath.Join(waitDir, "meta.json"), &waitMeta)
			waitMeta.Class = "gpu"
			_ = WriteJSON(filepath.Join(waitDir, "meta.json"), waitMeta)

			if variant.sysctlErr != nil {
				darwinSysctlKinfoProcSlice = func(name string, args ...int) ([]unix.KinfoProc, error) {
					if len(args) > 0 && args[0] == sleeperPID {
						return nil, variant.sysctlErr
					}
					return origSlice(name, args...)
				}
			}

			var launches []string
			runLauncher = func(d, name string) error {
				launches = append(launches, name)
				writeDeadProcessFileWithToken(t, filepath.Join(d, "supervisor.json"), selfPID, selfTok)
				return nil
			}

			// Host list reports Running=1, Free=0; SweepRecovery defers darwin-waiting across repeated sweeps.
			ls, err := Handle(Request{Action: "list"})
			if err != nil || ls.Running != 1 || ls.Free != 0 {
				t.Fatalf("expected Running=1 Free=0, got running=%d free=%d err=%v", ls.Running, ls.Free, err)
			}
			rep1, err := SweepRecovery(context.Background())
			if err != nil || rep1.Recovered != 0 || rep1.Deferred != 1 || len(launches) != 0 {
				t.Fatalf("sweep 1 launched waiting while occupied: rep=%+v err=%v launches=%v", rep1, err, launches)
			}
			setNow(now.Add(time.Minute))
			rep2, err := SweepRecovery(context.Background())
			if err != nil || rep2.Recovered != 0 || rep2.Deferred != 1 || len(launches) != 0 {
				t.Fatalf("sweep 2 launched waiting while occupied: rep=%+v err=%v launches=%v", rep2, err, launches)
			}
			if err := syscall.Kill(sleeperPID, 0); err != nil {
				t.Fatalf("occupied sleeper PID %d harmed: %v", sleeperPID, err)
			}

			// Reap sleeper -> slot frees, darwin-waiting launches once, next sweep launches 0.
			reapSleeper()
			setNow(now.Add(2 * time.Minute))
			rep3, err := SweepRecovery(context.Background())
			if err != nil || rep3.Recovered != 1 || strings.Join(launches, ",") != "darwin-waiting" {
				t.Fatalf("expected darwin-waiting to launch once after reap, got rep=%+v err=%v launches=%v", rep3, err, launches)
			}
			setNow(now.Add(3 * time.Minute))
			rep4, err := SweepRecovery(context.Background())
			if err != nil || rep4.Recovered != 0 || len(launches) != 1 {
				t.Fatalf("post-recovery sweep duplicated launch: rep=%+v err=%v launches=%v", rep4, err, launches)
			}
		})
	}

	t.Run("subsecond_tagged_UTC_pid_reuse_does_not_occupy_slot", func(t *testing.T) {
		setNow, setBoot := setupRecoveryEnv(t, "cap = 1\n[recovery]\nenabled = true\nmax_attempts = 3\n")
		setBoot("boot-darwin-occ-reuse")
		start := time.Date(2026, 12, 14, 17, 20, 0, 0, time.UTC)
		now := start.Add(2 * time.Minute)
		setNow(now)

		sleeperPID, _ := spawnDisposableSleeperPID(t)
		actualTok, err := processIdentity(sleeperPID)
		if err != nil {
			t.Fatal(err)
		}
		parsed := parseDarwinProcessCreatedToken(actualTok)
		if parsed.kind != darwinTokenTaggedUTC || !parsed.hasSubsec {
			t.Fatalf("expected subsecond tagged UTC token, got %q", actualTok)
		}
		otherUsec := (parsed.usec + 1) % 1000000
		priorSameSecTok, ok := formatTaggedUTCProcessIdentityMicro(parsed.sec, otherUsec)
		if !ok {
			t.Fatal("failed to format subsecond reuse token")
		}
		selfPID, selfTok, err := currentProcessIdentity()
		if err != nil {
			t.Fatal(err)
		}

		reusedDir := createInterruptedWorkerFixture(t, "darwin-reused-dead", start, true)
		_ = WriteJSON(filepath.Join(reusedDir, "result.json"), Result{Start: start, End: start.Add(time.Minute), ExitCode: 1, Branch: "d/darwin-reused-dead", SpanID: "1111111111111111"})
		writeDeadProcessFileWithToken(t, filepath.Join(reusedDir, "supervisor.json"), sleeperPID, priorSameSecTok)

		waitDir := createInterruptedWorkerFixture(t, "darwin-wait-reuse", start, false)
		_ = waitDir

		var launches []string
		runLauncher = func(d, name string) error {
			launches = append(launches, name)
			writeDeadProcessFileWithToken(t, filepath.Join(d, "supervisor.json"), selfPID, selfTok)
			return nil
		}
		rep, err := SweepRecovery(context.Background())
		if err != nil || rep.Recovered != 1 || strings.Join(launches, ",") != "darwin-wait-reuse" {
			t.Fatalf("subsecond reused PID wrongly occupied cap=1 slot: rep=%+v err=%v launches=%v", rep, err, launches)
		}
	})

	for _, harVariant := range []struct {
		name          string
		legacyTZ      string
		sysctlErr     error
		malformedLive bool
		disabledLease bool
	}{
		{name: "remaining_harness_only_tagged"},
		{name: "remaining_harness_only_legacy_XST5_20_19", legacyTZ: "XST5:20:19"},
		{name: "remaining_harness_only_sysctl_ESRCH", sysctlErr: unix.ESRCH},
		{name: "remaining_harness_only_malformed_live_pid", malformedLive: true},
		{name: "disabled_lease_dead_supervisor_live_harness", disabledLease: true},
	} {
		t.Run(harVariant.name, func(t *testing.T) {
			setNow, setBoot := setupRecoveryEnv(t, "cap = 1\n[classes]\ngpu = 1\n[recovery]\nenabled = true\nmax_attempts = 3\n")
			setBoot("boot-darwin-har-1")
			start := time.Date(2026, 12, 14, 18, 5, 0, 0, time.UTC)
			now := start.Add(2 * time.Minute)
			setNow(now)

			origSlice := darwinSysctlKinfoProcSlice
			t.Cleanup(func() { darwinSysctlKinfoProcSlice = origSlice })

			sleeperPID, reapSleeper := spawnDisposableSleeperPID(t)
			taggedTok, err := processIdentity(sleeperPID)
			if err != nil {
				t.Fatal(err)
			}
			selfPID, selfTok, err := currentProcessIdentity()
			if err != nil {
				t.Fatal(err)
			}

			harTok := taggedTok
			if harVariant.legacyTZ != "" {
				harTok = realLegacyToken(t, sleeperPID, harVariant.legacyTZ)
			}
			if harVariant.malformedLive {
				harTok = "!"
			}

			occDir := createInterruptedWorkerFixture(t, "a-darwin-har", start, false)
			var occMeta Meta
			_ = readJSON(filepath.Join(occDir, "meta.json"), &occMeta)
			occMeta.Class = "gpu"
			_ = WriteJSON(filepath.Join(occDir, "meta.json"), occMeta)
			writeDeadProcessFileWithToken(t, filepath.Join(occDir, "harness.json"), sleeperPID, harTok)
			if harVariant.disabledLease {
				deadSupPID := 99991
				for deadSupPID == selfPID || deadSupPID == sleeperPID || !errors.Is(syscall.Kill(deadSupPID, 0), syscall.ESRCH) {
					deadSupPID--
				}
				deadTok := testDeadBootToken()
				writeDeadProcessFileWithToken(t, filepath.Join(occDir, "supervisor.json"), deadSupPID, deadTok)
				_ = saveRecoveryRecord(occDir, &RecoveryRecord{
					Version: 1, Kind: "run", Name: "a-darwin-har", Status: "disabled", Disabled: true, DisabledReason: "hold", FirstSeenAt: start,
					Active: &RecoveryLease{
						BootID: "boot-darwin-har-1", PID: deadSupPID, Created: deadTok,
						AttemptStart: start, SpanID: "1111111111111111", Phase: "running", UpdatedAt: start,
					},
				})
			} else {
				_ = os.Remove(filepath.Join(occDir, "supervisor.json"))
				_ = os.Remove(filepath.Join(occDir, "recovery.json"))
			}

			waitDir := createInterruptedWorkerFixture(t, "b-darwin-wait", start, false)
			var waitMeta Meta
			_ = readJSON(filepath.Join(waitDir, "meta.json"), &waitMeta)
			waitMeta.Class = "gpu"
			_ = WriteJSON(filepath.Join(waitDir, "meta.json"), waitMeta)

			if harVariant.sysctlErr != nil {
				darwinSysctlKinfoProcSlice = func(name string, args ...int) ([]unix.KinfoProc, error) {
					if len(args) > 0 && args[0] == sleeperPID {
						return nil, harVariant.sysctlErr
					}
					return origSlice(name, args...)
				}
			}

			var launches []string
			runLauncher = func(d, name string) error {
				launches = append(launches, name)
				writeDeadProcessFileWithToken(t, filepath.Join(d, "supervisor.json"), selfPID, selfTok)
				return nil
			}

			ls, err := Handle(Request{Action: "list"})
			if err != nil || ls.Running != 1 || ls.Free != 0 {
				t.Fatalf("expected Running=1 Free=0, got running=%d free=%d err=%v", ls.Running, ls.Free, err)
			}
			rep1, err := SweepRecovery(context.Background())
			if err != nil || rep1.Recovered != 0 || rep1.Deferred != 1 || len(launches) != 0 {
				t.Fatalf("sweep 1 launched b-darwin-wait over surviving harness: rep=%+v err=%v launches=%v", rep1, err, launches)
			}
			setNow(now.Add(time.Minute))
			rep2, err := SweepRecovery(context.Background())
			if err != nil || rep2.Recovered != 0 || rep2.Deferred != 1 || len(launches) != 0 {
				t.Fatalf("sweep 2 launched b-darwin-wait over surviving harness: rep=%+v err=%v launches=%v", rep2, err, launches)
			}
			if err := syscall.Kill(sleeperPID, 0); err != nil {
				t.Fatalf("surviving harness PID %d harmed: %v", sleeperPID, err)
			}

			if harVariant.disabledLease {
				// Re-enable -> justified orphan cleanup reaps harness and recovers a-darwin-har once without self-blocking!
				if _, err := ControlItemRecovery("a-darwin-har", false, false, "resume"); err != nil {
					t.Fatal(err)
				}
				setNow(now.Add(2 * time.Minute))
				rep3, err := SweepRecovery(context.Background())
				if err != nil || rep3.Recovered != 1 || strings.Join(launches, ",") != "a-darwin-har" {
					t.Fatalf("expected a-darwin-har to clean up orphan and recover once, got rep=%+v err=%v launches=%v", rep3, err, launches)
				}
				return
			}

			reapSleeper()
			setNow(now.Add(2 * time.Minute))
			rep3, err := SweepRecovery(context.Background())
			if err != nil || rep3.Recovered != 1 || strings.Join(launches, ",") != "b-darwin-wait" {
				t.Fatalf("expected b-darwin-wait to launch once after harness reaped, got rep=%+v err=%v launches=%v", rep3, err, launches)
			}
		})
	}
}
