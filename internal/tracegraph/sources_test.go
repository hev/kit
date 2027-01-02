package tracegraph

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestTranscriptOriginsAndEncoding(t *testing.T) {
	for _, origin := range []string{"javascript:alert(1)", "http://remote.example.org", "//example.org", "https://user:secret@example.org", "https://example.org/path", "https://example.org?", "https://example.org#", "https://example.org:0", "https://example.org:99999", "https://example.org\\evil"} {
		if (Origins{Dashboard: origin}).Validate() == nil {
			t.Errorf("accepted unsafe origin %q", origin)
		}
	}
	for _, origin := range []string{"", "https://dashboard.example.org/", "http://127.0.0.1:8080", "http://[::1]:8080"} {
		if err := (Origins{Dashboard: origin, Board: origin}).Validate(); err != nil {
			t.Error(err)
		}
	}
	r := Result{Documents: []Document{{Record: Record{SessionID: "session /?&+#é", TraceID: "never-use-this-trace", SourceNamespace: "archive"}}}}
	if err := r.AddSourceLinks(Origins{Dashboard: "https://dashboard.example.org/"}); err != nil {
		t.Fatal(err)
	}
	s := r.Documents[0].SourceLinks[0]
	if s.URL != "https://dashboard.example.org/?session=session%20%2F%3F%26%2B%23%C3%A9&view=dashboard#transcript" || s.SessionID != "session /?&+#é" || strings.Contains(s.URL, "never-use") {
		t.Fatalf("wrong transcript identity/encoding: %+v", s)
	}
	if err := r.AddSourceLinks(Origins{}); err != nil {
		t.Fatal(err)
	}
	s = r.Documents[0].SourceLinks[0]
	if s.URL != "" || !reflect.DeepEqual(s.Argv, []string{"hev", "traces", "show", "session /?&+#é", "--namespace", "archive"}) {
		t.Fatalf("unsafe absent-origin fallback: %+v", s)
	}
}

func TestBoardAndOrderSourceLabels(t *testing.T) {
	r := Result{Documents: []Document{
		{Record: Record{SessionID: "citing-session", SourceNamespace: "archive", BoardID: 7}},
		{Record: Record{Kind: "order", SessionID: "first-session", SourceNamespace: "archive", Attempts: []Attempt{
			{Number: 1, SessionID: "first-session", SourceRevision: "rev-a"},
			{Number: 2, SessionID: "second-session", SourceRevision: "rev-b"},
		}}},
	}}
	if err := r.AddSourceLinks(Origins{Dashboard: "https://dashboard.example.org", Board: "https://board.example.org"}); err != nil {
		t.Fatal(err)
	}
	b := r.Documents[0].SourceLinks
	if len(b) != 2 || b[0].Label != "Citing session" || b[1].Kind != "board_thread" || b[1].URL != "https://board.example.org/t/7" || b[1].SessionID != "" {
		t.Fatalf("board and citing session conflated: %+v", b)
	}
	a := r.Documents[1].SourceLinks
	if len(a) != 3 || a[0].Label != "First attempt transcript" || a[1].Label != "Attempt 1 transcript" || a[2].SessionID != "second-session" || !strings.Contains(a[2].URL, "session=second-session&") || a[2].SourceRevision != "rev-b" {
		t.Fatalf("missing attempt citations: %+v", a)
	}
}

