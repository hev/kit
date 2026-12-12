package dispatch

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/hev/kit/internal/weave"
)

func TestInstructionAliasProjection(t *testing.T) {
	for _, tc := range []struct {
		name           string
		sources        []weave.Source
		agents, claude string
		link           bool
	}{
		{"narrow-target", []weave.Source{{Path: "AGENTS.md", Target: "AGENTS.md", Keep: []string{"## Keep"}}}, "narrow", "narrow", true},
		{"exclude-target", []weave.Source{{Path: "other.md", Target: "other.md"}}, "absent", "absent", false},
		{"narrow-alias", []weave.Source{{Path: "AGENTS.md", Target: "AGENTS.md"}, {Path: "CLAUDE.md", Target: "CLAUDE.md", Keep: []string{"## Keep"}}}, "full", "narrow", false},
		{"whole-alias-narrow-target", []weave.Source{{Path: "AGENTS.md", Target: "AGENTS.md", Keep: []string{"## Keep"}}, {Path: "CLAUDE.md", Target: "CLAUDE.md"}}, "narrow", "full", false},
		{"whole-alias-only", []weave.Source{{Path: "CLAUDE.md", Target: "CLAUDE.md"}}, "absent", "full", false},
		{"alias-only", []weave.Source{{Path: "CLAUDE.md", Target: "CLAUDE.md", Keep: []string{"## Keep"}}}, "absent", "narrow", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			dir := t.TempDir()
			wt := filepath.Join(dir, "wt")
			if err := os.Mkdir(wt, 0700); err != nil {
				t.Fatal(err)
			}
			git := func(args ...string) {
				t.Helper()
				if _, err := gitOutput(wt, args...); err != nil {
					t.Fatal(err)
				}
			}
			git("init", "-q")
			git("config", "user.email", "test@example.invalid")
			git("config", "user.name", "Test")
			full := []byte("# Project\n\n## Keep\nKeep this.\n\n## Drop\nDrop this.\n")
			for _, p := range []string{"AGENTS.md", "other.md"} {
				if err := os.WriteFile(filepath.Join(wt, p), full, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink("AGENTS.md", filepath.Join(wt, "CLAUDE.md")); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			git("add", ".")
			git("commit", "-qm", "fixture")
			recipe := weave.Recipe{Version: 1, Task: "test", Sources: tc.sources}
			files, err := planInstructions(wt, recipe)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(recipe)
			if err != nil {
				t.Fatal(err)
			}
			rp := filepath.Join(dir, "recipe.json")
			if err = os.WriteFile(rp, raw, 0600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err = weave.Run([]string{"build", "--root", wt, "--recipe", rp, "--out", filepath.Join(dir, "bundle")}, &out); err != nil {
				t.Fatal(err)
			}
			bundle, err := weave.LoadBundle(filepath.Join(dir, "bundle"))
			if err != nil {
				t.Fatal(err)
			}
			for i, f := range files {
				for _, b := range bundle.Files {
					if f.Path == b.Path && f.Form == FormNarrowed {
						files[i].SHA256 = b.SHA256
						files[i].Bytes = b.Bytes
					}
				}
			}
			restore, err := applyInstructions(dir, Meta{ContextBundle: &ContextRecord{Bundle: "bundle", Instructions: files}})
			if err != nil {
				t.Fatal(err)
			}
			narrow, _, err := weave.Narrow(full, []string{"## Keep"}, nil)
			if err != nil {
				t.Fatal(err)
			}
			for p, want := range map[string]string{"AGENTS.md": tc.agents, "CLAUDE.md": tc.claude} {
				data, err := os.ReadFile(filepath.Join(wt, p))
				if want == "absent" {
					if !os.IsNotExist(err) {
						t.Fatalf("%s should be absent: %v", p, err)
					}
					if _, err := os.Lstat(filepath.Join(wt, p)); !os.IsNotExist(err) {
						t.Fatalf("dangling alias %s", p)
					}
					continue
				}
				expected := full
				if want == "narrow" {
					expected = narrow
				}
				if err != nil || !bytes.Equal(data, expected) {
					t.Fatalf("%s: %q, %v", p, data, err)
				}
			}
			st, err := os.Lstat(filepath.Join(wt, "CLAUDE.md"))
			if tc.claude != "absent" && (err != nil || (st.Mode()&os.ModeSymlink != 0) != tc.link) {
				t.Fatalf("alias form: %v %v", st, err)
			}
			if warnings := restore(); len(warnings) != 0 {
				t.Fatalf("restore warnings: %v", warnings)
			}
			if target, err := os.Readlink(filepath.Join(wt, "CLAUDE.md")); err != nil || target != "AGENTS.md" {
				t.Fatalf("alias not restored: %s %v", target, err)
			}
			if data, err := os.ReadFile(filepath.Join(wt, "AGENTS.md")); err != nil || !bytes.Equal(data, full) {
				t.Fatal("target not restored", err)
			}
			status, err := gitOutput(wt, "status", "--porcelain")
			if err != nil || len(status) != 0 {
				t.Fatalf("dirty after restore: %s %v", status, err)
			}
			if tc.name == "exclude-target" {
				git("rm", "--cached", "CLAUDE.md")
				if _, err := planInstructions(wt, recipe); err == nil {
					t.Fatal("accepted removal of an untracked alias's target")
				}
			}
		})
	}
}
