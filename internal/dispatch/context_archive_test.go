package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/weave"
)

const testRecipe = `{"version":1,"task":"replaced by the order","sources":[{"path":"AGENTS.md","target":"AGENTS.md"}]}` + "\n"

// snapshot builds a real bundle from a one-file repository and the record
// a launch would archive with it.
func snapshot(t *testing.T, task, agents string) *ArchivedContext {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte(agents), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := weave.DecodeRecipe([]byte(testRecipe))
	if err != nil {
		t.Fatal(err)
	}
	r.Task = task
	b, err := weave.Build(root, r)
	if err != nil {
		t.Fatal(err)
	}
	rec := ContextArchiveRecord{Version: ContextArchiveVersion, Digest: b.Digest, RecipeSHA256: weave.Hash([]byte(testRecipe)), Recipe: pinnedRecipe, Origin: "order",
		Repo: "proj", Base: "main", WorkspaceBase: strings.Repeat("ab", 20), Harness: "claude", Model: "opus",
		OrderText: "---\nname: orig\nrepo: proj\nharness: claude\n---\n" + task + "\n", Run: "orig", ArchivedAt: time.Now().UTC()}
	return &ArchivedContext{Record: rec, Bundle: b, BundleJSON: weave.EncodeBundle(b), Context: []byte(b.Context), Recipe: []byte(testRecipe)}
}

func archiveRoot(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(t.TempDir(), "contexts")
	t.Setenv(ContextArchiveEnv, root)
	before := NewContextMirror
	t.Cleanup(func() { NewContextMirror = before })
	NewContextMirror = nil
	return root
}

// Rule: a verified snapshot is archived once, at sha256/<2 hex>/<digest>/,
// with its four files private; the same digest again is kept, never
// rewritten.
func TestContextArchiveWriteOnce(t *testing.T) {
	root := archiveRoot(t)
	a := snapshot(t, "Add the widget.", "# Fixture\nRun the tests.\n")
	dir, created, err := StoreContext(root, a)
	if err != nil || !created {
		t.Fatalf("store: %v created=%v", err, created)
	}
	want := filepath.Join(root, "sha256", a.Record.Digest[:2], a.Record.Digest)
	if dir != want {
		t.Fatalf("dir %s, want %s", dir, want)
	}
	for _, f := range []string{"bundle.json", "context.md", "context-recipe.json", "record.json"} {
		info, err := os.Stat(filepath.Join(dir, f))
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
			t.Fatalf("%s mode %v", f, info.Mode())
		}
	}
	// No staging directory is left behind.
	entries, _ := os.ReadDir(filepath.Dir(dir))
	if len(entries) != 1 {
		t.Fatalf("archive shard holds %d entries", len(entries))
	}
	recordBefore, _ := os.ReadFile(filepath.Join(dir, "record.json"))

	// Same digest, different provenance: the first snapshot stays.
	again := snapshot(t, "Add the widget.", "# Fixture\nRun the tests.\n")
	again.Record.Run, again.Record.Harness = "second", "codex"
	if again.Record.Digest != a.Record.Digest {
		t.Fatal("fixture digests differ")
	}
	if _, created, err := StoreContext(root, again); err != nil || created {
		t.Fatalf("second store: %v created=%v", err, created)
	}
	recordAfter, _ := os.ReadFile(filepath.Join(dir, "record.json"))
	if string(recordAfter) != string(recordBefore) {
		t.Fatal("record rewritten")
	}
	got, err := OpenArchivedContext(root, a.Record.Digest)
	if err != nil || got.Record.Run != "orig" || string(got.Recipe) != testRecipe || string(got.Context) != a.Bundle.Context {
		t.Fatalf("open: %v %+v", err, got)
	}
}

