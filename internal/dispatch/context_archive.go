package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hev/kit/internal/hevpaths"
	"github.com/hev/kit/internal/platformops"
	"github.com/hev/kit/internal/redact"
	"github.com/hev/kit/internal/weave"
)

// The context archive keeps every context bundle a dispatch launched with,
// by its verified bundle digest, outside the run record, so the context and
// the order it served outlive the run directory:
//
//	<archive>/sha256/<first two hex digits>/<digest>/
//	    bundle.json          the Weave manifest, sources included
//	    context.md           the exact standard input the harness was given
//	    context-recipe.json  the pinned recipe bytes, when there were any
//	    record.json          run-independent replay metadata
//
// <archive> is $HEV_CONTEXT_ARCHIVE_DIR, else ~/.hev/contexts. A snapshot is
// staged in a temporary directory, verified there and renamed into place, so
// a reader never sees a partial one; once written it never changes. The
// bundle is digest-covered, so it cannot be rewritten to hide a secret: a
// bundle or recipe that carries a secret or a local home path is refused
// whole, and only record.json's free text is redacted.

// ContextArchiveEnv overrides where the context archive lives.
const ContextArchiveEnv = "HEV_CONTEXT_ARCHIVE_DIR"

// MaxContextArchiveBytes caps one archived snapshot (all four files): a
// pinned recipe is at most maxRecipeBytes, and a bundle carries its sources
// twice (manifest and context.md), base64 in the manifest.
const MaxContextArchiveBytes = 8 << 20

// ContextArchiveVersion is record.json's and the sealed form's version.
const ContextArchiveVersion = 1

// MinDigestPrefix is the shortest digest prefix show, export and replay
// resolve.
const MinDigestPrefix = 8

var (
	// ErrContextNotFound means no archived context has the digest.
	ErrContextNotFound = errors.New("no archived context has that digest")
	// ErrContextUnsafe means the bundle or recipe carries a secret or a local
	// path, so it is not archived.
	ErrContextUnsafe = errors.New("context carries a secret or a local path")
)

// ContextArchiveRecord is record.json: what a replay needs besides the
// bundle, with nothing that names the host's paths. Run names the run that
// first archived the digest; a later run with identical context shares it.
type ContextArchiveRecord struct {
	Version       int    `json:"version"`
	Digest        string `json:"digest"`
	RecipeSHA256  string `json:"recipe_sha256"`
	RecipeCommit  string `json:"recipe_commit,omitempty"`
	Recipe        string `json:"recipe,omitempty"`
	Origin        string `json:"origin,omitempty"`
	Repo          string `json:"repo"`
	Base          string `json:"base"`
	WorkspaceBase string `json:"workspace_base"`
	Harness       string `json:"harness"`
	Model         string `json:"model,omitempty"`
	// OrderText is the order the attempt ran, without its carried recipe
	// (that is context-recipe.json) and with secrets and local paths
	// redacted from its frontmatter.
	OrderText  string    `json:"order_text"`
	Run        string    `json:"run,omitempty"`
	ArchivedAt time.Time `json:"archived_at"`
}

// ArchivedContext is one snapshot, verified.
type ArchivedContext struct {
	Record     ContextArchiveRecord
	Bundle     weave.Bundle
	BundleJSON []byte
	Context    []byte
	Recipe     []byte
}

// SealedContext is a snapshot as one JSON document: what the remote mirror
// stores and the context-fetch action returns. Bytes are base64 in JSON.
type SealedContext struct {
	Version int                  `json:"version"`
	Digest  string               `json:"digest"`
	Bundle  []byte               `json:"bundle"`
	Context []byte               `json:"context"`
	Recipe  []byte               `json:"recipe,omitempty"`
	Record  ContextArchiveRecord `json:"record"`
}

// ContextArchiveDir is the archive root.
func ContextArchiveDir() string {
	if d := os.Getenv(ContextArchiveEnv); d != "" {
		return d
	}
	return filepath.Join(hevpaths.Base(hevpaths.Home()), "contexts")
}

