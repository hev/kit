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

func TestOrchestratorLauncherSurvivesVersionPruning(t *testing.T) {
	home := t.TempDir()
	makeBinary := func(version, message string) string {
		t.Helper()
		path := filepath.Join(home, ".hev", "versions", version, "hev")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\necho "+message+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	old := makeBinary("old", "old")
	current := makeBinary("current", "updated")
	launcher := filepath.Join(home, ".local", "bin", "hev")
	if err := os.MkdirAll(filepath.Dir(launcher), 0700); err != nil {
		t.Fatal(err)
	}
	fallback := func() (string, error) { return old, nil }
	assertResolved := func(want string) string {
		t.Helper()
		got, err := resolveOrchestratorExecutable(home, old, fallback)
		if err != nil || got != want {
			t.Fatalf("resolved %q, want %q: %v", got, want, err)
		}
		return got
	}
	assertResolved(old)
	if err := os.WriteFile(launcher, nil, 0600); err != nil {
		t.Fatal(err)
	}
	assertResolved(old)
	if err := os.Remove(launcher); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(old, launcher); err != nil {
		t.Fatal(err)
	}
	command := assertResolved(launcher)

	pending := launcher + ".new"
	if err := os.Symlink(current, pending); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(pending, launcher); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(old)); err != nil {
		t.Fatal(err)
	}
	assertResolved(launcher)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, command).CombinedOutput(); err != nil || string(out) != "updated\n" {
		t.Fatalf("cached launcher failed after version pruning: %q, %v", out, err)
	}
}
