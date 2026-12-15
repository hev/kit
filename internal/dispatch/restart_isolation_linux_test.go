//go:build linux

package dispatch

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseCgroup(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"unified", "0::/user.slice/user-1000.slice/user@1000.service/app.slice/hevd.service\n", "/user.slice/user-1000.slice/user@1000.service/app.slice/hevd.service"},
		{"hybrid prefers name=systemd", "12:cpu,cpuacct:/user.slice\n1:name=systemd:/system.slice/hevd.service\n0::/\n", "/system.slice/hevd.service"},
		{"none", "", ""},
	} {
		got, err := parseCgroup(bufio.NewScanner(strings.NewReader(c.in)))
		if err != nil || got != c.want {
			t.Fatalf("%s: %q, %v; want %q", c.name, got, err, c.want)
		}
	}
}

// Rule: work is exposed to a daemon restart exactly when one of its recorded
// processes is in the daemon's own systemd service cgroup (or below it) and
// the unit's KillMode would kill the group: control-group, mixed, or a mode
// systemd would not say. Work in another cgroup, a unit with KillMode=process
// or none, and a daemon outside any service are never exposed.
func TestRestartExposure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	const hevd = "/user.slice/user-1000.slice/user@1000.service/app.slice/hevd.service"
	cgroups := map[int]string{}
	savedCgroup, savedPID, savedMode := processCgroup, daemonPID, unitKillMode
	t.Cleanup(func() { processCgroup, daemonPID, unitKillMode = savedCgroup, savedPID, savedMode })
	processCgroup = func(pid int) (string, error) {
		cg, ok := cgroups[pid]
		if !ok {
			return "", os.ErrNotExist
		}
		return cg, nil
	}
	daemonPID = func() int { return 1 }
	mode, modeErr := "control-group", error(nil)
	var asked []string
	unitKillMode = func(unit string, user bool) (string, error) {
		asked = append(asked, unit+map[bool]string{true: " --user", false: ""}[user])
		return mode, modeErr
	}
	// Real processes, so the records are live; this test kills only them.
	work := func(name string, records ...string) (WorkDir, []int) {
		dir := filepath.Join(Root(), name)
		os.MkdirAll(dir, 0o700)
		var pids []int
		for _, rec := range records {
			c := exec.Command("sleep", "60")
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
			if err := writeProcessRecord(filepath.Join(dir, rec), c.Process.Pid); err != nil {
				t.Fatal(err)
			}
			pids = append(pids, c.Process.Pid)
		}
		return WorkDir{Name: name, Dir: dir}, pids
	}
	shared, sp := work("run-via-rpc", "supervisor.json")
	harness, hp := work("run-harness-below", "supervisor.json", "harness.json")
	apart, ap := work("run-via-ssh", "supervisor.json")
	gone := WorkDir{Name: "run-gone", Dir: filepath.Join(Root(), "run-gone")}
	cgroups[1] = hevd
	cgroups[sp[0]] = hevd
	cgroups[hp[0]] = "/user.slice/user-1000.slice/session-4.scope"
	cgroups[hp[1]] = hevd + "/sub"
	cgroups[ap[0]] = "/user.slice/user-1000.slice/session-3.scope"
	// A sibling unit whose name merely starts with hevd's is not hevd's.
	sibling, sib := work("run-sibling-unit", "supervisor.json")
	cgroups[sib[0]] = hevd + "-other.service"
	all := []WorkDir{shared, harness, apart, gone, sibling}

	// Refused: shared cgroup with a group-killing or unknown KillMode.
	for _, m := range []struct {
		mode string
		err  error
		want string
	}{{"control-group", nil, "control-group"}, {"mixed", nil, "mixed"}, {"", errors.New("no bus"), "unknown"}} {
		mode, modeErr = m.mode, m.err
		got, err := restartExposure(all)
		want := []string{
			"run-via-rpc (in hevd.service's cgroup, KillMode=" + m.want + ")",
			"run-harness-below (in hevd.service's cgroup, KillMode=" + m.want + ")",
		}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("KillMode %q: %v %v; want %v", m.mode, got, err, want)
		}
	}
	if asked[0] != "hevd.service --user" {
		t.Fatalf("asked systemd about %v", asked)
	}
	// Kept: a unit that stops hevd alone.
	for _, m := range []string{"process", "none"} {
		mode, modeErr = m, nil
		if got, err := restartExposure(all); err != nil || len(got) != 0 {
			t.Fatalf("KillMode=%s: %v %v", m, got, err)
		}
	}
	// Kept: work in other cgroups never asks systemd.
	mode, modeErr, asked = "control-group", nil, nil
	if got, _ := restartExposure([]WorkDir{apart, sibling, gone}); len(got) != 0 || len(asked) != 0 {
		t.Fatalf("isolated work exposed: %v (asked %v)", got, asked)
	}
	// Kept: a daemon outside a service (a shell, a tmux scope), or in no
	// cgroup it can name.
	for _, own := range []string{"/user.slice/user-1000.slice/session-2.scope", "/", ""} {
		cgroups[1] = own
		if own == "" {
			delete(cgroups, 1)
		}
		if got, _ := restartExposure(all); len(got) != 0 {
			t.Fatalf("daemon in %q: %v", own, got)
		}
	}
	// A system unit is asked about without --user.
	cgroups[1] = "/system.slice/hevd.service"
	cgroups[sp[0]] = "/system.slice/hevd.service"
	asked = nil
	if got, _ := restartExposure([]WorkDir{shared}); len(got) != 1 || !reflect.DeepEqual(asked, []string{"hevd.service"}) {
		t.Fatalf("system unit: %v asked %v", got, asked)
	}

	// UpdateBlockers puts it together: a run being admitted waits whatever
	// its cgroup; exposed work waits; the rest goes ahead.
	admitting := filepath.Join(Root(), "run-admitting")
	os.MkdirAll(admitting, 0o700)
	if err := writeProcessRecord(filepath.Join(admitting, "admission.json"), os.Getpid()); err != nil {
		t.Fatal(err)
	}
	cgroups[1] = hevd
	cgroups[sp[0]] = hevd
	got, err := UpdateBlockers()
	want := []string{"run-admitting (starting)", "run-harness-below (in hevd.service's cgroup, KillMode=control-group)", "run-via-rpc (in hevd.service's cgroup, KillMode=control-group)"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("blockers = %v %v; want %v", got, err, want)
	}
	mode = "process"
	if got, err := UpdateBlockers(); err != nil || !reflect.DeepEqual(got, []string{"run-admitting (starting)"}) {
		t.Fatalf("blockers with KillMode=process = %v %v", got, err)
	}
}

