//go:build !windows

package dispatch

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Rule: no back-of-house environment carries the caller's tmux client
// identity. Kept: everything else the caller exported still reaches it.
func TestBOHEnvironmentsDropTmuxIdentity(t *testing.T) {
	t.Setenv("TMUX", "/tmp/tmux-501/default,123,0")
	t.Setenv("TMUX_PANE", "%7")
	t.Setenv("TMUX_TMPDIR", "/tmp/kept")
	t.Setenv("BOH_KEPT", "yes")
	envs := map[string][]string{
		"child":        childEnvironment(""),
		"orchestrator": childEnvironment("follow-x"),
		"control":      controlEnvironment(),
		"worker":       workerEnvironment(Meta{}, os.Environ(), nil),
	}
	for name, env := range envs {
		joined := "\n" + strings.Join(env, "\n") + "\n"
		if strings.Contains(joined, "\nTMUX=") || strings.Contains(joined, "\nTMUX_PANE=") {
			t.Errorf("%s environment carries tmux identity", name)
		}
		if !strings.Contains(joined, "\nBOH_KEPT=yes\n") || !strings.Contains(joined, "\nTMUX_TMPDIR=/tmp/kept\n") {
			t.Errorf("%s environment dropped unrelated names", name)
		}
	}
}

// Rule: a worker sees no TMUX/TMUX_PANE, dispatch itself never runs tmux,
// and the worker's own `tmux kill-server` cannot end another run, whose
// liveness is its supervisor process record.
func TestWorkerTmuxKillCannotEndAnotherRun(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TMUX", "/tmp/tmux-501/default,123,0")
	t.Setenv("TMUX_PANE", "%7")
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	tmuxLog := filepath.Join(bin, "tmux.log")
	t.Setenv("BOH_TMUX_LOG", tmuxLog)
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\necho \"$*\" >> \"$BOH_TMUX_LOG\"\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	harness := "#!/bin/sh\necho '{\"type\":\"thread.started\",\"thread_id\":\"boh-session\"}'\nenv > ../worker.env\ntmux kill-server\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(harness), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}

	// Another run, live by its supervisor record.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	other := exec.CommandContext(ctx, "/bin/sh", "-c", "exec sleep 60")
	other.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Process.Kill(); _ = other.Wait() }()
	otherDir := filepath.Join(Root(), "other-run")
	if err := os.MkdirAll(otherDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeProcessRecord(filepath.Join(otherDir, "supervisor.json"), other.Process.Pid); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(Root(), "boh-worker")
	if err := os.MkdirAll(filepath.Join(dir, "wt"), 0700); err != nil {
		t.Fatal(err)
	}
	m := Meta{LaunchResolved: true, Order: Order{Name: "boh-worker", Harness: "codex", Timeout: 1}, Branch: "d/boh-worker"}
	if err := WriteJSON(filepath.Join(dir, "meta.json"), m); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- Supervise("boh-worker") }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(45 * time.Second):
		_ = os.WriteFile(filepath.Join(dir, "stop"), nil, 0600)
		t.Fatal("supervisor did not finish")
	}

	env, err := os.ReadFile(filepath.Join(dir, "worker.env"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(env), "\n") {
		if strings.HasPrefix(line, "TMUX=") || strings.HasPrefix(line, "TMUX_PANE=") {
			t.Fatalf("worker sees %s", line)
		}
	}
	calls, _ := os.ReadFile(tmuxLog)
	if got := strings.TrimSpace(string(calls)); got != "kill-server" {
		t.Fatalf("tmux calls other than the worker's own kill-server: %q", got)
	}
	if !supervisorLive(otherDir) {
		t.Fatal("another run died when a worker killed its tmux server")
	}
	if names, err := liveNames(); err != nil || !names["other-run"] || names["boh-worker"] {
		t.Fatalf("liveness from process records: %v %v", names, err)
	}
}
