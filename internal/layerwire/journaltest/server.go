// Package journaltest serves the subset of Layer v0 used by the peer journal.
package journaltest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hev/kit/internal/layerwire"
)

func Start(t *testing.T) {
	t.Helper()
	var mu sync.Mutex
	rows := map[string]layerwire.Document{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var req struct {
			Schema             map[string]map[string]any
			Include            []string
			Upsert             []layerwire.Document `json:"upsert_rows"`
			Patch              []layerwire.Document `json:"patch_rows"`
			Condition          []any                `json:"upsert_condition"`
			Match              []any                `json:"patch_condition"`
			Consistency, After string
			Limit              int
			Filters            []any
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/layer/v0/namespaces/test-peers/write":
			affected := 0
			if len(req.Upsert) == 1 {
				if req.Schema["payload"]["filterable"] != false || req.Schema["payload_sha"]["filterable"] != true {
					t.Error("invalid payload schema")
					w.WriteHeader(400)
					return
				}
				d := req.Upsert[0]
				for field, value := range map[string]string{"kind": d.Kind, "host": d.Host, "stream": d.Stream, "payload": d.Payload, "payload_sha": d.PayloadSHA} {
					if req.Schema[field]["filterable"] == true && len(value) > 4096 {
						w.WriteHeader(400)
						return
					}
				}
				old, exists := rows[d.ID]
				allowed := !exists
				if !slices.Equal(req.Condition, []any{"id", "Eq", nil}) {
					expected, _ := json.Marshal([]any{"Or", []any{[]any{"id", "Eq", nil}, []any{"created", "Lte", d.Created}}})
					actual, _ := json.Marshal(req.Condition)
					if string(actual) != string(expected) {
						t.Error("invalid upsert condition")
						w.WriteHeader(400)
						return
					}
					allowed = allowed || old.Created <= d.Created
				}
				if allowed {
					rows[d.ID] = d
					affected++
				}
			} else if len(req.Patch) == 1 && len(req.Match) == 3 && req.Match[0] == "payload_sha" && req.Match[1] == "Eq" {
				d := req.Patch[0]
				old := rows[d.ID]
				if old.PayloadSHA == req.Match[2] {
					old.PayloadSHA = d.PayloadSHA
					old.Payload = d.Payload
					rows[d.ID] = old
					affected++
				}
			} else {
				t.Error("expected conditional write")
			}
			json.NewEncoder(w).Encode(map[string]int{"rows_affected": affected})
		case "/layer/v0/namespaces/test-peers/query":
			if !slices.Contains(req.Include, "payload_sha") || req.Consistency != "strong" || req.Limit < 1 || req.Limit > 1000 || len(req.Filters) != 2 || req.Filters[0] != "And" {
				t.Error("invalid query")
				w.WriteHeader(400)
				return
			}
			var page []layerwire.Document
			for _, d := range rows {
				if d.ID <= req.After {
					continue
				}
				fields := map[string]string{"kind": d.Kind, "host": d.Host, "stream": d.Stream}
				match := true
				for _, raw := range req.Filters[1].([]any) {
					f := raw.([]any)
					if f[0] == "created" && f[1] == "Gt" {
						if float64(d.Created) <= f[2].(float64) {
							match = false
						}
						continue
					}
					if f[1] != "Eq" || fields[f[0].(string)] != f[2] {
						match = false
					}
				}
				if match {
					page = append(page, d)
				}
			}
			slices.SortFunc(page, func(a, b layerwire.Document) int { return strings.Compare(a.ID, b.ID) })
			after := ""
			// Force keyset traversal even for small test cases.
			if len(page) > 1 {
				page = page[:1]
				after = page[0].ID
			}
			json.NewEncoder(w).Encode(map[string]any{"rows": page, "pagination": map[string]string{"after": after}})
		default:
			t.Errorf("unexpected route %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("HEV_CONFIG", t.TempDir()+"/config.toml")
	t.Setenv("HEVLAYER_ENDPOINT", server.URL)
	t.Setenv("HEVLAYER_API_KEY", "test-key")
	t.Setenv("HEVLAYER_NAMESPACE", "test")
}