// ValidContextDigest reports whether d is a full lowercase hex bundle digest.
func ValidContextDigest(d string) bool { return len(d) == 64 && hexOnly(d) }

func hexOnly(s string) bool {
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return s != ""
}

// LooksLikeDigest reports whether ref could name an archived context: 8 to
// 64 lowercase hex digits.
func LooksLikeDigest(ref string) bool {
	return len(ref) >= MinDigestPrefix && len(ref) <= 64 && hexOnly(ref)
}

// IsCommitSHA reports whether base is a full commit SHA (SHA-1 or SHA-256),
// which dispatch checks out as is instead of as origin/<base>.
func IsCommitSHA(base string) bool { return (len(base) == 40 || len(base) == 64) && hexOnly(base) }

// BaseRef is the ref a run's base names in its repository.
func BaseRef(base string) string {
	if IsCommitSHA(base) {
		return base
	}
	return "origin/" + base
}

func shortHex(d string) string {
	if len(d) > 12 {
		return d[:12]
	}
	return d
}

func archivePath(root, digest string) string {
	return filepath.Join(root, "sha256", digest[:2], digest)
}

// Seal is the snapshot as one document.
func (a *ArchivedContext) Seal() ([]byte, error) {
	return json.Marshal(SealedContext{Version: ContextArchiveVersion, Digest: a.Record.Digest, Bundle: a.BundleJSON, Context: a.Context, Recipe: a.Recipe, Record: a.Record})
}

// verifySnapshot checks a snapshot is whole and self-consistent: the bundle
// verifies and has the digest asked for, context.md is the bundle's, the
// recipe hashes to the recorded hash and the record names the same digest.
func verifySnapshot(digest string, bundleJSON, contextMD, recipe []byte, rec ContextArchiveRecord) (weave.Bundle, error) {
	short := shortHex(digest)
	if len(bundleJSON)+len(contextMD)+len(recipe) > MaxContextArchiveBytes {
		return weave.Bundle{}, fmt.Errorf("archived context %s exceeds %d bytes", short, MaxContextArchiveBytes)
	}
	b, err := weave.ParseBundle(bundleJSON)
	if err != nil {
		return b, fmt.Errorf("archived context %s: %w", short, err)
	}
	if b.Digest != digest {
		return b, fmt.Errorf("archived context %s: bundle digest %s does not match", short, shortHex(b.Digest))
	}
	if rec.Digest != digest {
		return b, fmt.Errorf("archived context %s: record names digest %s", short, shortHex(rec.Digest))
	}
	if string(contextMD) != b.Context {
		return b, fmt.Errorf("archived context %s: context.md does not match its manifest", short)
	}
	if recipe != nil && weave.Hash(recipe) != rec.RecipeSHA256 {
		return b, fmt.Errorf("archived context %s: recipe does not match the recorded hash", short)
	}
	return b, nil
}

// Unseal verifies a sealed snapshot against the digest asked for.
func Unseal(data []byte, digest string) (*ArchivedContext, error) {
	if len(data) > 2*MaxContextArchiveBytes {
		return nil, fmt.Errorf("sealed context exceeds %d bytes", 2*MaxContextArchiveBytes)
	}
	var s SealedContext
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("sealed context: %w", err)
	}
	if s.Version != ContextArchiveVersion || !ValidContextDigest(s.Digest) {
		return nil, fmt.Errorf("sealed context: unsupported version or digest")
	}
	if digest != "" && s.Digest != digest {
		return nil, fmt.Errorf("sealed context %s is not the requested %s", shortHex(s.Digest), shortHex(digest))
	}
	b, err := verifySnapshot(s.Digest, s.Bundle, s.Context, s.Recipe, s.Record)
	if err != nil {
		return nil, err
	}
	return &ArchivedContext{Record: s.Record, Bundle: b, BundleJSON: s.Bundle, Context: s.Context, Recipe: s.Recipe}, nil
}

// OpenArchivedContext reads and verifies the snapshot with the full digest.
func OpenArchivedContext(root, digest string) (*ArchivedContext, error) {
	if !ValidContextDigest(digest) {
		return nil, ErrContextNotFound
	}
	return openSnapshotDir(archivePath(root, digest), digest)
}

