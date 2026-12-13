package codesearch

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestUnauthorizedOrMalformedVersionInvalidatesTheEntireResponse(t *testing.T) {
	ctx := context.Background()
	caller := Scope{"demo", "repo", "host", "one"}
	branch := "main"
	now := time.Now().Unix()
	v := Version{Scope: caller, Path: "file.rs", RefKind: "worktree", BaseSHA: strings.Repeat("a", 40),
		Branch: &branch, ObservedAt: now, Availability: "available", SessionID: "agent"}
	variants := []func(*Version){
		func(v *Version) { v.WorkspaceID = "other" },
		func(v *Version) { v.RepoID = "other" },
		func(v *Version) { v.WorktreeID = "two" },
		func(v *Version) { v.HostID = "other" },
		func(v *Version) { v.SessionID = "other" },
		func(v *Version) { v.Path = "../outside" },
		func(v *Version) { v.Path = ".env.local" },
		func(v *Version) { v.RefKind = "commit" },
		func(v *Version) { v.Availability = "offline" },
		func(v *Version) { v.ObservedAt = now - 901 },
		func(v *Version) { v.ObservedAt = now + 3600 },
		func(v *Version) { v.BaseSHA = "short" },
		func(v *Version) { v.SessionID = "sk-" + strings.Repeat("k", 24) },
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		second := v
		second.Path = "also.rs"
		if i < len(variants) {
			variants[i](&second)
		}
		json.NewEncoder(w).Encode(Results{Version: 1, Results: []Hit{{
			Path: v.Path, StartLine: 1, EndLine: 1, Content: "pub fn demo() {}\n", Versions: []Version{v, second},
		}}})
	}))
	defer server.Close()
	c := Client{Endpoint: server.URL, Key: "test-only"}
	for i := range variants {
		result, err := c.Search(ctx, caller, Selection{Agent: "agent"}, "demo")
		if err != ErrUnavailable || result.Results != nil {
			t.Fatalf("variant %d leaked a hit or count", i)
		}
	}
	got, err := c.Search(ctx, caller, Selection{Agent: "agent"}, "demo")
	if err != nil || len(got.Results) != 1 {
		t.Fatal("refused authorized cross-path match")
	}
	var text bytes.Buffer
	if got.Human(&text) != nil || !strings.Contains(text.String(), "repo/also.rs:1-1") ||
		!strings.Contains(text.String(), "repo/file.rs:1-1") || strings.Count(text.String(), "pub fn") != 1 {
		t.Fatal("human output conflated paths or repeated identical content")
	}
}

func TestFilteringNeverChangesTheCallerOrRetriesARefusal(t *testing.T) {
	caller := Scope{"workspace", "repo", "host", "a"}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var req searchRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Context != caller || req.Scope != "workspace" ||
			req.Worktree != "b" || req.Host != "remote" || req.Repo != "other" || req.Agent != "agent-b" {
			t.Error("filters changed the authenticated caller")
		}
		http.Error(w, "private-canary forbidden count=123", 403)
	}))
	defer server.Close()
	c := Client{Endpoint: server.URL, Key: "test-only"}
	ctx := context.Background()
	for _, mode := range []string{"private-canary", "HYBRID", "vector "} {
		if _, err := c.Search(ctx, caller, Selection{Mode: mode}, "valid"); err != ErrMode {
			t.Fatal("invalid mode accepted or echoed")
		}
	}
	for _, s := range []Selection{{Repo: "other"}, {Worktree: "b"}, {Host: "remote"}, {Branch: "../main"},
		{Branch: "HEAD"}, {Branch: "main", Repo: "other"}, {History: true, Scope: "workspace"},
		{Commit: strings.Repeat("a", 40), Agent: "x"}, {History: true, Host: "remote"}, {History: true, Worktree: "b"}} {
		if _, err := c.Search(ctx, caller, s, "valid"); err == nil {
			t.Fatal("accepted conflicting selector")
		}
	}
	for _, q := range []string{" ", "test-only", strings.Repeat("x", 4097), "ghp_" + strings.Repeat("a", 32)} {
		if _, err := c.Search(ctx, caller, Selection{}, q); err == nil || strings.Contains(err.Error(), q) && q != " " {
			t.Fatal("invalid query accepted or echoed")
		}
	}
	if calls.Load() != 0 {
		t.Fatal("a contradictory or sensitive request reached transport")
	}
	s := Selection{Scope: "workspace", Host: "remote", Repo: "other", Worktree: "b", Agent: "agent-b"}
	if result, err := c.Search(ctx, caller, s, "valid"); err != ErrUnavailable || result.Results != nil || calls.Load() != 1 {
		t.Fatal("a denial fell back or disclosed forbidden metadata")
	}
}

