package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"github.com/hev/kit/internal/publictrace"
	"github.com/hev/kit/internal/trace"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPublicCLI(t *testing.T) {
	store, sources, home := statsFixture(t)
	indexFixture(t, store, sources)
	// Use the same archive target as normal trace CLI commands.
	t.Setenv("HEV_ARCHIVE_DIR", filepath.Join(home, "archive"))
	t.Setenv("HEV_API_KEY", "hk_abcdefghijklmnopqrstuvwxyz1234567890123456789")
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer hk_") {
			t.Error("auth")
		}
		switch r.Method {
		case "POST":
			gz, e := gzip.NewReader(r.Body)
			if e != nil {
				t.Error(e)
				return
			}
			defer gz.Close()
			var s publictrace.Snapshot
			if e = json.NewDecoder(gz).Decode(&s); e != nil {
				t.Error(e)
			}
			if len(s.Sessions) != 1 || len(s.Sessions[0].Turns) == 0 {
				t.Error("missing transcript")
			}
			w.WriteHeader(201)
			io.WriteString(w, `{"id":"abc","url":"https://hevkit.com/t/abc"}`)
		case "GET":
			if r.URL.Path == "/v1/whoami" {
				io.WriteString(w, `{"author":{"name":"Adam"}}`)
			} else {
				io.WriteString(w, `{"traces":[{"id":"abc"}]}`)
			}
		case "DELETE":
			w.WriteHeader(204)
		}
	}))
	defer srv.Close()
	t.Setenv("HEV_KIT_SERVICE", srv.URL)
	orderPath, reportPath := filepath.Join(home, "order.md"), filepath.Join(home, "report.md")
	for _, path := range []string{orderPath, reportPath} {
		if err := os.WriteFile(path, []byte("---\nhost: private\nreply: route\n---\n# Attached\ninternal/foo.go\nsk-abcdefghijklmnopqrstuvwxyz123456"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(home, "snapshot.json")
	cmd := newTracesPublishCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"0b0b0b0b", "--dry-run", "--out", out, "--json", "--order-file", orderPath, "--report-file", reportPath, "--title", "public title", "--note", "public note", "--author", "hevbot"})
	if e := cmd.Execute(); e != nil {
		t.Fatal(e)
	}
	if calls != 0 {
		t.Fatal("dry run used network")
	}
	data, e := os.ReadFile(out)
	if e != nil {
		t.Fatal(e)
	}
	var snapshot publictrace.Snapshot
	if e = json.Unmarshal(data, &snapshot); e != nil {
		t.Fatal(e)
	}
	if snapshot.Title != "public title" || snapshot.Note != "public note" || snapshot.Author.Handle != "hevbot" || !strings.Contains(buf.String(), `"sessions":1`) {
		t.Fatalf("snapshot/summary: %s %s", data, buf.String())
	}
	for _, text := range []string{snapshot.Order, snapshot.Report, snapshot.Sessions[0].Order, snapshot.Sessions[0].Report} {
		if !strings.Contains(text, "# Attached\ninternal/foo.go") || strings.Contains(text, "host:") || strings.Contains(text, "reply:") || strings.Contains(text, "sk-abcdefghijklmnopqrstuvwxyz") {
			t.Fatalf("attachment: %q", text)
		}
	}
	cmd = newTracesPublishCmd()
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"0b0b0b0b", "--json"})
	if e = cmd.Execute(); e != nil {
		t.Fatal(e)
	}
	un := newTracesUnpublishCmd()
	un.SetOut(&buf)
	un.SetArgs([]string{"abc", "--json"})
	if e = un.Execute(); e != nil {
		t.Fatal(e)
	}
	ls := newTracesPublicCmd()
	ls.SetOut(&buf)
	ls.SetArgs([]string{"ls", "--json"})
	if e = ls.Execute(); e != nil {
		t.Fatal(e)
	}
	if calls != 4 {
		t.Fatalf("requests=%d", calls)
	}
	// Two sessions form a bundle in argument order.
	cmd = newTracesPublishCmd()
	buf.Reset()
	cmd.SetOut(&buf)
	cmd.SetArgs([]string{"0b0b0b0b", "0a0a0a0a", "--dry-run", "--json"})
	if e = cmd.Execute(); e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(buf.String(), `"kind":"bundle"`) {
		t.Fatal(buf.String())
	}
	rows, e := store.ListSessionRows(-1, nil)
	if e != nil {
		t.Fatal(e)
	}
	for i := range rows {
		rows[i].TraceID = "shared-trace"
	}
	if _, e = store.WriteSessions(rows); e != nil {
		t.Fatal(e)
	}
	for i, r := range rows {
		bs, e := store.ListBlockRows(r.SessionID)
		if e != nil {
			t.Fatal(e)
		}
		for j := range bs {
			if i == 0 {
				bs[j].AgentID = "parent-agent"
			} else {
				bs[j].AgentID = "child-agent"
				bs[j].ParentAgentID = "parent-agent"
			}
		}
		if _, e = store.WriteBlocks(bs); e != nil {
			t.Fatal(e)
		}
	}
	for _, id := range []string{"shared-trace", rows[0].SessionID} {
		cmd = newTracesPublishCmd()
		buf.Reset()
		cmd.SetOut(&buf)
		cmd.SetArgs([]string{id, "--tree", "--dry-run", "--out", out, "--json"})
		if e = cmd.Execute(); e != nil {
			t.Fatal(e)
		}
		data, e = os.ReadFile(out)
		if e != nil {
			t.Fatal(e)
		}
		if e = json.Unmarshal(data, &snapshot); e != nil {
			t.Fatal(e)
		}
		if snapshot.Kind != "tree" || len(snapshot.Sessions) != 2 || snapshot.Sessions[1].Parent != "s1" {
			t.Fatalf("tree: %s", data)
		}
	}

}
func TestPublicTurnsOutcomes(t *testing.T) {
	exit := int64(4)
	turns := publicTurns([]trace.BlockRow{{Seq: 1, TurnUUID: "turn", Role: "assistant", BlockType: "tool_result", Text: "result", ExitCode: &exit, Resulted: true, OK: false, ToolName: "Bash"}})
	if len(turns) != 1 || !turns[0].Blocks[0].IsError || *turns[0].Blocks[0].ExitCode != 4 {
		t.Fatal(turns)
	}
}

