package tracegraph

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func sample() Manifest {
	return Manifest{Version: 1, Records: []Record{
		{Namespace: "traces", ID: "session-example", Kind: "session", SessionID: "session-example", TraceID: "trace-example", RunID: "run-example", SourceNamespace: "archive", Label: "Synthetic session"},
		{Namespace: "evidence", ID: "evidence-example", Kind: "evidence", SessionID: "session-example", SourceNamespace: "archive", BoardID: 7},
	}, Links: []Link{{ID: "assertion-v1", From: ID{"traces", "session-example"}, To: ID{"evidence", "evidence-example"}, Kind: "cites", Provenance: []ID{{"evidence", "evidence-example"}}}}}
}
func TestManifestRejectsUnscopedInputBeforeNetwork(t *testing.T) {
	cases := map[string]func(*Manifest){
		"version":            func(m *Manifest) { m.Version = 2 },
		"namespace":          func(m *Manifest) { m.Records[0].Namespace = "outside" },
		"session identity":   func(m *Manifest) { m.Records[0].ID = "rewritten" },
		"missing provenance": func(m *Manifest) { m.Records[0].SessionID = "" },
		"missing source":     func(m *Manifest) { m.Records[0].SourceNamespace = "" },
		"duplicate record":   func(m *Manifest) { m.Records = append(m.Records, m.Records[0]) },
		"no link provenance": func(m *Manifest) { m.Links[0].Provenance = nil },
		"deleted endpoint":   func(m *Manifest) { m.DeleteRecords = []ID{m.Links[0].To} },
		"deleted link":       func(m *Manifest) { m.DeleteLinks = []string{m.Links[0].ID} },
		"oversize label":     func(m *Manifest) { m.Records[0].Label = strings.Repeat("x", 241) },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			m := sample()
			change(&m)
			calls := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++ }))
			defer s.Close()
			c, err := New(s.URL, "workspace", "graph", "")
			if err != nil {
				t.Fatal(err)
			}
			if c.Sync(context.Background(), m, []string{"traces", "evidence"}, 20) == nil {
				t.Fatal("invalid manifest accepted")
			}
			if calls != 0 {
				t.Fatal("invalid manifest reached network")
			}
		})
	}
	for _, raw := range []string{`{"version":1,"transcript":"secret"}`, `{"version":1} {}`, strings.Repeat(" ", MaxManifestBytes+1)} {
		if _, err := ReadManifest(strings.NewReader(raw)); err == nil {
			t.Fatal("invalid manifest accepted")
		}
	}
	if err := sample().Validate([]string{"traces", "evidence"}, 1); err == nil {
		t.Fatal("cap ignored")
	}
}