func TestRefreshSessionIdentityAndValidatorRevision(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, value any) string {
		t.Helper()
		b, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, b, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	result := func(session, revision string) map[string]any {
		return map[string]any{"session_id": session, "head_sha": revision, "trace_id": "dispatch-trace", "error": "PRIVATE unprojected text"}
	}
	write("history.json", map[string]any{"attempts": []any{
		map[string]any{"number": 1, "result": result("first-session", "rev-a")},
		map[string]any{"number": 2},
	}, "revisions": []any{map[string]any{"order": "PRIVATE order text"}}})
	write("latest.json", result("second-session", "rev-b"))
	write("validator.json", result("validator-session", "rev-b"))
	sourceFile := write("sources.json", map[string]any{"version": 1, "sources": []any{
		map[string]any{"namespace": "orders", "id": "order-example", "history_file": "history.json", "result_file": "latest.json"},
		map[string]any{"namespace": "evidence", "id": "validation-example", "result_file": "validator.json"},
		map[string]any{"namespace": "runs", "id": "run-example", "result_file": "latest.json"},
	}})
	m := Manifest{Version: 1, Records: []Record{
		{Namespace: "orders", ID: "order-example", Kind: "order", SessionID: "first-session", SourceNamespace: "archive"},
		{Namespace: "evidence", ID: "validation-example", Kind: "evidence", SessionID: "implementer-session", SourceNamespace: "archive", SourceRevision: "rev-b"},
		{Namespace: "runs", ID: "run-example", Kind: "run", SessionID: "second-session", SourceNamespace: "archive", SourceRevision: "rev-b"},
		{Namespace: "memories", ID: "board-7", Kind: "memory", SessionID: "citing-session", SourceNamespace: "archive", BoardID: 7},
		{Namespace: "traces", ID: "first-session", Kind: "session", SessionID: "first-session", SourceNamespace: "archive", TraceID: "original-trace"},
	}}
	members := []string{"orders", "evidence", "runs", "memories", "traces"}
	before, _ := json.Marshal(m)
	got, err := Refresh(m, sourceFile, members, 20)
	if err != nil {
		t.Fatal(err)
	}
	if got.Records[0].SessionID != "first-session" || len(got.Records[0].Attempts) != 2 || got.Records[0].Attempts[1].SessionID != "second-session" || got.Records[1].SessionID != "validator-session" || got.Records[1].TraceID != "dispatch-trace" || got.Records[2].SessionID != "second-session" || !reflect.DeepEqual(got.Records[3:], m.Records[3:]) {
		t.Fatalf("lost source identity: %+v", got.Records)
	}
	after, _ := json.Marshal(m)
	if string(before) != string(after) {
		t.Fatal("refresh mutated input")
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), "PRIVATE") {
		t.Fatal("unreviewed fields leaked")
	}
	again, err := Refresh(got, sourceFile, members, 20)
	if err != nil || !reflect.DeepEqual(got, again) {
		t.Fatal("refresh not reproducible", err)
	}
	got.Records[0].Attempts[1].SessionID = "original-later-session"
	if _, err := Refresh(got, sourceFile, members, 20); err == nil {
		t.Fatal("earlier refresh attempt identity was replaced")
	}
	for _, bad := range []map[string]any{result("validator-session", "wrong-revision"), result("validator-session", ""), result("", "rev-b"), {"trace_id": "not-a-session", "head_sha": "rev-b"}} {
		write("validator.json", bad)
		if _, err := Refresh(m, sourceFile, members, 20); err == nil {
			t.Fatal("invalid validator identity/revision accepted")
		}
	}
	write("validator.json", result("validator-session", "rev-b"))
	write("latest.json", result("rewritten-session", "rev-b"))
	if _, err := Refresh(m, sourceFile, members, 20); err == nil {
		t.Fatal("run session was silently replaced")
	}
	write("latest.json", result("second-session", "rev-b"))
	m.Records[0].SessionID = "wrong-first-session"
	if _, err := Refresh(m, sourceFile, members, 20); err == nil {
		t.Fatal("order first session was silently replaced")
	}
}

func TestRefreshRejectsUnscopedOrUnboundedSources(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sources.json")
	for _, body := range []string{
		`{"version":2,"sources":[]}`,
		`{"version":1,"sources":[],"secret":"unreviewed"}`,
		`{"version":1,"sources":[{"namespace":"outside","id":"other","result_file":"missing.json"}]}`,
		`{"version":1,"sources":[{"namespace":"traces","id":"session-example","result_file":"missing.json","transcript":"raw"}]}`,
		`{"version":1,"sources":[]} {}`,
		strings.Repeat(" ", MaxManifestBytes+1),
	} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Refresh(sample(), path, []string{"traces", "evidence"}, 20); err == nil {
			t.Fatal("invalid source map accepted")
		}
	}
	for _, attempts := range [][]Attempt{
		{{Number: 2, SessionID: "first-session"}},
		{{Number: 1, SessionID: "first-session"}, {Number: 3, SessionID: "later-session"}},
		{{Number: 1, SessionID: "wrong-first-session"}},
		{{Number: 1, SessionID: "first-session"}, {Number: 2, SessionID: ""}},
		make([]Attempt, 101),
	} {
		m := Manifest{Version: 1, Records: []Record{{Namespace: "orders", ID: "order-example", Kind: "order", SessionID: "first-session", SourceNamespace: "archive", Attempts: attempts}}}
		if err := m.Validate([]string{"orders"}, 20); err == nil {
			t.Fatal("invalid attempt provenance accepted")
		}
	}
}
