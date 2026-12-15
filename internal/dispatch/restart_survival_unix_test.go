//go:build !windows

package dispatch

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Copies of the test binary play the parts of a self-update: hevd before and
// after it re-executes in place onto a new build, the `hev dispatch rpc`
// child that launches supervisors on hevd's behalf, and the supervisors.
// They run before TestMain, so none of them runs the suite.
func init() {
	role := os.Getenv("REEXEC_HELPER")
	if role == "" {
		return
	}
	if err := reexecHelper(role, os.Getenv("REEXEC_MARKS")); err != nil {
		fmt.Fprintln(os.Stderr, role+":", err)
		os.Exit(1)
	}
	os.Exit(0)
}

const reexecWait = 30 * time.Second

func reexecHelper(role, marks string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	mark := func(name, body string) error {
		return os.WriteFile(filepath.Join(marks, name), []byte(body), 0o600)
	}
	env := func(role string, extra ...string) []string {
		out := []string{"REEXEC_HELPER=" + role}
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "REEXEC_HELPER=") && !strings.HasPrefix(kv, "REEXEC_WORK=") {
				out = append(out, kv)
			}
		}
		return append(out, extra...)
	}
	switch role {
	case "daemon-v1":
		// A dispatch RPC: hevd runs `hev dispatch rpc` as a child, which
		// starts the supervisors detached and exits.
		rpc := exec.Command(self)
		rpc.Env = env("rpc")
		if out, err := rpc.CombinedOutput(); err != nil {
			return fmt.Errorf("rpc: %v: %s", err, out)
		}
		if err := mark("v1.pid", strconv.Itoa(os.Getpid())); err != nil {
			return err
		}
		// The update switched builds: re-execute in place, as
		// nativeDaemonRun does on daemon.ErrRestart.
		return syscall.Exec(self, []string{self}, env("daemon-v2"))
	case "rpc":
		for _, name := range []string{"kit-long-build", "orch-release-train"} {
			dir := filepath.Join(Root(), name)
			c := exec.Command(self)
			c.Dir = dir
			c.Env = env("supervisor", "REEXEC_WORK="+dir)
			if err := startDetachedSupervisor(c, dir); err != nil {
				return err
			}
		}
		return nil
	case "supervisor":
		// The run (or round) goes on until told to finish, then records
		// its own completion: no daemon takes part.
		dir := os.Getenv("REEXEC_WORK")
		deadline := time.Now().Add(reexecWait)
		for !exists(filepath.Join(dir, "finish")) {
			if time.Now().After(deadline) {
				return fmt.Errorf("never told to finish")
			}
			time.Sleep(20 * time.Millisecond)
		}
		if orchestratorStateDir(filepath.Base(dir)) {
			return WriteJSON(filepath.Join(dir, "state.json"), OrchestratorState{State: "waiting"})
		}
		if err := os.WriteFile(filepath.Join(dir, "notice.sent"), []byte("done"), 0o600); err != nil {
			return err
		}
		return WriteJSON(filepath.Join(dir, "result.json"), Result{End: time.Now().UTC(), Head: "abc1234"})
	case "daemon-v2":
		// The new build reads what runs here from disk, as the old one did.
		if err := mark("v2.pid", strconv.Itoa(os.Getpid())); err != nil {
			return err
		}
		deadline := time.Now().Add(reexecWait)
		tracked := false
		for time.Now().Before(deadline) {
			busy, err := BusyWork()
			if err != nil {
				return err
			}
			if !tracked && len(busy) > 0 {
				tracked = true
				if err := mark("v2.tracking", strings.Join(busy, ",")); err != nil {
					return err
				}
			}
			if tracked && len(busy) == 0 {
				return mark("v2.idle", "")
			}
			time.Sleep(20 * time.Millisecond)
		}
		return fmt.Errorf("work never finished")
	}
	return fmt.Errorf("unknown role %q", role)
}

