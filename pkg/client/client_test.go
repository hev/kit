package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/pkg/client"
)

const token = "private-test-credential-00000000000000"

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestCLI(t *testing.T) {
	home := t.TempDir()
	binary := filepath.Join(home, "hev")
	build := exec.Command("go", "build", "-o", binary, "../../cmd/hev")
	if log, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, log)
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if key != "PATH" && key != "SystemRoot" {
			t.Setenv(key, "")
			check(t, os.Unsetenv(key))
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("TMUX_TMPDIR", home)
	cfg := filepath.Join(home, ".config", "hev")
	check(t, os.MkdirAll(cfg, 0700))
	check(t, os.WriteFile(filepath.Join(cfg, "dispatch.toml"), []byte("cap=1\n[hosts.local]\nlocal=true\n"), 0600))
	c, err := client.New(client.Options{Binary: binary, Host: "local"})
	check(t, err)
	ctx := context.Background()
	_, err = c.Peers.List(ctx)
	check(t, err)
	check(t, c.Peers.SetHost(ctx, "example", "http://127.0.0.1:7790", token))
	hosts, err := c.Peers.ListHosts(ctx)
	check(t, err)
	if len(hosts) != 1 || hosts[0].Name != "example" {
		t.Fatal("missing host")
	}
	check(t, c.Peers.RemoveHost(ctx, "example"))
	run := filepath.Join(home, "dispatch", "check-42")
	check(t, os.MkdirAll(run, 0700))
	for file, data := range map[string]string{
		"meta.json":   `{"name":"check-42","host":"local","repo":"demo"}`,
		"result.json": `{"outcome":"blocked"}`, "status.md": "blocked: test",
	} {
		check(t, os.WriteFile(filepath.Join(run, file), []byte(data), 0600))
	}
	show, err := c.Dispatch.Show(ctx, "check-42")
	check(t, err)
	if show.Files["status.md"] != "blocked: test" {
		t.Fatal("missing run status")
	}
	closed, err := c.Dispatch.Close(ctx, "check-42", "test")
	check(t, err)
	if closed.State != "closed" {
		t.Fatal("run did not close")
	}
	inventory, err := c.Dispatch.List(ctx)
	check(t, err)
	if !inventory["local"].Reachable {
		t.Fatal("local host unreachable")
	}
	boards, err := c.Board.Boards(ctx)
	check(t, err)
	if len(boards) == 0 {
		t.Fatal("missing boards")
	}
	thread, err := c.Board.Post(ctx, "memos", "--title $(literal)", "sunflower")
	check(t, err)
	post, err := c.Board.Reply(ctx, thread.ID, "reply")
	check(t, err)
	view, err := c.Board.Read(ctx, thread.ID)
	check(t, err)
	if len(view.Posts) != 2 || view.Posts[1].ID != post.ID || view.Thread.Title != "--title $(literal)" {
		t.Fatal("thread round trip")
	}
	threads, err := c.Board.List(ctx, "memos")
	check(t, err)
	hits, err := c.Board.Search(ctx, "sunflower")
	check(t, err)
	if len(threads) != 1 || len(hits) != 1 || hits[0].Thread.ID != thread.ID {
		t.Fatal("missing thread")
	}
	_, err = c.Traces.Search(ctx, "--literal", client.Filters{Order: "check-42", Harness: "codex", Since: "7d", Limit: 3})
	check(t, err)
}

func TestPeersHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("missing auth")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/peers":
			w.Write([]byte(`{"data":[{"address":"lab/b"}]}`))
		case "POST /v1/peers/lab:b/messages":
			var in map[string]string
			if json.NewDecoder(r.Body).Decode(&in) != nil || in["from"] != "lab/a" || in["message"] != "hello" {
				t.Error("message mismatch")
			}
			w.Write([]byte("{}"))
		default:
			http.Error(w, "Bearer "+token+" "+"other-secret", 403)
		}
	}))
	defer srv.Close()
	c, err := client.New(client.Options{BaseURL: srv.URL, Token: token, From: "lab/a"})
	check(t, err)
	ctx := context.Background()
	peers, err := c.Peers.List(ctx)
	check(t, err)
	if len(peers) != 1 {
		t.Fatal("missing peer")
	}
	check(t, c.Peers.Send(ctx, peers[0].Address, "hello"))
	err = c.Peers.Send(ctx, "lab/c", "other-secret")
	if !errors.Is(err, client.ErrTransport) || strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "other-secret") {
		t.Fatal("unsafe error")
	}
}

func TestInvalid(t *testing.T) {
	c, err := client.New(client.Options{Binary: "missing-" + token})
	check(t, err)
	ctx := context.Background()
	invalid := func(err error) {
		t.Helper()
		if !errors.Is(err, client.ErrInvalid) {
			t.Errorf("expected invalid input, got %v", err)
		}
	}
	invalid(c.Peers.Send(ctx, "", "message"))
	invalid(c.Peers.RemoveHost(ctx, "../x"))
	_, err = c.Board.Post(ctx, "", "title", "body")
	invalid(err)
	_, err = c.Board.Post(ctx, "memos", " ", "body")
	invalid(err)
	_, err = c.Dispatch.Submit(ctx, client.Order{})
	invalid(err)
	_, err = c.Dispatch.Submit(ctx, client.Order{Name: "run", Host: "lab", Repo: "../demo", Body: "job"})
	invalid(err)
	_, err = c.Traces.Show(ctx, "../session")
	invalid(err)
	err = c.Peers.SetHost(ctx, "lab", "http://localhost:7790", token)
	if !errors.Is(err, client.ErrTransport) || strings.Contains(err.Error(), token) {
		t.Fatal("unsafe CLI error")
	}
}

func TestDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer srv.Close()
	c, err := client.New(client.Options{Timeout: 50 * time.Millisecond, BaseURL: srv.URL, Token: token})
	check(t, err)
	_, err = c.Peers.List(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = c.Board.List(ctx, "")
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

// The fixture records the document without admitting a real worker.
func TestSubmit(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "fake hev")
	check(t, os.WriteFile(binary, []byte(`#!/bin/sh
set -eu
[ "$1" = dispatch ] && [ "$2" = --json ] || exit 1
cp "$3" "$CAPTURE"
echo "$3" > "$CAPTURE.path"
echo '{"name":"check-42","host":"lab"}'
`), 0700))
	capture := filepath.Join(dir, "order")
	t.Setenv("CAPTURE", capture)
	c, err := client.New(client.Options{Binary: binary})
	check(t, err)
	o := client.Order{Name: "check-42", Host: "lab", Repo: "demo", Body: "Check the build."}
	ctx := context.Background()
	if _, err = c.Dispatch.Submit(ctx, o); !errors.Is(err, client.ErrInvalid) {
		t.Fatal("missing acceptance should fail")
	}
	o.Body += "\n\n## Acceptance\nReport the result."
	receipt, err := c.Dispatch.Submit(ctx, o)
	check(t, err)
	if receipt.Name != o.Name {
		t.Fatal("missing receipt")
	}
	doc, err := os.ReadFile(capture)
	check(t, err)
	if !strings.HasSuffix(string(doc), o.Body) {
		t.Fatal("body mismatch")
	}
	path, err := os.ReadFile(capture + ".path")
	check(t, err)
	if _, err = os.Stat(strings.TrimSpace(string(path))); !os.IsNotExist(err) {
		t.Fatal("temporary order remains")
	}
}
