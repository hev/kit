package codesearch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestPublicationRequiresOptInAndKeepsMonotonicCompleteSnapshots(t *testing.T) {
	d := repo(t)
	put(t, d, "code.go", "original\n")
	runGit(t, d, "add", ".")
	runGit(t, d, "commit", "-m", "synthetic")
	requests := []map[string]json.RawMessage{}
	deny := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("invalid request")
		}
		requests = append(requests, body)
		if deny {
			w.WriteHeader(403)
			return
		}
		var files []File
		json.Unmarshal(body["files"], &files)
		json.NewEncoder(w).Encode(map[string]any{"version": 1, "generation": body["generation"], "accepted_files": len(files)})
	}))
	defer server.Close()
	p := Publisher{Client: Client{Endpoint: server.URL, Key: "synthetic"}, StateDir: t.TempDir()}
	cfg := Config{WorkspaceID: "workspace", HostID: "host", Worktrees: []Worktree{{Root: d}}}
	if p.Cycle(context.Background(), cfg) != nil || len(requests) != 0 {
		t.Fatal("publication auto-enabled")
	}
	cfg.Enabled = true
	if e := p.Cycle(context.Background(), cfg); e != nil {
		t.Fatal(e)
	}
	if e := p.Cycle(context.Background(), cfg); e != nil || len(requests) != 1 {
		t.Fatal("unchanged manifest must not upload before heartbeat")
	}
	put(t, d, "code.go", "changed\n")
	deny = true
	if p.Cycle(context.Background(), cfg) != ErrUnavailable {
		t.Fatal("denied publication succeeded")
	}
	deny = false
	os.Remove(filepath.Join(d, "code.go"))
	if e := p.Cycle(context.Background(), cfg); e != nil {
		t.Fatal(e)
	}
	for i, want := range []uint64{1, 2, 3} {
		var gen uint64
		json.Unmarshal(requests[i]["generation"], &gen)
		if gen != want {
			t.Fatalf("replay: %d != %d", gen, want)
		}
	}
	var files []File
	json.Unmarshal(requests[2]["files"], &files)
	if len(files) != 0 {
		t.Fatal("deletion absent from complete snapshot")
	}
	cfg.NoUpload = true
	if e := p.Cycle(context.Background(), cfg); e != nil {
		t.Fatal(e)
	}
	var withdrawn bool
	json.Unmarshal(requests[3]["withdraw"], &withdrawn)
	if !withdrawn {
		t.Fatal("no-upload must withdraw")
	}
}
func TestSelectionKeepsExplicitHistoryAndRejectsContradictions(t *testing.T) {
	for _, s := range []Selection{{}, {Scope: "workspace"}, {Branch: "main"}, {History: true}} {
		if s.Validate() != nil {
			t.Fatalf("refused valid selection %+v", s)
		}
	}
	for _, s := range []Selection{{Scope: "all"}, {Branch: "main", Commit: "abc"}, {Branch: "main", History: true}, {Commit: "abc"}, {Branch: "main", Worktree: "x"}} {
		if s.Validate() == nil {
			t.Fatalf("accepted contradictory selection %+v", s)
		}
	}
}

func committedRepo(t *testing.T) string {
	t.Helper()
	d := repo(t)
	put(t, d, "code.go", "unchanged\n")
	runGit(t, d, "add", ".")
	runGit(t, d, "commit", "-m", "fixture")
	return d
}

// recorder runs the wire in isolation, not a Layer integration.
func recorder(t *testing.T) (Publisher, chan snapshot) {
	t.Helper()
	requests := make(chan snapshot, 16)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req snapshot
		if json.NewDecoder(r.Body).Decode(&req) != nil || r.URL.Path != "/v2/git/snapshots" ||
			r.Header.Get("Authorization") != "Bearer synthetic" || !req.Complete || req.Files == nil {
			t.Error("invalid publication")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case requests <- req:
		default:
			t.Error("excess requests")
		}
		json.NewEncoder(w).Encode(map[string]any{"version": 1, "generation": req.Generation, "accepted_files": len(req.Files)})
	}))
	t.Cleanup(s.Close)
	return Publisher{Client: Client{Endpoint: s.URL, Key: "synthetic"}, StateDir: t.TempDir()}, requests
}

