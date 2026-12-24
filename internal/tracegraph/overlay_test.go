package tracegraph

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func overlayFixture() (Result, Manifest) {
	r := Record{Namespace: "evidence", ID: "review-example", Kind: "evidence", SessionID: "implementation-session", TraceID: "implementation-trace", SourceNamespace: "archive", SourceRevision: "rev-a", Label: "Reviewed report"}
	ref := Ref{Namespace: r.Namespace, ID: r.ID, Revision: "graph-revision"}
	from := Ref{Namespace: "runs", ID: "run-example", Revision: "run-graph-revision"}
	result := Result{Paths: []Path{{Vertices: []Ref{from, ref}, Links: []CitedLink{{ID: "explicit-citation", From: from, To: ref, Kind: "cites", Provenance: []Ref{ref}}}}}, Documents: []Document{{Reference: ref, Record: r, Citations: r.Citations()}}, Notice: "Caller assertions"}
	r.SessionID, r.TraceID = "reviewer /?&session", "reviewer-trace"
	return result, Manifest{Version: 1, Records: []Record{r}}
}

func TestCitationOverlayPreservesGraphAndSource(t *testing.T) {
	result, overlay := overlayFixture()
	before, _ := json.Marshal(result)
	if err := result.AddSourceLinks(Origins{Dashboard: "https://dashboard.example.org"}); err != nil {
		t.Fatal(err)
	}
	if err := result.ApplyCitationOverlay(overlay, []string{"evidence"}, 20, Origins{Dashboard: "https://dashboard.example.org"}); err != nil {
		t.Fatal(err)
	}
	d := result.Documents[0]
	if len(d.SourceLinks) != 2 || d.SourceLinks[0].SessionID != "reviewer /?&session" || !strings.Contains(d.SourceLinks[0].URL, "reviewer%20%2F%3F%26session") || !strings.Contains(d.SourceLinks[0].Label, "navigation only") || !strings.Contains(d.SourceLinks[1].Label, "fallback") || !strings.Contains(d.NavigationNotice, "not independent proof") {
		t.Fatalf("bad navigation: %+v", d)
	}
	result.Documents[0].SourceLinks = nil
	result.Documents[0].NavigationNotice = ""
	after, _ := json.Marshal(result)
	if string(before) != string(after) {
		t.Fatalf("source/graph changed: %s", after)
	}
}

func TestCitationOverlayRejectsUntrustedInputAtomically(t *testing.T) {
	for _, name := range []string{"revision", "empty revision", "unknown identity", "unscoped", "duplicate", "missing identity", "links", "delete links", "delete records", "kind", "source namespace", "run identity", "board identity", "unsafe origin", "duplicate returned identity"} {
		t.Run(name, func(t *testing.T) {
			result, m := overlayFixture()
			members := []string{"evidence"}
			origins := Origins{}
			switch name {
			case "revision":
				m.Records[0].SourceRevision = "rev-b"
			case "empty revision":
				m.Records[0].SourceRevision = ""
			case "unknown identity":
				m.Records[0].ID = "missing"
			case "unscoped":
				members = []string{"runs"}
			case "duplicate":
				m.Records = append(m.Records, m.Records[0])
			case "missing identity":
				m.Records[0].Namespace = ""
			case "links":
				m.Links = []Link{{ID: "injected"}}
			case "delete links":
				m.DeleteLinks = []string{"injected"}
			case "delete records":
				m.DeleteRecords = []ID{{Namespace: "evidence", ID: "injected"}}
			case "kind":
				m.Records[0].Kind = "run"
			case "source namespace":
				m.Records[0].SourceNamespace = "elsewhere"
			case "run identity":
				m.Records[0].RunID = "injected"
			case "board identity":
				m.Records[0].BoardID = 7
			case "unsafe origin":
				origins.Dashboard = "javascript:alert(1)"
			case "duplicate returned identity":
				result.Documents = append(result.Documents, result.Documents[0])
			}
			before, _ := json.Marshal(result)
			if err := result.ApplyCitationOverlay(m, members, 20, origins); err == nil {
				t.Fatal("accepted invalid overlay")
			}
			after, _ := json.Marshal(result)
			if string(before) != string(after) {
				t.Fatal("partial overlay on error")
			}
		})
	}
	if _, err := ReadManifest(strings.NewReader(`{"version":1,"records":[],"paths":[]}`)); err == nil {
		t.Fatal("injected graph field accepted")
	}
	for _, raw := range []string{
		`{"version":1,"links":[{"id":"injected"}],"links":[]}`,
		`{"version":1,"Links":[{"id":"injected"}],"links":[]}`,
		`{"version":1,"records":[{"id":"first","ID":"replacement"}]}`,
	} {
		if _, err := ReadManifest(strings.NewReader(raw)); err == nil {
			t.Fatal("duplicate graph/identity key accepted")
		}
	}
}

