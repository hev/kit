package codesearch

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"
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

var ErrSelection = errors.New("invalid or contradictory code search filters")

func (s Selection) Validate() error {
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
	Mode    string `json:"mode"`
	TopK    int    `json:"top_k"`
	Selection
}

func (c Client) Search(ctx context.Context, scope Scope, s Selection, query string) (Results, error) {
	if s.Scope == "" {
		s.Scope = "worktree"
	}
	if !scope.valid() || s.Validate() != nil || s.Scope == "worktree" && !s.intersects(scope) {
		return Results{}, ErrSelection
	}
	if len(query) > 4096 || strings.TrimSpace(query) == "" || !utf8.ValidString(query) || sensitive(query) ||
		c.containsKey(query, s.Repo, s.Host, s.Worktree, s.Agent, s.Branch, scope.WorkspaceID, scope.HostID, scope.WorktreeID, scope.RepoID) {
		return Results{}, errors.New("invalid or sensitive code search query")
	}
	req := searchRequest{Version: 1, Context: scope, Query: query, Mode: "lexical", TopK: 10, Selection: s}
	var result Results
	if c.Post(ctx, "/v2/git/search", req, &result) != nil || !result.valid(req) {
		return Results{}, ErrUnavailable
	}
	return result, nil
}
