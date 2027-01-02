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

func TestTracesGraphRefreshRejectsAttemptProvenanceReplacement(t *testing.T) {
	for _, withResult := range []bool{false, true} {
		for _, field := range []string{"trace_id", "head_sha"} {
			mode := "history_only"
			if withResult {
				mode = "history_and_result"
			}
			t.Run(mode+"/"+field, func(t *testing.T) {
				dir := t.TempDir()
				result := map[string]string{"session_id": "session-one", "trace_id": "trace-original", "head_sha": "rev-original"}
				result[field] = "replacement"
				source := map[string]string{"namespace": "orders", "id": "order-example", "history_file": "history.json"}
				if withResult {
					source["result_file"] = "result.json"
				}
				manifest := `{"version":1,"records":[{"namespace":"orders","id":"order-example","kind":"order","session_id":"session-one","source_namespace":"archive","attempts":[{"number":1,"session_id":"session-one","trace_id":"trace-original","source_revision":"rev-original"}]}]}`
				for name, value := range map[string]any{
					"manifest.json": json.RawMessage(manifest),
					"history.json":  map[string]any{"attempts": []any{map[string]any{"number": 1, "result": result}}},
					"result.json":   result,
					"sources.json":  map[string]any{"version": 1, "sources": []any{source}},
				} {
					b, err := json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, name), b, 0600); err != nil {
						t.Fatal(err)
					}
				}
				c := newTracesGraphCmd()
				c.SilenceErrors, c.SilenceUsage = true, true
				out := new(bytes.Buffer)
				c.SetOut(out)
				c.SetErr(new(bytes.Buffer))
				c.SetArgs([]string{"refresh", "--manifest", filepath.Join(dir, "manifest.json"), "--sources", filepath.Join(dir, "sources.json"), "--members", "orders"})
				if err := c.Execute(); err == nil || out.Len() != 0 {
					t.Fatalf("conflicting attempt emitted a manifest: %s; error: %v", out, err)
				}
			})
		}
	}
}