func TestCitationOverlayOrderRunAndBoardIdentities(t *testing.T) {
	records := []Record{
		{Namespace: "orders", ID: "order-example", Kind: "order", SessionID: "first-session", RunID: "order-run", SourceNamespace: "archive", SourceRevision: "rev-a", Attempts: []Attempt{{Number: 1, SessionID: "first-session"}, {Number: 2, SessionID: "second-session"}}},
		{Namespace: "runs", ID: "run-example", Kind: "run", SessionID: "second-session", RunID: "run-example", SourceNamespace: "archive", SourceRevision: "rev-a"},
		{Namespace: "memories", ID: "board-example", Kind: "memory", SessionID: "citing-session", BoardID: 7, SourceNamespace: "archive", SourceRevision: "rev-a"},
	}
	var result Result
	for _, r := range records {
		result.Documents = append(result.Documents, Document{Reference: Ref{Namespace: r.Namespace, ID: r.ID, Revision: "graph-rev"}, Record: r, Citations: r.Citations()})
	}
	m := Manifest{Version: 1, Records: records}
	origins := Origins{Dashboard: "https://dashboard.example.org", Board: "https://board.example.org"}
	members := []string{"orders", "runs", "memories"}
	if err := result.ApplyCitationOverlay(m, members, 20, origins); err != nil {
		t.Fatal(err)
	}
	if len(result.Documents[0].SourceLinks) != 3 || result.Documents[0].SourceLinks[0].Label != "First attempt transcript" || result.Documents[2].SourceLinks[0].Label != "Citing session" || result.Documents[2].SourceLinks[1].URL != "https://board.example.org/t/7" {
		t.Fatal("order/board navigation changed")
	}
	for _, i := range []int{0, 1, 2} {
		bad := m
		bad.Records = append([]Record(nil), m.Records...)
		bad.Records[i].SessionID = "replacement"
		if err := result.ApplyCitationOverlay(bad, members, 20, origins); err == nil {
			t.Fatal("session identity replaced", i)
		}
	}
	bad := m
	bad.Records = append([]Record(nil), m.Records...)
	bad.Records[0].Attempts = []Attempt{{Number: 1, SessionID: "first-session"}}
	if err := result.ApplyCitationOverlay(bad, members, 20, origins); err == nil {
		t.Fatal("attempt removed")
	}
	if !reflect.DeepEqual(result.Documents[0].Record, records[0]) {
		t.Fatal("source record changed")
	}
}

func TestRefreshPreservesRunTraceProvenance(t *testing.T) {
	dir := t.TempDir()
	m := Manifest{Version: 1, Records: []Record{{Namespace: "runs", ID: "run-example", Kind: "run", SessionID: "session-example", TraceID: "original-trace", SourceNamespace: "archive", SourceRevision: "rev-a"}}}
	source := filepath.Join(dir, "sources.json")
	if err := os.WriteFile(source, []byte(`{"version":1,"sources":[{"namespace":"runs","id":"run-example","result_file":"result.json"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, trace := range []string{"", "original-trace", "replacement-trace"} {
		b, _ := json.Marshal(map[string]string{"session_id": "session-example", "head_sha": "rev-a", "trace_id": trace})
		if err := os.WriteFile(filepath.Join(dir, "result.json"), b, 0600); err != nil {
			t.Fatal(err)
		}
		got, err := Refresh(m, source, []string{"runs"}, 20)
		if trace == "replacement-trace" {
			if err == nil {
				t.Fatal("run trace identity replaced")
			}
			continue
		}
		if err != nil || got.Records[0].TraceID != "original-trace" {
			t.Fatalf("lost run provenance: %+v %v", got, err)
		}
	}
}
