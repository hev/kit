package tracegraph

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestReadLocalJSONKeysAndDepth(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		deny       bool
	}{
		{"duplicate", `{"trace_id":"other","trace_id":""}`, true},
		{"case_variant", `{"trace_id":"other","TRACE_ID":""}`, true},
		{"nested_array", `{"extra":[{"nested":{"key":1,"KEY":2}}]}`, true},
		{"unique_unknown", `{"extra":[{"nested":{"key":1}},{"key":2}]}`, false},
		{"depth_boundary", strings.Repeat(`{"extra":`, 32) + `0` + strings.Repeat(`}`, 32), false},
		{"depth_exceeded", strings.Repeat(`{"extra":`, 33) + `0` + strings.Repeat(`}`, 33), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "source.json")
			if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			var got sourceResult
			err := readLocalJSON(path, &got, false)
			if (err != nil) != tc.deny {
				t.Fatalf("deny=%v, got error: %v", tc.deny, err)
			}
		})
	}
}

// Use omitted fields to exercise sparse archived results, not only empty strings.
type refreshTestResult struct {
	SessionID string `json:"session_id"`
	TraceID   string `json:"trace_id,omitempty"`
	Head      string `json:"head_sha,omitempty"`
}

func writeRefreshJSON(t *testing.T, dir, name string, value any) string {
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

func TestRefreshOrderAttemptProvenance(t *testing.T) {
	original := Attempt{Number: 1, SessionID: "session-one", TraceID: "trace-original", SourceRevision: "rev-original"}
	for _, withResult := range []bool{false, true} {
		mode := "history_only"
		if withResult {
			mode = "history_and_result"
		}
		for _, tc := range []struct {
			name     string
			existing Attempt
			results  []refreshTestResult
			want     []Attempt
		}{
			{"omitted", original, []refreshTestResult{{SessionID: original.SessionID}}, []Attempt{original}},
			{"trace_omitted", original, []refreshTestResult{{SessionID: original.SessionID, Head: original.SourceRevision}}, []Attempt{original}},
			{"revision_omitted", original, []refreshTestResult{{SessionID: original.SessionID, TraceID: original.TraceID}}, []Attempt{original}},
			{"matching", original, []refreshTestResult{{SessionID: original.SessionID, TraceID: original.TraceID, Head: original.SourceRevision}}, []Attempt{original}},
			{"trace_replaced", original, []refreshTestResult{{SessionID: original.SessionID, TraceID: "trace-other", Head: original.SourceRevision}}, nil},
			{"revision_replaced", original, []refreshTestResult{{SessionID: original.SessionID, TraceID: original.TraceID, Head: "rev-other"}}, nil},
			{"both_replaced", original, []refreshTestResult{{SessionID: original.SessionID, TraceID: "trace-other", Head: "rev-other"}}, nil},
			{"session_replaced", original, []refreshTestResult{{SessionID: "session-other"}}, nil},
			{"fill_empty", Attempt{Number: 1, SessionID: original.SessionID}, []refreshTestResult{{SessionID: original.SessionID, TraceID: original.TraceID, Head: original.SourceRevision}}, []Attempt{original}},
			{"append", original, []refreshTestResult{{SessionID: original.SessionID}, {SessionID: "session-two", TraceID: "trace-two", Head: "rev-two"}}, []Attempt{original, {Number: 2, SessionID: "session-two", TraceID: "trace-two", SourceRevision: "rev-two"}}},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				m := Manifest{Version: 1, Records: []Record{{Namespace: "orders", ID: "order-example", Kind: "order", SessionID: original.SessionID, SourceNamespace: "archive", Attempts: []Attempt{tc.existing}}}}
				before, _ := json.Marshal(m)
				attempts := make([]any, len(tc.results))
				for i, result := range tc.results {
					attempts[i] = map[string]any{"number": i + 1, "result": result}
				}
				writeRefreshJSON(t, dir, "history.json", map[string]any{"attempts": attempts})
				src := refreshSource{Namespace: "orders", ID: "order-example", HistoryFile: "history.json"}
				if withResult {
					src.ResultFile = "result.json"
					writeRefreshJSON(t, dir, "result.json", tc.results[len(tc.results)-1])
				}
				source := writeRefreshJSON(t, dir, "sources.json", map[string]any{"version": 1, "sources": []refreshSource{src}})
				got, err := Refresh(m, source, []string{"orders"}, 20)
				after, _ := json.Marshal(m)
				if string(before) != string(after) {
					t.Fatal("refresh mutated input")
				}
				if tc.want == nil {
					if err == nil || !reflect.DeepEqual(got, Manifest{}) {
						t.Fatalf("conflict returned manifest: %+v; error: %v", got, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got.Records[0].Attempts, tc.want) {
					t.Fatalf("attempt provenance: got %+v; want %+v", got.Records[0].Attempts, tc.want)
				}
			})
		}
	}
}

func TestRefreshOrderHistoryResultProvenance(t *testing.T) {
	for _, tc := range []struct {
		name   string
		latest refreshTestResult
		deny   bool
	}{
		{"omitted_preserves_history", refreshTestResult{SessionID: "session-one"}, false},
		{"matching", refreshTestResult{SessionID: "session-one", TraceID: "trace-one", Head: "rev-one"}, false},
		{"trace_conflict", refreshTestResult{SessionID: "session-one", TraceID: "trace-other"}, true},
		{"revision_conflict", refreshTestResult{SessionID: "session-one", Head: "rev-other"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			m := Manifest{Version: 1, Records: []Record{{Namespace: "orders", ID: "order-example", Kind: "order", SessionID: "session-one", SourceNamespace: "archive"}}}
			writeRefreshJSON(t, dir, "history.json", map[string]any{"attempts": []any{map[string]any{"number": 1, "result": refreshTestResult{SessionID: "session-one", TraceID: "trace-one", Head: "rev-one"}}}})
			writeRefreshJSON(t, dir, "result.json", tc.latest)
			source := writeRefreshJSON(t, dir, "sources.json", map[string]any{"version": 1, "sources": []refreshSource{{Namespace: "orders", ID: "order-example", HistoryFile: "history.json", ResultFile: "result.json"}}})
			got, err := Refresh(m, source, []string{"orders"}, 20)
			if tc.deny {
				if err == nil || !reflect.DeepEqual(got, Manifest{}) {
					t.Fatalf("history conflict returned manifest: %+v; error: %v", got, err)
				}
				return
			}
			want := []Attempt{{Number: 1, SessionID: "session-one", TraceID: "trace-one", SourceRevision: "rev-one"}}
			if err != nil || !reflect.DeepEqual(got.Records[0].Attempts, want) {
				t.Fatalf("lost history provenance: %+v; error: %v", got, err)
			}
		})
	}
}

func TestRefreshEvidenceTraceProvenance(t *testing.T) {
	for _, tc := range []struct {
		name, session, trace, want string
		deny                       bool
	}{
		{"omitted", "reviewer-session", "", "original-trace", false},
		{"matching", "reviewer-session", "original-trace", "original-trace", false},
		{"conflicting", "reviewer-session", "other-trace", "", true},
		{"different_validator", "next-reviewer", "next-trace", "next-trace", false},
		{"different_validator_without_trace", "next-reviewer", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			m := Manifest{Version: 1, Records: []Record{{Namespace: "evidence", ID: "review-example", Kind: "evidence", SessionID: "reviewer-session", TraceID: "original-trace", SourceNamespace: "archive", SourceRevision: "rev-one"}}}
			writeRefreshJSON(t, dir, "result.json", refreshTestResult{SessionID: tc.session, TraceID: tc.trace, Head: "rev-one"})
			source := writeRefreshJSON(t, dir, "sources.json", map[string]any{"version": 1, "sources": []refreshSource{{Namespace: "evidence", ID: "review-example", ResultFile: "result.json"}}})
			got, err := Refresh(m, source, []string{"evidence"}, 20)
			if tc.deny {
				if err == nil || !reflect.DeepEqual(got, Manifest{}) {
					t.Fatalf("evidence trace replaced: %+v; error: %v", got, err)
				}
				return
			}
			if err != nil || got.Records[0].SessionID != tc.session || got.Records[0].TraceID != tc.want {
				t.Fatalf("wrong evidence provenance: %+v; error: %v", got, err)
			}
		})
	}
}
