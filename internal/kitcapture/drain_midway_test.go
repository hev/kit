package kitcapture

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fullRows is one file's worth of rows for session id: 32 rows, the
// combine limit, so no two such files share a request.
func fullRows(id string, end int64) []syncRow {
	rows := make([]syncRow, 32)
	for i := range rows {
		rows[i] = syncRow{ID: fmt.Sprintf("%s/%d", id, i), SessionID: id, End: end}
	}
	return rows
}

// Rule: a file queued while a long drain runs is ordered in after the wave
// it arrived in, not after the whole backlog the drain started with; and
// it still waits for every older file of its own session.
func TestDrainOrdersInFilesQueuedMidDrain(t *testing.T) {
	o := syncOutbox(t)
	const backlog = 10
	for i := 1; i <= backlog; i++ {
		if err := EnqueueRows(o, KindSessions, fullRows(fmt.Sprintf("old%d", i), int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	var order []string // session of each request, in arrival order
	calls := 0
	client := ingestFixture(t, func(w http.ResponseWriter, _ *http.Request, rows []syncRow) {
		mu.Lock()
		calls++
		if calls == 1 {
			// Capture queues a new session and a new version of an old
			// one while the probe request is in flight.
			if err := EnqueueRows(o, KindSessions, []syncRow{{ID: "fresh/0", SessionID: "fresh", End: 1000}}); err != nil {
				t.Error(err)
			}
			if err := EnqueueRows(o, KindSessions, []syncRow{{ID: "old3/v2", SessionID: "old3", End: 1001}}); err != nil {
				t.Error(err)
			}
		}
		for _, r := range rows {
			if len(order) == 0 || order[len(order)-1] != r.SessionID+"@"+fmt.Sprint(calls) {
				order = append(order, r.SessionID+"@"+fmt.Sprint(calls))
			}
		}
		mu.Unlock()
		fmt.Fprintf(w, `{"accepted":%d}`, len(rows))
	})
	res, err := o.Drain(t.Context(), client, nil)
	if err != nil || res.Pending != 0 || res.Sent != backlog+2 {
		t.Fatalf("drain=%+v err=%v", res, err)
	}
	index := func(prefix string) []int {
		var at []int
		for i, s := range order {
			if strings.HasPrefix(s, prefix+"@") {
				at = append(at, i)
			}
		}
		return at
	}
	fresh := index("fresh")
	if len(fresh) != 1 {
		t.Fatalf("fresh sent %d times: %v", len(fresh), order)
	}
	// The probe is one request; the next wave (at most drainWorkers
	// requests) must carry the fresh file, ahead of the old backlog.
	if fresh[0] > drainWorkers {
		t.Fatalf("fresh file waited behind the backlog: %v", order)
	}
	// Session old3 now has two files: the older one goes first, in its
	// own earlier request.
	old3 := index("old3")
	if len(old3) != 2 {
		t.Fatalf("old3 requests = %v in %v", old3, order)
	}
	if !strings.HasPrefix(order[old3[0]], "old3@") || old3[0] >= old3[1] {
		t.Fatalf("old3 versions out of order: %v", order)
	}
	if got := strings.Split(order[old3[0]], "@")[1]; got == strings.Split(order[old3[1]], "@")[1] {
		t.Fatalf("old3 versions shared a request: %v", order)
	}
}

// Rule: a refusal's failed/ note and log line carry the server's error
// code and detail when they have the ingest API's shape, with the rows of
// a split file the refused request carried; text that is not, such as a
// path or a key in the detail, or a page instead of a code, is left out.
func TestRefusalNoteNamesTheRuleWithoutLeaking(t *testing.T) {
	cases := []struct {
		name, body string
		want       string
		refuse     []string
	}{
		{
			name: "api refusal kept",
			body: `{"error":"invalid_rows","message":"row 1: needs an id"}`,
			want: "Club Kit API refused trace batch (HTTP 400 invalid_rows: row 1: needs an id; rows 32-63 of 71)",
		},
		{
			name:   "path in detail dropped",
			body:   `{"error":"invalid_rows","message":"row 1: /Users/ada/private/s.jsonl hk_live_0123456789abcdef0123456789abcdef"}`,
			want:   "Club Kit API refused trace batch (HTTP 400 invalid_rows; rows 32-63 of 71)",
			refuse: []string{"/Users/", "private", "hk_live"},
		},
		{
			name:   "page instead of a code dropped",
			body:   `<html>Bad Request /srv/secret</html>`,
			want:   "Club Kit API refused trace batch (HTTP 400; rows 32-63 of 71)",
			refuse: []string{"html", "/srv/"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o := syncOutbox(t)
			var logs bytes.Buffer
			o.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			rows := make([]syncRow, 71) // split 32 + 32 + 7
			for i := range rows {
				rows[i] = syncRow{ID: fmt.Sprint("r", i), SessionID: "s"}
			}
			writeLegacy(t, o, KindChunks, rows)
			client := ingestFixture(t, func(w http.ResponseWriter, _ *http.Request, part []syncRow) {
				if part[0].ID == "r32" {
					w.WriteHeader(400)
					fmt.Fprint(w, tc.body)
					return
				}
				fmt.Fprintf(w, `{"accepted":%d}`, len(part))
			})
			res, err := o.Drain(t.Context(), client, nil)
			if err != nil || res.Failed != 1 || res.Pending != 0 {
				t.Fatalf("drain=%+v err=%v", res, err)
			}
			notes, _ := filepath.Glob(filepath.Join(o.Dir(), "failed", "*.error"))
			if len(notes) != 1 {
				t.Fatalf("notes = %v", notes)
			}
			note, _ := os.ReadFile(notes[0])
			if strings.TrimSpace(string(note)) != tc.want {
				t.Fatalf("note = %q, want %q", note, tc.want)
			}
			if !strings.Contains(logs.String(), "kept a refused trace batch in failed/") || !strings.Contains(logs.String(), "kind=chunks rows=71") {
				t.Fatalf("no refusal log line: %s", logs.String())
			}
			for _, s := range tc.refuse {
				if strings.Contains(string(note), s) || strings.Contains(logs.String(), s) {
					t.Fatalf("%q leaked: note %q, logs %s", s, note, logs.String())
				}
			}
		})
	}
}
