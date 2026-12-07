package weave

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func dropFixture(t *testing.T) (root, recipe string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"AGENTS.md":      guide,
		"docs/AGENTS.md": "# Docs\n## Style\nshort\n## Release\nrelease steps\n",
	} {
		p := filepath.Join(root, name)
		os.MkdirAll(filepath.Dir(p), 0755)
		if err := os.WriteFile(p, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	r := Recipe{Version: 1, Task: "t", Sources: []Source{{Path: "AGENTS.md", Target: "AGENTS.md"}, {Path: "docs/AGENTS.md", Target: "CLAUDE.md"}}}
	b, _ := json.Marshal(r)
	recipe = filepath.Join(t.TempDir(), "recipe.json")
	if err := os.WriteFile(recipe, b, 0644); err != nil {
		t.Fatal(err)
	}
	return root, recipe
}

func built(t *testing.T, out string) Bundle {
	t.Helper()
	b, err := LoadBundle(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Rule: each --drop FILE:## Heading removes exactly that section from the
// source it names (by path or by target) and keeps everything else; the
// recipe file itself is not changed.
func TestBuildDropKeeps(t *testing.T) {
	root, recipe := dropFixture(t)
	before, _ := os.ReadFile(recipe)
	out := filepath.Join(t.TempDir(), "b")
	var w bytes.Buffer
	if err := Run([]string{"build", "--root", root, "--recipe", recipe, "--out", out, "--drop", "AGENTS.md:## Deploy", "--drop=CLAUDE.md: ## Release"}, &w); err != nil {
		t.Fatal(err)
	}
	b := built(t, out)
	agents, docs := string(b.Files[0].Data), string(b.Files[1].Data)
	if strings.Contains(agents, "ship it") || !strings.Contains(agents, "run go test") || !strings.Contains(agents, "make") {
		t.Fatalf("AGENTS.md: %q", agents)
	}
	if strings.Contains(docs, "release steps") || !strings.Contains(docs, "short") {
		t.Fatalf("docs/AGENTS.md: %q", docs)
	}
	if !strings.Contains(w.String(), "dropped 1)") {
		t.Fatalf("summary: %s", w.String())
	}
	after, _ := os.ReadFile(recipe)
	if !bytes.Equal(before, after) {
		t.Fatal("--drop rewrote the recipe file")
	}
	// Without --drop the bundle is whole.
	whole := filepath.Join(t.TempDir(), "w")
	if err := Run([]string{"build", "--root", root, "--recipe", recipe, "--out", whole}, &w); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(built(t, whole).Files[0].Data), "ship it") {
		t.Fatal("whole build dropped a section")
	}
	// The longest source name wins: docs/AGENTS.md is not AGENTS.md.
	r := Recipe{Sources: []Source{{Path: "AGENTS.md", Target: "AGENTS.md"}, {Path: "docs/AGENTS.md", Target: "docs/AGENTS.md"}}}
	if err := ApplyDrops(&r, []string{"docs/AGENTS.md:## Style"}); err != nil || len(r.Sources[0].Drop) != 0 || r.Sources[1].Drop[0] != "## Style" {
		t.Fatalf("%v %+v", err, r.Sources)
	}
}

// Rule: a --drop naming no source, no heading in it, a malformed selector,
// or a non-build command is refused and nothing is written.
func TestBuildDropRefuses(t *testing.T) {
	root, recipe := dropFixture(t)
	for _, tc := range []struct {
		drop, want string
	}{
		{"README.md:## Deploy", `no recipe source is "README.md"`},
		{"AGENTS.md:## Nope", `matches no heading`},
		{"CLAUDE.md:## Deploy", `matches no heading`},
		{"AGENTS.md:Deploy", "invalid section selector"},
		{"AGENTS.md", "write FILE:## Heading"},
	} {
		out := filepath.Join(t.TempDir(), "b")
		err := Run([]string{"build", "--root", root, "--recipe", recipe, "--out", out, "--drop", tc.drop}, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%q: %v", tc.drop, err)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatalf("%q: wrote %s", tc.drop, out)
		}
	}
	if err := Run([]string{"assess", "--root", root, "--out", filepath.Join(t.TempDir(), "a"), "--drop", "AGENTS.md:## Deploy"}, &bytes.Buffer{}); err == nil {
		t.Fatal("assess accepted --drop")
	}
}
