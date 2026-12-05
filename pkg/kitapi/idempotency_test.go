package kitapi_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/hev/kit/pkg/kitapi"
)

// Rule: a retry of an ingest request the server already committed carries
// the same Idempotency-Key and never inserts a row twice; a different
// request carries a different key.
func TestPostSyncBatchRetryIsIdempotent(t *testing.T) {
	var mu sync.Mutex
	stored := map[string]int{} // row id -> times written
	var keys []string
	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var batch struct {
			Rows []struct {
				ID string `json:"id"`
			} `json:"rows"`
		}
		_ = json.Unmarshal(body, &batch)
		mu.Lock()
		attempts++
		first := attempts == 1
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		// An upsert store: a row id is one row however often it arrives.
		for _, row := range batch.Rows {
			stored[row.ID]++
		}
		mu.Unlock()
		if first {
			// The server commits, then the answer is lost.
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]int{"accepted": len(batch.Rows)})
	}))
	defer srv.Close()
	c := kitapi.New(srv.URL, "hk_test_key_123456")
	c.Backoff = func(int) time.Duration { return 0 }

	body := []byte(`{"rows":[{"id":"r1","session_id":"s"},{"id":"r2","session_id":"s"}]}`)
	n, _, err := c.PostSyncBatch(context.Background(), "blocks", body, kitapi.SyncProgress{})
	if err != nil || n != 2 {
		t.Fatalf("post = %d, %v", n, err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want a retry", attempts)
	}
	if keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("retry keys = %q, want one stable non-empty key", keys)
	}
	if len(stored) != 2 {
		t.Fatalf("server holds %d rows, want 2", len(stored))
	}
	if keys[0] != kitapi.BatchKey("blocks", body) {
		t.Fatalf("key %q is not BatchKey", keys[0])
	}
	// The other side: another body or another kind is another request.
	other := []byte(`{"rows":[{"id":"r3","session_id":"s"}]}`)
	if kitapi.BatchKey("blocks", other) == keys[0] || kitapi.BatchKey("chunks", body) == keys[0] {
		t.Fatal("distinct requests share an idempotency key")
	}
	if _, _, err := c.PostSyncBatch(context.Background(), "blocks", other, kitapi.SyncProgress{}); err != nil {
		t.Fatal(err)
	}
	if keys[2] == keys[0] {
		t.Fatal("a new batch reused the previous batch's key")
	}
}

// Rule: the sync status report, which shares the header code, carries no
// idempotency key and its JSON carries none either.
func TestSyncProgressCarriesNoKey(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Idempotency-Key")
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		if len(m) != 4 {
			t.Errorf("status body fields = %v", m)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	c := kitapi.New(srv.URL, "hk_test_key_123456")
	c.ReportSync(context.Background(), kitapi.SyncProgress{PendingBatches: 1})
	if got != "" {
		t.Fatalf("status report carried Idempotency-Key %q", got)
	}
}
