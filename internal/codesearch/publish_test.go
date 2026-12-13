package codesearch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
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
		w.Write([]byte(`{"version":1}`))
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
