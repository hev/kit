package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/weave"
)

const archiveTestRecipe = `{"version":1,"task":"replaced by the order","sources":[{"path":"AGENTS.md","target":"AGENTS.md","drop":["## Release"]}]}` + "\n"

// archiveEnv isolates HOME and the context archive, with no mirror.
func archiveEnv(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(t.TempDir(), "contexts")
	t.Setenv(dispatch.ContextArchiveEnv, root)
	before := dispatch.NewContextMirror
	t.Cleanup(func() { dispatch.NewContextMirror = before })
	dispatch.NewContextMirror = nil
	return root
}

// testBundle builds a narrowed bundle from a fixture repository.
func testBundle(t *testing.T, task string) weave.Bundle {
	t.Helper()
	repo := t.TempDir()
	agents := "# Fixture\nRun the tests.\n\n## Release\nTag it.\n"
	if err := os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte(agents), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := weave.DecodeRecipe([]byte(archiveTestRecipe))
	if err != nil {
		t.Fatal(err)
	}
	r.Task = task
	b, err := weave.Build(repo, r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func archiveTestContext(t *testing.T, root string) *dispatch.ArchivedContext {
	t.Helper()
	b := testBundle(t, "Add the widget.\n\n## Acceptance\n- It works.")
	a := &dispatch.ArchivedContext{Record: dispatch.ContextArchiveRecord{Version: dispatch.ContextArchiveVersion, Digest: b.Digest, RecipeSHA256: weave.Hash([]byte(archiveTestRecipe)),
		Recipe: "context-recipe.json", Origin: "order", Repo: "proj", Base: "main", WorkspaceBase: strings.Repeat("c", 40), Harness: "claude", Model: "opus",
		OrderText: "---\nname: orig\nrepo: proj\nharness: claude\n---\nAdd the widget.\n", Run: "orig", ArchivedAt: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)},
		Bundle: b, BundleJSON: weave.EncodeBundle(b), Context: []byte(b.Context), Recipe: []byte(archiveTestRecipe)}
	if _, _, err := dispatch.StoreContext(root, a); err != nil {
		t.Fatal(err)
	}
	return a
}

// Rule: show and export find an archived context by full digest or an
// unambiguous 8+ digit prefix, print what it pinned, and export a bundle
// directory that loads, reviews and diffs as Weave's own; a short, unknown
// or tampered digest is refused and export never writes into an existing
// directory.
func TestContextShowExport(t *testing.T) {
	root := archiveEnv(t)
	a := archiveTestContext(t, root)
	d := a.Record.Digest

	out, err := runContextCLI(t, "show", d[:10])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{d, "repo proj, base main at " + strings.Repeat("c", 40), weave.Hash([]byte(archiveTestRecipe)), "AGENTS.md → AGENTS.md", "dropped: ## Release", "kept: # Fixture", "archived 2026-11-29T12:00:00Z"} {
		if !strings.Contains(out, want) {
			t.Fatalf("show lacks %q:\n%s", want, out)
		}
	}
	out, err = runContextCLI(t, "show", d, "--json")
	if err != nil {
		t.Fatal(err)
	}
	var s contextSummary
	if err := json.Unmarshal([]byte(out), &s); err != nil || s.Digest != d || s.WorkspaceBase != strings.Repeat("c", 40) || len(s.Sources) != 1 || s.Sources[0].Dropped[0] != "## Release" || s.Bytes == 0 {
		t.Fatalf("show --json %v: %s", err, out)
	}

	exported := filepath.Join(t.TempDir(), "exported")
	if _, err := runContextCLI(t, "export", d[:8], "--out", exported); err != nil {
		t.Fatal(err)
	}
	b, err := weave.LoadBundle(exported)
	if err != nil || b.Digest != d {
		t.Fatalf("exported bundle: %v", err)
	}
	if raw, _ := os.ReadFile(filepath.Join(exported, "context-recipe.json")); string(raw) != archiveTestRecipe {
		t.Fatalf("exported recipe %q", raw)
	}
	if raw, _ := os.ReadFile(filepath.Join(exported, "context.md")); string(raw) != b.Context {
		t.Fatal("exported context.md")
	}
	// hev context diff reads it like any bundle.
	other := filepath.Join(t.TempDir(), "other")
	if err := weave.Publish(other, testBundle(t, "Something else.")); err != nil {
		t.Fatal(err)
	}
	if _, err := runContextCLI(t, "diff", "--before", exported, "--after", other, "--out", filepath.Join(t.TempDir(), "diff")); err != nil {
		t.Fatalf("diff on export: %v", err)
	}
	if _, err := runContextCLI(t, "export", d, "--out", exported); err == nil {
		t.Fatal("exported over an existing directory")
	}

	for _, ref := range []string{d[:7], "not-a-digest", strings.Repeat("0", 64)} {
		if _, err := runContextCLI(t, "show", ref); err == nil {
			t.Fatalf("show %q", ref)
		}
	}
	// Tampered on disk: refused on read, nothing exported.
	dir := filepath.Join(root, "sha256", d[:2], d)
	if err := os.WriteFile(filepath.Join(dir, "context.md"), []byte("# Assignment\n\nsomething else\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runContextCLI(t, "show", d); err == nil {
		t.Fatal("showed a tampered context")
	}
	tampered := filepath.Join(t.TempDir(), "tampered")
	if _, err := runContextCLI(t, "export", d, "--out", tampered); err == nil {
		t.Fatal("exported a tampered context")
	}
	if _, err := os.Stat(tampered); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("tampered export left a directory")
	}
}