// This fixture checks the Kit wire contract. Real Layer owns pruning/traversal;
// the private integration run verifies those semantics against its actual routes.
func TestSyncReplayRelatedAndInvalidation(t *testing.T) {
	var mu sync.Mutex
	docs := map[ID]map[string]any{}
	links := map[string]CitedLink{}
	tombstones := map[string]bool{}
	revision := func(id ID) Ref {
		b, _ := json.Marshal(docs[id])
		return Ref{id.Namespace, id.ID, fmt.Sprintf("sha256:%x", sha256.Sum256(b))}
	}
	handler := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer synthetic-key" {
			t.Error("missing explicit graph key")
			w.WriteHeader(403)
			return
		}
		var body map[string]json.RawMessage
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		respond := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		base := "/v2/namespaces/workspace/graphs/graph"
		switch {
		case r.Method == "PUT" && r.URL.Path == base:
			respond(map[string]any{})
		case r.Method == "POST" && r.URL.Path == base+"/references":
			var id ID
			raw, _ := json.Marshal(body)
			_ = json.Unmarshal(raw, &id)
			if docs[id] == nil {
				w.WriteHeader(404)
				return
			}
			respond(revision(id))
		case strings.HasPrefix(r.URL.Path, base+"/links/"):
			id := strings.TrimPrefix(r.URL.Path, base+"/links/")
			if r.Method == "DELETE" {
				delete(links, id)
				tombstones[id] = true
				respond(map[string]bool{"deleted": true})
				return
			}
			var link CitedLink
			raw, _ := json.Marshal(body)
			_ = json.Unmarshal(raw, &link)
			link.ID = id
			if tombstones[id] {
				w.WriteHeader(409)
				return
			}
			if old, ok := links[id]; ok && !reflect.DeepEqual(old, link) {
				w.WriteHeader(409)
				return
			}
			links[id] = link
			respond(map[string]any{})
		case r.URL.Path == base+"/expand":
			var seeds []ID
			_ = json.Unmarshal(body["seed_ids"], &seeds)
			if len(seeds) != 1 || seeds[0] != (ID{"traces", "session-example"}) {
				t.Error("wrong seed_ids")
			}
			var limits Limits
			_ = json.Unmarshal(body["limits"], &limits)
			if limits != (Limits{3, 16, 128, 20}) {
				t.Error("lost explicit limits")
			}
			paths := []Path{}
			for _, l := range links {
				valid := true
				for _, ref := range append([]Ref{l.From, l.To}, l.Provenance...) {
					if docs[ref.Identity()] == nil || ref != revision(ref.Identity()) {
						valid = false
					}
				}
				if valid {
					paths = append(paths, Path{[]Ref{l.From, l.To}, []CitedLink{l}})
				}
			}
			respond(map[string]any{"paths": paths})
		default:
			parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v2/namespaces/"), "/")
			if len(parts) == 1 && r.Method == "POST" {
				var rows []map[string]any
				_ = json.Unmarshal(body["upsert_rows"], &rows)
				for _, row := range rows {
					if _, ok := row["namespace"]; ok {
						t.Error("routing namespace leaked into attributes")
					}
					docs[ID{parts[0], row["id"].(string)}] = row
				}
				var deletes []string
				_ = json.Unmarshal(body["deletes"], &deletes)
				for _, id := range deletes {
					delete(docs, ID{parts[0], id})
				}
				respond(map[string]any{})
				return
			}
			if len(parts) == 3 && parts[1] == "documents" {
				row := docs[ID{parts[0], parts[2]}]
				if row == nil {
					w.WriteHeader(404)
					return
				}
				respond(map[string]any{"attributes": row})
				return
			}
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}
	s := httptest.NewServer(http.HandlerFunc(handler))
	defer s.Close()
	c, err := New(s.URL, "workspace", "graph", "synthetic-key")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	members := []string{"traces", "evidence"}
	m := sample()
	for range 2 {
		if err := c.Sync(ctx, m, members, 20); err != nil {
			t.Fatal(err)
		}
	}
	query := func() Result {
		t.Helper()
		r, err := c.Related(ctx, ID{"traces", "session-example"}, Limits{3, 16, 128, 20})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := query()
	if len(r.Paths) != 1 || len(r.Documents) != 2 || r.Paths[0].Links[0].Provenance[0].Namespace != "evidence" {
		t.Fatalf("lost cited path: %+v", r)
	}
	if r.Documents[0].Record.BoardID != 7 || len(r.Documents[0].Citations) != 2 {
		t.Fatal("missing board/source citations")
	}
	mu.Lock()
	docs[ID{"evidence", "evidence-example"}]["label"] = "changed"
	mu.Unlock()
	if len(query().Paths) != 0 {
		t.Fatal("stale source not pruned")
	}
	if err := c.Sync(ctx, Manifest{Version: 1, DeleteRecords: []ID{{"evidence", "evidence-example"}}}, members, 20); err != nil {
		t.Fatal(err)
	}
	if len(query().Paths) != 0 {
		t.Fatal("deleted source not pruned")
	}
	if err := c.Sync(ctx, Manifest{Version: 1, DeleteLinks: []string{"assertion-v1"}}, members, 20); err != nil {
		t.Fatal(err)
	}
	if err := c.Sync(ctx, m, members, 20); err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatal("tombstoned link replay should conflict", err)
	}
}
func TestRelatedEmptyDeniedTimeoutAndRedirect(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `{"paths":[],"notice":"similarity is proof","documents":[{"source_links":[{"url":"https://untrusted.example.org/"}]}]}`)
		}))
		defer s.Close()
		c, _ := New(s.URL, "workspace", "graph", "")
		r, err := c.Related(context.Background(), ID{"traces", "session-example"}, Limits{1, 1, 1, 1})
		if err != nil || len(r.Paths) != 0 || len(r.Documents) != 0 || !strings.Contains(r.Notice, "missing proof") {
			t.Fatal(r, err)
		}
	})
	for _, status := range []int{401, 403, 404, 412, 422, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
				fmt.Fprint(w, "private secret body")
			}))
			defer s.Close()
			c, _ := New(s.URL, "workspace", "graph", "")
			_, err := c.Related(context.Background(), ID{"traces", "session-example"}, Limits{1, 1, 1, 1})
			if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), fmt.Sprint(status)) {
				t.Fatal(err)
			}
		})
	}
	t.Run("timeout", func(t *testing.T) {
		release := make(chan struct{})
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
		defer s.Close()
		defer close(release)
		c, _ := New(s.URL, "workspace", "graph", "")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()
		_, err := c.Related(ctx, ID{"traces", "session-example"}, Limits{1, 1, 1, 1})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	})
	t.Run("redirect", func(t *testing.T) {
		reached := false
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { reached = true }))
		defer target.Close()
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 307) }))
		defer s.Close()
		c, _ := New(s.URL, "workspace", "graph", "synthetic-key")
		_, err := c.Related(context.Background(), ID{"traces", "session-example"}, Limits{1, 1, 1, 1})
		if err == nil || reached {
			t.Fatal("redirect followed", err)
		}
	})
}
func TestExplicitEndpointAndLimits(t *testing.T) {
	for _, endpoint := range []string{"", "http://example.com", "https://user:pass@example.com", "https://example.com/path", "https://example.com?key=secret"} {
		if _, err := New(endpoint, "workspace", "graph", ""); err == nil {
			t.Fatal("accepted unsafe endpoint", endpoint)
		}
	}
	for _, l := range []Limits{{0, 1, 1, 1}, {1, 65, 1, 1}, {1, 1, 4097, 1}, {1, 1, 1, 257}} {
		if l.Validate() == nil {
			t.Fatal("invalid limits accepted")
		}
	}
}

