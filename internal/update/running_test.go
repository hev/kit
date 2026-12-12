package update

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// Rule: running work does not defer the daemon's automatic update; what
// Busy names does. A dispatch run is its own detached process with its state
// on disk, and the daemon re-executes in place, so the update goes ahead and
// says what kept running. Before this, a 2-4h build on Oven pinned hevd to
// an old build that refused newer order fields for the build's whole life.
func TestAutoUpdateGoesAheadBesideRunningWork(t *testing.T) {
	h := newHarness(t, edgeA)
	h.repo.publish(edgeA, publishOpt{})
	h.repo.publish(edgeB, publishOpt{})
	now := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)
	u := h.updater(edgeA)
	u.Now = func() time.Time { return now }
	u.Config = Config{Auto: true, Channel: ChannelEdge, Interval: "1h", MaxDefer: "6h"}
	running := []string{"kit-oven-benchmark-20261211", "orch-release-train"}
	u.Running = func() ([]string, error) { return running, nil }
	var blockers []string
	u.Busy = func() ([]string, error) { return blockers, nil }

	// Kept: running work alone does not defer.
	d := u.Deferral()
	if d.Deferred() || !reflect.DeepEqual(d.Running, running) || d.String() != "" {
		t.Fatalf("deferral with running work only = %+v (%q)", d, d.String())
	}
	r := u.Auto(context.Background())
	if !r.Ran || !r.Restart || r.Deferred != "" || r.Forced != "" || r.Err != nil || h.running(t) != edgeB {
		t.Fatalf("auto beside running work = %+v", r)
	}
	if last := r.Report.Steps[len(r.Report.Steps)-1]; last != "updated beside running work, which keeps running: kit-oven-benchmark-20261211, orch-release-train" {
		t.Fatalf("the report does not say what kept running: %v", r.Report.Steps)
	}
	st, _ := u.LoadState()
	if !st.DeferredSince.IsZero() || st.DeferReason != "" || st.Pending == nil || st.Pending.To != edgeB {
		t.Fatalf("state = %+v", st)
	}
	for _, e := range st.History {
		if e.Result == "deferred" {
			t.Fatalf("recorded a deferral: %+v", st.History)
		}
	}

	// Refused: what Busy names still defers, with its reason, and running
	// work is not reported as a reason.
	h.repo.publish("0.7.0-edge.ccccccc", publishOpt{})
	u2 := h.updater(edgeB)
	u2.Now, u2.Config, u2.Running = u.Now, u.Config, u.Running
	blockers = []string{"kit-starting (starting)", "kit-exposed (in hevd.service's cgroup, KillMode=control-group)"}
	u2.Busy = u.Busy
	now = now.Add(2 * time.Hour)
	r = u2.Auto(context.Background())
	if r.Ran || r.Restart || h.running(t) != edgeB {
		t.Fatalf("auto with blockers = %+v", r)
	}
	if want := "waiting for: kit-starting (starting), kit-exposed (in hevd.service's cgroup, KillMode=control-group)"; r.Deferred != want {
		t.Fatalf("deferred = %q, want %q", r.Deferred, want)
	}
	// A failed listing of running work defers too: the host's work is unknown.
	u2.Busy = nil
	u2.Running = func() ([]string, error) { return nil, context.DeadlineExceeded }
	if d := u2.Deferral(); !d.Deferred() || d.BusyError == "" {
		t.Fatalf("deferral with a failed running listing = %+v", d)
	}
}

// Rule: an update leaves the binaries running work executes from in place:
// pruning keeps every version directory a live supervisor runs from, beyond
// the current, the previous and the three newest others.
func TestPruneKeepsVersionsRunningWorkExecutesFrom(t *testing.T) {
	h := newHarness(t, edgeA)
	u := h.updater(edgeA)
	vdir := u.versionsDir()
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	names := []string{"v1", "v2", "v3", "v4", "v5", "v6", "v7", "cur", "prev"}
	for i, n := range names {
		p := filepath.Join(vdir, n)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(p, "hev"), []byte(n), 0o755)
		mt := base.Add(time.Duration(i) * time.Hour)
		os.Chtimes(p, mt, mt)
	}
	// v1 is the oldest; a supervisor started from it is still running. A
	// pin outside the versions directory and one naming the directory
	// itself pin nothing.
	u.Pinned = func() []string {
		return []string{filepath.Join(vdir, "v1", "hev"), "/usr/local/bin/hev", vdir}
	}
	u.prune(&State{Current: "cur", Previous: "prev"})
	got := listDirs(t, vdir)
	if want := []string{"cur", "prev", "v1", "v5", "v6", "v7"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("kept %v, want %v", got, want)
	}

	// The same pin through a symlinked path to the versions directory
	// (macOS's /var is /private/var) still pins.
	link := filepath.Join(t.TempDir(), "versions-link")
	if err := os.Symlink(vdir, link); err != nil {
		t.Skip("no symlinks:", err)
	}
	resolved, _ := filepath.EvalSymlinks(vdir)
	u.Pinned = func() []string { return []string{filepath.Join(resolved, "v5", "hev")} }
	for _, n := range []string{"v8", "v9", "v10"} {
		p := filepath.Join(vdir, n)
		os.MkdirAll(p, 0o755)
	}
	u.prune(&State{Current: "cur", Previous: "prev"})
	got = listDirs(t, vdir)
	if !contains(got, "v5") || contains(got, "v1") {
		t.Fatalf("after the second prune: %v", got)
	}
	// Kept: no pins, the old rule (three newest others) applies.
	u.Pinned = nil
	u.prune(&State{Current: "cur", Previous: "prev"})
	if got := listDirs(t, vdir); len(got) != 5 {
		t.Fatalf("unpinned prune kept %v", got)
	}
}

func listDirs(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if strings.EqualFold(y, x) {
			return true
		}
	}
	return false
}