// openSnapshotDir reads and verifies the snapshot files in dir.
func openSnapshotDir(dir, digest string) (*ArchivedContext, error) {
	bundleJSON, err := readCapped(filepath.Join(dir, "bundle.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrContextNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("archived context %s: %w", shortHex(digest), err)
	}
	contextMD, err := readCapped(filepath.Join(dir, "context.md"))
	if err != nil {
		return nil, fmt.Errorf("archived context %s: context.md: %w", shortHex(digest), errors.Unwrap(err))
	}
	var rec ContextArchiveRecord
	if err := readJSON(filepath.Join(dir, "record.json"), &rec); err != nil {
		return nil, fmt.Errorf("archived context %s: record.json is missing or invalid", shortHex(digest))
	}
	recipe, err := readCapped(filepath.Join(dir, pinnedRecipe))
	if errors.Is(err, os.ErrNotExist) {
		recipe, err = nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("archived context %s: %s: %w", shortHex(digest), pinnedRecipe, errors.Unwrap(err))
	}
	b, err := verifySnapshot(digest, bundleJSON, contextMD, recipe, rec)
	if err != nil {
		return nil, err
	}
	return &ArchivedContext{Record: rec, Bundle: b, BundleJSON: bundleJSON, Context: contextMD, Recipe: recipe}, nil
}

// readCapped reads a regular file of at most MaxContextArchiveBytes.
func readCapped(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), errors.New("not a regular file"))
	}
	if info.Size() > MaxContextArchiveBytes {
		return nil, fmt.Errorf("%s: %w", filepath.Base(path), fmt.Errorf("exceeds %d bytes", MaxContextArchiveBytes))
	}
	return os.ReadFile(path)
}

// ResolveContextDigest finds the one archived digest ref names: a full
// digest or a prefix of at least MinDigestPrefix hex digits. Two matches
// are refused; none is ErrContextNotFound.
func ResolveContextDigest(root, ref string) (string, error) {
	ref = strings.ToLower(strings.TrimSpace(ref))
	if !LooksLikeDigest(ref) {
		return "", fmt.Errorf("invalid context digest %q: want %d to 64 hex digits", ref, MinDigestPrefix)
	}
	if ValidContextDigest(ref) {
		if _, err := os.Stat(filepath.Join(archivePath(root, ref), "bundle.json")); err != nil {
			return "", ErrContextNotFound
		}
		return ref, nil
	}
	entries, err := os.ReadDir(filepath.Join(root, "sha256", ref[:2]))
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrContextNotFound
	}
	if err != nil {
		return "", fmt.Errorf("context archive: %w", errors.Unwrap(err))
	}
	var matches []string
	for _, e := range entries {
		if e.IsDir() && ValidContextDigest(e.Name()) && strings.HasPrefix(e.Name(), ref) {
			matches = append(matches, e.Name())
		}
	}
	sort.Strings(matches)
	switch len(matches) {
	case 0:
		return "", ErrContextNotFound
	case 1:
		return matches[0], nil
	}
	short := make([]string, len(matches))
	for i, m := range matches {
		short[i] = shortHex(m)
	}
	return "", fmt.Errorf("context digest prefix %s is ambiguous: %s; give more digits", ref, strings.Join(short, ", "))
}

