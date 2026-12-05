package kitcapture

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hev/kit/pkg/kitapi"
)

// slowIngest is a fake ingest server whose time is per row, scaled from
// the hevmind.com measurement (about 2 s + 0.19 s per blocks row against a
// 25 s budget) by 1/100. A request that would pass the budget waits out the
// budget and answers 503, as the real server does.
type slowIngest struct {
	base, perRow, budget time.Duration

	mu        sync.Mutex
	committed map[string][]string // session -> row IDs in commit order
	all       []string            // every committed row ID
	requests  []ingestRequest
}

type ingestRequest struct {
	key, bodySum string
	rows, bytes  int
	status       int
}

func newSlowIngest(t *testing.T, perRow time.Duration) (*slowIngest, *kitapi.Client) {
	t.Helper()
	s := &slowIngest{base: 20 * time.Millisecond, perRow: perRow, budget: 250 * time.Millisecond, committed: map[string][]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/whoami" {
			fmt.Fprint(w, `{"team":{"id":"team_test"}}`)
			return
		}
		kind, ok := strings.CutPrefix(r.URL.Path, "/v1/traces/")
		if !ok {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(io.LimitReader(r.Body, kitapi.MaxBatchBytes+1))
		var batch struct {
			Rows []syncRow `json:"rows"`
		}
		if json.Unmarshal(body, &batch) != nil || len(batch.Rows) == 0 {
			t.Error("ingest body invalid")
			w.WriteHeader(400)
			return
		}
		sum := sha256.Sum256(body)
		req := ingestRequest{key: r.Header.Get("Idempotency-Key"), bodySum: fmt.Sprintf("%x", sum), rows: len(batch.Rows), bytes: len(body), status: 200}
		if req.key != kitapi.BatchKey(kind, body) {
			t.Error("Idempotency-Key is not the stable key of this body")
		}
		cost := s.base + time.Duration(len(batch.Rows))*s.perRow
		if cost > s.budget {
			req.status = http.StatusServiceUnavailable
			cost = s.budget
		}
		select {
		case <-time.After(cost):
		case <-r.Context().Done():
			req.status = 0 // the client gave up first
		}
		s.mu.Lock()
		s.requests = append(s.requests, req)
		if req.status == 200 {
			for _, row := range batch.Rows {
				s.committed[row.SessionID] = append(s.committed[row.SessionID], row.ID)
				s.all = append(s.all, row.ID)
			}
		}
		s.mu.Unlock()
		if req.status != 200 {
			http.Error(w, "budget exceeded", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintf(w, `{"accepted":%d}`, len(batch.Rows))
	}))
	t.Cleanup(srv.Close)
	client := kitapi.New(srv.URL, "hk_fixture_only")
	client.SyncTimeout = 300 * time.Millisecond // hevd's 30 s, scaled
	client.Backoff = func(int) time.Duration { return time.Millisecond }
	return s, client
}

// queueBlocks writes one blocks file per entry in files (as hevd's scanner
// would, oldest first) and returns each session's row IDs in queue order.
func queueBlocks(t *testing.T, o *Outbox, files []struct {
	session   string
	rows, pad int
}) map[string][]string {
	t.Helper()
	want := map[string][]string{}
	for i, f := range files {
		rows := make([]syncRow, f.rows)
		for j := range rows {
			rows[j] = syncRow{ID: fmt.Sprintf("%s/%02d/%03d", f.session, i, j), SessionID: f.session, End: int64(1000 + i), Text: strings.Repeat("b", f.pad)}
			want[f.session] = append(want[f.session], rows[j].ID)
		}
		writeLegacy(t, o, KindBlocks, rows)
	}
	return want
}

func outboxSums(t *testing.T, o *Outbox) map[string][32]byte {
	t.Helper()
	names, err := o.Pending()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][32]byte{}
	for _, name := range names {
		raw, err := os.ReadFile(filepath.Join(o.Dir(), name))
		if err != nil {
			t.Fatal(err)
		}
		out[name] = sha256.Sum256(raw)
	}
	return out
}

// firstCommits reduces each session's commit log to first commits, so an
// idempotent resend of a row does not count as a reorder.
func (s *slowIngest) firstCommits() map[string][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string][]string{}
	for session, ids := range s.committed {
		seen := map[string]bool{}
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				out[session] = append(out[session], id)
			}
		}
	}
	return out
}

