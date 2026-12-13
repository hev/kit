//go:build !windows

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPickerResolution(t *testing.T) {
	sibling, other := t.TempDir(), t.TempDir()
	t.Setenv("PATH", other)
	hev := filepath.Join(sibling, "hev")
	if _, err := pickerBinary(hev); err == nil {
		t.Fatal("accepted missing picker")
	}
	for _, dir := range []string{other, sibling} {
		path := filepath.Join(dir, "hev-pick")
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if got, err := pickerBinary(hev); err != nil || got != path {
			t.Fatalf("resolved %q, %v", got, err)
		}
	}
}

func TestPickerForwardsFlagsAndScopesState(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	if err := os.WriteFile(path, []byte(`[workspaces.acme]
dir="~/acme"
color="#123456"
[workspaces.acme.kit]
key="private-marker"
[workspaces.hev.projects.tools]
dir="~/tools"
`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "hev-pick"), []byte(`#!/bin/sh
echo "$*|$TMUX_CLIENTS|$TMUX_THEME_COLORS|$TMUX_FOH_PLACES|$HEV_PICK_STATE"
`), 0700); err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	run := func(socket string, args ...string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		child := exec.CommandContext(ctx, exe, args...)
		child.Env = []string{"HEV_TEST_AS_HEV=1", "HOME=" + home, "HEV_CONFIG=" + path, "PATH=" + home, "TMUX=" + socket + ",1,1", "TMUX_FOH_PLACES=override"}
		out, err := child.CombinedOutput()
		if err != nil || strings.Contains(string(out), "private-marker") {
			t.Fatalf("picker failed or leaked private configuration: %v", err)
		}
		return strings.TrimSpace(string(out))
	}
	list := run("a", "pick", "--emit-list")
	wall := run("a", "wall", "3x2")
	if !strings.HasPrefix(list, "--emit-list|acme ~/acme") || !strings.Contains(list, "acme #123456") || !strings.Contains(list, "|override|") || strings.Replace(list, "--emit-list", "--wall 3x2", 1) != wall || wall == run("b", "pick", "--wall", "3x2") {
		t.Fatal("flags, configuration precedence or socket isolation failed")
	}
}

func TestPickerReceptionUsesWorkspaceProfile(t *testing.T) {
	home := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(home, "config.toml")
	if err := os.WriteFile(cfg, []byte("[workspaces.acme]\ndir='~/acme'\nlogin='own'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "claude"), []byte(`#!/bin/sh
test "$HEV_WORKSPACE" = acme && test "$CLAUDE_CONFIG_DIR" = "$HOME/.hev/workspaces/acme/harnesses/claude" && test -z "$ANTHROPIC_API_KEY" || exit 3
echo "$*"
`), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, exe, "pick-agent", "claude")
	child.Env = []string{"HOME=" + home, "PATH=" + home, "HEV_TEST_AS_HEV=1", "HEV_CONFIG=" + cfg, "HEV_WORKSPACE=acme", "ANTHROPIC_API_KEY=must-not-cross"}
	out, err := child.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "XP-style pairing across models") || strings.Contains(string(out), "must-not-cross") {
		t.Fatalf("reception profile or pairing instructions missing: %v", err)
	}
}