// StoreContext archives a verified snapshot write-once. created is false
// when a snapshot with the digest is already archived and verifies; a
// damaged one is replaced. A refused snapshot writes nothing.
func StoreContext(root string, a *ArchivedContext) (dir string, created bool, err error) {
	digest := a.Record.Digest
	if !ValidContextDigest(digest) {
		return "", false, fmt.Errorf("context archive: invalid digest")
	}
	if _, err := verifySnapshot(digest, a.BundleJSON, a.Context, a.Recipe, a.Record); err != nil {
		return "", false, err
	}
	if err := checkArchivable(a); err != nil {
		return "", false, err
	}
	dir = archivePath(root, digest)
	if _, err := OpenArchivedContext(root, digest); err == nil {
		return dir, false, nil
	}
	parent := filepath.Dir(dir)
	if err := platformops.MkdirAll(parent, 0o700); err != nil {
		return "", false, fmt.Errorf("context archive: %w", errors.Unwrap(err))
	}
	tmp, err := os.MkdirTemp(parent, ".tmp-")
	if err != nil {
		return "", false, fmt.Errorf("context archive: cannot stage a snapshot")
	}
	defer os.RemoveAll(tmp)
	rec, _ := json.MarshalIndent(a.Record, "", "  ")
	files := map[string][]byte{"bundle.json": a.BundleJSON, "context.md": a.Context, "record.json": append(rec, '\n')}
	if a.Recipe != nil {
		files[pinnedRecipe] = a.Recipe
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(tmp, name), data, 0o600); err != nil {
			return "", false, fmt.Errorf("context archive: cannot write %s", name)
		}
	}
	if err := os.Chmod(tmp, 0o700); err != nil {
		return "", false, fmt.Errorf("context archive: cannot stage a snapshot")
	}
	// Verify what landed on disk before it becomes visible.
	if _, err := openSnapshotDir(tmp, digest); err != nil {
		return "", false, err
	}
	if _, statErr := os.Lstat(dir); statErr == nil {
		// Damaged (it did not verify above): move it aside, then replace it.
		aside := filepath.Join(parent, ".damaged-"+digest[:12]+"-"+fmt.Sprint(time.Now().UnixNano()))
		if err := os.Rename(dir, aside); err != nil {
			return "", false, fmt.Errorf("context archive: cannot replace damaged snapshot %s", shortHex(digest))
		}
		defer os.RemoveAll(aside)
	}
	if err := os.Rename(tmp, dir); err != nil {
		// A concurrent writer may have won; its snapshot is as good.
		if _, openErr := OpenArchivedContext(root, digest); openErr == nil {
			return dir, false, nil
		}
		return "", false, fmt.Errorf("context archive: cannot publish snapshot %s", shortHex(digest))
	}
	return dir, true, nil
}

var (
	archiveScrubberOnce sync.Once
	archiveScrubber     *redact.Scrubber
	archiveScrubberErr  error
)

// scrubber detects secrets; its fingerprints are never stored, so a fixed
// salt is enough.
func contextScrubber() (*redact.Scrubber, error) {
	archiveScrubberOnce.Do(func() {
		salt := bytes.Repeat([]byte("hev-context-archive"), 2)
		archiveScrubber, archiveScrubberErr = redact.New(salt)
	})
	return archiveScrubber, archiveScrubberErr
}

// homePathPattern matches paths into a user's home on macOS, Linux and
// Windows: what would name the operator or their machine layout.
var homePathPattern = regexp.MustCompile(`(?i)(?:/(?:Users|home)/[^/\s"'<>` + "`" + `]+|[a-z]:[\\/]+Users[\\/]+[^\\/\s"'<>` + "`" + `]+)`)

// unsafeText names why text cannot be archived as is, or "".
func unsafeText(text string) string {
	s, err := contextScrubber()
	if err != nil {
		return "the secret scrubber is unavailable"
	}
	if _, counts := s.Text(text); len(counts) > 0 {
		return "a secret"
	}
	if redact.HideKitKeys(text, "") != text {
		return "a secret"
	}
	if homePathPattern.MatchString(text) {
		return "a local home path"
	}
	for _, p := range localPaths() {
		if strings.Contains(text, p) {
			return "a local path"
		}
	}
	return ""
}

// localPaths are this host's own directories, which no snapshot may name.
func localPaths() []string {
	var out []string
	for _, p := range []string{hevpaths.Home(), Root()} {
		if len(p) > 1 && filepath.IsAbs(p) {
			out = append(out, p)
		}
	}
	return out
}

// scrubText redacts secrets and local paths from free text.
func scrubText(text string) string {
	if s, err := contextScrubber(); err == nil {
		text, _ = s.Text(text)
	} else {
		text = "[redacted]"
	}
	text = redact.HideKitKeys(text, "")
	for _, p := range localPaths() {
		text = strings.ReplaceAll(text, p, "[local path]")
	}
	return homePathPattern.ReplaceAllString(text, "[local path]")
}