// Rule: a dispatch run and an orchestrator round survive hevd re-executing
// itself onto a new build, the re-executed hevd tracks them from disk, and
// they report completion themselves afterwards. The daemon keeps no run in
// memory and is not the parent of any supervisor: the RPC child that starts
// one exits, and the supervisor runs in its own session.
func TestRunSurvivesDaemonReexecAndReportsCompletion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	marks := t.TempDir()
	run := filepath.Join(Root(), "kit-long-build")
	orch := filepath.Join(Root(), "orch-release-train")
	for _, d := range []string{run, orch} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := WriteJSON(filepath.Join(run, "meta.json"), Meta{Order: Order{Name: "kit-long-build", Host: "local"}}); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(filepath.Join(orch, "state.json"), OrchestratorState{State: "running"}); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	daemon := exec.Command(self)
	daemon.Env = append(os.Environ(), "REEXEC_HELPER=daemon-v1", "REEXEC_MARKS="+marks)
	daemon.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var out strings.Builder
	daemon.Stdout, daemon.Stderr = &out, &out
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- daemon.Wait() }()
	// Kill only what this test started, if it is still there.
	t.Cleanup(func() {
		for _, d := range []string{run, orch} {
			if p, live := liveProcessRecord(filepath.Join(d, "supervisor.json")); live {
				_ = syscall.Kill(p.PID, syscall.SIGKILL)
			}
		}
		_ = syscall.Kill(-daemon.Process.Pid, syscall.SIGKILL)
	})
	waitMark := func(name string) string {
		t.Helper()
		deadline := time.Now().Add(reexecWait)
		for {
			if b, err := os.ReadFile(filepath.Join(marks, name)); err == nil {
				return string(b)
			}
			select {
			case err := <-exited:
				t.Fatalf("daemon exited (%v) before %s: %s", err, name, out.String())
			default:
			}
			if time.Now().After(deadline) {
				t.Fatalf("no %s: %s", name, out.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// The daemon re-executed in place: the same process, so a service
	// manager sees no restart, and the new build tracks both.
	tracking := waitMark("v2.tracking")
	v1, v2 := waitMark("v1.pid"), waitMark("v2.pid")
	if v1 != v2 || v1 != strconv.Itoa(daemon.Process.Pid) {
		t.Fatalf("not re-executed in place: v1 %s, v2 %s, started %d", v1, v2, daemon.Process.Pid)
	}
	if tracking != "kit-long-build,orch-release-train" {
		t.Fatalf("re-executed daemon tracks %q", tracking)
	}
	sup := map[string]pidRecord{}
	for _, d := range []string{run, orch} {
		p, live := liveProcessRecord(filepath.Join(d, "supervisor.json"))
		if !live {
			t.Fatalf("%s's supervisor did not survive the re-execution", filepath.Base(d))
		}
		if p.PID == daemon.Process.Pid {
			t.Fatal("the daemon is its own supervisor")
		}
		if sid, err := unix.Getsid(p.PID); err != nil || sid != p.PID {
			t.Fatalf("%s's supervisor is not in its own session: sid %d, %v", filepath.Base(d), sid, err)
		}
		sup[filepath.Base(d)] = p
	}
	if busy, err := BusyWork(); err != nil || !reflect.DeepEqual(busy, []string{"kit-long-build", "orch-release-train"}) {
		t.Fatalf("busy after re-execution = %v %v", busy, err)
	}

	// The work finishes after the update and reports completion itself.
	for _, d := range []string{run, orch} {
		if err := os.WriteFile(filepath.Join(d, "finish"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	waitMark("v2.idle")
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("daemon: %v: %s", err, out.String())
		}
	case <-time.After(reexecWait):
		t.Fatal("daemon did not exit")
	}
	var r Result
	if err := readJSON(filepath.Join(run, "result.json"), &r); err != nil || r.End.IsZero() || r.Head != "abc1234" {
		t.Fatalf("run result = %+v, %v", r, err)
	}
	if !exists(filepath.Join(run, "notice.sent")) {
		t.Fatal("the run's completion notice was lost")
	}
	var st OrchestratorState
	if err := readJSON(filepath.Join(orch, "state.json"), &st); err != nil || st.State != "waiting" {
		t.Fatalf("orchestrator state = %+v, %v", st, err)
	}
	if busy, err := BusyWork(); err != nil || len(busy) != 0 {
		t.Fatalf("busy after completion = %v %v", busy, err)
	}
	t.Logf("supervisors %v survived re-execution of daemon pid %d", sup, daemon.Process.Pid)
}
