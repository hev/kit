package compat

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCodexInboxCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix install layout")
	}
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home = filepath.Join(home, "home with spaces")
	t.Setenv("HOME", home)
	link := filepath.Join(home, ".local", "bin", "hev")
	if err := os.MkdirAll(filepath.Dir(link), 0755); err != nil {
		t.Fatal(err)
	}
	const fallback = "pinned"
	want := shlexQuote(link) + " peers-native inbox-hook"
	for _, version := range []string{"first", "second"} {
		exe := filepath.Join(home, ".hev", "versions", version, "hev")
		if err := os.MkdirAll(filepath.Dir(exe), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(exe, nil, 0755); err != nil {
			t.Fatal(err)
		}
		if got := codexInboxCommand(exe, fallback); got != fallback {
			t.Fatal("accepted absent or mismatched link")
		}
		if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if err := os.Symlink(exe, link); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PEERS_INBOX_BIN", exe)
		if got := codexInboxCommand(exe, fallback); got != want {
			t.Fatal("hook command changed across updates")
		}
		if peersCommand()[0] != exe {
			t.Fatal("lost pinned runtime")
		}
	}
}
