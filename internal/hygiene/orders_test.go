package hygiene

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatch"
)

func TestOrderPruneConfig(t *testing.T) {
	cfg := DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if !cfg.PruneOrdersEnabled() || cfg.PruneOrdersAfter != "14d" || cfg.PruneOrdersAfterDuration() != 14*24*time.Hour {
		t.Fatalf("defaults: %+v", cfg)
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("[hygiene]\n"+body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("prune_orders = false\nprune_orders_after = \"30d\"\n")
	cfg, err := Load(path)
	if err != nil || cfg.PruneOrdersEnabled() || cfg.PruneOrdersAfterDuration() != 30*24*time.Hour {
		t.Fatalf("loaded: %+v %v", cfg, err)
	}
	write("enabled = false\n")
	if cfg, err = Load(path); err != nil || !cfg.PruneOrdersEnabled() || cfg.PruneOrdersAfter != "14d" {
		t.Fatalf("unset keys: %+v %v", cfg, err)
	}
	write("prune_orders_after = \"12h\"\n")
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "prune_orders_after") {
		t.Fatalf("short retention: %v", err)
	}
}

// The runner always asks for a mirrored-only prune with the configured
// retention, folds its bytes into the pass and records it in state.
func TestRunnerOrderPruneHook(t *testing.T) {
	home := t.TempDir()
	var got []dispatch.PruneOptions
	r := Runner{
		Home: home, TempDir: t.TempDir(), DispatchDir: home, OS: "linux",
		DiskFree:    func(string) (uint64, error) { return 100 * BytesPerGiB, nil },
		CompactRuns: func(dispatch.CompactOptions) (dispatch.CompactReport, error) { return dispatch.CompactReport{}, nil },
		PruneRuns: func(_ context.Context, opts dispatch.PruneOptions) (dispatch.PruneReport, error) {
			got = append(got, opts)
			return dispatch.PruneReport{DryRun: opts.DryRun, Pruned: 3, BytesFreed: 7 << 20, Names: []string{"a", "b", "c"}, SkippedUnmirrored: 2}, nil
		},
	}
	cfg := DefaultConfig()
	rep, err := r.Run(context.Background(), cfg, true)
	if err != nil || rep.Orders == nil || rep.Orders.Pruned != 3 || rep.BytesFreed != 7<<20 {
		t.Fatalf("dry run: %+v %v", rep, err)
	}
	if _, err := os.Stat(StatePath(home)); !os.IsNotExist(err) {
		t.Fatalf("dry run wrote state: %v", err)
	}
	rep, err = r.Run(context.Background(), cfg, false)
	if err != nil || rep.Orders == nil || rep.Orders.Pruned != 3 {
		t.Fatalf("run: %+v %v", rep, err)
	}
	if len(got) != 2 || !got[0].DryRun || got[1].DryRun {
		t.Fatalf("dry-run not respected: %+v", got)
	}
	for _, opts := range got {
		if opts.ForceUnmirrored || opts.OlderThan != 14*24*time.Hour {
			t.Fatalf("hygiene prune options: %+v", opts)
		}
	}
	st, err := readState(home)
	if err != nil || st.PrunedOrders != 3 || st.PrunedOrderBytes != 7<<20 {
		t.Fatalf("state: %+v %v", st, err)
	}

	off := false
	cfg.PruneOrders = &off
	got = nil
	if rep, err = r.Run(context.Background(), cfg, true); err != nil || rep.Orders != nil || len(got) != 0 {
		t.Fatalf("disabled: %+v %v %v", rep.Orders, err, got)
	}
}

// writeRun creates an ended run under root; mirrored also records hevd's
// acknowledgement of exactly these files, as host-side mirroring does.
func writeRun(t *testing.T, root, name string, end time.Time, mirrored bool) {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := dispatch.WriteJSON(filepath.Join(dir, "meta.json"), dispatch.Meta{Order: dispatch.Order{Name: name}}); err != nil {
		t.Fatal(err)
	}
	if err := dispatch.WriteJSON(filepath.Join(dir, "result.json"), dispatch.Result{Start: end.Add(-time.Hour), End: end}); err != nil {
		t.Fatal(err)
	}
	if !mirrored {
		return
	}
	var stamp strings.Builder
	for _, f := range []string{"meta.json", "result.json"} {
		info, err := os.Stat(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&stamp, "%s:%d:%d;", f, info.Size(), info.ModTime().UnixNano())
	}
	state := filepath.Join(root, ".mirror", "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"fingerprint": "fp", "stamp": stamp.String(), "host": "oven", "sent": end})
	if err := os.WriteFile(filepath.Join(state, name+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// Through the real dispatch pass: a mirrored old run goes, an unmirrored
// one of the same age stays, and a dry run deletes nothing.
func TestRunnerPrunesOnlyMirroredOrders(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, "orders")
	t.Setenv("HEV_ORDERS_DIR", root)
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	writeRun(t, root, "mirrored-old", now.Add(-20*24*time.Hour), true)
	writeRun(t, root, "unmirrored-old", now.Add(-20*24*time.Hour), false)
	writeRun(t, root, "mirrored-new", now.Add(-24*time.Hour), true)

	r := Runner{Home: home, TempDir: t.TempDir(), DispatchDir: root, OS: "linux", Now: func() time.Time { return now },
		DiskFree:    func(string) (uint64, error) { return 100 * BytesPerGiB, nil },
		CompactRuns: func(dispatch.CompactOptions) (dispatch.CompactReport, error) { return dispatch.CompactReport{}, nil }}
	exists := func(name string) bool { _, err := os.Stat(filepath.Join(root, name)); return err == nil }

	rep, err := r.Run(context.Background(), DefaultConfig(), true)
	if err != nil || rep.Orders == nil || rep.Orders.Pruned != 1 || rep.Orders.Names[0] != "mirrored-old" ||
		rep.Orders.SkippedUnmirrored != 1 || rep.Orders.SkippedRecent != 1 || rep.Orders.BytesFreed <= 0 || len(rep.Errors) != 0 {
		t.Fatalf("dry run: %+v %+v %v", rep, rep.Orders, err)
	}
	if !exists("mirrored-old") {
		t.Fatal("dry run deleted a run")
	}
	rep, err = r.Run(context.Background(), DefaultConfig(), false)
	if err != nil || rep.Orders == nil || rep.Orders.Pruned != 1 || len(rep.Errors) != 0 {
		t.Fatalf("run: %+v %+v %v", rep, rep.Orders, err)
	}
	if exists("mirrored-old") || !exists("unmirrored-old") || !exists("mirrored-new") {
		t.Fatalf("after prune: mirrored-old=%v unmirrored-old=%v mirrored-new=%v", exists("mirrored-old"), exists("unmirrored-old"), exists("mirrored-new"))
	}
	st, err := readState(home)
	if err != nil || st.PrunedOrders != 1 || st.PrunedOrderBytes <= 0 {
		t.Fatalf("state: %+v %v", st, err)
	}
}
