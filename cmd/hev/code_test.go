package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// This is pinned-fixture transport acceptance, not real Layer integration.
func TestCodeSearchPinnedFixtureCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HEV_SESSION_ID", "synthetic-session")
	t.Setenv("HEVLAYER_API_KEY", "synthetic-key")
	root := t.TempDir()
	for _, args := range [][]string{{"init", "-b", "main"}, {"config", "user.name", "Synthetic"}, {"config", "user.email", "synthetic@example.invalid"}} {
		codeTestGit(t, root, args...)
	}
	os.WriteFile(filepath.Join(root, "code.go"), []byte("package fixture\n"), 0600)
	codeTestGit(t, root, "add", ".")
	codeTestGit(t, root, "commit", "-m", "fixture")
	t.Chdir(root)
	fixture, e := os.ReadFile(filepath.Join(codeSourceDir(t), "internal", "codesearch", "testdata", "v1", "search.response.json"))
	if e != nil {
		t.Fatal(e)
	}
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/v2/git/search" || r.Header.Get("Authorization") != "Bearer synthetic-key" {
			t.Error("wrong transport")
		}
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		if req["scope"] != "workspace" || req["query"] != "greeting" || req["version"] != float64(1) {
			t.Errorf("wire mismatch: %v", req)
		}
		ctx := req["context"].(map[string]any)
		if ctx["repo_id"] != "repo-demo" || ctx["worktree_id"] != "worktree-demo" {
			t.Error("context mismatch")
		}
		w.Write(fixture)
	}))
	defer server.Close()
	t.Setenv("HEVLAYER_ENDPOINT", server.URL)
	config := filepath.Join(home, "config.toml")
	b, _ := json.Marshal(root)
	os.WriteFile(config, []byte("[code]\nworkspace_id='workspace-demo'\nhost_id='host-demo'\n[[code.worktrees]]\nroot="+string(b)+"\nrepo_id='repo-demo'\nworktree_id='worktree-demo'\n"), 0600)
	t.Setenv("HEV_CONFIG", config)
	cmd := newCodeCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"search", "greeting", "--scope", "workspace", "--json"})
	if e := cmd.Execute(); e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(out.String(), "greeting") || !strings.Contains(out.String(), "repo-demo") || calls != 1 {
		t.Fatal("missing authorized provenance")
	}
	cmd = newCodeCommand()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"search", "greeting", "--scope", "workspace", "--branch", "main"})
	if cmd.Execute() == nil || calls != 1 {
		t.Fatal("contradiction must be refused before network")
	}
}
func codeTestGit(t *testing.T, root string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if e := exec.CommandContext(ctx, "git", append([]string{"-C", root}, args...)...).Run(); e != nil {
		t.Fatal(e)
	}
}

func codeSourceDir(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("missing source")
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(file)))
}
