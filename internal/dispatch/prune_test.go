//go:build !windows

package dispatch

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

type pruneFixture struct {
	t    *testing.T
	home string
	root string
	now  time.Time
}

func newPruneFixture(t *testing.T) *pruneFixture {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, "orders")
	t.Setenv("HEV_ORDERS_DIR", root)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	// The list cache is process-wide; start each fixture from disk.
	listCache.Lock()
	listCache.rows, listCache.loaded, listCache.dirty = map[string]listCacheEntry{}, false, false
	listCache.Unlock()
	return &pruneFixture{t: t, home: home, root: root, now: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)}
}

// run writes NAME with result (nil writes none) and returns its directory.
func (f *pruneFixture) run(name string, result *Result) string {
	f.t.Helper()
	dir := filepath.Join(f.root, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := WriteJSON(filepath.Join(dir, "meta.json"), Meta{Order: Order{Name: name, Host: "oven"}}); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "report.md"), []byte("report for "+name+"\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
	if result != nil {
		if err := WriteJSON(filepath.Join(dir, "result.json"), result); err != nil {
			f.t.Fatal(err)
		}
	}
	return dir
}

// mirrored records an acknowledged mirror of NAME's current files.
func (f *pruneFixture) mirrored(name string) {
	f.t.Helper()
	if err := saveMirrorState(name, mirrorState{Fingerprint: "fp-" + name, Stamp: mirrorStamp(name), Host: "oven", Workspace: "client", Sent: f.now.Add(-time.Hour)}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *pruneFixture) done(age time.Duration) *Result {
	end := f.now.Add(-age)
	return &Result{Start: end.Add(-time.Hour), End: end}
}

func (f *pruneFixture) exists(name string) bool {
	_, err := os.Lstat(filepath.Join(f.root, name))
	return err == nil
}

// tree lists every path and mode under root, to prove a dry run wrote nothing.
func tree(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, p+" "+info.Mode().String()+" "+info.ModTime().String())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func TestPruneTerminalRunsEligibility(t *testing.T) {
	f := newPruneFixture(t)
	old := 20 * 24 * time.Hour

	// Eligible: old, mirrored done and closed runs.
	doneDir := f.run("old-done", f.done(old))
	// A Go module cache in a scratch dir: 0444 files in 0555 directories.
	modDir := filepath.Join(doneDir, "wt", "scratch", "gomod", "pkg@v1.0.0")
	if err := os.MkdirAll(modDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte(strings.Repeat("m", 4096)), 0o444); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		for _, d := range []string{modDir, filepath.Dir(modDir)} {
			if err := os.Chmod(d, 0o555); err != nil {
				t.Fatal(err)
			}
		}
	}
	f.mirrored("old-done")
	// Fresh mtime (a reindex or journal write) does not make it recent.
	if err := os.Chtimes(doneDir, f.now, f.now); err != nil {
		t.Fatal(err)
	}
	closed := &Result{ExitCode: 1, Start: f.now.Add(-60 * 24 * time.Hour), End: f.now.Add(-60 * 24 * time.Hour), ClosedAt: f.now.Add(-15 * 24 * time.Hour), ClosedBy: "hev"}
	f.run("old-closed", closed)
	f.mirrored("old-closed")

	// Recent by completion time even though the directory looks ancient.
	recentDir := f.run("recent-done", f.done(2*24*time.Hour))
	f.mirrored("recent-done")
	ancient := f.now.Add(-365 * 24 * time.Hour)
	if err := os.Chtimes(recentDir, ancient, ancient); err != nil {
		t.Fatal(err)
	}
	// A run closed recently, though it ended long ago.
	f.run("recent-closed", &Result{ExitCode: 0, Start: ancient, End: ancient, ClosedAt: f.now.Add(-time.Hour)})
	f.mirrored("recent-closed")

	// Unmirrored: no state, a pending dirty marker, and stale state.
	f.run("unmirrored", f.done(old))
	f.run("dirty", f.done(old))
	f.mirrored("dirty")
	MarkMirrorDirty("dirty")
	f.run("stale", f.done(old))
	f.mirrored("stale")
	if err := os.WriteFile(filepath.Join(f.root, "stale", "status.md"), []byte("late\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.run("active-mirror", f.done(old))
	if err := saveMirrorState("active-mirror", mirrorState{Fingerprint: "x", Stamp: mirrorStamp("active-mirror"), Sent: f.now, Active: true}); err != nil {
		t.Fatal(err)
	}

	// Never pruned, even when old and mirrored.
	active := map[string]*Result{
		"blocked":      {Start: f.now.Add(-old), End: f.now.Add(-old), Outcome: OutcomeBlocked},
		"needs-review": {Start: f.now.Add(-old), End: f.now.Add(-old), NeedsReview: true},
		"decision":     {Start: f.now.Add(-old), End: f.now.Add(-old), Outcome: OutcomeNeedsDecision, Key: "db"},
		"died":         {Start: f.now.Add(-old)},
		"failed":       {Start: f.now.Add(-old), End: f.now.Add(-old), ExitCode: 1},
		"halted":       {Start: f.now.Add(-old), End: f.now.Add(-old), Halted: true},
		"validating":   {Start: f.now.Add(-old), End: f.now.Add(-old), Validation: "pending"},
		"unconfirmed":  {Start: f.now.Add(-old), End: f.now.Add(-old), LaunchUnconfirmed: true},
	}
	for name, res := range active {
		f.run(name, res)
		f.mirrored(name)
	}
	f.run("running", nil)
	if err := os.WriteFile(filepath.Join(f.root, "running", "supervisor.json"), []byte(`{"pid":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.mirrored("running")
	f.run("supervised", f.done(old))
	if err := os.WriteFile(filepath.Join(f.root, "supervised", "supervisor.json"), []byte(`{"pid":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.mirrored("supervised")
	f.run("queued", f.done(old))
	f.mirrored("queued")
	if err := os.MkdirAll(filepath.Dir(queuePath("queued")), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(queuePath("queued"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	// An orchestrator directory, even one shaped like a done run.
	f.run("orch-boss", f.done(old))
	f.mirrored("orch-boss")
	// A symlinked run directory is never followed.
	outside := filepath.Join(f.home, "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(filepath.Join(outside, "meta.json"), Meta{Order: Order{Name: "linked"}}); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(filepath.Join(outside, "result.json"), f.done(old)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(f.root, "linked")); err != nil {
		t.Fatal(err)
	}

	// Seed the list cache with a pruned and a kept row.
	storeListRow("old-done", "k", Row{State: "done"})
	storeListRow("blocked", "k", Row{State: "blocked"})
	saveListCache()

	keptAlways := []string{"recent-done", "recent-closed", "blocked", "needs-review", "decision", "died", "failed", "halted",
		"validating", "unconfirmed", "running", "supervised", "queued", "orch-boss", "linked", "active-mirror"}

	// 1. Dry run: exact names and bytes, nothing written.
	before := tree(t, f.home)
	rep, err := PruneTerminalRuns(context.Background(), PruneOptions{OlderThan: 14 * 24 * time.Hour, Now: f.now, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(rep.Names)
	if !rep.DryRun || rep.Pruned != 2 || !slices.Equal(rep.Names, []string{"old-closed", "old-done"}) || rep.BytesFreed < 4096 {
		t.Fatalf("dry run report: %+v", rep)
	}
	if rep.SkippedUnmirrored != 4 || rep.SkippedRecent != 2 || rep.SkippedActive != 12 || rep.Failed != 0 || rep.OlderThan != "14d" {
		t.Fatalf("dry run counts: %+v", rep)
	}
	if after := tree(t, f.home); !slices.Equal(before, after) {
		t.Fatalf("dry run changed files:\nbefore %v\nafter  %v", before, after)
	}

	// 2. A real call removes only the eligible runs, read-only trees included.
	rep, err = PruneTerminalRuns(context.Background(), PruneOptions{OlderThan: 14 * 24 * time.Hour, Now: f.now})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(rep.Names)
	if rep.DryRun || rep.Pruned != 2 || !slices.Equal(rep.Names, []string{"old-closed", "old-done"}) || rep.Failed != 0 || rep.BytesFreed < 4096 {
		t.Fatalf("prune report: %+v", rep)
	}
	for _, name := range []string{"old-done", "old-closed"} {
		if f.exists(name) {
			t.Fatalf("%s survived prune", name)
		}
		st, ok := loadMirrorState(name)
		if !ok || st.Pruned.IsZero() || st.Fingerprint == "" {
			t.Fatalf("%s mirror tombstone: %+v %v", name, st, ok)
		}
	}
	for _, name := range append([]string{"unmirrored", "dirty", "stale"}, keptAlways...) {
		if !f.exists(name) {
			t.Fatalf("%s was pruned", name)
		}
	}
	if _, err := os.Stat(filepath.Join(outside, "meta.json")); err != nil {
		t.Fatalf("symlink target touched: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(f.root, pruneTrashDir)); len(entries) != 0 {
		t.Fatalf("prune area not emptied: %v", entries)
	}
	listCache.Lock()
	listCache.rows, listCache.loaded = map[string]listCacheEntry{}, false
	loadListCache()
	_, prunedRow := listCache.rows["old-done"]
	_, keptRow := listCache.rows["blocked"]
	listCache.Unlock()
	if prunedRow || !keptRow {
		t.Fatalf("list cache: pruned row present=%v kept row present=%v", prunedRow, keptRow)
	}

	// 3. --force-unmirrored waives only the mirror gate.
	rep, err = PruneTerminalRuns(context.Background(), PruneOptions{OlderThan: 14 * 24 * time.Hour, Now: f.now, ForceUnmirrored: true})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(rep.Names)
	if !slices.Equal(rep.Names, []string{"active-mirror", "dirty", "stale", "unmirrored"}) || rep.SkippedUnmirrored != 0 {
		t.Fatalf("forced report: %+v", rep)
	}
	if _, err := os.Lstat(filepath.Join(mirrorDirtyDir(), "dirty")); !os.IsNotExist(err) {
		t.Fatalf("forced prune left the dirty marker: %v", err)
	}
	for _, name := range keptAlways {
		if name != "active-mirror" && !f.exists(name) {
			t.Fatalf("%s was pruned by a forced call", name)
		}
	}
}

func TestPruneTerminalRunsBounded(t *testing.T) {
	f := newPruneFixture(t)
	for _, name := range []string{"a-run", "b-run", "c-run"} {
		f.run(name, f.done(30*24*time.Hour))
		f.mirrored(name)
	}
	rep, err := PruneTerminalRuns(context.Background(), PruneOptions{Now: f.now, Limit: 2})
	if err != nil || rep.Pruned != 2 || !rep.Truncated {
		t.Fatalf("bounded call: %+v %v", rep, err)
	}
	rep, err = PruneTerminalRuns(context.Background(), PruneOptions{Now: f.now, Limit: 2})
	if err != nil || rep.Pruned != 1 || rep.Truncated {
		t.Fatalf("second call: %+v %v", rep, err)
	}
	if _, err := PruneTerminalRuns(context.Background(), PruneOptions{Now: f.now, OlderThan: time.Minute}); err == nil {
		t.Fatal("a one-minute retention was accepted")
	}
}

// A pruned run's tombstone keeps the verify pass from re-queueing it.
func TestPrunedMirrorStateIsNeverRequeued(t *testing.T) {
	f := newPruneFixture(t)
	f.run("gone", f.done(30*24*time.Hour))
	f.mirrored("gone")
	f.run("kept", f.done(time.Hour))
	f.mirrored("kept")
	if rep, err := PruneTerminalRuns(context.Background(), PruneOptions{Now: f.now}); err != nil || rep.Pruned != 1 {
		t.Fatalf("prune: %+v %v", rep, err)
	}
	old := hostMirrorHosted
	t.Cleanup(func() { hostMirrorHosted = old })
	hostMirrorHosted = func(context.Context, mirrorSignIn, string) (map[string]bool, error) { return map[string]bool{}, nil }
	hm := &HostMirror{}
	hm.verify(context.Background(), map[string]mirrorSignIn{"client": {}}, f.now)
	if _, err := os.Lstat(filepath.Join(mirrorDirtyDir(), "gone")); !os.IsNotExist(err) {
		t.Fatalf("pruned run re-queued: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(mirrorDirtyDir(), "kept")); err != nil {
		t.Fatalf("control run was not re-queued: %v", err)
	}
	// A later sweep has no directory to pick up either.
	if names := hm.sweep(f.now); slices.Contains(names, "gone") {
		t.Fatalf("sweep found pruned run: %v", names)
	}
}

func TestPruneRPC(t *testing.T) {
	f := newPruneFixture(t)
	f.run("old-done", f.done(30*24*time.Hour))
	f.mirrored("old-done")
	f.run("unmirrored", f.done(30*24*time.Hour))
	r, err := Handle(Request{Action: "prune", OlderThan: "14d", DryRun: true})
	if err != nil || r.Prune == nil || r.Prune.Pruned != 1 || !r.Prune.DryRun || r.Prune.SkippedUnmirrored != 1 {
		t.Fatalf("dry-run rpc: %+v %v", r.Prune, err)
	}
	if !f.exists("old-done") {
		t.Fatal("dry-run rpc deleted a run")
	}
	r, err = Handle(Request{Action: "prune", OlderThan: "14d", ForceUnmirrored: true})
	if err != nil || r.Prune == nil || r.Prune.Pruned != 2 || f.exists("old-done") || f.exists("unmirrored") {
		t.Fatalf("forced rpc: %+v %v", r.Prune, err)
	}
	if _, err := Handle(Request{Action: "prune", OlderThan: "5m"}); err == nil {
		t.Fatal("short retention accepted over RPC")
	}
	// Pruning is owner authority: a teammate grant never reaches it.
	f.run("grant-target", f.done(30*24*time.Hour))
	if _, err := HandleGrant(Request{Action: "prune", ForceUnmirrored: true}, "alex", []string{RepoCapability}); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("grant prune: %v", err)
	}
	if !f.exists("grant-target") {
		t.Fatal("grant pruned a run")
	}
}

func TestParsePruneAge(t *testing.T) {
	for in, want := range map[string]time.Duration{"": DefaultPruneAge, "14d": 14 * 24 * time.Hour, "36h": 36 * time.Hour, "1h": time.Hour} {
		if got, err := ParsePruneAge(in); err != nil || got != want {
			t.Fatalf("ParsePruneAge(%q) = %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"59m", "x", "-1d", "1.5d", "0"} {
		if _, err := ParsePruneAge(in); err == nil {
			t.Fatalf("ParsePruneAge(%q) accepted", in)
		}
	}
	if FormatPruneAge(14*24*time.Hour) != "14d" || FormatPruneAge(36*time.Hour) != "36h0m0s" {
		t.Fatal("FormatPruneAge")
	}
}