func nextRequest(t *testing.T, requests chan snapshot) snapshot {
	t.Helper()
	select {
	case req := <-requests:
		return req
	default:
		t.Fatal("expected complete publication")
		return snapshot{}
	}
}

func TestOnlyExactAbsoluteRootsAndUniqueEffectiveBindingsCanPublishOrSearch(t *testing.T) {
	ctx := context.Background()
	a, b := committedRepo(t), committedRepo(t)
	if err := os.Mkdir(filepath.Join(a, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	_, local, err := Discover(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	// Git environment variables never redirect a scan or query to another repo.
	t.Setenv("GIT_DIR", filepath.Join(b, ".git"))
	t.Setenv("GIT_WORK_TREE", b)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(b, ".git", "index"))
	p, requests := recorder(t)
	cfg := Config{Enabled: true, WorkspaceID: "demo", HostID: "demo"}
	for _, entries := range [][]Worktree{
		{{}}, {{Root: "."}}, {{Root: filepath.Join(a, "absent")}}, {{Root: filepath.Join(a, "nested")}},
		{{Root: a}, {Root: a, RepoID: "other"}},
		{{Root: a}, {Root: b, RepoID: local.RepoID, WorktreeID: local.WorktreeID}},
	} {
		cfg.Worktrees = entries
		if p.Cycle(ctx, cfg) == nil || len(requests) != 0 {
			t.Fatal("invalid or ambiguous mapping uploaded bytes")
		}
		if _, err := Match(ctx, cfg, a); err == nil {
			t.Fatal("query accepted an ambiguous mapping")
		}
	}
	cfg.Worktrees = []Worktree{{Root: a, SessionID: "agent-a"}}
	scope, err := Match(ctx, cfg, filepath.Join(a, "nested"))
	if err != nil || scope.RepoID != local.RepoID || scope.WorktreeID != local.WorktreeID {
		t.Fatal("query lost the configured Git root")
	}
	if err := p.Cycle(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	req := nextRequest(t, requests)
	if req.Context != scope || req.SessionID != "agent-a" || req.Files[0].Dirty || req.ExpiresAt-req.ObservedAt != 900 {
		t.Fatal("publication and caller binding diverged")
	}
	cfg.NoUpload = true
	if _, err := Match(ctx, cfg, a); err != ErrUnavailable {
		t.Fatal("pending global withdrawal still allowed a query")
	}
	cfg.NoUpload = false
	cfg.Worktrees[0].Withdraw = true
	if _, err := Match(ctx, cfg, a); err != ErrUnavailable {
		t.Fatal("pending worktree withdrawal still allowed a query")
	}
}

func TestIncompleteScanPreservesPriorManifestAndDoesNotBlockWithdrawal(t *testing.T) {
	ctx := context.Background()
	a, b := committedRepo(t), committedRepo(t)
	p, requests := recorder(t)
	cfg := Config{Enabled: true, WorkspaceID: "demo", HostID: "demo", Worktrees: []Worktree{{Root: a}, {Root: b}}}
	if err := p.Cycle(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	first, second := nextRequest(t, requests), nextRequest(t, requests)
	// Create an unmerged entry. Git can still identify the checkout, but the
	// scanner cannot produce a coherent inventory from these index stages.
	runGit(t, a, "checkout", "-b", "conflict")
	put(t, a, "code.go", "conflict\n")
	runGit(t, a, "commit", "-am", "conflict")
	runGit(t, a, "checkout", "main")
	put(t, a, "code.go", "other\n")
	runGit(t, a, "commit", "-am", "other")
	if _, err := git(ctx, a, "merge", "conflict"); err == nil {
		t.Fatal("fixture did not produce an unmerged index")
	}
	cfg.Worktrees[1].Withdraw = true
	if err := p.Cycle(ctx, cfg); err != ErrScan {
		t.Fatal("partial scan succeeded")
	}
	withdrawn := nextRequest(t, requests)
	if withdrawn.Context != second.Context || withdrawn.Generation <= second.Generation || !withdrawn.Withdraw ||
		len(withdrawn.Files) != 0 || len(requests) != 0 {
		t.Fatal("broken sibling prevented a clean independent withdrawal")
	}
	state, err := p.load()
	if err != nil || len(state.Active) != 1 {
		t.Fatal("unexpected retained manifests")
	}
	for _, receipt := range state.Active {
		if receipt.Context != first.Context || receipt.Digest == "" {
			t.Fatal("partial generation promoted")
		}
	}
	// Global withdrawal works even when no Git directory is readable.
	cfg.NoUpload = true
	cfg.Worktrees[0].Root = filepath.Join(a, "absent")
	if err := p.Cycle(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	req := nextRequest(t, requests)
	if !req.Withdraw || req.Context != first.Context || len(req.Files) != 0 {
		t.Fatal("no-upload scanned or left a live snapshot")
	}
	cfg.NoUpload = false
	cfg.Worktrees = []Worktree{{Root: b}}
	if err := p.Cycle(ctx, cfg); err != nil || nextRequest(t, requests).Generation <= req.Generation {
		t.Fatal("pruning a withdrawal permitted a replay")
	}
}

func TestMissingRetainedRootAllowsOnlyUnambiguousRemoval(t *testing.T) {
	ctx := context.Background()
	a, b := committedRepo(t), committedRepo(t)
	p, requests := recorder(t)
	cfg := Config{Enabled: true, WorkspaceID: "demo", HostID: "host", Worktrees: []Worktree{{Root: a}, {Root: b}}}
	if err := p.Cycle(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	first, second := nextRequest(t, requests), nextRequest(t, requests)
	if err := os.Rename(a, filepath.Join(t.TempDir(), "offline")); err != nil {
		t.Fatal(err)
	}
	// An explicit reassignment to the missing root is ambiguous. Keep both
	// until the root can be checked or the operator clarifies the mapping.
	cfg.Worktrees = []Worktree{{Root: a, WorktreeID: second.Context.WorktreeID}}
	if err := p.Cycle(ctx, cfg); err != ErrScan || len(requests) != 0 {
		t.Fatal("a missing root or potentially rebound scope was treated as deleted")
	}
	cfg.Worktrees = []Worktree{{Root: a}}
	if err := p.Cycle(ctx, cfg); err != ErrScan {
		t.Fatal("the retained checkout is still unavailable")
	}
	retired := nextRequest(t, requests)
	if !retired.Withdraw || len(retired.Files) != 0 || retired.Context != second.Context ||
		retired.Generation <= second.Generation || len(requests) != 0 {
		t.Fatal("only the unambiguously removed worktree should be withdrawn")
	}
	l, err := p.load()
	if err != nil || len(l.Active) != 1 {
		t.Fatal("expected the retained checkout's receipt")
	}
	for _, r := range l.Active {
		if r.Context != first.Context || r.Digest == "" {
			t.Fatal("an unavailable checkout lost its last acknowledged snapshot")
		}
	}
}

func TestPublicationRechecksTheWholeConfigurationBeforeSend(t *testing.T) {
	root := committedRepo(t)
	p, requests := recorder(t)
	dir := t.TempDir()
	p.ConfigPath = filepath.Join(dir, "config.toml")
	config := func(endpoint string) {
		put(t, dir, "config.toml", fmt.Sprintf(`[layer]
endpoint = %q
[code]
enabled = true
workspace_id = "workspace"
host_id = "host"
[[code.worktrees]]
root = %q
`, endpoint, root))
	}
	config(p.Client.Endpoint)
	cfg, err := Load(p.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	config("https://new-target.invalid")
	if err := p.Cycle(context.Background(), cfg); err != errPolicy || len(requests) != 0 {
		t.Fatal("an endpoint edit outside the code table reached the old target")
	}
	config(p.Client.Endpoint)
	if err := p.Cycle(context.Background(), cfg); err != nil || nextRequest(t, requests).Generation != 1 {
		t.Fatal("restoring consent did not allow a fresh generation")
	}
}

func TestOnlyExactAcknowledgementsSuppressRepublication(t *testing.T) {
	ctx := context.Background()
	d := committedRepo(t)
	cfg := Config{Enabled: true, WorkspaceID: "demo", HostID: "host", Worktrees: []Worktree{{Root: d, SessionID: "role-a"}}}
	replies := []string{
		`{"version":1,"generation":1,"accepted_files":1}`,
		`{"version":1,"generation":1,"accepted_files":1}`,
		`{"version":1,"generation":3,"accepted_files":0}`,
		`{"version":1,"generation":4}`,
		`{"version":2,"generation":5,"accepted_files":1}`,
		`{"version":1,"generation":6,"accepted_files":1}`,
		`{"version":1,"generation":7,"accepted_files":1}`,
	}
	var calls atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(replies) {
			t.Error("unexpected publication")
			return
		}
		var req snapshot
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Generation != uint64(i+1) {
			t.Error("replayed an unacknowledged generation")
		}
		w.Write([]byte(replies[i]))
	}))
	defer s.Close()
	p := Publisher{Client: Client{Endpoint: s.URL, Key: "synthetic"}, StateDir: t.TempDir()}
	if err := p.Cycle(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	put(t, d, "code.go", "new content\n")
	for i := 2; i <= 5; i++ {
		if err := p.Cycle(ctx, cfg); err != ErrUnavailable {
			t.Fatalf("accepted invalid receipt %d", i)
		}
		// Even a revert needs a new generation after a lost acknowledgement.
		put(t, d, "code.go", "unchanged\n")
	}
	if err := p.Cycle(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if err := p.Cycle(ctx, cfg); err != nil || calls.Load() != 6 {
		t.Fatal("unchanged snapshot resent without need")
	}
	l, err := p.load()
	if err != nil {
		t.Fatal(err)
	}
	for id, r := range l.Active {
		r.Attempt -= int64(refreshAfter / time.Second)
		l.Active[id] = r
	}
	if p.save(l) != nil || p.Cycle(ctx, cfg) != nil || calls.Load() != 7 {
		t.Fatal("unchanged worktrees need a bounded freshness heartbeat")
	}
	var usage map[string]Counters
	raw, err := os.ReadFile(filepath.Join(p.StateDir, "usage.json"))
	if err != nil || json.Unmarshal(raw, &usage) != nil || usage[digest([]byte("role-a"))].Publications != 3 ||
		usage[digest([]byte("role-a"))].Searches != 0 {
		t.Fatal("an enrolled non-searching session must count in the denominator")
	}
}

func TestPublicationOwnershipScopesRemovalAndNoUploadToOneConfig(t *testing.T) {
	ctx := context.Background()
	p, requests := recorder(t)
	a, b := committedRepo(t), committedRepo(t)
	sameHome := t.TempDir()
	cycle := func(config, root, id string, disabled bool) error {
		t.Helper()
		p.ConfigPath = filepath.Join(sameHome, config)
		doc := fmt.Sprintf("[code]\nenabled=true\nworkspace_id='demo'\nhost_id='host'\nno_upload=%t\n", disabled)
		if root != "" {
			doc += fmt.Sprintf("[[code.worktrees]]\nroot=%q\nrepo_id='repo'\nworktree_id=%q\n", root, id)
		}
		put(t, sameHome, config, doc)
		cfg, err := Load(p.ConfigPath)
		if err != nil {
			t.Fatal(err)
		}
		return p.Cycle(ctx, cfg)
	}
	check := func(name, root, id string, noUpload bool, want string, withdrawal bool, generation uint64) {
		t.Helper()
		if err := cycle(name, root, id, noUpload); err != nil {
			t.Fatal(err)
		}
		if want != "" {
			req := nextRequest(t, requests)
			if req.Context.WorktreeID != want || req.Withdraw != withdrawal || req.Generation != generation {
				t.Fatal("another owner's receipt or sequence was changed")
			}
		}
		if len(requests) > 0 {
			t.Fatal("published or retired another configuration's entry")
		}
	}
	check("first.toml", a, "a", false, "a", false, 1)
	check("second.toml", b, "b", false, "b", false, 2)
	check("first.toml", a, "a", false, "", false, 0)
	if err := cycle("third.toml", b, "b", false); err == nil || len(requests) != 0 {
		t.Fatal("a second configuration took over an active tuple")
	}
	check("first.toml", a, "a", true, "a", true, 3)
	check("second.toml", b, "b", false, "", false, 0)
	check("first.toml", a, "a", false, "a", false, 4)
	check("second.toml", "", "", false, "b", true, 5)
	check("first.toml", a, "a", false, "", false, 0)
	check("second.toml", b, "b", false, "b", false, 6)
	raw, err := os.ReadFile(p.ledgerPath())
	if err != nil || bytes.Contains(raw, []byte(sameHome)) || bytes.Contains(raw, []byte(".toml")) ||
		bytes.Contains(raw, []byte(a)) || bytes.Contains(raw, []byte(b)) {
		t.Fatal("private configuration or checkout path appeared in local receipts")
	}
}
