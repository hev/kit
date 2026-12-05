package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/daemon"
)

// Rule: --brief keeps the daemon, last run, units, last error, storage,
// a disk total and one skills line, and leaves out the per-skill table,
// the per-surface disk lines and any service dump or key.
func TestStatusBriefKeepsSummaryDropsDetail(t *testing.T) {
	b := statusBrief{
		running: true,
		status:  daemon.Status{LastRun: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC), UnitsIndexed: 42, LastError: "upload failed for " + fakeLeakKey + "\nstack trace line"},
		storage: "Storage (daemon): files at ~/.hev/traces (pid 7)\n",
		disk:    diskUsage{Root: "/nowhere/.hev", Total: 3 << 20, Surfaces: map[string]int64{"traces": 2 << 20}},
		skills: []skillState{
			{"claude", "hev-board", "current", "/x"}, {"claude", "hev-dispatch", "current", "/x"},
			{"codex", "hev-board", "stale", "/x"}, {"codex", "hev-dispatch", "missing", "/x"},
			{"agents", "hev-peers", "locally edited", "/x"}, {"agents", "secret-ops", "not for member", "/x"},
		},
	}
	var out bytes.Buffer
	writeStatusBrief(&out, b)
	s := out.String()
	for _, want := range []string{"Daemon: running\n", "Last run: 2026-12-05T12:00:00Z\n", "Units indexed: 42\n", "Last error: upload failed for [redacted]\n", "Storage (daemon): files at ~/.hev/traces (pid 7)\n", "Disk usage (/nowhere/.hev): ", "skills: 2 current, 2 drifted, 1 locally edited (hev skills sync)\n"} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q:\n%s", want, s)
		}
	}
	for _, not := range []string{"claude/hev-board", "hev-dispatch:", "stack trace line", fakeLeakKey, "  traces", "LaunchAgent", "Systemd", "Processes:"} {
		if strings.Contains(s, not) {
			t.Fatalf("--brief printed %q:\n%s", not, s)
		}
	}
	if n := strings.Count(s, "skills"); n != 2 { // the line and its sync hint
		t.Fatalf("skills mentioned %d times:\n%s", n, s)
	}
	b.running, b.statusErr = false, errors.New("no status")
	b.skills = b.skills[:2]
	out.Reset()
	writeStatusBrief(&out, b)
	if !strings.Contains(out.String(), "Daemon: stopped\n") || !strings.Contains(out.String(), "Last run: never") || !strings.Contains(out.String(), "skills: 2 current\n") {
		t.Fatal(out.String())
	}
}

// hev s --brief runs end to end in a temporary home without printing the
// per-skill table; hev s without it still prints that table.
func TestStatusBriefCommand(t *testing.T) {
	home, _ := storageHome(t, "")
	if err := os.MkdirAll(filepath.Join(home, ".claude", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_DISPATCH_CONFIG", filepath.Join(home, "dispatch.toml"))
	var out bytes.Buffer
	sCmd.SetOut(&out)
	t.Cleanup(func() { sCmd.SetOut(nil); _ = sCmd.Flags().Set("brief", "false") })
	if err := sCmd.Flags().Set("brief", "true"); err != nil {
		t.Fatal(err)
	}
	if err := sCmd.RunE(sCmd, nil); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if !strings.Contains(s, "Daemon: ") || !strings.Contains(s, "Disk usage (") || !strings.Contains(s, "skills: 0 current, ") {
		t.Fatalf("brief:\n%s", s)
	}
	if strings.Contains(s, "claude/") {
		t.Fatalf("--brief printed the per-skill table:\n%s", s)
	}
	// The default path still syncs and lists each skill (as before).
	var table bytes.Buffer
	if _, err := syncSkills(home, machineSkillAudience(home, &table), false, false, &table); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(table.String(), "claude/") {
		t.Fatalf("default skill table:\n%s", table.String())
	}
}
