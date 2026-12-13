package codesearch

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
)

type Selection struct {
	Scope    string `json:"scope"`
	Repo     string `json:"repo_id,omitempty"`
	Branch   string `json:"branch,omitempty"`
	Commit   string `json:"commit,omitempty"`
	Worktree string `json:"worktree_id,omitempty"`
	Host     string `json:"host_id,omitempty"`
	Agent    string `json:"session_id,omitempty"`
	History  bool   `json:"history,omitempty"`
}

func (s Selection) Validate() error {
	if s.Scope != "" && s.Scope != "worktree" && s.Scope != "workspace" {
		return errors.New("scope must be worktree or workspace")
	}
	if s.Scope == "workspace" && (s.Branch != "" || s.Commit != "") {
		return errors.New("committed selection requires current repository scope")
	}
	if s.Branch != "" && s.Commit != "" {
		return errors.New("branch and commit contradict")
	}
	if (s.Branch != "" || s.Commit != "" || s.History) && (s.Worktree != "" || s.Host != "" || s.Agent != "") {
		return errors.New("committed selection contradicts live worktree filters")
	}
	if s.History && (s.Branch != "" || s.Commit != "" || s.Scope == "workspace") {
		return errors.New("history contradicts branch, commit or workspace scope")
	}
	if s.Commit != "" {
		if len(s.Commit) != 40 && len(s.Commit) != 64 {
			return errors.New("commit requires a full object ID")
		}
		for _, c := range s.Commit {
			if !strings.ContainsRune("0123456789abcdef", c) {
				return errors.New("commit requires a full object ID")
			}
		}
	}
	return nil
}

// Match only accepts an explicitly configured root. No parent/repo fallback.
func Match(ctx context.Context, cfg Config, cwd string) (Worktree, Context, error) {
	root, c, err := Discover(ctx, cwd)
	if err != nil {
		return Worktree{}, c, err
	}
	if cfg.WorkspaceID == "" || cfg.HostID == "" {
		return Worktree{}, c, ErrUnavailable
	}
	for _, w := range cfg.Worktrees {
		abs, e := filepath.Abs(w.Root)
		if e != nil {
			continue
		}
		abs, e = filepath.EvalSymlinks(abs)
		if e != nil {
			continue
		}
		if root == abs && !w.Withdraw {
			if w.RepoID != "" {
				c.RepoID = w.RepoID
			}
			if w.WorktreeID != "" {
				c.WorktreeID = w.WorktreeID
			}
			return w, c, nil
		}
	}
	return Worktree{}, c, ErrUnavailable
}