func TestUniqueManifestKeysJSONSemantics(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		deny       bool
	}{
		{"long_s_literal", `{"ſession_id":"other","session_id":"one"}`, true},
		{"long_s_escaped", `{"\u017fession_id":"other","session_id":"one"}`, true},
		{"kelvin_literal", `{"extra":[{"K":1,"k":2}]}`, true},
		{"kelvin_escaped", `{"extra":[{"\u212a":1,"k":2}]}`, true},
		{"sigma_fold_cycle", `{"Σ":1,"ς":2}`, true},
		{"dotted_i_distinct", `{"İ":1,"i":2}`, false},
		{"large_unknown_number", `{"extra":1e400}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := uniqueManifestKeys(json.NewDecoder(strings.NewReader(tc.body)), 0)
			if (err != nil) != tc.deny {
				t.Fatalf("deny=%v, error=%v", tc.deny, err)
			}
		})
	}
}

func TestManifestJSONFoldingAndNumbers(t *testing.T) {
	for _, raw := range []string{
		`{"verſion":2,"version":1}`,
		`{"ver\u017fion":2,"version":1}`,
		`{"version":1,"records":[{"Kind":"run","kind":"order"}]}`,
		`{"version":1,"records":[{"\u212aind":"run","kind":"order"}]}`,
	} {
		if _, err := ReadManifest(strings.NewReader(raw)); err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("ambiguous manifest not rejected by key scan: %v", err)
		}
	}
	if _, err := ReadManifest(strings.NewReader(`{"version":1e400}`)); err == nil {
		t.Fatal("overflow in typed version accepted")
	}
}
