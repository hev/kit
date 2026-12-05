package kitcapture

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/hev/kit/internal/layer"
	"github.com/hev/kit/pkg/kitapi"
)

// capFixture records every ingest request's row IDs per kind. It accepts
// up to kitapi.MaxBatchRows rows per request for every kind, so the
// client-side cap is what keeps chunk requests small.
type capFixture struct {
	mu       sync.Mutex
	requests map[string][][]string
	status   func(kind string, call int) int
}

func newCapFixture(t *testing.T) (*capFixture, *kitapi.Client) {
	t.Helper()
	f := &capFixture{requests: map[string][][]string{}}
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
		if json.Unmarshal(body, &batch) != nil || len(batch.Rows) > kitapi.MaxBatchRows {
			t.Error("ingest body invalid or over the contract cap")
			w.WriteHeader(413)
			return
		}
		ids := make([]string, len(batch.Rows))
		for i, row := range batch.Rows {
			ids[i] = row.ID
		}
		f.mu.Lock()
		f.requests[kind] = append(f.requests[kind], ids)
		call := len(f.requests[kind])
		f.mu.Unlock()
		if f.status != nil {
			if code := f.status(kind, call); code != 0 {
				http.Error(w, "refused", code)
				return
			}
		}
		fmt.Fprintf(w, `{"accepted":%d}`, len(batch.Rows))
	}))
	t.Cleanup(srv.Close)
	client := kitapi.New(srv.URL, "hk_fixture_only")
	client.Retries = 0
	return f, client
}

func (f *capFixture) sizes(kind string) []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int
	for _, ids := range f.requests[kind] {
		out = append(out, len(ids))
	}
	sort.Sort(sort.Reverse(sort.IntSlice(out)))
	return out
}

func (f *capFixture) ids(kind string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, ids := range f.requests[kind] {
		out = append(out, ids...)
	}
	sort.Strings(out)
	return out
}

func rowsFor(prefix string, n int, end int64) []syncRow {
	rows := make([]syncRow, n)
	for i := range rows {
		rows[i] = syncRow{ID: fmt.Sprintf("%s/%04d", prefix, i), SessionID: prefix, End: end}
	}
	return rows
}

// writeLegacy queues a file the way an older build did: one body of up to
// kitapi.MaxBatchRows rows, bypassing EnqueueRows' chunk cap.
func writeLegacy(t *testing.T, o *Outbox, kind string, rows []syncRow) {
	t.Helper()
	body, err := json.Marshal(map[string][]syncRow{"rows": rows})
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Enqueue(kind, body); err != nil {
		t.Fatal(err)
	}
}

func sortedIDs(rows ...[]syncRow) []string {
	var out []string
	for _, rs := range rows {
		for _, r := range rs {
			out = append(out, r.ID)
		}
	}
	sort.Strings(out)
	return out
}

// Rule: every kind coalesces small files into one request but never past
// combineLimit (32 rows, under layer.MaxEmbeddedWriteRows for chunks), and
// a file over the limit (50 rows) is never combined: it goes as 32 + 18.
func TestDrainCoalescesUploadsToCombineLimit(t *testing.T) {
	const files = 10
	for _, tc := range []struct {
		kind    string
		perFile int
		want    []int
	}{
		{KindChunks, 10, []int{30, 30, 30, 10}},
		{KindBlocks, 10, []int{30, 30, 30, 10}},
		{KindSessions, 10, []int{30, 30, 30, 10}},
		{KindChunks, 50, []int{32, 32, 32, 32, 32, 32, 32, 32, 32, 32, 18, 18, 18, 18, 18, 18, 18, 18, 18, 18}},
		{KindBlocks, 50, []int{32, 32, 32, 32, 32, 32, 32, 32, 32, 32, 18, 18, 18, 18, 18, 18, 18, 18, 18, 18}},
		{KindSessions, 50, []int{32, 32, 32, 32, 32, 32, 32, 32, 32, 32, 18, 18, 18, 18, 18, 18, 18, 18, 18, 18}},
	} {
		perFile := tc.perFile
		t.Run(fmt.Sprintf("%s/%d", tc.kind, perFile), func(t *testing.T) {
			o := syncOutbox(t)
			var all [][]syncRow
			for i := range files {
				rows := rowsFor(fmt.Sprintf("s%d", i), perFile, int64(files-i))
				all = append(all, rows)
				if err := EnqueueRows(o, tc.kind, rows); err != nil {
					t.Fatal(err)
				}
			}
			f, client := newCapFixture(t)
			res, err := o.Drain(t.Context(), client, nil)
			if err != nil || res.Sent != files || res.Failed != 0 || res.Pending != 0 || res.Rows != files*perFile {
				t.Fatalf("drain=%+v err=%v", res, err)
			}
			if got := f.sizes(tc.kind); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("request sizes=%v want %v", got, tc.want)
			}
			if !reflect.DeepEqual(f.ids(tc.kind), sortedIDs(all...)) {
				t.Fatal("rows were dropped or duplicated")
			}
		})
	}
}

// Rule: EnqueueRows never writes a chunk file over the embedding cap, while
// other kinds still fill a file to kitapi.MaxBatchRows.
func TestEnqueueRowsCapsChunkFiles(t *testing.T) {
	for kind, want := range map[string][]int{
		KindChunks:   {200, 200, 200, 200, 200},
		KindSessions: {500, 500},
	} {
		o := syncOutbox(t)
		if err := EnqueueRows(o, kind, rowsFor("x", 1000, 1)); err != nil {
			t.Fatal(err)
		}
		names, err := o.Pending()
		if err != nil {
			t.Fatal(err)
		}
		var got []int
		for _, name := range names {
			b, err := o.inspect(name)
			if err != nil || b.invalid {
				t.Fatalf("inspect %s: %+v %v", name, b, err)
			}
			got = append(got, b.rows)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s files=%v want %v", kind, got, want)
		}
	}
}

