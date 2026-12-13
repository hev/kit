package main

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// This is pinned-fixture transport acceptance, not real Layer integration.
func TestCodeSearchPinnedFixtureCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HEV_WORKSPACE", "")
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
	// Preserve the pinned wire example while keeping the observation fresh.
	fixture = bytes.ReplaceAll(fixture, []byte("1797184800"), []byte(strconv.FormatInt(time.Now().Unix(), 10)))
	raw, e := os.ReadFile(filepath.Join(codeSourceDir(t), "internal", "codesearch", "testdata", "v1", "search.request.json"))
	var expected map[string]any
	if e != nil || json.Unmarshal(raw, &expected) != nil {
		t.Fatal("invalid pinned request")
	}
	searches := []struct {
		flags       []string
		mode, scope string
	}{
		{[]string{"--json"}, "lexical", "worktree"},
		{[]string{"--scope", "workspace", "--scope=workspace"}, "lexical", "workspace"},
		{[]string{"--mode=lexical"}, "lexical", "worktree"},
		{[]string{"--mode", "hybrid", "--mode=hybrid", "--json"}, "hybrid", "worktree"},
		{[]string{"--mode", "vector", "--scope", "workspace"}, "vector", "workspace"},
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(calls.Add(1)) - 1
		if i >= len(searches) {
			t.Error("unexpected request")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path != "/v2/git/search" || r.Header.Get("Authorization") != "Bearer synthetic-key" {
			t.Error("wrong transport")
		}
		var req map[string]any
		json.NewDecoder(r.Body).Decode(&req)
		want := maps.Clone(expected)
		want["mode"], want["scope"] = searches[i].mode, searches[i].scope
		if !reflect.DeepEqual(req, want) {
			t.Error("CLI request differs from pinned selection or caller")
		}
		w.Write(fixture)
	}))
	defer server.Close()
	t.Setenv("HEVLAYER_ENDPOINT", server.URL)
	config := filepath.Join(home, "config.toml")
	b, _ := json.Marshal(root)
	os.WriteFile(config, []byte("[code]\nworkspace_id='workspace-demo'\nhost_id='host-demo'\n[[code.worktrees]]\nroot="+string(b)+"\nrepo_id='repo-demo'\nworktree_id='worktree-demo'\n"), 0600)
	t.Setenv("HEV_CONFIG", config)
	execute := func(args ...string) (string, error) {
		cmd := newCodeCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), err
	}
	help, err := execute("search", "--help")
	if err != nil || !strings.Contains(help, "--mode") || !strings.Contains(help, `lexical, hybrid or vector (default "lexical")`) {
		t.Fatal("search help must describe the opt-in modes and lexical default")
	}
	for _, search := range searches {
		out, err := execute(append([]string{"search", "greeting"}, search.flags...)...)
		if err != nil || !strings.Contains(out, "greeting") || !strings.Contains(out, "repo-demo") {
			t.Fatal("missing authorized provenance")
		}
	}
	for _, flags := range [][]string{
		{"--mode"}, {"--mode="}, {"--mode", "HYBRID"}, {"--mode", " vector"},
		{"--mode", "/private-canary"}, {"--mode=hybrid", "--mode", "lexical"},
		{"--mode", "vector", "--history", "--scope", "workspace"},
		{"--mode", "hybrid", "--worktree", "other"},
		{"--scope", "workspace", "--branch", "main"}, {"--branch="}, {"--scope", "bad"}, {"--worktree", "other"},
		{"--unknown-private-canary"}, {"--agent", "/private-canary"}, {"--commit", "bad"},
		{"--scope=worktree", "--scope", "workspace"}, {"--repo", "other", "--repo=repo-demo"},
		{"--branch=main", "--branch=other"}, {"--history", "--history=false"},
		{"--agent=private-canary", "--agent=agent-a"}, {"--host=other", "--host=host-demo"},
		{"--worktree=other", "--worktree=worktree-demo"},
	} {
		out, err := execute(append([]string{"search", "private-canary"}, flags...)...)
		if err == nil || int(calls.Load()) != len(searches) || strings.Contains(out+err.Error(), "private-canary") {
			t.Fatal("invalid input reached transport or leaked into diagnostics")
		}
	}
	t.Chdir(home)
	out, err := execute("search", "private-canary", "--scope", "workspace", "--mode", "hybrid")
	if err == nil || int(calls.Load()) != len(searches) || strings.Contains(out, "private-canary") || strings.Contains(out, home) {
		t.Fatal("missing current context disclosed input or widened scope")
	}
	counters, err := os.ReadFile(filepath.Join(home, ".hev", "code", "usage.json"))
	if err != nil {
		t.Fatal("missing local counters")
	}
	for _, forbidden := range []string{"private-canary", "synthetic-session", "synthetic-key", "greeting", "repo-demo", root} {
		if bytes.Contains(counters, []byte(forbidden)) {
			t.Fatal("usage included private request or result data")
		}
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
