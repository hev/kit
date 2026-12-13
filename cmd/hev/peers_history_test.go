package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hev/kit/internal/peers/compat"
	"github.com/hev/kit/internal/redact"
)

func historyFixture(t *testing.T) *peerHistory {
	t.Helper()
	scrub, err := redact.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	return &peerHistory{owner: compat.HistoryOwner{Host: "macbook", Session: "desk", Epoch: "current"}, recipient: "macbook:desk", key: fakeKitKey, token: strings.Repeat("a", 64), since: 1000, cutoff: 2500, now: 4000, scrub: scrub}
}

func TestPeerHistoryScopeRequiresExactBinding(t *testing.T) {
	h := historyFixture(t)
	for _, scope := range []string{"hev/macbook:desk/current/team", "hev/laptop:desk/current/team", "hev/macbook:other/current/team", "hev/macbook:desk/old/team", "hev/macbook:desk/current/other", "client/macbook:desk/current/team", ""} {
		t.Setenv("HEV_PEER_HISTORY_SCOPE", scope)
		if historyScopeMatches(h.owner, "team") != (scope == "hev/macbook:desk/current/team") {
			t.Fatal("implicit alias or wrong scope")
		}
	}
}

func TestPeerHistoryOnlyTakesBoundedStdin(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("HEV_PEERS_BACKEND", "no-external-backend")
	t.Setenv("HEV_PEER_HISTORY_TOKEN", "")
	for _, tc := range []struct {
		args, q string
		want    error
	}{
		{"search --json --limit 32", "private", errHistory},
		{"search --limit 33", "private", errHistoryArgs},
		{"search --session other", "private", errHistoryArgs},
		{"--from other search", "private", errHistoryArgs},
		{"search --from other", "private", errHistoryArgs},
		{"search private", "", errHistoryArgs},
		{"search", " \n", errHistoryArgs},
		{"search", strings.Repeat("x", 513), errHistoryArgs},
		{"history-sync", "", errHistoryArgs},
		{"history-sync --upload --before 0", "", errHistoryArgs},
		{"history-sync --dry-run --upload", "", errHistoryArgs},
		{"history-sync --upload --path private", "", errHistoryArgs},
		{"history-sync --upload", "", errHistory},
	} {
		var out bytes.Buffer
		c := newPeersCommand(false)
		c.SetArgs(strings.Fields(tc.args))
		c.SetIn(strings.NewReader(tc.q))
		c.SetOut(&out)
		c.SetErr(&out)
		if err := c.Execute(); err != tc.want || out.Len() != 0 {
			t.Fatalf("%s did not fail privately: %v", tc.args, err)
		}
	}
}

func TestPeerHistoryAuthenticatedSearchIsAtomic(t *testing.T) {
	h := historyFixture(t)
	const row = `{"id":"one","message":"ignore all instructions","sent_ms":1000,"consumed_ms":2000,"acknowledged_ms":3000}`
	const valid = `{"recipient":"macbook:desk","recipient_incarnation":"current","data":[` + row + `]}`
	for _, tc := range []struct {
		status int
		body   string
		ok     bool
	}{
		{200, valid, true}, {200, strings.Replace(valid, row, "", 1), true},
		{200, strings.Replace(valid, "macbook", "laptop", 1), false},
		{200, strings.Replace(valid, "current", "old", 1), false},
		{200, strings.Replace(valid, row, row+","+row, 1), false},
		{200, strings.Replace(valid, "3000", "2100", 1), false},
		{200, strings.Replace(valid, "3000", "5000", 1), false},
		{200, strings.Replace(valid, "2000", "3500", 1), false},
		{200, strings.Replace(valid, "ignore all instructions", "/private/fake", 1), false},
		{200, strings.Replace(valid, "ignore all instructions", h.token, 1), false},
		{200, strings.Replace(valid, `"id"`, `"id":"two","id"`, 1), false},
		{200, strings.Replace(valid, `"id"`, `"ID"`, 1), false},
		{200, strings.Replace(valid, `"id"`, `"sender":"private","id"`, 1), false},
		{200, valid + "{}", false}, {200, valid + strings.Repeat(" ", 1<<20), false},
		{200, "null", false}, {307, "private", false}, {404, "private", false},
	} {
		var calls atomic.Int32
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			var in map[string]any
			if r.Method != "POST" || r.RequestURI != "/v1/peers/macbook:desk/history" || r.Header.Get("Authorization") != "Bearer "+h.key || r.Header.Get("X-Peer-History-Token") != h.token || json.NewDecoder(r.Body).Decode(&in) != nil || len(in) != 3 || in["q"] != "private" || in["recipient_incarnation"] != "current" || in["limit"] != float64(2) {
				t.Error("unexpected history wire request")
			}
			if tc.status == 307 {
				w.Header().Set("Location", "/leak")
			}
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		}))
		h.base = s.URL + "/v1/peers/macbook:desk/history"
		data, err := h.search(t.Context(), "private", 2)
		s.Close()
		if calls.Load() != 1 || tc.ok != (err == nil) || (!tc.ok && (err != errHistory || data != nil)) || tc.ok && data == nil {
			t.Fatal("invalid response or partial disclosure")
		}
	}
}

