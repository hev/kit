package dispatch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Rule: a recipe-driven launch archives its verified bundle by digest; the
// archive outlives the run record, and a replay built from it, based on the
// recorded commit, rebuilds the same digest on the target. A replay whose
// rebuilt context differs is refused unless drift was allowed.
func TestContextArchiveReplayLifecycle(t *testing.T) {
	allowHarnessProbes(t)
	h := newContextHarness(t)
	root := filepath.Join(t.TempDir(), "contexts")
	t.Setenv(ContextArchiveEnv, root)
	before := NewContextMirror
	t.Cleanup(func() { NewContextMirror = before })
	NewContextMirror = nil

	if err := h.start(contextOrder("ctx-orig", "claude", "recipes/ok.json")); err != nil {
		t.Fatal(err)
	}
	m := runMeta(t, "ctx-orig")
	digest := m.ContextDigest
	baseCommit := h.git(filepath.Join(Root(), "ctx-orig", "wt"), "rev-parse", "origin/main")
	if err := superviseRound("ctx-orig"); err != nil {
		t.Fatal(err)
	}
	if r := ctxResult(t, filepath.Join(Root(), "ctx-orig")); r.ContextArchiveError != "" || r.Error != "" {
		t.Fatalf("result %+v", r)
	}
	a, err := OpenArchivedContext(root, digest)
	if err != nil {
		t.Fatalf("launch did not archive %s: %v", digest, err)
	}
	rec := a.Record
	if rec.Repo != "proj" || rec.Base != "main" || rec.WorkspaceBase != baseCommit || rec.Harness != "claude" || rec.Recipe != "recipes/ok.json" || rec.RecipeCommit != baseCommit || rec.Run != "ctx-orig" {
		t.Fatalf("record %+v", rec)
	}
	recipe, _ := os.ReadFile(filepath.Join(h.origin, "recipes", "ok.json"))
	if string(a.Recipe) != string(recipe) || !strings.Contains(rec.OrderText, "Add the widget.") {
		t.Fatalf("recipe %q order %q", a.Recipe, rec.OrderText)
	}
	// What the harness was given is what was archived.
	stdin, _ := h.captured(1, "claude")
	if string(stdin) != string(a.Context) {
		t.Fatal("archived context.md differs from the harness's standard input")
	}

	// A second launch with the same context keeps the one snapshot.
	info, _ := os.Stat(filepath.Join(archivePath(root, digest), "record.json"))
	if _, err := archiveAttemptContext(filepath.Join(Root(), "ctx-orig"), runMeta(t, "ctx-orig")); err != nil {
		t.Fatal(err)
	}
	again, _ := os.Stat(filepath.Join(archivePath(root, digest), "record.json"))
	if !again.ModTime().Equal(info.ModTime()) {
		t.Fatal("snapshot rewritten")
	}

	// A run that predates the archive is served from its run record, which
	// then archives it.
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	r, err := Handle(Request{Action: "context-fetch", Name: "ctx-orig"})
	if err != nil {
		t.Fatal(err)
	}
	fetched, err := Unseal(r.ContextArchive, digest)
	if err != nil || fetched.Record.WorkspaceBase != baseCommit {
		t.Fatalf("context-fetch: %v", err)
	}
	if _, err := OpenArchivedContext(root, digest); err != nil {
		t.Fatalf("run-record fallback not archived: %v", err)
	}

	// The run record goes away; the archive still replays it.
	if _, err := Handle(Request{Action: "clean", Name: "ctx-orig"}); err != nil {
		_ = os.RemoveAll(filepath.Join(Root(), "ctx-orig"))
	}
	if _, err := os.Stat(filepath.Join(Root(), "ctx-orig")); err == nil {
		_ = os.RemoveAll(filepath.Join(Root(), "ctx-orig"))
	}
	found, err := FindContext(digest[:10])
	if err != nil {
		t.Fatal(err)
	}

	// The default branch moves on and changes a recipe source.
	if err := os.WriteFile(filepath.Join(h.origin, "AGENTS.md"), []byte("# Fixture\nScope: all tasks.\nA new rule.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	h.git(h.origin, "commit", "-q", "-am", "move on")

	// Replayed on the recorded commit: same digest, and the target launches.
	rp, err := BuildReplay(found, ReplayOptions{Name: "ctx-replay", Harness: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.start(rp.Order); err != nil {
		t.Fatalf("replay start: %v", err)
	}
	rm := runMeta(t, "ctx-replay")
	if rm.ContextDigest != digest || rm.Base != baseCommit || rm.Harness != "codex" {
		t.Fatalf("replay meta digest=%s base=%s harness=%s", rm.ContextDigest, rm.Base, rm.Harness)
	}
	if head := h.git(filepath.Join(Root(), "ctx-replay", "wt"), "rev-parse", "HEAD"); head != baseCommit {
		t.Fatalf("replay worktree at %s, want %s", head, baseCommit)
	}

	// The same expectation on the moved branch is refused at launch.
	drifted := strings.Replace(rp.Order, "name: ctx-replay", "name: ctx-drift", 1)
	drifted = strings.Replace(drifted, "base: "+baseCommit, "base: main", 1)
	if err := h.start(drifted); err == nil || !strings.Contains(err.Error(), "context drift") {
		t.Fatalf("drifted replay: %v", err)
	}
	// With drift allowed it launches on the new context.
	rp, err = BuildReplay(found, ReplayOptions{Name: "ctx-allowed", Base: "main", AllowDrift: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.start(rp.Order); err != nil {
		t.Fatalf("allowed drift: %v", err)
	}
	if d := runMeta(t, "ctx-allowed").ContextDigest; d == "" || d == digest {
		t.Fatalf("allowed drift digest %s", d)
	}
}