// Rule: every live supervisor's binary is pinned, idle orchestrators
// included (they start their next round from it); finished work pins nothing.
func TestWorkExecutables(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	saved := processExecutable
	t.Cleanup(func() { processExecutable = saved })
	exes := map[int]string{}
	processExecutable = func(pid int) string { return exes[pid] }
	start := func(name, exe string) {
		dir := filepath.Join(Root(), name)
		os.MkdirAll(dir, 0o700)
		c := exec.Command("sleep", "60")
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Process.Kill(); _ = c.Wait() })
		if err := writeProcessRecord(filepath.Join(dir, "supervisor.json"), c.Process.Pid); err != nil {
			t.Fatal(err)
		}
		exes[c.Process.Pid] = exe
	}
	start("run-a", "/h/.hev/versions/v1/hev")
	start("run-b", "/h/.hev/versions/v2/hev")
	start("orch-idle", "/h/.hev/versions/v1/hev")
	if err := WriteJSON(filepath.Join(Root(), "orch-idle", "state.json"), OrchestratorState{State: "waiting"}); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(Root(), "run-finished"), 0o700)
	if got := WorkExecutables(); !reflect.DeepEqual(got, []string{"/h/.hev/versions/v1/hev", "/h/.hev/versions/v2/hev"}) {
		t.Fatalf("pinned %v", got)
	}
	// The real reader names this process's binary.
	processExecutable = saved
	if exe := processExecutable(os.Getpid()); exe == "" || strings.HasSuffix(exe, " (deleted)") {
		t.Fatalf("own executable = %q", exe)
	}
}
