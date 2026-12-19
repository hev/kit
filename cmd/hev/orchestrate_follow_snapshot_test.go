package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/spf13/cobra"
)

// followSnapshotFixture is a dispatch.toml with oven, mini and an unrelated
// client host win-oven, and an inventory where the caller has an open run on
// oven and on mini. down names hosts whose snapshot fails.
func followSnapshotFixture(t *testing.T, down ...string) (run func(args ...string) (string, string, error), started *string, snapshotted *[]string) {
	t.Helper()
	oldInv, oldRPC, oldStart, oldOwn, oldNow := followInventory, followRPC, followStart, followOwnAddress, followNow
	t.Cleanup(func() {
		followInventory, followRPC, followStart, followOwnAddress, followNow = oldInv, oldRPC, oldStart, oldOwn, oldNow
	})
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HEV_CONFIG", filepath.Join(home, ".hev", "config.toml"))
	t.Setenv("HEV_WORKSPACE", "")
	config := filepath.Join(t.TempDir(), "dispatch.toml")
	if err := os.WriteFile(config, []byte("[hosts.oven]\nssh = 'oven'\ncap = 4\n[hosts.mini]\nssh = 'mini'\ncap = 4\n[hosts.win-oven]\nssh = 'hev@100.64.0.9'\ncap = 2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	followOwnAddress = func(context.Context) (string, error) { return "desk/foh", nil }
	followNow = func() time.Time { return time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC) }
	snapshotted = &[]string{}
	followInventory = func(cfg dispatch.Config, host string, _ *dispatch.ListFilter) map[string]dispatch.Response {
		out := map[string]dispatch.Response{}
		for name := range cfg.Hosts {
			*snapshotted = append(*snapshotted, name)
			r := dispatch.Response{Rows: []dispatch.Row{{Meta: dispatch.Meta{Order: dispatch.Order{Name: "task-" + name, Repo: "kit", Reply: "desk/foh"}}, State: "running"}}}
			for _, d := range down {
				if d == name {
					r = dispatch.Response{Error: "hevd on " + name + " unreachable (dial tcp: i/o timeout); not falling back to ssh"}
				}
			}
			out[name] = r
		}
		sort.Strings(*snapshotted)
		return out
	}
	started = new(string)
	followStart = func(_ *cobra.Command, _ dispatch.Config, h dispatch.Host, o dispatch.Order, text, _ string) error {
		*started = text
		return nil
	}
	followRPC = func(context.Context, dispatch.Host, dispatch.Request) (dispatch.Response, error) {
		t.Fatal("unexpected rpc")
		return dispatch.Response{}, nil
	}
	run = func(args ...string) (string, string, error) {
		c := newOrchestrateCommand()
		var out, errout bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&errout)
		c.SetArgs(append(append([]string{"follow"}, args...), "--config", config))
		err := c.Execute()
		return out.String(), errout.String(), err
	}
	return run, started, snapshotted
}

// Rule (board #61, kept): an unrelated host in dispatch.toml that cannot be
// snapshotted does not block `follow --host oven`; it is named in a warning,
// its runs are left out, and the runs on every reachable host are followed.
func TestFollowSnapshotSkipsUnreachableUnrelatedHost(t *testing.T) {
	run, started, _ := followSnapshotFixture(t, "win-oven")
	_, errout, err := run("--host", "oven")
	if err != nil {
		t.Fatal(err, errout)
	}
	if !strings.Contains(errout, "warning: skipping host win-oven") || !strings.Contains(errout, "not followed") {
		t.Fatalf("no warning: %q", errout)
	}
	if !strings.Contains(*started, `"name": "task-oven"`) || !strings.Contains(*started, `"name": "task-mini"`) || strings.Contains(*started, "task-win-oven") {
		t.Fatalf("plan: %s", *started)
	}
}

// Rule (board #61, refused): when the target host itself cannot be
// snapshotted, follow fails cleanly, naming it, and starts nothing; an
// unknown target fails before any snapshot.
func TestFollowSnapshotFailsWhenTargetUnreachable(t *testing.T) {
	run, started, snapshotted := followSnapshotFixture(t, "oven", "win-oven")
	_, _, err := run("--host", "oven")
	if err == nil || !strings.Contains(err.Error(), "cannot snapshot target host oven") || *started != "" {
		t.Fatalf("err %v started %q", err, *started)
	}
	*snapshotted = nil
	if _, _, err := run("--host", "nowhere"); err == nil || len(*snapshotted) != 0 {
		t.Fatal("unknown target:", err, *snapshotted)
	}
}

// Rule (workspace scope): follow snapshots only the active workspace's
// hosts; a host outside it is never asked, reachable or not.
func TestFollowSnapshotIsWorkspaceScoped(t *testing.T) {
	run, started, snapshotted := followSnapshotFixture(t, "win-oven")
	os.MkdirAll(filepath.Dir(os.Getenv("HEV_CONFIG")), 0700)
	if err := os.WriteFile(os.Getenv("HEV_CONFIG"), []byte("[workspaces.hevonly]\ndir='~/workspace'\nhosts=['oven','mini']\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_WORKSPACE", "hevonly")
	_, errout, err := run("--host", "oven")
	if err != nil {
		t.Fatal(err, errout)
	}
	if strings.Join(*snapshotted, ",") != "mini,oven" {
		t.Fatalf("snapshotted %v", *snapshotted)
	}
	if strings.Contains(errout, "win-oven") || *started == "" {
		t.Fatalf("stderr %q", errout)
	}
}
