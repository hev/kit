//go:build linux

package dispatch

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// processCgroup returns the cgroup a process is in: the unified (v2)
// hierarchy's path, or on a hybrid host the name=systemd hierarchy's. Tests
// replace it.
var processCgroup = func(pid int) (string, error) {
	f, err := os.Open(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return "", err
	}
	defer f.Close()
	return parseCgroup(bufio.NewScanner(f))
}

func parseCgroup(sc *bufio.Scanner) (string, error) {
	var unified, named string
	for sc.Scan() {
		parts := strings.SplitN(sc.Text(), ":", 3)
		if len(parts) != 3 {
			continue
		}
		switch {
		case parts[0] == "0" && parts[1] == "":
			unified = parts[2]
		case parts[1] == "name=systemd":
			named = parts[2]
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	// A hybrid host has a unified line too, but systemd tracks units in
	// name=systemd there.
	if named != "" {
		return named, nil
	}
	return unified, nil
}

// daemonPID is the process whose service unit an automatic update would
// restart: the daemon itself, which is the caller when it updates.
var daemonPID = os.Getpid

// unitKillMode asks systemd how stopping a unit treats the rest of its
// cgroup. Tests replace it.
var unitKillMode = func(unit string, user bool) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	args := []string{"show", "--property=KillMode", "--value", unit}
	if user {
		args = append([]string{"--user"}, args...)
	}
	out, err := exec.CommandContext(ctx, "systemctl", args...).Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// restartExposure names the work a failed daemon restart would kill. The
// daemon re-executes in place, so systemd sees no restart; but if the new
// build cannot start, systemd stops the unit, and with KillMode=control-group
// (the default) or mixed it kills every process left in the unit's cgroup.
// Work launched through the daemon (its dispatch RPC children start
// supervisors) inherits that cgroup unless the unit says KillMode=process,
// which hev up writes. Work in another cgroup (an SSH session's scope, a
// tmux server's) never is.
func restartExposure(entries []WorkDir) ([]string, error) {
	own, err := processCgroup(daemonPID())
	if err != nil || own == "" || own == "/" {
		// Not a cgroup we can name: no unit to restart.
		return nil, nil
	}
	unit := path.Base(own)
	if !strings.HasSuffix(unit, ".service") {
		// Started from a shell, a scope or a session: no service manager
		// restarts it, and nothing stops its cgroup when it exits.
		return nil, nil
	}
	var shared []string
	for _, e := range entries {
		for _, pid := range workPIDs(e.Dir) {
			cg, err := processCgroup(pid)
			if err != nil {
				continue // it exited
			}
			if cg == own || strings.HasPrefix(cg, own+"/") {
				shared = append(shared, e.Name)
				break
			}
		}
	}
	if len(shared) == 0 {
		return nil, nil
	}
	mode, err := unitKillMode(unit, strings.Contains(own, "/user@"))
	switch {
	case err == nil && (mode == "process" || mode == "none"):
		return nil, nil
	case err != nil:
		mode = "unknown"
	}
	out := make([]string, 0, len(shared))
	for _, n := range shared {
		out = append(out, fmt.Sprintf("%s (in %s's cgroup, KillMode=%s)", n, unit, mode))
	}
	return out, nil
}

// workPIDs are the recorded processes of one piece of work that a daemon
// restart must not reach: its supervisor and, for a run, its harness.
func workPIDs(dir string) []int {
	var pids []int
	for _, f := range []string{"supervisor.json", "harness.json"} {
		if p, live := liveProcessRecord(filepath.Join(dir, f)); live {
			pids = append(pids, p.PID)
		}
	}
	return pids
}

// processExecutable is the file a process runs, as the kernel names it; a
// replaced or removed file still names its old path. Tests replace it.
var processExecutable = func(pid int) string {
	exe, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(exe, " (deleted)")
}

// WorkExecutables are the hev binaries live supervisors execute from: every
// run's and every orchestrator's, idle ones included, since an orchestrator
// between rounds starts its next round from its own executable. An update
// keeps their version directories: a run's harness hooks name the binary its
// supervisor started from (os.Executable resolves to the version directory
// on Linux) for the run's whole life.
func WorkExecutables() []string {
	dirs, err := os.ReadDir(Root())
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		p, live := liveProcessRecord(filepath.Join(Root(), d.Name(), "supervisor.json"))
		if !live {
			continue
		}
		if exe := processExecutable(p.PID); exe != "" && !seen[exe] {
			seen[exe] = true
			out = append(out, exe)
		}
	}
	sort.Strings(out)
	return out
}
