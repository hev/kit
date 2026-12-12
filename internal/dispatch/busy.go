package dispatch

import (
	"os"
	"path/filepath"
	"sort"
)

// busyEntry is one piece of work running on this host: a dispatch run with a
// live session, supervisor or admission reservation, or an orchestrator in
// the middle of a round.
type busyEntry struct {
	Name string
	Dir  string
	// Admitting is a run whose admission reservation is held but whose
	// supervisor is not live yet: it is being started right now.
	Admitting bool
}

// busyEntries lists the work running here, sorted by name. An orchestrator is
// an orch-NAME state directory with no meta.json (orchestratorStateDir); a
// dispatch run may also be named orch-NAME, and counts as a run. An
// orchestrator between rounds is idle (its supervisor only waits) and is not
// listed.
func busyEntries() ([]busyEntry, error) {
	if _, err := os.Stat(Root()); os.IsNotExist(err) {
		return nil, nil
	}
	live, err := liveNames()
	if err != nil {
		return nil, err
	}
	if err := addReservations(live); err != nil {
		return nil, err
	}
	var out []busyEntry
	for n := range live {
		if orchestratorStateDir(n) {
			continue
		}
		dir := filepath.Join(Root(), n)
		out = append(out, busyEntry{Name: n, Dir: dir, Admitting: !supervisorLive(dir) && processRecordLive(filepath.Join(dir, "admission.json"))})
	}
	dirs, err := os.ReadDir(Root())
	if err != nil {
		return nil, err
	}
	for _, d := range dirs {
		if !d.IsDir() || !orchestratorStateDir(d.Name()) {
			continue
		}
		dir := filepath.Join(Root(), d.Name())
		var st OrchestratorState
		if readJSON(filepath.Join(dir, "state.json"), &st) != nil || st.State != "running" {
			continue
		}
		if live[d.Name()] || supervisorLive(dir) {
			out = append(out, busyEntry{Name: d.Name(), Dir: dir})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// BusyWork names what runs on this host: every dispatch run with a live
// session, supervisor or admission reservation, and every orchestrator in the
// middle of a round. An automatic update goes ahead beside it (the daemon
// re-executes in place and every run is its own detached process with its
// state on disk) unless UpdateBlockers names it.
func BusyWork() ([]string, error) {
	entries, err := busyEntries()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name)
	}
	return out, nil
}

// UpdateBlockers names the running work an automatic update must still wait
// for, each with why:
//
//   - a run being admitted: its starter is between reserving the slot and
//     publishing a supervisor, which takes seconds;
//   - work whose processes a failed daemon restart would kill: on Linux, a
//     supervisor or harness in hevd's own systemd service cgroup while that
//     unit's KillMode kills the whole group (control-group, mixed, or
//     unknown). The re-execution keeps the cgroup, but a new build that
//     fails to start makes systemd stop the unit and its cgroup.
//
// Every other run, and every orchestrator round, keeps running across the
// update: it is a detached process in its own session, and the daemon keeps
// nothing about it in memory.
func UpdateBlockers() ([]string, error) {
	entries, err := busyEntries()
	if err != nil {
		return nil, err
	}
	var out []string
	var exposed []WorkDir
	for _, e := range entries {
		if e.Admitting {
			out = append(out, e.Name+" (starting)")
			continue
		}
		exposed = append(exposed, WorkDir{Name: e.Name, Dir: e.Dir})
	}
	if len(exposed) > 0 {
		reasons, err := RestartExposure(exposed)
		if err != nil {
			return out, err
		}
		out = append(out, reasons...)
	}
	return out, nil
}

// WorkDir is one piece of running work and its state directory.
type WorkDir struct{ Name, Dir string }

// RestartExposure names, with why, the running work a failed daemon restart
// would kill (see UpdateBlockers). It depends on the host's service manager;
// tests in other packages replace it.
var RestartExposure = restartExposure
