package codesearch

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestPinnedContractKeepsResultProvenanceAndFullManifest(t *testing.T) {
	b, e := os.ReadFile("testdata/v1/search.response.json")
	if e != nil {
		t.Fatal(e)
	}
	var r Results
	if json.Unmarshal(b, &r) != nil || r.Version != 1 || len(r.Results) != 1 || len(r.Results[0].Versions) != 1 || r.Results[0].Versions[0].RepoID != "repo-demo" {
		t.Fatal("result contract drift")
	}
	b, e = os.ReadFile("testdata/v1/snapshot.request.json")
	if e != nil {
		t.Fatal(e)
	}
	var req struct {
		Version  int
		Complete bool
		Files    []File
	}
	if json.Unmarshal(b, &req) != nil || !req.Complete || len(req.Files) != 1 || req.Files[0].SHA256 != digest([]byte(req.Files[0].Content)) || !req.Files[0].Dirty {
		t.Fatal("snapshot contract drift")
	}
}

func TestPublisherConsumesPinnedSnapshotAndReceipt(t *testing.T) {
	raw, err := os.ReadFile("testdata/v1/snapshot.request.json")
	var want snapshot
	if err != nil || json.Unmarshal(raw, &want) != nil {
		t.Fatal("invalid snapshot fixture")
	}
	ack, err := os.ReadFile("testdata/v1/snapshot.response.json")
	if err != nil {
		t.Fatal(err)
	}
	d := repo(t)
	if err := os.Mkdir(filepath.Join(d, "src"), 0700); err != nil {
		t.Fatal(err)
	}
	put(t, d, want.Files[0].Path, "initial\n")
	put(t, d, "guide.md", "Read op://Synthetic/Demo/field for this example.\n")
	put(t, d, "short.md", "xOxZ-\n")
	runGit(t, d, "add", ".")
	runGit(t, d, "commit", "-m", "fixture")
	put(t, d, want.Files[0].Path, want.Files[0].Content)
	// The active opaque bearer is excluded even in an unlabelled literal.
	const key = "opaque-fixture-value"
	put(t, d, "excluded.txt", key)
	received := make(chan snapshot, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var item snapshot
		if r.URL.Path != "/v2/git/snapshots" || r.Header.Get("Authorization") != "Bearer "+key || json.NewDecoder(r.Body).Decode(&item) != nil {
			t.Error("invalid wire envelope")
		}
		received <- item
		w.Write(ack)
	}))
	defer server.Close()
	p := Publisher{Client: Client{Endpoint: server.URL, Key: key}, StateDir: t.TempDir()}
	cfg := Config{Enabled: true, WorkspaceID: want.Context.WorkspaceID, HostID: want.Context.HostID, Worktrees: []Worktree{{
		Root: d, RepoID: want.Context.RepoID, WorktreeID: want.Context.WorktreeID, SessionID: want.SessionID, Untracked: []string{"excluded.txt"},
	}}}
	if err := p.Cycle(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	got := nextRequest(t, received)
	if !objectID(got.BaseSHA) || got.ExpiresAt-got.ObservedAt != want.ExpiresAt-want.ObservedAt {
		t.Fatal("missing actual Git identity or lease")
	}
	want.BaseSHA, want.ObservedAt, want.ExpiresAt = got.BaseSHA, got.ObservedAt, got.ExpiresAt
	if !reflect.DeepEqual(want, got) {
		t.Fatal("complete inventory differs from the v1 snapshot")
	}
}
