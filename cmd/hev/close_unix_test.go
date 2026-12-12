//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/peers"
	"github.com/hev/kit/internal/testenv"
)

func TestCloseCLIRealTmux(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux is required")
	}

	home := t.TempDir()
	workDir := filepath.Join(home, "work")
	otherDir := filepath.Join(home, "other")
	for _, dir := range []string{workDir, otherDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("HEV_CONFIG", filepath.Join(home, ".hev", "config.toml"))
	t.Setenv("HEV_WORKSPACE", "")
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("TMUX_TMPDIR", testenv.SocketDir(t))
	oldWorkspaceFlag := workspaceFlag
	workspaceFlag = ""
	t.Cleanup(func() { workspaceFlag = oldWorkspaceFlag })

	tmuxRun := func(args ...string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c := exec.CommandContext(ctx, "tmux", append([]string{"-f", "/dev/null"}, args...)...)
		out, err := c.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	mustTmux := func(args ...string) string {
		t.Helper()
		out, err := tmuxRun(args...)
		if err != nil {
			t.Fatalf("tmux %v: %v (%s)", args, err, out)
		}
		return out
	}
	hasSession := func(id string) bool {
		_, err := tmuxRun("has-session", "-t", id)
		return err == nil
	}
	newSession := func(name, dir string) (id, pane string) {
		t.Helper()
		id = mustTmux("new-session", "-d", "-s", name, "-c", dir, "-P", "-F", "#{session_id}", "sleep 60")
		t.Cleanup(func() { _, _ = tmuxRun("kill-session", "-t", id) })
		pane = mustTmux("display-message", "-p", "-t", id, "#{pane_id}")
		wantDir := dir
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			wantDir = real
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if got, err := tmuxRun("display-message", "-p", "-t", id, "#{pane_current_path}"); err == nil && (got == dir || got == wantDir) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		return id, pane
	}

	runClose := func(args ...string) (string, string, error) {
		c := newCloseCommand(peers.New)
		var out, errOut bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&errOut)
		c.SetArgs(args)
		err := c.Execute()
		return out.String(), errOut.String(), err
	}

	alphaID, alphaPane := newSession("alpha", workDir)
	betaID, _ := newSession("beta", workDir)
	outsideID, outsidePane := newSession("outside", otherDir)
	jobID, jobPane := newSession("job-build", workDir)
	orchID, _ := newSession("orch-desk", workDir)
	mustTmux("set-option", "-t", orchID, "@peers-role", "orchestrator")

	// 1. No args outside tmux refuses without touching any session.
	if _, _, err := runClose(); err == nil || !strings.Contains(err.Error(), "outside tmux") {
		t.Fatalf("no-arg outside tmux: got err=%v", err)
	}
	for _, id := range []string{alphaID, betaID, outsideID, jobID, orchID} {
		if !hasSession(id) {
			t.Fatalf("session %s was touched on outside-tmux refusal", id)
		}
	}

	// 2. Unresolvable $TMUX_PANE fails closed without touching any session.
	t.Setenv("TMUX_PANE", "%99999")
	if _, _, err := runClose(); err == nil || !strings.Contains(err.Error(), "$TMUX_PANE") {
		t.Fatalf("unresolvable pane: got err=%v", err)
	}
	if !hasSession(alphaID) || !hasSession(betaID) {
		t.Fatal("sessions were touched on unresolvable $TMUX_PANE")
	}

	// 3. No args inside tmux with --dry-run --json plans only the current session.
	t.Setenv("TMUX_PANE", alphaPane)
	out, _, err := runClose("--dry-run", "--json")
	if err != nil {
		t.Fatalf("no-arg dry-run: %v", err)
	}
	var dryRes peers.CloseResult
	if err := json.Unmarshal([]byte(out), &dryRes); err != nil {
		t.Fatalf("parse dry-run json %q: %v", out, err)
	}
	if !dryRes.DryRun || len(dryRes.Sessions) != 1 || dryRes.Sessions[0].Name != "alpha" || dryRes.Sessions[0].ID != alphaID || dryRes.Sessions[0].Status != "planned" {
		t.Fatalf("unexpected dry-run result: %+v", dryRes)
	}
	if !hasSession(alphaID) {
		t.Fatal("dry-run closed current session")
	}

	// 4. No args inside tmux closes only the current session.
	out, _, err = runClose()
	if err != nil {
		t.Fatalf("no-arg close: %v", err)
	}
	if !strings.Contains(out, "alpha: close closed") {
		t.Fatalf("unexpected close output: %q", out)
	}
	if hasSession(alphaID) {
		t.Fatal("current session survived no-arg close")
	}
	if !hasSession(betaID) {
		t.Fatal("other session was closed by no-arg close")
	}

	// 5. Machinery and orchestrator sessions are refused (both explicit and no-arg).
	t.Setenv("TMUX_PANE", jobPane)
	if _, _, err := runClose(); err == nil || !strings.Contains(err.Error(), "machinery session") {
		t.Fatalf("no-arg inside machinery session: got err=%v", err)
	}
	if !hasSession(jobID) {
		t.Fatal("machinery session was closed by no-arg close")
	}
	t.Setenv("TMUX_PANE", "")
	for _, protected := range []string{"job-build", "orch-desk"} {
		if _, _, err := runClose("beta", protected); err == nil || !strings.Contains(err.Error(), "machinery session") {
			t.Fatalf("protected %q: got err=%v", protected, err)
		}
		if !hasSession(betaID) || !hasSession(jobID) || !hasSession(orchID) {
			t.Fatalf("protected batch closed a session for %q", protected)
		}
	}

	// 6. Workspace scoping refuses out-of-workspace sessions (both explicit and no-arg) while allowing in-workspace sessions.
	cfgPath := os.Getenv("HEV_CONFIG")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := "[workspaces.work]\ndir = " + `"` + filepath.ToSlash(workDir) + `"` + "\n" +
		"[workspaces.other]\ndir = " + `"` + filepath.ToSlash(otherDir) + `"` + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HEV_WORKSPACE", "work")
	if _, _, err := runClose("outside"); err == nil || !strings.Contains(err.Error(), "current workspace") {
		t.Fatalf("out-of-workspace session accepted: err=%v", err)
	}
	t.Setenv("TMUX_PANE", outsidePane)
	if _, _, err := runClose(); err == nil || !strings.Contains(err.Error(), "current workspace") {
		t.Fatalf("no-arg out-of-workspace session accepted: err=%v", err)
	}
	t.Setenv("TMUX_PANE", "")
	if !hasSession(outsideID) {
		t.Fatal("out-of-workspace session was closed")
	}

	// Explicit session close inside workspace with --json succeeds.
	out, _, err = runClose("beta", "--json")
	if err != nil {
		t.Fatalf("explicit in-workspace close: %v", err)
	}
	var closeRes peers.CloseResult
	if err := json.Unmarshal([]byte(out), &closeRes); err != nil {
		t.Fatalf("parse close json %q: %v", out, err)
	}
	if closeRes.DryRun || len(closeRes.Sessions) != 1 || closeRes.Sessions[0].Name != "beta" || closeRes.Sessions[0].ID != betaID || closeRes.Sessions[0].Status != "closed" {
		t.Fatalf("unexpected explicit close result: %+v", closeRes)
	}
	if hasSession(betaID) {
		t.Fatal("explicit session survived close")
	}

	// 7. Backward compatibility: `hev peers close` still works and still requires SESSION args.
	compatID, _ := newSession("compat-sess", workDir)
	runPeers := func(args ...string) (string, error) {
		c := newPeersCommand(true)
		var out, errOut bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&errOut)
		c.SetArgs(args)
		err := c.Execute()
		return out.String(), err
	}
	if _, err := runPeers("close"); err == nil {
		t.Fatal("hev peers close accepted zero arguments")
	}
	out, err = runPeers("close", "compat-sess", "--dry-run", "--json")
	if err != nil {
		t.Fatalf("hev peers close dry-run: %v", err)
	}
	var compatDry peers.CloseResult
	if err := json.Unmarshal([]byte(out), &compatDry); err != nil || !compatDry.DryRun || len(compatDry.Sessions) != 1 || compatDry.Sessions[0].ID != compatID {
		t.Fatalf("unexpected peers close dry-run: %q err=%v", out, err)
	}
	if !hasSession(compatID) {
		t.Fatal("peers close dry-run closed session")
	}
	if _, err := runPeers("close", compatID); err != nil {
		t.Fatalf("hev peers close by ID: %v", err)
	}
	if hasSession(compatID) {
		t.Fatal("compat session survived hev peers close")
	}
}
