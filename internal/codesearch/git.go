package codesearch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type Context struct {
	RepoID     string `json:"repo_id"`
	WorktreeID string `json:"worktree_id"`
	BaseSHA    string `json:"base_sha"`
	Branch     string `json:"branch,omitempty"`
	Detached   bool   `json:"detached"`
	Dirty      bool   `json:"dirty"`
}

// Use only the selected checkout. Inherited GIT_DIR, GIT_INDEX_FILE, tracing,
// config overrides and credentials must not follow the daemon into Git.
func git(ctx context.Context, root string, args ...string) ([]byte, error) {
	return gitInput(ctx, root, nil, false, args...)
}

func gitInput(ctx context.Context, root string, input []byte, allowOne bool, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	base := []string{"--no-optional-locks", "-c", "core.fsmonitor=false", "-C", root}
	cmd := exec.CommandContext(ctx, "git", append(base, args...)...)
	cmd.WaitDelay = time.Second
	cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1"}
	for _, key := range []string{"PATH", "HOME", "XDG_CONFIG_HOME", "SYSTEMROOT", "USERPROFILE", "TMP", "TEMP"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	var out limitedBuffer
	cmd.Stdout = &out
	cmd.Stdin = bytes.NewReader(input)
	err := cmd.Run()
	if exit, ok := err.(*exec.ExitError); ok && allowOne && exit.ExitCode() == 1 {
		err = nil
	}
	if err != nil || out.overflow || ctx.Err() != nil {
		return nil, ErrScan
	}
	return out.buf.Bytes(), nil
}

type limitedBuffer struct {
	buf      bytes.Buffer
	overflow bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > MaxSnapshotBytes {
		b.overflow = true
		return 0, ErrScan
	}
	return b.buf.Write(p)
}

func digest(v []byte) string {
	s := sha256.Sum256(v)
	return hex.EncodeToString(s[:])
}

func gitRoot(ctx context.Context, cwd string) (string, error) {
	if !filepath.IsAbs(cwd) {
		return "", ErrScan
	}
	raw, err := git(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	root := filepath.FromSlash(strings.TrimSuffix(string(raw), "\n"))
	if !filepath.IsAbs(root) || strings.ContainsAny(root, "\r\n") {
		return "", ErrScan
	}
	return root, nil
}

// Discover exposes local IDs for admission without sending absolute paths.
// The common Git directory is shared across linked worktrees. The checkout
// root distinguishes them even when they are detached at the same commit.
func Discover(ctx context.Context, cwd string) (string, Context, error) {
	root, c, err := discover(ctx, cwd)
	if err != nil {
		return "", c, err
	}
	raw, err := git(ctx, root, "status", "--porcelain", "-uno", "--ignore-submodules=all")
	c.Dirty = len(raw) > 0
	return root, c, err
}

func discover(ctx context.Context, cwd string) (string, Context, error) {
	var c Context
	root, err := gitRoot(ctx, cwd)
	if err != nil {
		return "", c, err
	}
	common, err := git(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", c, err
	}
	c.RepoID = digest(bytes.TrimSuffix(common, []byte("\n")))
	c.WorktreeID = digest([]byte(root))
	raw, err := git(ctx, root, "rev-parse", "--verify", "HEAD^{commit}")
	c.BaseSHA = strings.TrimSpace(string(raw))
	if err != nil || !objectID(c.BaseSHA) {
		return "", c, ErrScan
	}
	raw, err = gitInput(ctx, root, nil, true, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return "", c, err
	}
	c.Detached = len(raw) == 0
	if !c.Detached {
		name, ok := strings.CutPrefix(strings.TrimSuffix(string(raw), "\n"), "refs/heads/")
		if !ok || !validBranch(name) {
			return "", c, ErrScan
		}
		c.Branch = name
	}
	return root, c, nil
}