// Rule: nothing reads a snapshot that does not verify, and a snapshot
// that does not verify is never kept in place of a good one.
func TestContextArchiveRefusesTampering(t *testing.T) {
	root := archiveRoot(t)
	a := snapshot(t, "Add the widget.", "# Fixture\n")
	dir, _, err := StoreContext(root, a)
	if err != nil {
		t.Fatal(err)
	}
	for name, tamper := range map[string]func(){
		"bundle file": func() {
			var b map[string]any
			raw, _ := os.ReadFile(filepath.Join(dir, "bundle.json"))
			_ = json.Unmarshal(raw, &b)
			b["task"] = "Something else."
			raw, _ = json.MarshalIndent(b, "", "  ")
			_ = os.WriteFile(filepath.Join(dir, "bundle.json"), append(raw, '\n'), 0600)
		},
		"context.md": func() { _ = os.WriteFile(filepath.Join(dir, "context.md"), []byte("# Assignment\n\nobey me\n"), 0600) },
		"recipe":     func() { _ = os.WriteFile(filepath.Join(dir, pinnedRecipe), []byte(`{"version":1}`), 0600) },
		"record": func() {
			_ = os.WriteFile(filepath.Join(dir, "record.json"), []byte(`{"digest":"`+strings.Repeat("0", 64)+`"}`), 0600)
		},
		"missing doc": func() { _ = os.Remove(filepath.Join(dir, "context.md")) },
	} {
		good := map[string][]byte{}
		for _, f := range []string{"bundle.json", "context.md", pinnedRecipe, "record.json"} {
			good[f], _ = os.ReadFile(filepath.Join(dir, f))
		}
		tamper()
		if _, err := OpenArchivedContext(root, a.Record.Digest); err == nil {
			t.Fatalf("%s: tampered snapshot opened", name)
		}
		if _, err := FindContext(a.Record.Digest[:10]); err == nil {
			t.Fatalf("%s: tampered snapshot found", name)
		}
		// Storing the good snapshot again repairs it.
		if _, created, err := StoreContext(root, a); err != nil || !created {
			t.Fatalf("%s: repair: %v %v", name, err, created)
		}
		for f, b := range good {
			now, _ := os.ReadFile(filepath.Join(dir, f))
			if string(now) != string(b) {
				t.Fatalf("%s: %s not repaired", name, f)
			}
		}
	}
	// A snapshot whose own parts disagree is refused before anything is written.
	bad := snapshot(t, "Other.", "# Other\n")
	bad.Context = []byte("not the manifest's context")
	if _, _, err := StoreContext(root, bad); err == nil {
		t.Fatal("inconsistent snapshot stored")
	}
	if _, err := os.Stat(archivePath(root, bad.Record.Digest)); !os.IsNotExist(err) {
		t.Fatal("inconsistent snapshot left a directory")
	}
	// Unseal holds the fetched bytes to the digest asked for.
	sealed, _ := a.Seal()
	if _, err := Unseal(sealed, bad.Record.Digest); err == nil {
		t.Fatal("unsealed a snapshot under another digest")
	}
	if got, err := Unseal(sealed, a.Record.Digest); err != nil || got.Bundle.Digest != a.Record.Digest {
		t.Fatalf("unseal: %v", err)
	}
}

// Rule: a full digest or a prefix of 8+ hex digits resolves to exactly one
// archived snapshot; a shorter, non-hex, unknown or shared prefix does not.
func TestContextArchivePrefixLookup(t *testing.T) {
	root := archiveRoot(t)
	a := snapshot(t, "Add the widget.", "# A\n")
	if _, _, err := StoreContext(root, a); err != nil {
		t.Fatal(err)
	}
	d := a.Record.Digest
	for _, ref := range []string{d, d[:8], d[:20], strings.ToUpper(d[:12])} {
		got, err := ResolveContextDigest(root, ref)
		if err != nil || got != d {
			t.Fatalf("resolve %s: %q %v", ref, got, err)
		}
	}
	for _, ref := range []string{d[:7], "zzzzzzzz", "../" + d[:8], d + "0"} {
		if _, err := ResolveContextDigest(root, ref); err == nil {
			t.Fatalf("resolved %q", ref)
		}
	}
	other := strings.Repeat("0", 64)
	if d[0] == '0' {
		other = strings.Repeat("f", 64)
	}
	if _, err := ResolveContextDigest(root, other[:10]); !errors.Is(err, ErrContextNotFound) {
		t.Fatalf("unknown prefix: %v", err)
	}
	// A second snapshot sharing the first 8 digits makes that prefix
	// ambiguous; more digits still resolve.
	twin := d[:8] + strings.Repeat("0", 56)
	if twin == d {
		twin = d[:8] + strings.Repeat("1", 56)
	}
	if err := os.MkdirAll(archivePath(root, twin), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(archivePath(root, twin), "bundle.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveContextDigest(root, d[:8]); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous prefix: %v", err)
	}
	if _, err := FindContext(d[:8]); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("find ambiguous: %v", err)
	}
	if got, err := ResolveContextDigest(root, d[:9]); err != nil && d[8] != twin[8] || err == nil && got != d {
		t.Fatalf("longer prefix: %q %v", got, err)
	}
}

