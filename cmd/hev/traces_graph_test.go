package main

import (
	"bytes"
	"encoding/json"
	"github.com/hev/kit/internal/tracegraph"
	"net/http"
	"net/http/httptest"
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
