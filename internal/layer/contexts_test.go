package layer

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Rule: the contexts mirror writes one row per digest into
// <namespace>-contexts and reads back only the row with that id; a
// collection never written is "not there", not an error, and every call is
// bounded by the client's timeout.
func TestContextArchiveMirror(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	stored := map[string]string{}
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		switch r.URL.Path {
		case "/v2/namespaces/ns-contexts":
			for _, row := range body["upsert_rows"].([]any) {
				m := row.(map[string]any)
				stored[m["id"].(string)] = m["archive"].(string)
			}
			_, _ = w.Write([]byte(`{"status":"OK","rows_upserted":1}`))
		case "/v2/namespaces/ns-contexts/query":
			if len(stored) == 0 {
				http.Error(w, `{"error":"namespace not found"}`, 404)
				return
			}
			rows := []map[string]string{}
			for id, a := range stored {
				rows = append(rows, map[string]string{"id": id, "archive": a})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"rows": rows})
		case "/v2/namespaces/slow-contexts/query":
			time.Sleep(500 * time.Millisecond)
		default:
			http.Error(w, "unexpected", 500)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "key", "ns", "")
	ctx := context.Background()
	if b, err := c.GetContextArchive(ctx, digest); err != nil || b != nil {
		t.Fatalf("unwritten collection: %q %v", b, err)
	}
	if ids, err := c.FindContextDigests(ctx, digest[:8], 2); err != nil || len(ids) != 0 {
		t.Fatalf("unwritten prefix: %v %v", ids, err)
	}
	if err := c.PutContextArchive(ctx, digest, []byte(`{"sealed":true}`)); err != nil {
		t.Fatal(err)
	}
	if b, err := c.GetContextArchive(ctx, digest); err != nil || string(b) != `{"sealed":true}` {
		t.Fatalf("get: %q %v", b, err)
	}
	// A row with another id is never returned for this digest.
	other := strings.Repeat("cd", 32)
	if b, err := c.GetContextArchive(ctx, other); err != nil || b != nil {
		t.Fatalf("other digest: %q %v", b, err)
	}
	if ids, err := c.FindContextDigests(ctx, digest[:8], 2); err != nil || len(ids) != 1 || ids[0] != digest {
		t.Fatalf("prefix: %v %v", ids, err)
	}
	if ids, _ := c.FindContextDigests(ctx, "cdcdcdcd", 2); len(ids) != 0 {
		t.Fatalf("unrelated prefix: %v", ids)
	}
	slow := New(srv.URL, "key", "slow", "")
	slow.Timeout = 100 * time.Millisecond
	started := time.Now()
	if _, err := slow.GetContextArchive(ctx, digest); err == nil || time.Since(started) > time.Second {
		t.Fatalf("unbounded call: %v after %v", err, time.Since(started))
	}
}