// checkArchivable refuses a snapshot whose digest-covered bytes carry a
// secret or a local path (they cannot be redacted without breaking the
// digest), and redacts the record's free text in place.
func checkArchivable(a *ArchivedContext) error {
	// The decoded content, not bundle.json itself: base64 and hashes there
	// would only produce false matches.
	findings, _ := json.Marshal(a.Bundle.Assessment)
	parts := map[string][]byte{"task": []byte(a.Bundle.Task), "context.md": a.Context, "recipe": a.Recipe, "assessment": findings}
	for _, f := range a.Bundle.Files {
		parts["source "+f.Target] = f.Data
	}
	names := make([]string, 0, len(parts))
	for n := range parts {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if why := unsafeText(string(parts[n])); why != "" {
			return fmt.Errorf("%w: the %s holds %s, so context %s is not archived", ErrContextUnsafe, n, why, shortHex(a.Record.Digest))
		}
	}
	r := &a.Record
	for _, f := range []*string{&r.OrderText, &r.Repo, &r.Base, &r.WorkspaceBase, &r.Recipe, &r.RecipeCommit, &r.Harness, &r.Model, &r.Run} {
		*f = scrubText(*f)
	}
	return nil
}

// stripFrontmatterKeys drops the named keys from an order's frontmatter.
func stripFrontmatterKeys(text string, keys ...string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if len(lines) == 0 || lines[0] != "---" {
		return text
	}
	out := []string{lines[0]}
	i := 1
	for ; i < len(lines); i++ {
		if lines[i] == "---" {
			break
		}
		k, _, _ := strings.Cut(strings.TrimSpace(lines[i]), ":")
		drop := false
		for _, key := range keys {
			drop = drop || k == key
		}
		if !drop {
			out = append(out, lines[i])
		}
	}
	return strings.Join(append(out, lines[i:]...), "\n")
}

// attemptSnapshot assembles the snapshot of an attempt's verified bundle
// from its run record: bundle files, the recipe it was built from and the
// replay metadata.
func attemptSnapshot(dir string, m Meta, rec *ContextRecord, orderText string) (*ArchivedContext, error) {
	if rec == nil || rec.Bundle == "" {
		return nil, fmt.Errorf("the attempt has no context bundle")
	}
	if err := weave.CheckPath(rec.Bundle); err != nil {
		return nil, err
	}
	bundleDir := filepath.Join(dir, filepath.FromSlash(rec.Bundle))
	bundleJSON, err := readCapped(filepath.Join(bundleDir, "bundle.json"))
	if err != nil {
		return nil, fmt.Errorf("context bundle %s: %w", rec.Bundle, errors.Unwrap(err))
	}
	contextMD, err := readCapped(filepath.Join(bundleDir, "context.md"))
	if err != nil {
		return nil, fmt.Errorf("context bundle %s: %w", rec.Bundle, errors.Unwrap(err))
	}
	recipe, err := attemptRecipe(dir, rec)
	if err != nil {
		return nil, err
	}
	base := m.WorkspaceBase
	if base == "" {
		base = rec.RecipeCommit
	}
	if base == "" {
		if out, err := gitOutput(filepath.Join(dir, "wt"), "merge-base", "HEAD", BaseRef(rec.Base)); err == nil {
			base = strings.TrimSpace(string(out))
		}
	}
	r := ContextArchiveRecord{Version: ContextArchiveVersion, Digest: rec.Digest, RecipeSHA256: rec.RecipeSHA256, RecipeCommit: rec.RecipeCommit,
		Recipe: rec.Recipe, Origin: rec.Origin, Repo: m.Repo, Base: rec.Base, WorkspaceBase: base, Harness: m.Harness, Model: m.Model,
		OrderText: stripFrontmatterKeys(orderText, "context_recipe", "expect_context", "trace", "supersedes"), Run: m.Name, ArchivedAt: time.Now().UTC()}
	b, err := verifySnapshot(rec.Digest, bundleJSON, contextMD, recipe, r)
	if err != nil {
		return nil, err
	}
	return &ArchivedContext{Record: r, Bundle: b, BundleJSON: bundleJSON, Context: contextMD, Recipe: recipe}, nil
}

