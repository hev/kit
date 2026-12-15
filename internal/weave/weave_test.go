package weave

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T) string {
	t.Helper()
	p := t.TempDir()
	p, e := filepath.EvalSymlinks(p)
	if e != nil {
		t.Fatal(e)
	}
	files := map[string]string{"AGENTS.md": "Always run tests.\nKeep user-facing messages short and provide concrete recovery steps.\n[missing](gone.md)\n<script>alert(1)</script>\n", "CLAUDE.md": "Never run tests.\nKeep user-facing messages short and provide concrete recovery steps.\n", ".claude/skills/test/SKILL.md": "Scope: testing\n[asset](assets/a.bin)\n", ".claude/skills/test/assets/a.bin": string([]byte{0, 255, 128, 1})}
	for n, b := range files {
		path := filepath.Join(p, n)
		if e = os.MkdirAll(filepath.Dir(path), 0755); e != nil {
			t.Fatal(e)
		}
		if e = os.WriteFile(path, []byte(b), 0644); e != nil {
			t.Fatal(e)
		}
	}
	return p
}
func TestFlow(t *testing.T) {
	root := fixture(t)
	r, e := Discover(root)
	if e != nil {
		t.Fatal(e)
	}
	a := Assess(root, r)
	rules := map[string]bool{}
	for _, f := range a.Findings {
		rules[f.Rule] = true
		if f.Path == "" || f.Line < 1 {
			t.Fatal("finding lacks evidence")
		}
	}
	for _, rule := range []string{"possible-conflict", "unscoped", "missing-reference", "repeated-line"} {
		if !rules[rule] {
			t.Errorf("missing %s: %+v", rule, a)
		}
	}
	b, e := Build(root, r)
	if e != nil {
		t.Fatal(e)
	}
	again, _ := Build(root, r)
	if !bytes.Equal(encode(b), encode(again)) {
		t.Fatal("not deterministic")
	}
	out := filepath.Join(root, "bundle")
	if e = publish(out, bundleFiles(b)); e != nil {
		t.Fatal(e)
	}
	loaded, e := loadBundle(out)
	if e != nil || loaded.Digest != b.Digest {
		t.Fatal(e)
	}
	for _, f := range b.Files {
		raw, e := os.ReadFile(filepath.Join(out, "materialized", f.Target))
		if e != nil || !bytes.Equal(raw, f.Data) {
			t.Fatalf("lost bytes %s: %v", f.Target, e)
		}
	}
	r.Task = "Another assignment"
	r.Sources = r.Sources[:1]
	next, e := Build(root, r)
	if e != nil {
		t.Fatal(e)
	}
	diff := Diff(b, next)
	if len(diff.Changes) < 2 {
		t.Fatal("missing task/removal diff")
	}
	if e = publish(out, map[string][]byte{"context.md": []byte("overwrite")}); e == nil {
		t.Fatal("overwrote output")
	}
	for _, f := range b.Files {
		raw, _ := read(root, f.Path)
		if hash(raw) != f.SHA256 {
			t.Fatal("source changed")
		}
	}
	html := string(render(b, &diff))
	if strings.Contains(html, "<script>alert(1)</script>") {
		t.Fatal("raw injection")
	}
	if !strings.Contains(html, `\u003cscript\u003e`) {
		t.Fatal("missing escaped hostile content")
	}
}
func TestBadRecipesAndSources(t *testing.T) {
	root := fixture(t)
	for _, p := range []string{"../outside", "/etc/passwd", "a/../AGENTS.md", "a\\b", ".", ""} {
		_, e := Build(root, Recipe{Version: 1, Task: "test", Sources: []Source{{Path: p, Target: "AGENTS.md"}}})
		if e == nil {
			t.Errorf("accepted path %q", p)
		}
	}
	if e := os.Symlink(filepath.Join(t.TempDir(), "outside.md"), filepath.Join(root, "linked.md")); e != nil {
		t.Fatal(e)
	}
	for _, r := range []Recipe{{Version: 1, Task: "test", Sources: []Source{{Path: "linked.md", Target: "AGENTS.md"}}}, {Version: 1, Task: "test", Sources: []Source{{Path: "missing", Target: "x"}}}, {Version: 1, Task: "test", Sources: []Source{{Path: "AGENTS.md", Target: "../out"}}}, {Version: 1, Task: "test", Sources: []Source{{Path: "AGENTS.md", Target: "x"}, {Path: "CLAUDE.md", Target: "x"}}}, {Version: 1, Task: "test", Sources: []Source{{Path: "AGENTS.md", Target: "x"}, {Path: "CLAUDE.md", Target: "x/y"}}}, {Version: 2, Task: "test", Sources: []Source{{Path: "AGENTS.md", Target: "x"}}}} {
		if _, e := Build(root, r); e == nil {
			t.Errorf("accepted %+v", r)
		}
	}
	outside := t.TempDir()
	if e := os.WriteFile(filepath.Join(outside, "file"), []byte("outside"), 0600); e != nil {
		t.Fatal(e)
	}
	if e := os.Symlink(outside, filepath.Join(root, "escape")); e != nil {
		t.Fatal(e)
	}
	if _, e := read(root, "escape/file"); e == nil {
		t.Fatal("ancestor escape")
	}
	r, _ := Discover(root)
	if len(r.Sources) != 4 {
		t.Fatal("unexpected discovery", r)
	}
}
func TestDuplicateProposal(t *testing.T) {
	root := fixture(t)
	b, _ := read(root, "AGENTS.md")
	os.WriteFile(filepath.Join(root, "CLAUDE.md"), b, 0644)
	r, _ := Discover(root)
	a := Assess(root, r)
	if len(a.Improved.Sources) != len(r.Sources)-1 {
		t.Fatal("no concrete improvement")
	}
	if len(r.Sources) != 4 {
		t.Fatal("baseline mutated")
	}
}
func TestCLI(t *testing.T) {
	root := fixture(t)
	var w bytes.Buffer
	for _, cmd := range []string{"assess", "extract"} {
		out := filepath.Join(root, cmd)
		if e := Run([]string{cmd, "--root", root, "--out", out}, &w); e != nil {
			t.Fatal(e)
		}
	}
	var r Recipe
	if e := load(filepath.Join(root, "extract", "recipe.json"), &r); e != nil {
		t.Fatal(e)
	}
	p := filepath.Join(root, "recipe.json")
	os.WriteFile(p, encode(r), 0644)
	if e := Run([]string{"build", "--root", filepath.Join(root, "extract", "sources"), "--recipe", p, "--out", filepath.Join(root, "built")}, &w); e != nil {
		t.Fatal(e)
	}
	for _, raw := range []string{`{"version":1,"unknown":1}`, `{} {}`, `broken`} {
		os.WriteFile(p, []byte(raw), 0644)
		if e := Run([]string{"build", "--recipe", p, "--out", filepath.Join(root, "bad")}, &w); e == nil {
			t.Fatal("malformed accepted")
		}
	}
	if e := Run([]string{"review", "--bundle", filepath.Join(root, "built"), "--addr", "0.0.0.0:0"}, &w); e == nil {
		t.Fatal("public bind")
	}
	bundlePath := filepath.Join(root, "built", "bundle.json")
	var b Bundle
	load(bundlePath, &b)
	b.Task = "tampered"
	os.WriteFile(bundlePath, encode(b), 0644)
	if _, e := loadBundle(filepath.Dir(bundlePath)); e == nil {
		t.Fatal("tampering undetected")
	}
}
func TestManifestOrder(t *testing.T) {
	root := fixture(t)
	r, _ := Discover(root)
	a, _ := Build(root, r)
	r.Sources[0], r.Sources[1] = r.Sources[1], r.Sources[0]
	b, _ := Build(root, r)
	if len(Diff(a, b).Changes) == 0 {
		t.Fatal("reorder missing from diff")
	}
	if a.Digest == b.Digest {
		t.Fatal("order not hashed")
	}
	var decoded Bundle
	if e := json.Unmarshal(encode(a), &decoded); e != nil {
		t.Fatal(e)
	}
}

