//go:build !windows

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/weave"
)

// replayRun records an ended recipe-driven run on the local host "here",
// as a launch before the archive existed would have left it.
func replayRun(t *testing.T, name string) (dir string, b weave.Bundle, base string) {
	t.Helper()
	dir = filepath.Join(dispatch.Root(), name)
	if err := os.MkdirAll(filepath.Join(dir, "contexts"), 0700); err != nil {
		t.Fatal(err)
	}
	b = testBundle(t, "Add the widget.\n\n## Acceptance\n- It works.")
	if err := weave.Publish(filepath.Join(dir, "contexts", "1"), b); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "context-recipe.json"), []byte(archiveTestRecipe), 0600); err != nil {
		t.Fatal(err)
	}
	carried, err := dispatch.WithContextRecipe("---\nname: "+name+"\nhost: here\nrepo: proj\nharness: claude\nmodel: opus\nreply: macbook/foh\n---\nAdd the widget.\n\n## Acceptance\n- It works.\n", []byte(archiveTestRecipe))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "order.md"), []byte(carried), 0600); err != nil {
		t.Fatal(err)
	}
	base = strings.Repeat("e", 40)
	sum := weave.Hash([]byte(archiveTestRecipe))
	start := time.Now().UTC().Add(-time.Hour)
	m := dispatch.Meta{Order: dispatch.Order{Name: name, Host: "here", Repo: "proj", Base: "main", Harness: "claude", Model: "opus"}, Branch: "d/" + name, Start: start,
		WorkspaceBase: base, ContextDigest: b.Digest, ContextRecipeSHA256: sum,
		ContextBundle: &dispatch.ContextRecord{Digest: b.Digest, Recipe: "context-recipe.json", RecipeSHA256: sum, Base: "main", Bundle: "contexts/1",
			Manifest: "contexts/1/bundle.json", Context: "contexts/1/context.md", Delivery: "stdin", Origin: "order"}}
	if err := dispatch.WriteJSON(filepath.Join(dir, "meta.json"), m); err != nil {
		t.Fatal(err)
	}
	r := dispatch.Result{Start: start, End: start.Add(time.Minute), Branch: m.Branch, Outcome: dispatch.OutcomeDone, ContextDigest: b.Digest}
	if err := dispatch.WriteJSON(filepath.Join(dir, "result.json"), r); err != nil {
		t.Fatal(err)
	}
	return dir, b, base
}

// Rule: replay --dry-run reconstructs the order from a run (through its
// host) or from a digest after the run is gone: pinned to the recorded
// workspace_base, carrying the pinned recipe and the digest the target must
// rebuild, with --host/--harness/--model/--name applied; a --base other
// than the recorded one is refused without --allow-drift, and nothing is
// dispatched.
func TestDispatchReplayDryRun(t *testing.T) {
	cfg := closeHost(t)
	if err := os.WriteFile(cfg, []byte("[hosts.here]\nlocal = true\ncap = 1\n\n[hosts.mini]\nssh = \"mini.invalid\"\ncap = 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "contexts")
	t.Setenv(dispatch.ContextArchiveEnv, root)
	before := dispatch.NewContextMirror
	t.Cleanup(func() { dispatch.NewContextMirror = before })
	dispatch.NewContextMirror = nil
	dir, b, base := replayRun(t, "orig-run")

	// From the run: its host serves the run record (no archive yet).
	out, errOut, err := runCloseDispatch(t, "replay", "here/orig-run", "--dry-run", "--json", "--config", cfg)
	if err != nil {
		t.Fatalf("%v: %s", err, errOut)
	}
	var got struct {
		dispatch.Replay
		SourceRun  string `json:"source_run"`
		SourceHost string `json:"source_host"`
		Verified   bool   `json:"verified"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	o, err := dispatch.Parse(got.Order)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Verified || got.Digest != b.Digest || got.SourceRun != "orig-run" || got.SourceHost != "here" || o.Base != base || o.Host != "here" || o.Harness != "claude" || o.Model != "opus" || o.ExpectContext != b.Digest || !strings.HasPrefix(o.Name, "orig-run-replay-") {
		t.Fatalf("replay from run %+v\n%s", got, got.Order)
	}
	if raw, _ := dispatch.WithContextRecipe("---\nname: x\nrepo: p\n---\nx\n\n## Acceptance\n- y\n", []byte(archiveTestRecipe)); !strings.Contains(got.Order, strings.SplitN(strings.Split(raw, "\n")[1], " ", 2)[1]) {
		t.Fatal("replay does not carry the pinned recipe")
	}
	if strings.Contains(got.Order, "reply:") || dispatch.OrderIntent(got.Order) != "Add the widget.\n\n## Acceptance\n- It works." {
		t.Fatalf("replay order:\n%s", got.Order)
	}
	// Fetching it archived it here.
	if _, err := dispatch.OpenArchivedContext(root, b.Digest); err != nil {
		t.Fatalf("not archived: %v", err)
	}

	// The run record is removed; the digest still replays, with overrides.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	out, errOut, err = runCloseDispatch(t, "replay", b.Digest[:12], "--dry-run", "--config", cfg, "--host", "mini", "--harness", "codex", "--model", "gpt-5", "--name", "ab-codex")
	if err != nil {
		t.Fatalf("%v: %s", err, errOut)
	}
	for _, want := range []string{"Replay ab-codex (dry run; nothing sent)", "context " + b.Digest + ", verified, from the context archive", "target host mini", "base " + base, "harness codex gpt-5",
		"name: ab-codex\n", "host: mini\n", "harness: codex\n", "model: gpt-5\n", "expect_context: " + b.Digest, "context_recipe: "} {
		if !strings.Contains(out, want) {
			t.Fatalf("dry run lacks %q:\n%s", want, out)
		}
	}
	// A different base is drift: refused unless allowed.
	if _, _, err := runCloseDispatch(t, "replay", b.Digest, "--dry-run", "--config", cfg, "--base", "main"); err == nil || !strings.Contains(err.Error(), "--allow-drift") {
		t.Fatalf("drift without --allow-drift: %v", err)
	}
	out, _, err = runCloseDispatch(t, "replay", b.Digest, "--dry-run", "--config", cfg, "--base", "main", "--allow-drift")
	if err != nil || !strings.Contains(out, "base: main\n") || strings.Contains(out, "expect_context:") || !strings.Contains(out, "drift allowed") {
		t.Fatalf("allowed drift %v:\n%s", err, out)
	}
	// The run is gone and no digest matches: refused.
	if _, _, err := runCloseDispatch(t, "replay", "here/orig-run", "--dry-run", "--config", cfg); err == nil {
		t.Fatal("replayed a removed run")
	}
	if _, _, err := runCloseDispatch(t, "replay", strings.Repeat("0", 12), "--dry-run", "--config", cfg); err == nil {
		t.Fatal("replayed an unknown digest")
	}
	// Dry runs dispatch nothing.
	entries, _ := os.ReadDir(dispatch.Root())
	for _, e := range entries {
		if dispatch.ValidName(e.Name()) {
			t.Fatalf("dry run created run %s", e.Name())
		}
	}
}