// attemptRecipe is the recipe an attempt's bundle was built from: the
// pinned copy for a recipe carried in the order, else the committed file
// at the recorded commit. Either must hash to the recorded hash.
func attemptRecipe(dir string, rec *ContextRecord) ([]byte, error) {
	var raw []byte
	var err error
	if rec.Origin == "order" {
		raw, err = readCapped(filepath.Join(dir, pinnedRecipe))
		if err != nil {
			return nil, fmt.Errorf("the pinned context recipe is unavailable")
		}
	} else {
		if rec.RecipeCommit == "" || rec.Recipe == "" {
			return nil, fmt.Errorf("the attempt records no recipe commit")
		}
		wt, e := filepath.EvalSymlinks(filepath.Join(dir, "wt"))
		if e != nil {
			return nil, fmt.Errorf("context recipe %s: the worktree is gone", rec.Recipe)
		}
		if raw, err = readRecipe(wt, rec.RecipeCommit, rec.Recipe); err != nil {
			return nil, err
		}
	}
	if weave.Hash(raw) != rec.RecipeSHA256 {
		return nil, fmt.Errorf("context recipe %s does not match the recorded hash", rec.Recipe)
	}
	return raw, nil
}

// archiveAttemptContext archives a launching attempt's verified bundle and starts
// its best-effort mirror. It never blocks or fails the launch: the caller
// records the error.
func archiveAttemptContext(dir string, m Meta) (string, error) {
	orderText, err := os.ReadFile(filepath.Join(dir, "order.md"))
	if err != nil {
		return "", fmt.Errorf("context archive: the order is unreadable")
	}
	a, err := attemptSnapshot(dir, m, m.ContextBundle, string(orderText))
	if err != nil {
		return "", fmt.Errorf("context archive: %w", err)
	}
	path, created, err := StoreContext(ContextArchiveDir(), a)
	if err != nil {
		return "", err
	}
	if created {
		mirrorAsync(a)
	}
	return path, nil
}

// RunContext is the snapshot of a run's attempt on this host (the current
// one when attempt is 0): from the archive when the attempt's digest is
// there, else assembled from the run record, which it then archives.
func RunContext(name string, attempt int) (*ArchivedContext, error) {
	if !ValidName(name) {
		return nil, fmt.Errorf("invalid name")
	}
	dir := filepath.Join(Root(), name)
	var m Meta
	if err := readJSON(filepath.Join(dir, "meta.json"), &m); err != nil {
		return nil, fmt.Errorf("run %s not found on this host", name)
	}
	rec, am := m.ContextBundle, m
	orderText, _ := os.ReadFile(filepath.Join(dir, "order.md"))
	if attempt > 0 {
		h := history(dir, m)
		if attempt > len(h.Attempts) {
			return nil, fmt.Errorf("run %s has %d attempts", name, len(h.Attempts))
		}
		am = h.Attempts[attempt-1].Meta
		rec = am.ContextBundle
		if n := h.Attempts[attempt-1].Revision; n > 0 && n <= len(h.Revisions) {
			orderText = []byte(h.Revisions[n-1].Order)
		}
	}
	if rec == nil || rec.Digest == "" {
		return nil, fmt.Errorf("run %s has no context bundle for that attempt", name)
	}
	if a, err := OpenArchivedContext(ContextArchiveDir(), rec.Digest); err == nil {
		return a, nil
	}
	a, err := attemptSnapshot(dir, am, rec, string(orderText))
	if err != nil {
		return nil, fmt.Errorf("run %s: %w", name, err)
	}
	stored := *a
	if _, _, err := StoreContext(ContextArchiveDir(), &stored); err == nil {
		return &stored, nil
	}
	// Not archivable (it holds a secret or a local path): the run record
	// still serves this host's own replay.
	return a, nil
}