// Rule: an outbox head of 300-400 KB blocks files (the mini's backlog)
// drains in one Drain against a server whose time is per row: every request
// stays inside combineLimit (32 rows, 256 KiB) and inside the server's
// budget at the first attempt, every row arrives, and each session's rows
// arrive in queue order. Refused side: no request may carry more than the
// cap or draw a 503, and no file may be left behind or moved to failed/.
func TestDrainProgressesPastLargeBlocksHead(t *testing.T) {
	o := syncOutbox(t)
	var files []struct {
		session   string
		rows, pad int
	}
	for i := range 12 {
		// 300-400 KB files, as at the mini's head: some over the row cap
		// (34-45 rows of ~9 KB), some under it but over the byte cap
		// (26-31 rows of ~12 KB).
		rows, pad := 34+i, 9000
		if i%2 == 0 {
			rows, pad = 26+i/2, 12000
		}
		files = append(files, struct {
			session   string
			rows, pad int
		}{fmt.Sprintf("s%d", i%4), rows, pad})
	}
	want := queueBlocks(t, o, files)
	for name, sum := range outboxSums(t, o) {
		b, err := o.inspect(name)
		if err != nil || b.bytes < 300_000 || b.bytes > 410_000 || sum == [32]byte{} {
			t.Fatalf("fixture file %s is %d bytes", name, b.bytes)
		}
	}
	s, client := newSlowIngest(t, 1900*time.Microsecond)
	res, err := o.Drain(t.Context(), client, nil)
	if err != nil || res.Sent != len(files) || res.Failed != 0 || res.Pending != 0 {
		t.Fatalf("drain=%+v err=%v", res, err)
	}
	maxRows, maxBytes := combineLimit(KindBlocks)
	for _, r := range s.requests {
		if r.rows > maxRows || r.bytes > maxBytes {
			t.Errorf("a request carried %d rows / %d bytes, over %d / %d", r.rows, r.bytes, maxRows, maxBytes)
		}
		if r.status != 200 {
			t.Errorf("a request drew status %d: the cap did not keep it inside the server budget", r.status)
		}
	}
	if got := s.firstCommits(); !reflect.DeepEqual(got, want) {
		t.Fatal("rows were dropped or committed out of queue order")
	}
	if names, _ := o.Pending(); len(names) != 0 {
		t.Fatalf("%d files left queued", len(names))
	}
	if failed, _ := os.ReadDir(filepath.Join(o.Dir(), "failed")); len(failed) != 0 {
		t.Fatalf("failed/ has %d entries", len(failed))
	}
}

// Rule: when a combined request or a part of a split file times out (server
// 503 or hevd's request budget), the drain sends it again as halves in
// queue order, down to one file (or one row of an oversized file), within
// the same drain, instead of resending the body that timed out. Each body
// keeps one stable Idempotency-Key, nothing is dropped or reordered, and no
// file is removed before the request that carried it answered 2xx.
func TestDrainHalvesTimedOutRequests(t *testing.T) {
	o := syncOutbox(t)
	var files []struct {
		session   string
		rows, pad int
	}
	// Eight 8-row files combine to 32-row requests; one 64-row file splits
	// into 32-row parts. At 10 ms a row only 23 rows fit the 250 ms budget.
	for i := range 8 {
		files = append(files, struct {
			session   string
			rows, pad int
		}{fmt.Sprintf("s%d", i%3), 8, 100})
	}
	files = append(files, struct {
		session   string
		rows, pad int
	}{"big", 64, 100})
	want := queueBlocks(t, o, files)
	s, client := newSlowIngest(t, 10*time.Millisecond)
	client.Retries = 0 // count the drain's own resends, not the client's
	res, err := o.Drain(t.Context(), client, nil)
	if err != nil || res.Sent != len(files) || res.Failed != 0 || res.Pending != 0 {
		t.Fatalf("drain=%+v err=%v", res, err)
	}
	if got := s.firstCommits(); !reflect.DeepEqual(got, want) {
		t.Fatalf("rows were dropped or committed out of queue order:\n got %v\nwant %v", got, want)
	}
	timedOut, sends := 0, map[string]int{}
	keyBody := map[string]string{}
	for _, r := range s.requests {
		sends[r.key]++
		if prev, ok := keyBody[r.key]; ok && prev != r.bodySum {
			t.Error("one Idempotency-Key named two bodies")
		}
		keyBody[r.key] = r.bodySum
		if r.status != 200 {
			timedOut++
			if r.rows <= 1 {
				t.Error("the drain timed out a single row")
			}
		}
	}
	if timedOut == 0 {
		t.Fatal("fixture never timed a request out; halving untested")
	}
	for key, n := range sends {
		if n != 1 {
			t.Errorf("body %s was sent %d times in one drain; a timed-out body must be halved, not resent", key, n)
		}
	}
}