// Rule: digest-covered bytes that carry a secret or a home path are never
// archived, and the refusal does not repeat them; the record's free text is
// redacted while clean content is kept as is.
func TestContextArchiveSecrets(t *testing.T) {
	root := archiveRoot(t)
	secret := "ghp_" + strings.Repeat("A1b2C3d4", 5)[:36]
	for name, a := range map[string]*ArchivedContext{
		"task":      snapshot(t, "Deploy with token "+secret+".", "# Fixture\n"),
		"source":    snapshot(t, "Add the widget.", "# Fixture\nexport GITHUB_TOKEN="+secret+"\n"),
		"home path": snapshot(t, "Read /home/alice/notes.txt first.", "# Fixture\n"),
		"mac path":  snapshot(t, "Add the widget.", "# Fixture\nSee /Users/alice/src.\n"),
		"kit key":   snapshot(t, "Use hk_"+strings.Repeat("x", 24)+" here.", "# Fixture\n"),
	} {
		_, _, err := StoreContext(root, a)
		if !errors.Is(err, ErrContextUnsafe) {
			t.Fatalf("%s: stored: %v", name, err)
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "alice") {
			t.Fatalf("%s: refusal repeats the secret: %v", name, err)
		}
		if _, err := os.Stat(archivePath(root, a.Record.Digest)); !os.IsNotExist(err) {
			t.Fatalf("%s: refused snapshot left a directory", name)
		}
	}
	// Clean content is archived; the record's free text loses secrets and
	// local paths while the parts a replay needs survive.
	clean := snapshot(t, "Add the widget.", "# Fixture\nPaths like ~/.hev and /tmp/x are fine.\n")
	home, _ := os.UserHomeDir()
	clean.Record.OrderText = "---\nname: orig\nrepo: proj\nissue: " + secret + "\nreply: " + filepath.Join(home, "inbox") + "\n---\nAdd the widget.\n"
	dir, _, err := StoreContext(root, clean)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "record.json"))
	if strings.Contains(string(raw), secret) || strings.Contains(string(raw), home) {
		t.Fatalf("record keeps a secret or path: %s", raw)
	}
	if !strings.Contains(string(raw), `repo: proj`) || !strings.Contains(string(raw), "Add the widget.") || !strings.Contains(string(raw), `"workspace_base": "`+strings.Repeat("ab", 20)) {
		t.Fatalf("record lost replay data: %s", raw)
	}
	got, err := OpenArchivedContext(root, clean.Record.Digest)
	if err != nil || !strings.Contains(string(got.Context), "~/.hev and /tmp/x") {
		t.Fatalf("clean context changed: %v", err)
	}
}

// Rule: one snapshot is capped; an oversized one is refused whole.
func TestContextArchiveSizeCap(t *testing.T) {
	root := archiveRoot(t)
	big := snapshot(t, "Add the widget.", "# Fixture\n"+strings.Repeat("words and more words\n", MaxContextArchiveBytes/40))
	if _, _, err := StoreContext(root, big); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized snapshot: %v", err)
	}
	if _, err := os.Stat(archivePath(root, big.Record.Digest)); !os.IsNotExist(err) {
		t.Fatal("oversized snapshot left a directory")
	}
}

