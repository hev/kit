//go:build darwin

package dispatch

import (
	"context"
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