func TestTracesGraphRefreshSourceJSONKeys(t *testing.T) {
	const result = `{"session_id":"session-one","trace_id":"trace-original","head_sha":"rev-original"}`
	const source = `{"namespace":"orders","id":"order-example","history_file":"history.json","result_file":"result.json"}`
	for _, tc := range []struct {
		name, file, body string
		deny             bool
	}{
		{"mapping_root", "sources.json", `{"version":2,"version":1,"sources":[` + source + `]}`, true},
		{"mapping_case", "sources.json", `{"VERSION":2,"version":1,"sources":[` + source + `]}`, true},
		{"mapping_nested", "sources.json", `{"version":1,"sources":[{"namespace":"wrong","namespace":"orders","id":"order-example","history_file":"history.json","result_file":"result.json"}]}`, true},
		{"mapping_nested_case", "sources.json", `{"version":1,"sources":[{"namespace":"orders","ID":"wrong","id":"order-example","history_file":"history.json","result_file":"result.json"}]}`, true},
		{"history_root", "history.json", `{"attempts":[],"attempts":[{"number":1,"result":` + result + `}]}`, true},
		{"history_root_case", "history.json", `{"ATTEMPTS":[],"attempts":[{"number":1,"result":` + result + `}]}`, true},
		{"history_nested", "history.json", `{"attempts":[{"number":1,"result":{"session_id":"session-one","trace_id":"trace-other","trace_id":""}}]}`, true},
		{"history_nested_case", "history.json", `{"attempts":[{"number":1,"result":{"session_id":"session-one","TRACE_ID":"trace-other","trace_id":""}}]}`, true},
		{"history_unknown_nested", "history.json", `{"extra":[{"key":1,"KEY":2}],"attempts":[{"number":1,"result":` + result + `}]}`, true},
		{"result_root", "result.json", `{"session_id":"session-one","head_sha":"rev-original","trace_id":"trace-other","trace_id":""}`, true},
		{"result_case", "result.json", `{"session_id":"session-one","head_sha":"rev-original","TRACE_ID":"trace-other","trace_id":""}`, true},
		{"result_unknown_nested", "result.json", `{"session_id":"session-one","extra":[{"key":1,"KEY":2}]}`, true},
		{"unique_unknown_history", "history.json", `{"extra":[{"key":1},{"key":2}],"attempts":[{"number":1,"ignored":true,"result":{"session_id":"session-one","extra":{"key":1}}}]}`, false},
		{"unique_unknown_result", "result.json", `{"session_id":"session-one","extra":[{"key":1},{"key":2}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			files := map[string]string{
				"manifest.json": `{"version":1,"records":[{"namespace":"orders","id":"order-example","kind":"order","session_id":"session-one","source_namespace":"archive","attempts":[{"number":1,"session_id":"session-one","trace_id":"trace-original","source_revision":"rev-original"}]}]}`,
				"sources.json":  `{"version":1,"sources":[` + source + `]}`,
				"history.json":  `{"attempts":[{"number":1,"result":` + result + `}]}`,
				"result.json":   result,
			}
			files[tc.file] = tc.body
			for name, body := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			c := newTracesGraphCmd()
			c.SilenceErrors, c.SilenceUsage = true, true
			out := new(bytes.Buffer)
			c.SetOut(out)
			c.SetErr(new(bytes.Buffer))
			c.SetArgs([]string{"refresh", "--manifest", filepath.Join(dir, "manifest.json"), "--sources", filepath.Join(dir, "sources.json"), "--members", "orders"})
			err := c.Execute()
			if tc.deny {
				if err == nil || out.Len() != 0 {
					t.Fatalf("ambiguous JSON emitted a manifest: err=%v, stdout=%s", err, out)
				}
				return
			}
			var got tracegraph.Manifest
			if err != nil || json.Unmarshal(out.Bytes(), &got) != nil || len(got.Records) != 1 {
				t.Fatalf("unique unknown fields rejected: err=%v, stdout=%s", err, out)
			}
			want := tracegraph.Attempt{Number: 1, SessionID: "session-one", TraceID: "trace-original", SourceRevision: "rev-original"}
			if len(got.Records[0].Attempts) != 1 || got.Records[0].Attempts[0] != want || strings.Contains(out.String(), "extra") {
				t.Fatalf("unexpected projected metadata: %s", out)
			}
		})
	}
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

func TestTracesGraphCitationOverlayCLI(t *testing.T) {
	dir := t.TempDir()
	rec := tracegraph.Record{Namespace: "evidence", ID: "review-example", Kind: "evidence", SessionID: "implementation-session", SourceNamespace: "archive", SourceRevision: "rev-a"}
	ref := tracegraph.Ref{Namespace: rec.Namespace, ID: rec.ID, Revision: "graph-revision"}
	path := tracegraph.Path{Vertices: []tracegraph.Ref{ref}}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v2/namespaces/anchor/graphs/named/expand":
			json.NewEncoder(w).Encode(map[string]any{"paths": []tracegraph.Path{path}, "source_links": []any{"injected"}, "notice": "injected proof"})
		case "/v2/namespaces/evidence/documents/review-example":
			if r.Method != "GET" {
				t.Error("unexpected write", r.Method)
			}
			json.NewEncoder(w).Encode(map[string]any{"attributes": rec})
		case "/v2/namespaces/anchor/graphs/named/references":
			json.NewEncoder(w).Encode(ref)
		default:
			t.Error("unexpected request", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	write := func(name, body string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	raw, _ := json.Marshal(tracegraph.Manifest{Version: 1, Records: []tracegraph.Record{rec}})
	scope := write("scope.json", string(raw))
	sources := write("sources.json", `{"version":1,"sources":[{"namespace":"evidence","id":"review-example","result_file":"result.json"}]}`)
	write("result.json", `{"session_id":"reviewer-session","trace_id":"reviewer-trace","head_sha":"rev-a","private":"never export"}`)
	refresh := newTracesGraphCmd()
	out := new(bytes.Buffer)
	refresh.SetOut(out)
	refresh.SetArgs([]string{"refresh", "--manifest", scope, "--sources", sources, "--members", "evidence"})
	if err := refresh.Execute(); err != nil {
		t.Fatal(err)
	}
	overlay := write("overlay.json", out.String())
	run := func(extra ...string) (string, error) {
		t.Helper()
		c := newTracesGraphCmd()
		c.SilenceErrors, c.SilenceUsage = true, true
		out := new(bytes.Buffer)
		c.SetOut(out)
		c.SetErr(new(bytes.Buffer))
		args := []string{"related", "session-example", "--endpoint", server.URL, "--workspace", "anchor", "--graph", "named"}
		c.SetArgs(append(args, extra...))
		err := c.Execute()
		return out.String(), err
	}
	for _, format := range []string{"json", "detail", "concise"} {
		args := []string{"--citation-overlay", overlay, "--overlay-members", "evidence", "--dashboard-origin", "https://dashboard.example.org"}
		if format != "concise" {
			args = append(args, "--"+format)
		}
		body, err := run(args...)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"reviewer-session", "Historical source fallback", "navigation only", "not independent proof"} {
			if !strings.Contains(body, want) {
				t.Fatalf("%s missing %q: %s", format, want, body)
			}
		}
		if strings.Contains(body, "injected") || strings.Contains(body, "never export") {
			t.Fatal("untrusted fields escaped")
		}
		if format == "json" {
			var result tracegraph.Result
			if err := json.Unmarshal([]byte(body), &result); err != nil {
				t.Fatal(err)
			}
			d := result.Documents[0]
			if d.Record.SessionID != "implementation-session" || d.Citations[0][3] != "implementation-session" || result.Paths[0].Vertices[0] != ref {
				t.Fatal("immutable source changed", body)
			}
		}
	}
	body, err := run("--citation-overlay", overlay, "--overlay-members", "evidence", "--json")
	if err != nil || strings.Contains(body, `"url"`) {
		t.Fatal("absent origin fallback unsafe", body, err)
	}
	body, err = run()
	if err != nil || !strings.Contains(body, "Reviewer proof unavailable") {
		t.Fatal("unlabeled historical fallback", body, err)
	}
	for _, bad := range []string{
		strings.ReplaceAll(out.String(), "rev-a", "rev-b"),
		strings.ReplaceAll(out.String(), "review-example", "missing-document"),
		`{"version":1,"records":[],"paths":[]}`,
		strings.ReplaceAll(out.String(), `"version": 1`, `"version": 1, "links": [{"id":"injected"}]`),
	} {
		write("overlay.json", bad)
		body, err := run("--citation-overlay", overlay, "--overlay-members", "evidence", "--json")
		if err == nil || body != "" {
			t.Fatal("invalid overlay emitted output", body, err)
		}
	}
	write("overlay.json", out.String())
	before := requests
	for _, args := range [][]string{
		{"--overlay-members", "evidence"},
		{"--citation-overlay", overlay, "--overlay-members", "outside"},
		{"--citation-overlay", overlay, "--overlay-members", "evidence", "--dashboard-origin", "https://user:secret@example.org"},
	} {
		body, err := run(args...)
		if err == nil || body != "" || requests != before {
			t.Fatal("unsafe input reached network", body, err)
		}
	}
}

func TestTracesGraphRefreshJSONFoldingNumbers(t *testing.T) {
	const result = `{"session_id":"session-one"}`
	const source = `{"namespace":"orders","id":"order-example","history_file":"history.json","result_file":"result.json"}`
	const manifest = `{"version":1,"records":[{"namespace":"orders","id":"order-example","kind":"order","session_id":"session-one","source_namespace":"archive","attempts":[{"number":1,"session_id":"session-one","trace_id":"trace-original","source_revision":"rev-original"}]}]}`
	type testCase struct {
		name, file, body string
		deny             bool
	}
	cases := []testCase{
		{"history_large_unknown", "history.json", `{"extra":1e400,"attempts":[{"number":1,"result":` + result + `}]}`, false},
		{"result_large_unknown", "result.json", `{"extra":1e400,"session_id":"session-one"}`, false},
		{"history_dotted_i_distinct", "history.json", `{"İ":1,"i":2,"attempts":[{"number":1,"result":` + result + `}]}`, false},
		{"result_dotted_i_distinct", "result.json", `{"İ":1,"i":2,"session_id":"session-one"}`, false},
		{"mapping_typed_overflow", "sources.json", `{"version":1e400,"sources":[` + source + `]}`, true},
		{"manifest_typed_overflow", "manifest.json", strings.Replace(manifest, `"version":1`, `"version":1e400`, 1), true},
		{"history_typed_overflow", "history.json", `{"attempts":[{"number":1e400,"result":` + result + `}]}`, true},
		{"result_typed_overflow", "result.json", `{"session_id":1e400}`, true},
	}
	for _, spelling := range []struct{ name, longS, kelvin string }{
		{"literal", "ſ", "K"}, {"escaped", `\u017f`, `\u212a`},
	} {
		cases = append(cases,
			testCase{"mapping_long_s_" + spelling.name, "sources.json", `{"ver` + spelling.longS + `ion":2,"version":1,"sources":[` + source + `]}`, true},
			testCase{"manifest_long_s_" + spelling.name, "manifest.json", strings.Replace(manifest, `"version":1`, `"ver`+spelling.longS+`ion":2,"version":1`, 1), true},
			testCase{"manifest_kelvin_" + spelling.name, "manifest.json", strings.Replace(manifest, `"kind":"order"`, `"`+spelling.kelvin+`ind":"run","kind":"order"`, 1), true},
			testCase{"history_long_s_" + spelling.name, "history.json", `{"attempts":[{"number":1,"result":{"` + spelling.longS + `ession_id":"other","session_id":"session-one"}}]}`, true},
			testCase{"result_long_s_" + spelling.name, "result.json", `{"` + spelling.longS + `ession_id":"other","session_id":"session-one"}`, true},
			testCase{"history_kelvin_" + spelling.name, "history.json", `{"extra":[{"` + spelling.kelvin + `":1,"k":2}],"attempts":[{"number":1,"result":` + result + `}]}`, true},
			testCase{"result_kelvin_" + spelling.name, "result.json", `{"extra":[{"` + spelling.kelvin + `":1,"k":2}],"session_id":"session-one"}`, true},
		)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			files := map[string]string{
				"manifest.json": manifest,
				"sources.json":  `{"version":1,"sources":[` + source + `]}`,
				"history.json":  `{"attempts":[{"number":1,"result":` + result + `}]}`,
				"result.json":   result,
			}
			files[tc.file] = tc.body
			for name, body := range files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			c := newTracesGraphCmd()
			c.SilenceErrors, c.SilenceUsage = true, true
			out := new(bytes.Buffer)
			c.SetOut(out)
			c.SetErr(new(bytes.Buffer))
			c.SetArgs([]string{"refresh", "--manifest", filepath.Join(dir, "manifest.json"), "--sources", filepath.Join(dir, "sources.json"), "--members", "orders"})
			err := c.Execute()
			if tc.deny {
				if err == nil || out.Len() != 0 {
					t.Fatalf("invalid JSON emitted manifest: err=%v, stdout=%s", err, out)
				}
				return
			}
			var got tracegraph.Manifest
			if err != nil || json.Unmarshal(out.Bytes(), &got) != nil || len(got.Records) != 1 {
				t.Fatalf("unique fields rejected: err=%v, stdout=%s", err, out)
			}
			want := tracegraph.Attempt{Number: 1, SessionID: "session-one", TraceID: "trace-original", SourceRevision: "rev-original"}
			if len(got.Records[0].Attempts) != 1 || got.Records[0].Attempts[0] != want || strings.Contains(out.String(), "extra") || strings.Contains(out.String(), "1e400") || strings.Contains(out.String(), "İ") {
				t.Fatalf("unexpected projected metadata: %s", out)
			}
		})
	}
}