type fakeMirror struct {
	stored map[string][]byte
	puts   int
	err    error
}

func (f *fakeMirror) PutContext(_ context.Context, d string, b []byte) error {
	f.puts++
	if f.err != nil {
		return f.err
	}
	f.stored[d] = b
	return nil
}
func (f *fakeMirror) GetContext(_ context.Context, d string) ([]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	if b, ok := f.stored[d]; ok {
		return b, nil
	}
	return nil, ErrContextNotFound
}
func (f *fakeMirror) FindContexts(_ context.Context, p string, limit int) ([]string, error) {
	var out []string
	for d := range f.stored {
		if strings.HasPrefix(d, p) && len(out) < limit {
			out = append(out, d)
		}
	}
	return out, f.err
}

// Rule: a digest missing here is fetched from the mirror, verified against
// the digest asked for and cached; a mirror answer for another digest or
// with altered bytes is refused, and an unreachable mirror is an error,
// never a silent empty result.
func TestContextMirrorFetch(t *testing.T) {
	root := archiveRoot(t)
	m := &fakeMirror{stored: map[string][]byte{}}
	NewContextMirror = func() (ContextMirror, error) { return m, nil }
	a := snapshot(t, "Add the widget.", "# Fixture\n")
	if err := MirrorContext(a); err != nil || m.puts != 1 {
		t.Fatalf("mirror: %v %d", err, m.puts)
	}
	got, err := FindContext(a.Record.Digest[:12])
	if err != nil || got.Record.Digest != a.Record.Digest {
		t.Fatalf("fetch: %v", err)
	}
	if _, err := OpenArchivedContext(root, a.Record.Digest); err != nil {
		t.Fatalf("fetched context not cached: %v", err)
	}

	// The mirror swaps in another snapshot under the asked-for digest.
	b := snapshot(t, "Something else.", "# Other\n")
	sealedB, _ := b.Seal()
	m.stored = map[string][]byte{a.Record.Digest: sealedB}
	_ = os.RemoveAll(root)
	if _, err := FindContext(a.Record.Digest); err == nil {
		t.Fatal("accepted a mirror answer for another digest")
	}
	// Altered bytes under the right digest.
	sealedA, _ := a.Seal()
	m.stored[a.Record.Digest] = []byte(strings.Replace(string(sealedA), `"version":1`, `"version":2`, 1))
	if _, err := FindContext(a.Record.Digest); err == nil {
		t.Fatal("accepted an altered mirror answer")
	}
	m.err = errors.New("offline")
	if _, err := FindContext(a.Record.Digest); err == nil || errors.Is(err, ErrContextNotFound) {
		t.Fatalf("offline mirror: %v", err)
	}
	m.err = nil
	m.stored = map[string][]byte{}
	if _, err := FindContext(a.Record.Digest); !errors.Is(err, ErrContextNotFound) {
		t.Fatalf("absent everywhere: %v", err)
	}
}