func TestPublicConfigAuthor(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	t.Setenv("HEV_CONFIG", path)
	t.Setenv("HEV_API_KEY", "hk_abcdefghijklmnopqrstuv")
	t.Setenv("HEV_KIT_SERVICE", "")
	if e := os.WriteFile(path, []byte("[kit]\nauthor_name = 'Adam'\n"), 0600); e != nil {
		t.Fatal(e)
	}
	_, _, a, e := publicTraceConfig()
	if e != nil || a.Handle != "hev" {
		t.Fatalf("config identity: %+v %v", a, e)
	}
}

func TestPublicHostedDryRunOffline(t *testing.T) {
	store, sources, home := statsFixture(t)
	indexFixture(t, store, sources)
	t.Setenv("HEV_ARCHIVE_DIR", filepath.Join(home, "archive"))
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); http.Error(w, "network forbidden", 500) }))
	defer srv.Close()
	t.Setenv("HEVLAYER_ENDPOINT", srv.URL)
	t.Setenv("HEVLAYER_API_KEY", "test-hosted-key")
	t.Setenv("HEV_KIT_SERVICE", srv.URL)
	for _, id := range []string{"0b0b0b0b", "missing-local-session"} {
		cmd := newTracesPublishCmd()
		var buf bytes.Buffer
		cmd.SetOut(&buf)
		cmd.SetArgs([]string{id, "--dry-run", "--json"})
		err := cmd.Execute()
		if id == "0b0b0b0b" {
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(buf.String(), `"sessions":1`) {
				t.Fatal(buf.String())
			}
		} else if err == nil || !strings.Contains(err.Error(), "offline dry-run: no local trace") {
			t.Fatalf("offline error: %v", err)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("dry run made %d HTTP requests", calls.Load())
	}
}
