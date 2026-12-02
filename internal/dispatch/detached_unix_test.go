//go:build !windows

package dispatch

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func rejectTmux(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	marker := filepath.Join(bin, "called")
	t.Setenv("DISPATCH_TMUX_MARKER", marker)
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\n: > \"$DISPATCH_TMUX_MARKER\"\nexit 99\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(func() {
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Errorf("dispatch invoked tmux: %v", err)
		}
	})
}

func TestPIDInventoryAndNotificationRejectStaleRecords(t *testing.T) {
	queueTestHome(t)
	rejectTmux(t)
	identity, err := processIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	for name, record := range map[string]pidRecord{
		"worker":        {os.Getpid(), identity},
		"orch-one":      {os.Getpid(), identity},
		"orch-recycled": {os.Getpid(), "stale-" + identity},
		"orch-dead":     {0, identity},
		"recycled":      {os.Getpid(), "stale-" + identity},
		"dead":          {0, identity},
	} {
		dir := filepath.Join(Root(), name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := WriteJSON(filepath.Join(dir, "supervisor.json"), record); err != nil {
			t.Fatal(err)
		}
	}
	names, err := liveNames()
	if err != nil || len(names) != 1 || !names["worker"] {
		t.Fatalf("unexpected dispatch inventory: %v, %v", names, err)
	}
	if n, err := LiveOrchestrators(); err != nil || n != 1 {
		t.Fatalf("unexpected orchestrator inventory: %d, %v", n, err)
	}
	if !notificationSessionExists("worker") || notificationSessionExists("dead") || notificationSessionExists("recycled") {
		t.Fatal("notification liveness disagrees with PID records")
	}
}

func TestStopRejectsRecycledHarnessPID(t *testing.T) {
	queueTestHome(t)
	rejectTmux(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "/bin/sh", "-c", "exec sleep 15")
	setupChild(c)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { killTree(c); _ = c.Wait() }()
	dir := filepath.Join(Root(), "recycled")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(filepath.Join(dir, "meta.json"), Meta{Order: Order{Name: "recycled"}}); err != nil {
		t.Fatal(err)
	}
	identity, err := processIdentity(c.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"supervisor.json", "harness.json"} {
		if err := WriteJSON(filepath.Join(dir, file), pidRecord{c.Process.Pid, "stale-" + identity}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Handle(Request{Action: "stop", Name: "recycled"}); err != nil {
		t.Fatal(err)
	}
	if got, err := processIdentity(c.Process.Pid); err != nil || got != identity {
		t.Fatalf("stop disturbed an unrelated process: %q, %v", got, err)
	}
}