// ContextMirror is a remote store for sealed snapshots, keyed by digest.
type ContextMirror interface {
	PutContext(ctx context.Context, digest string, sealed []byte) error
	GetContext(ctx context.Context, digest string) ([]byte, error)
	// FindContexts lists the mirrored digests that start with prefix, at
	// most limit of them.
	FindContexts(ctx context.Context, prefix string, limit int) ([]string, error)
}

// NewContextMirror opens the workspace's remote mirror; nil means none is
// configured. cmd/hev sets it to the Layer-backed mirror.
var NewContextMirror func() (ContextMirror, error)

// MirrorTimeout bounds every remote mirror call.
var MirrorTimeout = 20 * time.Second

// mirrorWarn reports a failed best-effort upload.
var mirrorWarn = func(string) {}

// SetMirrorWarn sets where failed best-effort mirror uploads are reported.
func SetMirrorWarn(f func(string)) { mirrorWarn = f }

var mirrorWG sync.WaitGroup

func openMirror() (ContextMirror, error) {
	if NewContextMirror == nil {
		return nil, nil
	}
	return NewContextMirror()
}

// mirrorAsync uploads a new snapshot in the background. It never delays a
// launch; failures go to mirrorWarn.
func mirrorAsync(a *ArchivedContext) {
	mirrorWG.Add(1)
	go func() {
		defer mirrorWG.Done()
		if err := MirrorContext(a); err != nil {
			mirrorWarn(err.Error())
		}
	}()
}

// MirrorContext uploads a snapshot to the configured mirror, if any.
func MirrorContext(a *ArchivedContext) error {
	m, err := openMirror()
	if err != nil || m == nil {
		return err
	}
	sealed, err := a.Seal()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), MirrorTimeout)
	defer cancel()
	if err := m.PutContext(ctx, a.Record.Digest, sealed); err != nil {
		return fmt.Errorf("context mirror: upload of %s failed", shortHex(a.Record.Digest))
	}
	return nil
}

// FindContext resolves ref against the local archive, then the configured
// mirror. A fetched snapshot is verified against the digest it was asked
// for and archived locally.
func FindContext(ref string) (*ArchivedContext, error) {
	root := ContextArchiveDir()
	digest, err := ResolveContextDigest(root, ref)
	if err == nil {
		return OpenArchivedContext(root, digest)
	}
	if !errors.Is(err, ErrContextNotFound) {
		return nil, err
	}
	m, merr := openMirror()
	if merr != nil {
		return nil, fmt.Errorf("context %s not in the local archive, and the mirror is unavailable: %w", ref, merr)
	}
	if m == nil {
		return nil, fmt.Errorf("context %s: %w", ref, ErrContextNotFound)
	}
	ctx, cancel := context.WithTimeout(context.Background(), MirrorTimeout)
	defer cancel()
	digest = strings.ToLower(ref)
	if !ValidContextDigest(digest) {
		found, err := m.FindContexts(ctx, digest, 2)
		if err != nil {
			return nil, fmt.Errorf("context %s not in the local archive, and the mirror lookup failed", ref)
		}
		switch len(found) {
		case 0:
			return nil, fmt.Errorf("context %s: %w", ref, ErrContextNotFound)
		case 1:
			digest = found[0]
		default:
			return nil, fmt.Errorf("context digest prefix %s is ambiguous in the mirror; give more digits", ref)
		}
		if !ValidContextDigest(digest) || !strings.HasPrefix(digest, strings.ToLower(ref)) {
			return nil, fmt.Errorf("the mirror answered %s with an unrelated digest", ref)
		}
	}
	sealed, err := m.GetContext(ctx, digest)
	if err != nil {
		if errors.Is(err, ErrContextNotFound) {
			return nil, fmt.Errorf("context %s: %w", ref, ErrContextNotFound)
		}
		return nil, fmt.Errorf("context %s not in the local archive, and the mirror fetch failed", ref)
	}
	a, err := Unseal(sealed, digest)
	if err != nil {
		return nil, fmt.Errorf("mirrored context: %w", err)
	}
	// Cache it; a snapshot that cannot be archived here is still usable.
	stored := *a
	_, _, _ = StoreContext(root, &stored)
	return a, nil
}