// Rule: a legacy chunk file with more rows than the embedding cap (up to
// kitapi.MaxBatchRows) is accepted and drained as several requests within
// combineLimit, with no row dropped; the file is removed only once all
// succeed.
func TestDrainSplitsLegacyOversizedChunkFile(t *testing.T) {
	o := syncOutbox(t)
	legacy := rowsFor("legacy", kitapi.MaxBatchRows, 2)
	writeLegacy(t, o, KindChunks, legacy)
	small := rowsFor("small", 30, 1)
	writeLegacy(t, o, KindChunks, small)
	f, client := newCapFixture(t)
	res, err := o.Drain(t.Context(), client, nil)
	if err != nil || res.Sent != 2 || res.Failed != 0 || res.Pending != 0 || res.Rows != len(legacy)+len(small) {
		t.Fatalf("drain=%+v err=%v", res, err)
	}
	sizes := f.sizes(KindChunks)
	for _, n := range sizes {
		if n > layer.MaxEmbeddedWriteRows {
			t.Fatalf("a request carried %d chunk rows: %v", n, sizes)
		}
	}
	if !reflect.DeepEqual(sizes, []int{32, 32, 32, 32, 32, 32, 32, 32, 32, 32, 32, 32, 32, 32, 32, 30, 20}) {
		t.Fatalf("request sizes=%v", sizes)
	}
	if !reflect.DeepEqual(f.ids(KindChunks), sortedIDs(legacy, small)) {
		t.Fatal("rows were dropped or duplicated")
	}
	if failed, _ := os.ReadDir(filepath.Join(o.Dir(), "failed")); len(failed) != 0 {
		t.Fatalf("failed/ has %d entries", len(failed))
	}
}

// Rule: a transient failure partway through a split keeps the legacy file
// queued; the next drain resends it and then removes it. (502 is not a
// timeout, so the part is not halved; TestDrainHalves* cover 503.)
func TestDrainKeepsSplitChunkFileOnTransientFailure(t *testing.T) {
	o := syncOutbox(t)
	legacy := rowsFor("legacy", kitapi.MaxBatchRows, 1)
	writeLegacy(t, o, KindChunks, legacy)
	f, client := newCapFixture(t)
	f.status = func(_ string, call int) int {
		if call == 2 {
			return http.StatusBadGateway
		}
		return 0
	}
	if _, err := o.Drain(t.Context(), client, nil); err == nil {
		t.Fatal("drain succeeded through a 502")
	}
	if names, _ := o.Pending(); len(names) != 1 {
		t.Fatalf("legacy file not kept: pending=%d", len(names))
	}
	f.status = nil
	res, err := o.Drain(t.Context(), client, nil)
	if err != nil || res.Sent != 1 || res.Pending != 0 {
		t.Fatalf("second drain=%+v err=%v", res, err)
	}
	for _, n := range f.sizes(KindChunks) {
		if n > layer.MaxEmbeddedWriteRows {
			t.Fatalf("a request carried %d chunk rows", n)
		}
	}
	got := map[string]bool{}
	for _, id := range f.ids(KindChunks) {
		got[id] = true
	}
	for _, r := range legacy {
		if !got[r.ID] {
			t.Fatalf("row %s never sent", r.ID)
		}
	}
}

// Rule: files the outbox refused before are still refused: a file over
// kitapi.MaxBatchRows, a malformed file, and a split part the API refuses
// with a non-retryable 4xx. None is sent as an oversized request.
func TestDrainStillRefusesMalformedAndOverContractChunkFiles(t *testing.T) {
	o := syncOutbox(t)
	writeLegacy(t, o, KindChunks, rowsFor("over", kitapi.MaxBatchRows+1, 3))
	if err := o.Enqueue(KindChunks, []byte(`{"rows":[{"id":"a"},`)); err != nil {
		t.Fatal(err)
	}
	if err := o.Enqueue(KindChunks, []byte(`{"rows":"nope"}`)); err != nil {
		t.Fatal(err)
	}
	f, client := newCapFixture(t)
	res, err := o.Drain(t.Context(), client, nil)
	if err != nil || res.Sent != 0 || res.Failed != 3 || res.Pending != 0 {
		t.Fatalf("drain=%+v err=%v", res, err)
	}
	if got := f.sizes(KindChunks); len(got) != 0 {
		t.Fatalf("refused files were posted: %v", got)
	}

	o = syncOutbox(t)
	writeLegacy(t, o, KindChunks, rowsFor("legacy", 60, 1))
	f, client = newCapFixture(t)
	f.status = func(_ string, call int) int {
		if call == 2 {
			return http.StatusBadRequest
		}
		return 0
	}
	res, err = o.Drain(t.Context(), client, nil)
	if err != nil || res.Sent != 0 || res.Failed != 1 || res.Pending != 0 {
		t.Fatalf("refused split drain=%+v err=%v", res, err)
	}
	if got := f.sizes(KindChunks); !reflect.DeepEqual(got, []int{32, 28}) {
		t.Fatalf("request sizes=%v", got)
	}
	if _, err := os.Stat(filepath.Join(o.Dir(), "failed")); err != nil {
		t.Fatal(err)
	}
}
