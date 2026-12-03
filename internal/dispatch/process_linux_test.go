package dispatch

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestRecordHarnessPreservesExitOfFastLinuxChild(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, "/bin/sh", "-c", "exit 7")
	setupChild(child)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = child.Process.Kill()
		if child.ProcessState == nil {
			_ = child.Wait()
		}
	}()

	// Force the child to exit before registration without reaping it.
	pid := child.Process.Pid
	for {
		_, alive, err := linuxProcessStat(pid)
		if err != nil {
			t.Fatal(err)
		}
		if !alive {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("harness did not exit")
		case <-time.After(time.Millisecond):
		}
	}
	if err := recordHarness(dir, child); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "harness.json")
	if processRecordLive(path) || processRecordMayBeLive(path) {
		t.Fatal("an exited harness must not count as live")
	}
	if err := child.Wait(); err == nil || child.ProcessState.ExitCode() != 7 {
		t.Fatalf("harness lost its exit status: %v", err)
	}
}