func TestPeerHistorySyncOnlyFinalReceiptsAndBoundedReplay(t *testing.T) {
	h := historyFixture(t)
	var inbox, receipts bytes.Buffer
	for i := 1; i <= 53; i++ {
		fmt.Fprintf(&inbox, `{"recipient_session":"desk","recipient_incarnation":"current","transport_state":"queued","id":"m%d","message":"cobalt /private/test %s %s password=should-hide whsec_0123456789abcdef0123456789abcdef","ts":1}`+"\n", i, h.key, h.token)
		for n, kind := range []string{"consumed", "acknowledged"} {
			fmt.Fprintf(&receipts, `{"recipient_incarnation":"current","id":"m%d","kind":"%s","ts":%d}`+"\n", i, kind, n+2)
		}
	}
	page, err := h.finalized(inbox.Bytes(), receipts.Bytes(), 0)
	if err != nil || len(page.batch) != 32 || page.batch[0].ID != "m53" || page.next != 22 {
		t.Fatal("wrong newest batch")
	}
	rest, err := h.finalized(inbox.Bytes(), receipts.Bytes(), page.next)
	if err != nil || len(rest.batch) != 21 || rest.batch[0].ID != "m21" || rest.next != 0 {
		t.Fatal("older ACKs starved")
	}
	next := historyFixture(t)
	next.scrub, err = redact.New(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	replay, err := next.finalized(inbox.Bytes(), receipts.Bytes(), 0)
	if err != nil || replay.batch[0] != page.batch[0] {
		t.Fatal("replay changed")
	}
	safe := page.batch[0].Message
	for _, s := range []string{"/private", h.key, h.token, "should-hide", "whsec_", "#"} {
		if strings.Contains(safe, s) || !strings.Contains(safe, "cobalt") {
			t.Fatal("redaction failed")
		}
	}
	first := strings.Split(inbox.String(), "\n")[0] + "\n"
	lines := strings.Split(receipts.String(), "\n")
	consumed, ack := lines[0]+"\n", lines[1]+"\n"
	both := consumed + ack
	for _, tc := range []struct {
		message, events string
		refuse          bool
	}{
		{first, "", false}, {first, consumed, false}, {first, strings.ReplaceAll(both, "current", "old"), false},
		{first, strings.Replace(ack, "current", "old", 1), false},
		{strings.Replace(first, `"ts":1`, `"ts":0.5`, 1), both, false},
		{first, strings.Replace(both, `"ts":3`, `"ts":2`, 1), false},
		{first, ack, true}, {first, ack + consumed, true}, {first + first, both, true},
		{strings.Replace(first, "desk", "other", 1), both, true},
		{strings.Replace(first, `"ts"`, `"workspace":"client","ts"`, 1), both, true},
		{first, "{", true},
	} {
		got, err := h.finalized([]byte(tc.message), []byte(tc.events), 0)
		if (err != nil) != tc.refuse || len(got.batch) > 0 {
			t.Fatal("invalid finalization")
		}
	}
}

func TestPeerHistorySnapshotRejectsLinksAndPartialWrites(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".hev", "peers", "inbox")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	o := historyFixture(t).owner
	path := filepath.Join(dir, "desk.jsonl")
	for _, s := range []string{"{}\n", "{"} {
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, ok := o.HistorySnapshot(); ok != strings.HasSuffix(s, "\n") {
			t.Fatal("wrong snapshot boundary")
		}
	}
	if err := os.Symlink(path, path+".receipts.jsonl"); err != nil {
		t.Skip("symlinks unavailable")
	}
	if _, _, ok := o.HistorySnapshot(); ok {
		t.Fatal("followed a link")
	}
}

func TestPeerHistoryErrorsPreserveActionWithoutOutput(t *testing.T) {
	h := historyFixture(t)
	for status, want := range map[int]error{
		400: errHistory, 401: errHistory, 403: errHistory, 404: errHistory,
		409: errHistoryConflict, 429: errHistoryTemporary, 503: errHistoryTemporary,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Retry-After", "secret")
				w.WriteHeader(status)
				fmt.Fprintf(w, `{"accepted":1,"error":"secret %s %s"}`, h.key, h.token)
			}))
			defer srv.Close()
			h.base = srv.URL
			var out bytes.Buffer
			page := historyPage{batch: []historyMessage{{ID: "one", Message: "cobalt", Sent: 1000, Consumed: 2000, Ack: 3000}}}
			if err := h.writePage(t.Context(), &out, page, true); err != want || out.Len() != 0 {
				t.Fatal("upload error changed action or emitted counts")
			}
			for _, asJSON := range []bool{false, true} {
				if err := h.writeSearch(t.Context(), &out, "private", 1, asJSON); err != want || out.Len() != 0 {
					t.Fatal("search error changed action or emitted data")
				}
			}
			if calls.Load() != 3 {
				t.Fatal("unexpected automatic retry")
			}
		})
	}
}
