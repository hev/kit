//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/followthrough"
)

func ledgerCLIHome(t *testing.T) (home, config, binding, calls string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HEV_HOME", home)
	t.Setenv("HEV_WORKSPACE", "")
	t.Setenv("HEV_KIT_MIRROR_ORDERS", "")
	t.Setenv("HEV_ORDERS_DIR", filepath.Join(home, "orders"))
	t.Setenv("HEV_RUN", "")
	t.Setenv("HEV_ORCHESTRATOR", "")
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("TMUX_TMPDIR", t.TempDir())
	config, binding, calls = filepath.Join(home, "dispatch.toml"), filepath.Join(home, "config.toml"), filepath.Join(home, "ssh-calls")
	t.Setenv("HEV_CONFIG", binding)
	t.Setenv("PATH", home+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("TEST_DISPATCH_SSH_CALLS", calls)
	return
}

func runDispatchCLI(t *testing.T, config string, args ...string) (string, string, error) {
	t.Helper()
	cmd := newDispatchCommand()
	var out, warnings bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&warnings)
	cmd.SetArgs(append([]string{"--config", config}, args...))
	err := cmd.Execute()
	return out.String(), warnings.String(), err
}

// A hosted answer with zero rows for a host known to publish there is
// coverage: ls does not scan that host directly. --live still does.
func TestDispatchLsTrustsEmptyHostedAnswerForCoveredHost(t *testing.T) {
	home, config, binding, calls := ledgerCLIHome(t)
	const key = "hev_0123456789abcdefghijklmnopqrstuv"
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(`{"data":[],"next_cursor":null}`))
	}))
	defer server.Close()
	write := func(path, data string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(binding, fmt.Sprintf("[kit]\napi = %q\nkey = %q\n", server.URL, key), 0600)
	write(config, "[hosts.remote]\nssh = 'remote'\n", 0600)
	// The remote's hevd mirrors its own orders and says so on list.
	write(filepath.Join(home, "ssh"), `#!/bin/sh
echo ssh >> "$TEST_DISPATCH_SSH_CALLS"
cat > "$TEST_DISPATCH_SSH_CALLS.req"
echo '{"host_mirrored":true,"rows":[{"name":"direct-run","host":"remote","repo":"kit","state":"running","start":"2026-01-01T00:00:00Z"}]}'
`, 0700)
	sshCalls := func() int {
		data, _ := os.ReadFile(calls)
		return strings.Count(string(data), "ssh\n")
	}
	out, warnings, err := runDispatchCLI(t, config, "ls", "--host", "remote")
	if err != nil || !strings.Contains(out, "direct-run") || warnings != "" || sshCalls() != 1 {
		t.Fatalf("first ls: %v %q %q ssh=%d", err, out, warnings, sshCalls())
	}
	req, _ := os.ReadFile(calls + ".req")
	if !strings.Contains(string(req), `"filter":{"visible":true}`) {
		t.Fatalf("ls did not send its view as a server-side filter: %s", req)
	}
	out, warnings, err = runDispatchCLI(t, config, "ls", "--host", "remote")
	if err != nil || strings.Contains(out, "direct-run") || warnings != "" || sshCalls() != 1 {
		t.Fatalf("covered host was scanned directly: %v %q %q ssh=%d", err, out, warnings, sshCalls())
	}
	if requests.Load() != 2 {
		t.Fatalf("hosted requests = %d", requests.Load())
	}
	out, _, err = runDispatchCLI(t, config, "ls", "--live", "--host", "remote")
	if err != nil || !strings.Contains(out, "direct-run") || sshCalls() != 2 {
		t.Fatalf("--live must stay the direct escape hatch: %v %q ssh=%d", err, out, sshCalls())
	}
}