// Rule: while every request times out, nothing is removed or rewritten:
// the drain reports the failure and every queued file is byte-identical.
func TestDrainKeepsEveryFileWhileRequestsTimeOut(t *testing.T) {
	o := syncOutbox(t)
	var files []struct {
		session   string
		rows, pad int
	}
	for i := range 4 {
		files = append(files, struct {
			session   string
			rows, pad int
		}{fmt.Sprintf("s%d", i), 40, 9000})
	}
	queueBlocks(t, o, files)
	before := outboxSums(t, o)
	s, client := newSlowIngest(t, 10*time.Millisecond)
	s.base = s.budget // every request runs out the budget
	client.Retries = 0
	res, err := o.Drain(t.Context(), client, nil)
	if err == nil || res.Sent != 0 {
		t.Fatalf("drain=%+v err=%v; want a failure with nothing sent", res, err)
	}
	if after := outboxSums(t, o); !reflect.DeepEqual(after, before) {
		t.Fatal("a queued file was removed or rewritten without a 2xx")
	}
	if len(s.all) != 0 {
		t.Fatal("fixture committed rows on a 503")
	}
}

// Rule: splitRows never passes either limit unless one row alone does, keeps
// every row once in order, and cuts the same rows the same way every time.
func TestSplitRowsBounds(t *testing.T) {
	var rows []json.RawMessage
	for i := range 100 {
		rows = append(rows, json.RawMessage(fmt.Sprintf(`{"id":"%d","t":"%s"}`, i, strings.Repeat("x", i*37%900))))
	}
	rows = append(rows, json.RawMessage(`"`+strings.Repeat("y", 5000)+`"`)) // one row over the byte limit
	for _, lim := range []struct{ rows, bytes int }{{32, 4096}, {7, 1 << 20}, {1, 10}, {500, 2048}} {
		parts := splitRows(rows, lim.rows, lim.bytes)
		var flat []json.RawMessage
		for _, part := range parts {
			if len(part) == 0 || len(part) > lim.rows {
				t.Fatalf("limit %+v: part of %d rows", lim, len(part))
			}
			if n := len(rowsBody(part)); n > lim.bytes && len(part) > 1 {
				t.Fatalf("limit %+v: %d-row part is %d bytes", lim, len(part), n)
			}
			flat = append(flat, part...)
		}
		if !reflect.DeepEqual(flat, rows) {
			t.Fatalf("limit %+v: rows dropped, duplicated or reordered", lim)
		}
		if again := splitRows(rows, lim.rows, lim.bytes); !reflect.DeepEqual(again, parts) {
			t.Fatalf("limit %+v: split is not deterministic", lim)
		}
	}
}

// Rule: only a timeout is answered by halving. A combined request refused
// for another reason (502, 500, 429, 401) is not resent smaller: the drain
// stops after that one request and keeps every file for the backoff.
func TestDrainDoesNotHalveNonTimeoutFailures(t *testing.T) {
	for _, code := range []int{http.StatusBadGateway, http.StatusInternalServerError, http.StatusTooManyRequests, http.StatusUnauthorized} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			o := syncOutbox(t)
			for i := range 4 {
				writeLegacy(t, o, KindBlocks, rowsFor(fmt.Sprintf("s%d", i), 8, int64(i+1)))
			}
			before := outboxSums(t, o)
			f, client := newCapFixture(t)
			f.status = func(string, int) int { return code }
			if _, err := o.Drain(t.Context(), client, nil); err == nil {
				t.Fatal("drain succeeded through a refusal")
			}
			if got := f.sizes(KindBlocks); !reflect.DeepEqual(got, []int{32}) {
				t.Fatalf("requests=%v; want the one combined request, not halves", got)
			}
			if after := outboxSums(t, o); !reflect.DeepEqual(after, before) {
				t.Fatal("a queued file was removed or rewritten without a 2xx")
			}
		})
	}
}