func TestSearchModesKeepScopeAndRankedScores(t *testing.T) {
	caller := Scope{"workspace", "repo", "host", "a"}
	for _, tc := range []struct {
		mode  string
		score float64
	}{
		{"", 1}, {"vector", -0.75}, {"hybrid", 0}, {"hybrid", 1.75},
	} {
		s := Selection{Mode: tc.mode, History: true, Repo: caller.RepoID}
		want := s
		want.Scope = "worktree"
		if want.Mode == "" {
			want.Mode = "lexical"
		}
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req searchRequest
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.Context != caller || req.Selection != want {
				t.Error("ranking changed the caller or committed selection")
			}
			v := Version{Scope: caller, Path: "main.rs", RefKind: "commit", BaseSHA: strings.Repeat("a", 40),
				ObservedAt: time.Now().Unix(), Availability: "available"}
			if calls.Add(1) > 1 {
				v.RefKind = "worktree"
			}
			json.NewEncoder(w).Encode(Results{Version: 1, Results: []Hit{{
				Score: tc.score, Path: v.Path, StartLine: 1, EndLine: 1, Content: "fn demo() {}", Versions: []Version{v},
			}}})
		}))
		c := Client{Endpoint: server.URL, Key: "test-only"}
		got, err := c.Search(context.Background(), caller, s, "demo")
		leak, denied := c.Search(context.Background(), caller, s, "demo")
		server.Close()
		if err != nil || len(got.Results) != 1 || got.Results[0].Score != tc.score {
			t.Fatal("valid ranked hit rejected or score changed")
		}
		if denied != ErrUnavailable || leak.Results != nil || calls.Load() != 2 {
			t.Fatal("mode allowed a live hit in history or retried")
		}
	}
}

func TestSearchReadinessNeverRetriesDowngradesOrEchoesTheServer(t *testing.T) {
	caller := Scope{"workspace", "repo", "host", "a"}
	for _, tc := range []struct {
		mode   string
		status int
		after  []string
		want   error
	}{
		{"hybrid", 503, []string{"5"}, errWorkerWarming},
		{"vector", 503, []string{"5"}, errWorkerWarming},
		{"hybrid", 503, nil, errSearchUnavailable},
		{"vector", 503, []string{"private-canary"}, errSearchUnavailable},
		{"vector", 503, []string{"5", "60"}, errSearchUnavailable},
		{"lexical", 503, []string{"5"}, ErrUnavailable},
		{"hybrid", 403, []string{"5"}, ErrUnavailable},
		{"vector", 422, nil, ErrUnavailable},
		{"vector", 200, nil, ErrUnavailable}, // malformed success
	} {
		var calls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			var req searchRequest
			if json.NewDecoder(r.Body).Decode(&req) != nil || req.Mode != tc.mode {
				t.Error("unexpected mode on wire")
			}
			for _, value := range tc.after {
				w.Header().Add("Retry-After", value)
			}
			w.WriteHeader(tc.status)
			w.Write([]byte(`{"error":"private-canary /local/path query-canary snippet-canary test-only"}`))
		}))
		c := Client{Endpoint: server.URL, Key: "test-only"}
		got, err := c.Search(context.Background(), caller, Selection{Mode: tc.mode}, "query-canary")
		server.Close()
		if err != tc.want || got.Results != nil || calls.Load() != 1 {
			t.Fatalf("%s HTTP %d did not fail once with the fixed diagnostic", tc.mode, tc.status)
		}
	}
}
