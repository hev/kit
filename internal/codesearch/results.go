package codesearch

import (
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
)

type Version struct {
	Scope
	Path         string  `json:"path"`
	RefKind      string  `json:"ref_kind"`
	BaseSHA      string  `json:"base_sha"`
	Branch       *string `json:"branch"`
	SessionID    string  `json:"session_id,omitempty"`
	Dirty        bool    `json:"dirty"`
	ObservedAt   int64   `json:"observed_at"`
	Availability string  `json:"availability"`
}

type Hit struct {
	Score     float64   `json:"score"`
	Path      string    `json:"path"`
	Symbol    *string   `json:"symbol"`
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

// The gateway enforces admission before ranking. Reject an inconsistent
// response in its entirety, including counts, before writing either format.
func (r Results) valid(q searchRequest) bool {
	if r.Version != 1 || r.Results == nil || r.VersionsComplete || len(r.Results) > q.TopK {
		return false
	}
	now := time.Now().Unix()
	for _, h := range r.Results {
		if h.StartLine < 1 || h.EndLine < h.StartLine || len(h.Content) > MaxFileBytes ||
			len(h.Versions) == 0 || len(h.Versions) > 100 || !safePath(h.Path) || sensitive(h.Content) ||
			(h.Symbol != nil && (strings.IndexFunc(*h.Symbol, unicode.IsControl) >= 0 || sensitive(*h.Symbol))) {
			return false
		}
		for i := range h.Versions {
			v := &h.Versions[i]
			// The original v1 fixture predates per-version path and ref_kind.
			if v.Path == "" {
				v.Path = h.Path
			}
			if v.RefKind == "" {
				v.RefKind = "worktree"
			}
			if (i == 0 && h.Path != v.Path) || !v.allowed(q, now) {
				return false
			}
		}
	}
	return true
}

func (v Version) allowed(q searchRequest, now int64) bool {
	if !v.Scope.valid() || v.WorkspaceID != q.Context.WorkspaceID || !q.intersects(v.Scope) ||
		!safePath(v.Path) || !objectID(v.BaseSHA) || (v.Branch != nil && !validBranch(*v.Branch)) ||
		(v.SessionID != "" && !validID(v.SessionID)) || (q.Agent != "" && v.SessionID != q.Agent) ||
		v.Availability != "available" || v.ObservedAt <= now-int64(snapshotTTL/time.Second) || v.ObservedAt > now+30 {
		return false
	}
	if !q.committed() {
		return v.RefKind == "worktree" && (q.Scope == "workspace" || v.Scope == q.Context)
	}
	if v.RepoID != q.Context.RepoID || v.Dirty || v.SessionID != "" {
		return false
	}
	if q.Branch != "" {
		return v.RefKind == "branch" && v.Branch != nil && *v.Branch == q.Branch
	}
	return v.RefKind == "commit" && v.Branch == nil && (q.History || v.BaseSHA == q.Commit)
}

// Source is untrusted terminal input. Preserve indentation and line breaks.
func terminalText(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			return '\uFFFD'
		}
		return r
	}, s)
}

func (r Results) Human(w io.Writer) error {
	if len(r.Results) == 0 {
		_, err := fmt.Fprintln(w, "No authorized matches.")
		return err
	}
	for _, hit := range r.Results {
		symbol := ""
		if hit.Symbol != nil {
			symbol = terminalText(*hit.Symbol)
		}
		for _, v := range hit.Versions {
			branch := "detached"
			if v.Branch != nil {
				branch = *v.Branch
			}
			if _, err := fmt.Fprintf(w, "%s/%s:%d-%d %s\n  ref=%s branch=%s commit=%s dirty=%t host=%s worktree=%s session=%s observed=%s availability=%s\n",
				v.RepoID, terminalText(v.Path), hit.StartLine, hit.EndLine, symbol, v.RefKind, terminalText(branch),
				v.BaseSHA, v.Dirty, v.HostID, v.WorktreeID, v.SessionID, time.Unix(v.ObservedAt, 0).UTC().Format(time.RFC3339), v.Availability); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(w, strings.TrimSuffix(terminalText(hit.Content), "\n")); err != nil {
			return err
		}
	}
	return nil
}