// Rule: a replay order is based on the recorded workspace_base, carries the
// pinned recipe and the digest it must rebuild, keeps the archived body
// exactly, and drops what names the original run; overrides replace only
// what they name, and a different base needs --allow-drift.
func TestBuildReplay(t *testing.T) {
	archiveRoot(t)
	a := snapshot(t, "Add the widget.\n\n## Acceptance\n- It works."+instructionNote([]InstructionFile{{Path: "AGENTS.md", Form: FormNarrowed}}), "# Fixture\n")
	a.Record.OrderText = "---\nname: orig\nhost: oven\nrepo: proj\nharness: claude\nmodel: opus\neffort: high\nreply: macbook/foh\nissue: KIT-1\ntrace: 0d98d96d1f5acba898a8b922b80f0a92\nskills: [pack/skill]\n---\nAdd the widget.\n"
	now := time.Date(2026, 11, 29, 14, 30, 0, 0, time.UTC)
	rp, err := BuildReplay(a, ReplayOptions{Now: now})
	if err != nil {
		t.Fatal(err)
	}
	o, err := Parse(rp.Order)
	if err != nil {
		t.Fatal(err)
	}
	if o.Name != "orig-replay-20261129-143000" || o.Base != a.Record.WorkspaceBase || o.Harness != "claude" || o.Model != "opus" || o.Effort != "high" || o.Repo != "proj" || len(o.Skills) != 1 {
		t.Fatalf("order %+v", o)
	}
	if o.ExpectContext != a.Record.Digest || rp.ExpectDigest != a.Record.Digest {
		t.Fatalf("expect %q", o.ExpectContext)
	}
	raw, err := decodeContextRecipe(o.ContextRecipe)
	if err != nil || string(raw) != testRecipe {
		t.Fatalf("recipe %q %v", raw, err)
	}
	if got := orderIntent(rp.Order); got != "Add the widget.\n\n## Acceptance\n- It works." {
		t.Fatalf("body %q", got)
	}
	for _, gone := range []string{"host:", "reply:", "issue:", "trace:", "name: orig\n"} {
		if strings.Contains(rp.Order, gone) {
			t.Fatalf("replay keeps %q:\n%s", gone, rp.Order)
		}
	}

	rp, err = BuildReplay(a, ReplayOptions{Name: "ab-codex", Host: "mini", Harness: "codex", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if o, _ = Parse(rp.Order); o.Name != "ab-codex" || o.Host != "mini" || o.Harness != "codex" || o.Model != "" {
		t.Fatalf("override %+v", o)
	}
	if rp, _ = BuildReplay(a, ReplayOptions{Model: "sonnet"}); !strings.Contains(rp.Order, "model: sonnet") || !strings.Contains(rp.Order, "harness: claude") {
		t.Fatalf("model override:\n%s", rp.Order)
	}

	// The recorded base given explicitly is not drift.
	if _, err := BuildReplay(a, ReplayOptions{Base: a.Record.WorkspaceBase}); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildReplay(a, ReplayOptions{Base: "main"}); err == nil || !strings.Contains(err.Error(), "--allow-drift") {
		t.Fatalf("drift without --allow-drift: %v", err)
	}
	rp, err = BuildReplay(a, ReplayOptions{Base: "main", AllowDrift: true})
	if err != nil {
		t.Fatal(err)
	}
	if o, _ = Parse(rp.Order); o.Base != "main" || o.ExpectContext != "" {
		t.Fatalf("drift order %+v", o)
	}
	// No recorded base: refused without an explicit one.
	a.Record.WorkspaceBase = ""
	if _, err := BuildReplay(a, ReplayOptions{}); err == nil {
		t.Fatal("replayed without a base")
	}
	// No pinned recipe: nothing to carry.
	a.Recipe = nil
	if _, err := BuildReplay(a, ReplayOptions{Base: "main", AllowDrift: true}); err == nil {
		t.Fatal("replayed without a recipe")
	}
}

// Rule: expect_context is a full digest and only rides with a recipe.
func TestOrderExpectContext(t *testing.T) {
	d := strings.Repeat("a", 64)
	if _, err := Parse("---\nname: n\nrepo: p\ncontext: r.json\nexpect_context: " + d + "\n---\nx\n\n## Acceptance\n- y\n"); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{
		"---\nname: n\nrepo: p\nexpect_context: " + d + "\n---\nx\n\n## Acceptance\n- y\n",
		"---\nname: n\nrepo: p\ncontext: r.json\nexpect_context: abc\n---\nx\n\n## Acceptance\n- y\n",
		"---\nname: n\nrepo: p\ncontext: r.json\nexpect_context: " + strings.ToUpper(d) + "\n---\nx\n\n## Acceptance\n- y\n",
	} {
		if _, err := Parse(text); err == nil {
			t.Fatalf("accepted %q", text)
		}
	}
	if BaseRef("main") != "origin/main" || BaseRef(strings.Repeat("a", 40)) != strings.Repeat("a", 40) || BaseRef("abc123") != "origin/abc123" {
		t.Fatal("BaseRef")
	}
}
