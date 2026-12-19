package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatch"
)

func prunedCLI(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := newDispatchCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(append([]string{"prune"}, args...))
	err := cmd.Execute()
	return out.String(), err
}

func isolatePruneCLI(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HEV_ORDERS_DIR", filepath.Join(home, "orders"))
	t.Setenv("HEV_DISPATCH_CONFIG", filepath.Join(home, "missing.toml"))
	return home
}

// The CLI forwards exactly the caller's choices; the host decides the rest.
func TestDispatchPruneCLIRequest(t *testing.T) {
	isolatePruneCLI(t)
	old := dispatchPruneRPC
	t.Cleanup(func() { dispatchPruneRPC = old })
	var got []dispatch.Request
	var hosts []dispatch.Host
	dispatchPruneRPC = func(_ context.Context, h dispatch.Host, q dispatch.Request) (dispatch.Response, error) {
		got, hosts = append(got, q), append(hosts, h)
		return dispatch.Response{Prune: &dispatch.PruneReport{DryRun: q.DryRun, OlderThan: q.OlderThan, Pruned: 2, BytesFreed: 2048, Names: []string{"a", "b"}, SkippedUnmirrored: 1}}, nil
	}
	out, err := prunedCLI(t, "--older-than", "3d", "--dry-run", "--force-unmirrored", "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(got) != 1 || got[0].Action != "prune" || got[0].OlderThan != "3d" || !got[0].DryRun || !got[0].ForceUnmirrored || !hosts[0].Local {
		t.Fatalf("request: %+v hosts %+v", got, hosts)
	}
	var res prunedHost
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Host != "local" || res.Report == nil || res.Report.Pruned != 2 || res.Report.BytesFreed != 2048 {
		t.Fatalf("json: %+v %v\n%s", res, err, out)
	}

	got = nil
	out, err = prunedCLI(t)
	if err != nil || len(got) != 1 || got[0].OlderThan != "14d" || got[0].DryRun || got[0].ForceUnmirrored {
		t.Fatalf("defaults: %+v %v\n%s", got, err, out)
	}
	if !strings.Contains(out, "pruned 2 runs older than 14d") || !strings.Contains(out, "1 unmirrored") || !strings.Contains(out, "pruned a") {
		t.Fatalf("text output:\n%s", out)
	}

	for _, bad := range [][]string{{"--older-than", "10m"}, {"--older-than", "soon"}, {"--host", "oven", "--all-hosts"}} {
		got = nil
		if out, err := prunedCLI(t, bad...); err == nil || len(got) != 0 {
			t.Fatalf("%v accepted: %s", bad, out)
		}
	}

	dispatchPruneRPC = func(context.Context, dispatch.Host, dispatch.Request) (dispatch.Response, error) {
		return dispatch.Response{}, nil
	}
	if out, err := prunedCLI(t); err == nil || !strings.Contains(out, "does not support prune") {
		t.Fatalf("old host: %v\n%s", err, out)
	}
}

func TestDispatchPruneTargets(t *testing.T) {
	cfg := dispatch.Config{Hosts: map[string]dispatch.Host{"oven": {SSH: "oven"}, "mini": {SSH: "mini"}}}
	load := func() (dispatch.Config, error) { return cfg, nil }
	ts, err := pruneTargets(load, "", true)
	if err != nil || len(ts) != 2 || ts[0].label != "mini" || ts[1].label != "oven" {
		t.Fatalf("all hosts: %+v %v", ts, err)
	}
	if ts, err = pruneTargets(load, "oven", false); err != nil || len(ts) != 1 || ts[0].host.SSH != "oven" {
		t.Fatalf("one host: %+v %v", ts, err)
	}
	if ts, err = pruneTargets(load, "", false); err != nil || len(ts) != 1 || !ts[0].host.Local {
		t.Fatalf("local: %+v %v", ts, err)
	}
	if _, err = pruneTargets(load, "nowhere", false); err == nil {
		t.Fatal("unknown host accepted")
	}
}

// End to end through the local RPC: without --force-unmirrored an unmirrored
// run is kept; with it, the old done run goes and the running one stays.
func TestDispatchPruneCLILocal(t *testing.T) {
	home := isolatePruneCLI(t)
	root := filepath.Join(home, "orders")
	end := time.Now().Add(-30 * 24 * time.Hour)
	mk := func(name string, result *dispatch.Result) {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := dispatch.WriteJSON(filepath.Join(dir, "meta.json"), dispatch.Meta{Order: dispatch.Order{Name: name}}); err != nil {
			t.Fatal(err)
		}
		if result != nil {
			if err := dispatch.WriteJSON(filepath.Join(dir, "result.json"), result); err != nil {
				t.Fatal(err)
			}
		}
	}
	mk("old-done", &dispatch.Result{Start: end, End: end})
	mk("still-running", nil)
	exists := func(name string) bool { _, err := os.Stat(filepath.Join(root, name)); return err == nil }

	out, err := prunedCLI(t, "--json")
	var res prunedHost
	if err != nil || json.Unmarshal([]byte(out), &res) != nil || res.Report == nil || res.Report.Pruned != 0 || res.Report.SkippedUnmirrored != 1 || res.Report.SkippedActive != 1 {
		t.Fatalf("default: %+v %v\n%s", res.Report, err, out)
	}
	if !exists("old-done") {
		t.Fatal("unmirrored run pruned without --force-unmirrored")
	}
	out, err = prunedCLI(t, "--force-unmirrored", "--dry-run")
	if err != nil || !strings.Contains(out, "would prune 1 runs") || !exists("old-done") {
		t.Fatalf("forced dry run: %v\n%s", err, out)
	}
	out, err = prunedCLI(t, "--force-unmirrored")
	if err != nil || !strings.Contains(out, "pruned 1 runs") || exists("old-done") || !exists("still-running") {
		t.Fatalf("forced: %v\n%s", err, out)
	}
}
