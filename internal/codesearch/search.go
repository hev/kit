package codesearch

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"
)

type Selection struct {
	Scope    string `json:"scope"`
	Mode     string `json:"mode"`
	Repo     string `json:"repo_id,omitempty"`
	Branch   string `json:"branch,omitempty"`
	Commit   string `json:"commit,omitempty"`
	Worktree string `json:"worktree_id,omitempty"`
	Host     string `json:"host_id,omitempty"`
	Agent    string `json:"session_id,omitempty"`
	History  bool   `json:"history,omitempty"`
}

var (
	ErrSelection = errors.New("invalid or contradictory code search filters")
	ErrMode      = errors.New("invalid code search mode (choose lexical, hybrid or vector)")
)

func (s Selection) Validate() error {
	switch s.Mode {
	case "", "lexical", "hybrid", "vector":
	default:
		return ErrMode
	}
	if s.Scope != "" && s.Scope != "worktree" && s.Scope != "workspace" {
		return ErrSelection
	}
	if s.Repo != "" && !validRepo(s.Repo) {
		return ErrSelection
	}
	for _, id := range []string{s.Host, s.Worktree, s.Agent} {
		if id != "" && !validID(id) {
			return ErrSelection
		}
	}
	if s.Branch != "" && (!validBranch(s.Branch) || s.Commit != "" || s.History) ||
		s.Commit != "" && (!objectID(s.Commit) || s.History) {
		return ErrSelection
	}
	if s.committed() && (s.Scope == "workspace" || s.Worktree != "" || s.Host != "" || s.Agent != "") {
		return ErrSelection
	}
	return nil
}

func (s Selection) committed() bool { return s.Branch != "" || s.Commit != "" || s.History }

func (s Selection) intersects(scope Scope) bool {
	return (s.Repo == "" || s.Repo == scope.RepoID) &&
		(s.Worktree == "" || s.Worktree == scope.WorktreeID) && (s.Host == "" || s.Host == scope.HostID)
}

type searchRequest struct {
	Version int    `json:"version"`
	Context Scope  `json:"context"`
	Query   string `json:"query"`
	TopK    int    `json:"top_k"`
	Selection
}

func (c Client) Search(ctx context.Context, scope Scope, s Selection, query string) (Results, error) {
	if s.Scope == "" {
		s.Scope = "worktree"
	}
	if s.Mode == "" {
		s.Mode = "lexical"
	}
	if err := s.Validate(); err != nil {
		return Results{}, err
	}
	if !scope.valid() || s.Scope == "worktree" && !s.intersects(scope) {
		return Results{}, ErrSelection
	}
	if len(query) > 4096 || strings.TrimSpace(query) == "" || !utf8.ValidString(query) || sensitive(query) ||
		c.containsKey(query, s.Repo, s.Host, s.Worktree, s.Agent, s.Branch, scope.WorkspaceID, scope.HostID, scope.WorktreeID, scope.RepoID) {
		return Results{}, errors.New("invalid or sensitive code search query")
	}
	req := searchRequest{Version: 1, Context: scope, Query: query, TopK: 10, Selection: s}
	var result Results
	if err := c.Post(ctx, "/v2/git/search", req, &result); err != nil {
		return Results{}, err
	}
	if !result.valid(req) {
		return Results{}, ErrUnavailable
	}
	return result, nil
}