func TestRelocatedSources(t *testing.T) {
	a, b := fixture(t), fixture(t)
	r, _ := Discover(a)
	x, e := Build(a, r)
	if e != nil {
		t.Fatal(e)
	}
	y, e := Build(b, r)
	if e != nil {
		t.Fatal(e)
	}
	if !bytes.Equal(encode(x), encode(y)) {
		t.Fatal("bundle embeds environment-dependent paths")
	}
}

// Internal aliases must work through discovery, planning and building; external
// targets, broken links and directories must never become recipe input.
func TestSymlinkBoundary(t *testing.T) {
	root := fixture(t)
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, target string
		allowed      bool
	}{
		{"internal", "AGENTS.md", true}, {"absolute-internal", filepath.Join(root, "AGENTS.md"), true},
		{"external", outside, false}, {"broken", "absent", false}, {"directory", ".claude", false}, {"root", ".", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := tc.name + ".md"
			if err := os.Symlink(tc.target, filepath.Join(root, p)); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			_, err := Build(root, Recipe{Version: 1, Task: "test", Sources: []Source{{Path: p, Target: "copy.md"}}})
			if (err == nil) != tc.allowed {
				t.Fatalf("allowed=%v: %v", tc.allowed, err)
			}
			if err != nil && strings.Contains(err.Error(), outside) {
				t.Fatal("leaked external path")
			}
		})
	}
}

func TestInstructionAliasFlow(t *testing.T) {
	for _, target := range []string{"AGENTS.md", "./AGENTS.md"} {
		t.Run(target, func(t *testing.T) {
			root := fixture(t)
			if err := os.Remove(filepath.Join(root, "CLAUDE.md")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(root, "CLAUDE.md")); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			// Exercise a symlinked ancestor and a root that itself is an alias.
			alias := filepath.Join(t.TempDir(), "repo")
			if err := os.Symlink(root, alias); err != nil {
				t.Fatal(err)
			}
			for _, r := range []string{root, alias} {
				found, err := Discover(r)
				if err != nil {
					t.Fatal(err)
				}
				if len(found.Sources) != 3 {
					t.Fatalf("duplicate sources: %+v", found)
				}
				plan, err := MakePlan(r, "test")
				if err != nil {
					t.Fatal(err)
				}
				bundle, err := Build(r, plan.Recipe)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Count(bundle.Context, "<script>alert(1)</script>") != 1 {
					t.Fatal("duplicated instruction content")
				}
			}
			if err := os.Remove(filepath.Join(root, "CLAUDE.md")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(t.TempDir(), "outside"), filepath.Join(root, "CLAUDE.md")); err != nil {
				t.Fatal(err)
			}
			if _, err := Discover(root); err == nil {
				t.Fatal("discovered broken alias")
			}
			outside := filepath.Join(t.TempDir(), "outside.md")
			if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(root, "CLAUDE.md")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(root, "CLAUDE.md")); err != nil {
				t.Fatal(err)
			}
			if _, err := Discover(root); err == nil {
				t.Fatal("discovered escaping alias")
			}
		})
	}
}
