package compat

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestCodexInboxCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix install layout")
	}
	home := filepath.Join(t.TempDir(), "home with 'quotes'")
	t.Setenv("HOME", home)
	link := filepath.Join(home, ".local", "bin", "hev")
	if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
		t.Fatal(err)
	}
	home, err := filepath.EvalSymlinks(home)
	if err != nil {
		t.Fatal(err)
	}
	const fallback = "pinned"
	if codexInboxCommand(link, fallback) != fallback {
		t.Fatal("changed unmanaged command")
	}
	var commands, binaries []string
	for _, version := range []string{"0.9.0-edge.1234567", "0.9.0-edge.abcdef0"} {
		exe := filepath.Join(home, ".hev", "versions", version, "hev")
		if err := os.MkdirAll(filepath.Dir(exe), 0755); err != nil {
			t.Fatal(err)
		}
		script := "#!/bin/sh\nprintf '%s' \"" + version + " $*\"\n"
		if err := os.WriteFile(exe, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.Symlink(exe, link); err != nil {
			t.Fatal(err)
		}
		binaries = append(binaries, exe)
		commands = append(commands, codexInboxCommand(exe, fallback))
	}
	if commands[0] != commands[1] {
		t.Fatal("command changed across updates")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	run := func(bin string) (string, error) {
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", commands[0])
		cmd.Env = []string{"PEERS_INBOX_BIN=" + bin}
		out, err := cmd.Output()
		return string(out), err
	}
	for _, bin := range binaries {
		want := filepath.Base(filepath.Dir(bin)) + " peers-native inbox-hook"
		if got, err := run(bin); err != nil || got != want {
			t.Fatalf("wrong runtime or arguments: %q, %v", got, err)
		}
	}
	root := filepath.Dir(filepath.Dir(binaries[0]))
	dirAlias := filepath.Join(root, "3.0.0")
	if err := os.Symlink(filepath.Dir(binaries[0]), dirAlias); err != nil {
		t.Fatal(err)
	}
	fileAlias := filepath.Join(root, "4.0.0", "hev")
	if err := os.MkdirAll(filepath.Dir(fileAlias), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(binaries[0], fileAlias); err != nil {
		t.Fatal(err)
	}
	for _, bin := range []string{"", link, fileAlias, filepath.Join(dirAlias, "hev"), filepath.Dir(binaries[0]) + "/../" + filepath.Base(filepath.Dir(binaries[1])) + "/hev"} {
		if _, err := run(bin); err == nil {
			t.Fatal("accepted missing or unpinned executable")
		}
	}
}
