// Package codesearch publishes derived, explicitly eligible Git snapshots.
package codesearch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hev/kit/internal/redact"
)

const MaxFileBytes = 256 << 10
const MaxSnapshotBytes = 8 << 20
const MaxFiles = 4096

var ErrScan = errors.New("code snapshot unavailable or incomplete")

type File struct {
	Path    string `json:"path"`
	SHA256  string `json:"content_hash"`
	Content string `json:"content"`
	Dirty   bool   `json:"dirty"`
}

type Context struct {
	RepoID     string `json:"repo_id"`
	WorktreeID string `json:"worktree_id"`
	BaseSHA    string `json:"base_sha"`
	Branch     string `json:"branch,omitempty"`
	Detached   bool   `json:"detached"`
	Dirty      bool   `json:"dirty"`
}

// git bounds time and output and never exposes stderr (which may contain paths).
func git(ctx context.Context, root string, args ...string) ([]byte, error) {
	return gitInput(ctx, root, nil, false, args...)
}
func gitInput(ctx context.Context, root string, input []byte, allowOne bool, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...)
	var out limitedBuffer
	cmd.Stdout = &out
	cmd.Stdin = bytes.NewReader(input)
	err := cmd.Run()
	if exit, ok := err.(*exec.ExitError); ok && allowOne && exit.ExitCode() == 1 {
		err = nil
	}
	if err != nil || out.overflow {
		return nil, ErrScan
	}
	return out.Bytes(), nil
}

type limitedBuffer struct {
	bytes.Buffer
	overflow bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > MaxSnapshotBytes {
		b.overflow = true
		return 0, ErrScan
	}
	return b.Buffer.Write(p)
}
func digest(v []byte) string { s := sha256.Sum256(v); return hex.EncodeToString(s[:]) }

// Discover identifies a worktree without putting absolute paths on the wire.
// IDs are stable for the lifetime of the local repository/worktree and must be
// admitted by the service; the hash is an identifier, never authorization.
func Discover(ctx context.Context, cwd string) (string, Context, error) {
	var c Context
	raw, err := git(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", c, err
	}
	root := strings.TrimSpace(string(raw))
	common, err := git(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", c, err
	}
	c.RepoID = digest(bytes.TrimSpace(common))
	c.WorktreeID = digest([]byte(root))
	raw, err = git(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return "", c, err
	}
	c.BaseSHA = strings.TrimSpace(string(raw))
	raw, err = git(ctx, root, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		c.Detached = true
	} else {
		c.Branch = strings.TrimSpace(string(raw))
	}
	raw, err = git(ctx, root, "status", "--porcelain", "-uno")
	if err != nil {
		return "", c, err
	}
	c.Dirty = len(raw) > 0
	return root, c, nil
}

// Scan returns a complete eligible manifest. Exclusion is deliberate; any
// unexpected read failure aborts the entire generation instead of deleting rows.
// Only tracked paths are eligible unless an untracked path is expressly named.
func Scan(ctx context.Context, root string, untracked []string) ([]File, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	confined, err := os.OpenRoot(root)
	if err != nil {
		return nil, ErrScan
	}
	defer confined.Close()
	raw, err := git(ctx, root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	tracked, err := git(ctx, root, "ls-files", "-z", "--cached")
	if err != nil {
		return nil, err
	}
	allowed := map[string]bool{}
	for _, p := range strings.Split(string(tracked), "\x00") {
		allowed[p] = true
	}
	for _, p := range untracked {
		allowed[p] = true
	}
	ignoredRaw, err := gitInput(ctx, root, raw, true, "check-ignore", "--no-index", "-z", "--stdin")
	if err != nil {
		return nil, err
	}
	ignored := map[string]bool{}
	for _, p := range strings.Split(string(ignoredRaw), "\x00") {
		ignored[p] = true
	}
	dirtyRaw, err := git(ctx, root, "diff", "--name-only", "-z", "HEAD", "--")
	if err != nil {
		return nil, err
	}
	dirty := map[string]bool{}
	for _, p := range strings.Split(string(dirtyRaw), "\x00") {
		dirty[p] = true
	}
	trackedSet := map[string]bool{}
	for _, p := range strings.Split(string(tracked), "\x00") {
		trackedSet[p] = true
	}

	scrub, err := redact.New([]byte("code-snapshot-exclusion-policy-v1-0001"))
	if err != nil {
		return nil, ErrScan
	}
	result := []File{}
	seen := map[string]bool{}
	total := 0
	for _, p := range strings.Split(string(raw), "\x00") {
		if p == "" || seen[p] || !allowed[p] {
			continue
		}
		seen[p] = true
		if len(seen) > MaxFiles {
			return nil, ErrScan
		}
		if !safePath(p) {
			continue
		}
		if ignored[p] {
			continue
		}

		full := filepath.Join(root, filepath.FromSlash(p))
		resolved, e := filepath.EvalSymlinks(full)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return nil, ErrScan
		}
		if resolved != full {
			continue
		} // refuse every symlink, including parent components
		st, e := os.Lstat(full)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return nil, ErrScan
		}
		if !st.Mode().IsRegular() || st.Size() > MaxFileBytes {
			continue
		}
		f, e := confined.Open(filepath.FromSlash(p))
		if e != nil {
			return nil, ErrScan
		}
		b, e := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
		after, statErr := f.Stat()
		f.Close()
		if statErr != nil || !os.SameFile(st, after) || st.Size() != after.Size() || !st.ModTime().Equal(after.ModTime()) {
			return nil, ErrScan
		}
		if e != nil {
			return nil, ErrScan
		}
		if len(b) > MaxFileBytes || bytes.IndexByte(b, 0) >= 0 || !utf8.Valid(b) {
			continue
		}
		clean, _ := scrub.Text(string(b))
		if clean != string(b) {
			continue
		}
		total += len(b)
		if total > MaxSnapshotBytes {
			return nil, ErrScan
		}
		result = append(result, File{Path: p, SHA256: digest(b), Content: string(b), Dirty: dirty[p] || !trackedSet[p]})
	}
	return result, nil
}
func safePath(p string) bool {
	if p == "" || strings.Contains(p, "\\") || filepath.IsAbs(p) || filepath.ToSlash(filepath.Clean(p)) != p || p == ".." || strings.HasPrefix(p, "../") {
		return false
	}
	for _, part := range strings.Split(strings.ToLower(p), "/") {
		if part == ".git" || part == ".env" || strings.HasPrefix(part, ".env.") || part == "credentials" || part == "secrets" || strings.HasSuffix(part, ".pem") || strings.HasSuffix(part, ".key") {
			return false
		}
	}
	return true
}
