package main

import (
	"bytes"
	"encoding/json"
	"github.com/hev/kit/internal/tracegraph"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTracesGraphCLI(t *testing.T) {
	t.Run("explicit configuration", func(t *testing.T) {
		c := newTracesGraphCmd()
		c.SilenceErrors = true
		c.SilenceUsage = true
		c.SetOut(new(bytes.Buffer))
		c.SetErr(new(bytes.Buffer))
		c.SetArgs([]string{"related", "synthetic-session"})
		if err := c.Execute(); err == nil || !strings.Contains(err.Error(), "endpoint") {
			t.Fatal(err)
		}
	})
	t.Run("actual JSON export", func(t *testing.T) {
		requests := 0
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			if r.URL.Path != "/v2/namespaces/anchor/graphs/named/expand" {
				t.Error(r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"paths":[]}`))
		}))
		defer s.Close()
		c := newTracesGraphCmd()
		out := new(bytes.Buffer)
		c.SetOut(out)
		c.SetArgs([]string{"related", "synthetic-session", "--endpoint", s.URL, "--workspace", "anchor", "--graph", "named", "--json"})
		if err := c.Execute(); err != nil {
			t.Fatal(err)
		}
		var result struct {
			Paths  []any  `json:"paths"`
			Notice string `json:"notice"`
		}
		if err := json.Unmarshal(out.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if requests != 1 || len(result.Paths) != 0 || !strings.Contains(result.Notice, "missing proof") {
			t.Fatal(out.String())
		}
	})
}

func TestTracesGraphSourcesAndRefreshCLI(t *testing.T) {
	t.Run("origin rejected before network", func(t *testing.T) {
		requests := 0
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++ }))
		defer s.Close()
		c := newTracesGraphCmd()
		c.SilenceErrors, c.SilenceUsage = true, true
		c.SetOut(new(bytes.Buffer))
		c.SetErr(new(bytes.Buffer))
		c.SetArgs([]string{"related", "session-example", "--endpoint", s.URL, "--workspace", "anchor", "--graph", "named", "--dashboard-origin", "https://example.org/untrusted/path"})
		if err := c.Execute(); err == nil || requests != 0 {
			t.Fatal("unsafe origin reached network", err, requests)
		}
	})
	t.Run("local refresh needs no endpoint and emits nothing on mismatch", func(t *testing.T) {
		dir := t.TempDir()
		manifest := `{"version":1,"records":[{"namespace":"evidence","id":"evidence-example","kind":"evidence","session_id":"original-session","source_namespace":"archive","source_revision":"rev-a"}]}`
		for name, body := range map[string]string{
			"manifest.json": manifest,
			"sources.json":  `{"version":1,"sources":[{"namespace":"evidence","id":"evidence-example","result_file":"result.json"}]}`,
			"result.json":   `{"session_id":"validator-session","trace_id":"dispatch-trace","head_sha":"rev-a"}`,
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
		}
		run := func() (string, error) {
			c := newTracesGraphCmd()
			c.SilenceErrors, c.SilenceUsage = true, true
			out := new(bytes.Buffer)
			c.SetOut(out)
			c.SetErr(new(bytes.Buffer))
			c.SetArgs([]string{"refresh", "--manifest", filepath.Join(dir, "manifest.json"), "--sources", filepath.Join(dir, "sources.json"), "--members", "evidence"})
			err := c.Execute()
			return out.String(), err
		}
		out, err := run()
		var got tracegraph.Manifest
		if err != nil || json.Unmarshal([]byte(out), &got) != nil || len(got.Records) != 1 || got.Records[0].SessionID != "validator-session" {
			t.Fatal(out, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "result.json"), []byte(`{"session_id":"validator-session","head_sha":"wrong-revision"}`), 0600); err != nil {
			t.Fatal(err)
		}
		out, err = run()
		if err == nil || out != "" {
			t.Fatal("wrong revision emitted a manifest", out, err)
		}
		unchanged, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
		if err != nil || string(unchanged) != manifest {
			t.Fatal("input changed", err)
		}
	})
}

func TestTracesGraphLabeledSourceDisplay(t *testing.T) {
	r := tracegraph.Result{Documents: []tracegraph.Document{{Reference: tracegraph.Ref{Namespace: "memories", ID: "board-7"}, Record: tracegraph.Record{SessionID: "citing-session", BoardID: 7, SourceNamespace: "archive"}}}}
	if err := r.AddSourceLinks(tracegraph.Origins{Dashboard: "https://dashboard.example.org", Board: "https://board.example.org"}); err != nil {
		t.Fatal(err)
	}
	for _, detail := range []bool{false, true} {
		var out bytes.Buffer
		printGraphRelated(&out, r, detail)
		for _, want := range []string{"Citing session", "Board thread", "https://board.example.org/t/7", "?session=citing-session&view=dashboard#transcript"} {
			if !strings.Contains(out.String(), want) {
				t.Fatalf("missing %q in %s", want, out.String())
			}
		}
	}
}

func TestTracesGraphReadablePaths(t *testing.T) {
	from := tracegraph.Ref{Namespace: "traces", ID: "session-example", Revision: "sha256:1234567890"}
	to := tracegraph.Ref{Namespace: "evidence", ID: "evidence-example", Revision: "sha256:abcdef1234"}
	doc := tracegraph.Record{Namespace: "evidence", ID: to.ID, Kind: "evidence", SessionID: from.ID, SourceNamespace: "archive", Label: "Reviewed validation report"}
	result := tracegraph.Result{Notice: "Bounded assertions", Paths: []tracegraph.Path{{Vertices: []tracegraph.Ref{from, to}, Links: []tracegraph.CitedLink{{ID: "assertion-example", From: from, To: to, Kind: "cites", Provenance: []tracegraph.Ref{to}}}}}, Documents: []tracegraph.Document{{Reference: to, Record: doc, Citations: doc.Citations()}}}
	var concise, detail bytes.Buffer
	printGraphRelated(&concise, result, false)
	printGraphRelated(&detail, result, true)
	if !strings.Contains(concise.String(), "Reviewed validation report") || !strings.Contains(concise.String(), "@abcdef12") || strings.Contains(concise.String(), "provenance:") {
		t.Fatal(concise.String())
	}
	if !strings.Contains(detail.String(), "provenance: evidence/evidence-example @ sha256:abcdef1234") || !strings.Contains(detail.String(), `["hev","traces","show","session-example","--namespace","archive"]`) {
		t.Fatal(detail.String())
	}
}
