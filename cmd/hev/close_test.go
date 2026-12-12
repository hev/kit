package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hev/kit/internal/peers"
)

func TestCloseHelpDocumentsSurface(t *testing.T) {
	c := newCloseCommand(peers.New)
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs([]string{"--help"})
	if err := c.Execute(); err != nil {
		t.Fatalf("close --help failed: %v", err)
	}
	help := out.String()
	for _, want := range []string{"[SESSION...]", "--dry-run", "--json", "current tmux", "$TMUX_PANE"} {
		if !strings.Contains(help, want) {
			t.Errorf("hev close --help missing %q:\n%s", want, help)
		}
	}
}

func TestCloseNoArgsRefusesOutsideTmuxAndInvalidPane(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HEV_CONFIG", filepath.Join(home, ".hev", "config.toml"))
	t.Setenv("HEV_WORKSPACE", "")
	oldWorkspaceFlag := workspaceFlag
	workspaceFlag = ""
	t.Cleanup(func() { workspaceFlag = oldWorkspaceFlag })

	called := false
	stubEngine := func() *peers.Engine {
		e := peers.New()
		e.Command = func(_ context.Context, _ string, _ io.Reader, _ ...string) (string, error) {
			called = true
			return "", errors.New("tmux: error connecting to /tmp/secret-home/tmux.sock")
		}
		return e
	}

	// Unset $TMUX_PANE: must refuse cleanly without touching tmux.
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	c := newCloseCommand(stubEngine)
	var out, errOut bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&errOut)
	c.SetArgs(nil)
	err := c.Execute()
	if err == nil || !strings.Contains(err.Error(), "outside tmux") || !strings.Contains(err.Error(), "SESSION") {
		t.Fatalf("outside tmux: got err=%v", err)
	}
	if called {
		t.Fatal("invoked tmux when $TMUX_PANE was unset")
	}

	// Non-pane $TMUX_PANE values must also fail closed without invoking tmux.
	for _, bad := range []string{"alpha", "0", "$0", "../%0", "%1\n"} {
		called = false
		t.Setenv("TMUX_PANE", bad)
		c := newCloseCommand(stubEngine)
		c.SetOut(&out)
		c.SetErr(&errOut)
		c.SetArgs(nil)
		err := c.Execute()
		if err == nil || !strings.Contains(err.Error(), "$TMUX_PANE") {
			t.Fatalf("pane %q: got err=%v", bad, err)
		}
		if called {
			t.Fatalf("pane %q: invoked tmux for malformed pane id", bad)
		}
	}

	// Valid-looking pane ID whose tmux query fails: error must not leak local socket paths.
	t.Setenv("TMUX_PANE", "%42")
	called = false
	c = newCloseCommand(stubEngine)
	c.SetOut(&out)
	c.SetErr(&errOut)
	c.SetArgs(nil)
	err = c.Execute()
	if err == nil || !strings.Contains(err.Error(), "$TMUX_PANE") {
		t.Fatalf("failed tmux query: got err=%v", err)
	}
	if strings.Contains(err.Error(), "/tmp/secret-home") {
		t.Fatalf("error leaked local path: %v", err)
	}
	if !called {
		t.Fatal("expected tmux lookup for well-formed pane id")
	}
}