func TestDispatchJournalCommandAndShowJournal(t *testing.T) {
	home, config, _, _ := ledgerCLIHome(t)
	if err := os.WriteFile(config, []byte("[hosts.desk]\nlocal = true\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(dispatch.Root(), "cli-run")
	if err := os.MkdirAll(filepath.Join(dir, "wt"), 0700); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(-time.Hour)
	meta, _ := json.Marshal(dispatch.Meta{Order: dispatch.Order{Name: "cli-run", Host: "desk", Repo: "kit"}, Start: start})
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), meta, 0600); err != nil {
		t.Fatal(err)
	}
	// Inside the worker: HEV_RUN names the order.
	t.Setenv("HEV_RUN", "cli-run")
	out, _, err := runDispatchCLI(t, config, "journal", "--kind", "progress", "--head", "abcdef1", "tests", "pass", "hev_0123456789abcdefghijklmnopqrstuv")
	if err != nil || !strings.Contains(out, "journaled cli-run") {
		t.Fatalf("journal: %v %q", err, out)
	}
	t.Setenv("HEV_RUN", "")
	// From the run's worktree.
	wd, _ := os.Getwd()
	if err := os.Chdir(filepath.Join(dir, "wt")); err != nil {
		t.Fatal(err)
	}
	out, _, err = runDispatchCLI(t, config, "journal", "--json", "--round", "2", "from", "the", "worktree")
	_ = os.Chdir(wd)
	var e dispatch.JournalEntry
	if err != nil || json.Unmarshal([]byte(out), &e) != nil || e.Round != 2 || e.Text != "from the worktree" {
		t.Fatalf("cwd journal: %v %q", err, out)
	}
	// Explicitly named, oversized and refused.
	if _, _, err = runDispatchCLI(t, config, "journal", "--name", "cli-run", strings.Repeat("x", dispatch.JournalMaxInput+1)); err == nil {
		t.Fatal("oversized journal entry accepted")
	}
	if _, _, err = runDispatchCLI(t, config, "journal", "--name", "cli-run", "--kind", "Bad Kind", "x"); err == nil {
		t.Fatal("invalid kind accepted")
	}
	if _, _, err = runDispatchCLI(t, config, "journal", "nothing to detect"); err == nil || !strings.Contains(err.Error(), "--name") {
		t.Fatalf("undetected journal must ask for --name: %v", err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, dispatch.JournalFile))
	if strings.Contains(string(raw), "hev_0123456789") || strings.Count(string(raw), "\n") != 2 {
		t.Fatalf("journal file: %s", raw)
	}
	out, _, err = runDispatchCLI(t, config, "show", "cli-run", "--journal")
	if err != nil || !strings.Contains(out, "progress") || !strings.Contains(out, "[round 2] from the worktree") || !strings.Contains(out, "abcdef1") {
		t.Fatalf("show --journal: %v\n%s", err, out)
	}
	out, _, err = runDispatchCLI(t, config, "show", "cli-run", "--json")
	var r dispatch.Response
	if err != nil || json.Unmarshal([]byte(out), &r) != nil || len(r.Journal) != 2 {
		t.Fatalf("show --json journal: %v %d", err, len(r.Journal))
	}
	_ = home
}

// Follow-through discovery asks hosts for this session's open runs only,
// and a round inspects one run by name with a bounded deadline.
func TestFollowUsesFilteredBoundedDiscovery(t *testing.T) {
	oldInv, oldRPC := followInventory, followRPC
	t.Cleanup(func() { followInventory, followRPC = oldInv, oldRPC })
	var filters []*dispatch.ListFilter
	followInventory = func(_ dispatch.Config, _ string, f *dispatch.ListFilter) map[string]dispatch.Response {
		filters = append(filters, f)
		return map[string]dispatch.Response{"worker": {Rows: []dispatch.Row{{Meta: dispatch.Meta{Order: dispatch.Order{Name: "task", Reply: "desk/foh"}}, State: "done"}}}}
	}
	inv, err := followSnapshot(dispatch.Config{Hosts: map[string]dispatch.Host{"worker": {Local: true}}}, "worker", "desk/foh", &bytes.Buffer{})
	if err != nil || len(inv["worker"].Rows) != 1 {
		t.Fatal(err)
	}
	if len(filters) != 1 || filters[0] == nil || filters[0].Reply != "desk/foh" || !filters[0].OpenOnly {
		t.Fatalf("follow snapshot filter = %+v", filters)
	}
	var got dispatch.Request
	var deadline time.Duration
	followRPC = func(ctx context.Context, _ dispatch.Host, q dispatch.Request) (dispatch.Response, error) {
		got = q
		if d, ok := ctx.Deadline(); ok {
			deadline = time.Until(d)
		}
		return dispatch.Response{Rows: []dispatch.Row{{Meta: dispatch.Meta{Order: dispatch.Order{Name: "task"}}, State: "running"}}}, nil
	}
	d := &followDriver{cfg: dispatch.Config{Hosts: map[string]dispatch.Host{"worker": {Local: true}}}}
	row, _, err := d.Inspect(context.Background(), followthrough.Run{Host: "worker", Name: "task"})
	if err != nil || row.Name != "task" {
		t.Fatal(err)
	}
	if got.Filter == nil || len(got.Filter.Names) != 1 || got.Filter.Names[0] != "task" {
		t.Fatalf("inspect list filter = %+v", got.Filter)
	}
	if deadline <= 0 || deadline > followInspectTimeout {
		t.Fatalf("inspect deadline %s", deadline)
	}
}
