package codesearch

import (
	"fmt"
	"io"
	"time"
)

type Version struct {
	WorkspaceID  string  `json:"workspace_id"`
	RepoID       string  `json:"repo_id"`
	HostID       string  `json:"host_id"`
	WorktreeID   string  `json:"worktree_id"`
	BaseSHA      string  `json:"base_sha"`
	Branch       *string `json:"branch"`
	Commit       string  `json:"commit,omitempty"`
	SessionID    string  `json:"session_id,omitempty"`
	Dirty        bool    `json:"dirty"`
	ObservedAt   int64   `json:"observed_at"`
	Availability string  `json:"availability"`
}
type Hit struct {
	Score     float64   `json:"score"`
	Path      string    `json:"path"`
	Symbol    string    `json:"symbol"`
	StartLine int       `json:"start_line"`
	EndLine   int       `json:"end_line"`
	Content   string    `json:"content"`
	Versions  []Version `json:"versions"`
}
type Results struct {
	Version          int   `json:"version"`
	Results          []Hit `json:"results"`
	VersionsComplete bool  `json:"versions_complete"`
}

func (r Results) Human(w io.Writer) error {
	for _, hit := range r.Results {
		for _, v := range hit.Versions {
			branch := "detached"
			if v.Branch != nil {
				branch = *v.Branch
			}
			if _, e := fmt.Fprintf(w, "%s/%s:%d-%d %s\n  branch=%s commit=%s dirty=%t host=%s worktree=%s session=%s observed=%s availability=%s\n%s\n", v.RepoID, hit.Path, hit.StartLine, hit.EndLine, hit.Symbol, branch, v.BaseSHA, v.Dirty, v.HostID, v.WorktreeID, v.SessionID, time.Unix(v.ObservedAt, 0).UTC().Format(time.RFC3339), v.Availability, hit.Content); e != nil {
				return e
			}
		}
	}
	if len(r.Results) == 0 {
		_, e := fmt.Fprintln(w, "No authorized matches.")
		return e
	}
	return nil
}
