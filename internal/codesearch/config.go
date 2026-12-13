package codesearch

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
)

const maxWorktrees = 32

var (
	errPolicy = errors.New("invalid code search policy")
	idPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,256}$`)
)

// Config records local eligibility. Layer binds each tuple to the authenticated
// caller independently, including when an operator assigned a cross-host ID.
type Config struct {
	Enabled     bool       `toml:"enabled"`
	NoUpload    bool       `toml:"no_upload"`
	WorkspaceID string     `toml:"workspace_id"`
	HostID      string     `toml:"host_id"`
	Worktrees   []Worktree `toml:"worktrees"`
	// In-memory only. Consent also depends on the surrounding workspace,
	// destination and credential settings in the same configuration file.
	revision string
}

type Worktree struct {
	Root       string   `toml:"root"`
	RepoID     string   `toml:"repo_id,omitempty"`
	WorktreeID string   `toml:"worktree_id,omitempty"`
	SessionID  string   `toml:"session_id,omitempty"`
	Untracked  []string `toml:"untracked,omitempty"`
	Withdraw   bool     `toml:"withdraw,omitempty"`
}

// Scope is a request context, never a set of caller-controlled search flags.
type Scope struct {
	WorkspaceID string `json:"workspace_id"`
	RepoID      string `json:"repo_id"`
	HostID      string `json:"host_id"`
	WorktreeID  string `json:"worktree_id"`
}

func (s Scope) valid() bool {
	return validID(s.WorkspaceID) && validRepo(s.RepoID) && validID(s.HostID) && validID(s.WorktreeID)
}

func validID(id string) bool {
	return idPattern.MatchString(id) && id != "." && id != ".." && !sensitive(id)
}

// A repository may also use its stable owner/name slug.
func validRepo(id string) bool {
	if owner, name, ok := strings.Cut(id, "/"); ok {
		return len(id) <= 256 && validID(owner) && validID(name) && !sensitive(id)
	}
	return validID(id)
}

func readBounded(path string, limit int64) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > limit {
		return nil, errPolicy
	}
	f, err := os.OpenFile(path, readFlags, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !sameFile(st, opened) {
		return nil, errPolicy
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit || int64(len(b)) != st.Size() {
		return nil, errPolicy
	}
	return b, nil
}

func Load(path string) (Config, error) {
	var doc struct {
		Code Config `toml:"code"`
	}
	data, err := readBounded(path, 1<<20)
	if os.IsNotExist(err) {
		return Config{}, nil
	}
	if err != nil {
		return Config{}, errPolicy
	}
	md, err := toml.Decode(string(data), &doc)
	if err != nil || len(doc.Code.Worktrees) > maxWorktrees {
		return Config{}, errPolicy
	}
	// A misspelled withdrawal or no_upload key must never enable publication.
	for _, key := range md.Undecoded() {
		if len(key) != 0 && strings.EqualFold(key[0], "code") {
			return Config{}, errPolicy
		}
	}
	doc.Code.revision = digest(data)
	return doc.Code, nil
}

// Current rejects a configuration replacement during caller resolution or a
// scan, even if the operator changed only the destination outside [code].
func (cfg Config) Current(path string) bool {
	current, err := Load(path)
	return err == nil && reflect.DeepEqual(current, cfg)
}

type binding struct {
	Worktree
	Scope Scope
	Local Context
}

// resolve requires the configured directory itself to be the Git top level.
// git -C on a subdirectory otherwise silently walks up to an enclosing repo.
func (cfg Config) resolve(ctx context.Context, w Worktree) (binding, error) {
	if !filepath.IsAbs(w.Root) || filepath.Clean(w.Root) != w.Root || len(w.Untracked) > MaxFiles ||
		(w.SessionID != "" && !validID(w.SessionID)) {
		return binding{}, errPolicy
	}
	root, local, err := discover(ctx, w.Root)
	if err != nil || root != w.Root {
		return binding{}, ErrScan
	}
	if w.RepoID != "" {
		local.RepoID = w.RepoID
	}
	if w.WorktreeID != "" {
		local.WorktreeID = w.WorktreeID
	}
	s := Scope{cfg.WorkspaceID, local.RepoID, cfg.HostID, local.WorktreeID}
	if !s.valid() {
		return binding{}, errPolicy
	}
	return binding{Worktree: w, Scope: s, Local: local}, nil
}

// Preflight every mapping before exposing any bytes. A broken checkout must
// not keep another, independently bound checkout from being withdrawn.
func (cfg Config) bindings(ctx context.Context) ([]binding, error) {
	if len(cfg.Worktrees) > maxWorktrees || !validID(cfg.WorkspaceID) || !validID(cfg.HostID) {
		return nil, errPolicy
	}
	var entries []binding
	roots := make(map[string]bool)
	scopes := make(map[Scope]bool)
	for _, w := range cfg.Worktrees {
		if roots[w.Root] || !filepath.IsAbs(w.Root) || filepath.Clean(w.Root) != w.Root {
			return nil, errPolicy
		}
		roots[w.Root] = true
		entry, err := cfg.resolve(ctx, w)
		if err != nil {
			if w.Withdraw && err == ErrScan {
				// A receipt can be retired after the checkout is gone.
				continue
			}
			return nil, err
		}
		if scopes[entry.Scope] {
			return nil, errPolicy
		}
		scopes[entry.Scope] = true
		entries = append(entries, entry)
	}
	return entries, nil
}

// Match resolves the caller from its actual Git worktree, independent of any
// filters. No enclosing configured worktree or other repository is a fallback.
func Match(ctx context.Context, cfg Config, cwd string) (Scope, error) {
	// A pending global withdrawal excludes the same callers as marking
	// each entry withdrawn, even before the gateway receives that change.
	if cfg.NoUpload {
		return Scope{}, ErrUnavailable
	}
	root, err := gitRoot(ctx, cwd)
	if err != nil {
		return Scope{}, err
	}
	entries, err := cfg.bindings(ctx)
	if err != nil {
		return Scope{}, err
	}
	for _, entry := range entries {
		if root == entry.Root && !entry.Withdraw {
			return entry.Scope, nil
		}
	}
	return Scope{}, ErrUnavailable
}
