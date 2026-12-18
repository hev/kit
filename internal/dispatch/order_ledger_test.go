package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hev/kit/pkg/kitapi"
)

// ledgerHome isolates the dispatch root, HOME and the workspace config.
func ledgerHome(t *testing.T) {
	t.Helper()
	orchHome(t)
	t.Setenv("HEV_ORDERS_DIR", filepath.Join(t.TempDir(), "orders"))
	t.Setenv("HEV_RUN", "")
	t.Setenv("HEV_ORCHESTRATOR", "")
	if err := os.MkdirAll(Root(), 0700); err != nil {
		t.Fatal(err)
	}
	listCache.Lock()
	listCache.rows, listCache.loaded, listCache.dirty = map[string]listCacheEntry{}, false, false
	listCache.Unlock()
}

type fixtureRun struct {
	name, reply, state string
	asks               int
	forward            *Host
}

// writeRun writes a run record: meta.json (with an order-sized intake ask
// per asks), and result.json for an ended or closed run.
func writeRun(t *testing.T, r fixtureRun) string {
	t.Helper()
	dir := filepath.Join(Root(), r.name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(-2 * time.Hour)
	m := Meta{Order: Order{Name: r.name, Host: "oven", Repo: "kit", Base: "main", Harness: "claude", Reply: r.reply}, Branch: "d/" + r.name, Start: start, Forward: r.forward,
		TraceID: "0123456789abcdef0123456789abcdef"}
	for i := 0; i < r.asks; i++ {
		m.Asks = append(m.Asks, AskSpan{SpanID: fmt.Sprintf("%016x", i+1), Kind: AskIntake, Action: "dispatch", Text: strings.Repeat("order text line\n", 200), Time: start})
	}
	if err := WriteJSON(filepath.Join(dir, "meta.json"), m); err != nil {
		t.Fatal(err)
	}
	switch r.state {
	case "done":
		_ = WriteJSON(filepath.Join(dir, "result.json"), Result{Start: start, End: start.Add(time.Hour), PR: "https://github.com/hev/kit/pull/1"})
	case "closed":
		_ = WriteJSON(filepath.Join(dir, "result.json"), Result{Start: start, End: start.Add(time.Hour), ClosedAt: start.Add(90 * time.Minute), ClosedReason: "merged"})
	case "running":
		if err := writeProcessRecord(filepath.Join(dir, "supervisor.json"), os.Getpid()); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func hostedTestServer(t *testing.T, handler http.HandlerFunc) *HostedOrders {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := kitapi.New(server.URL, mirrorTestKey)
	client.Retries = 0
	return &HostedOrders{client: client, key: mirrorTestKey}
}

// A hosted 200 with no rows is an answer, not a failure: it never produces
// a reason, and a host known to publish there is covered with zero rows.
// Transport and auth failures carry a fixed, non-secret reason code.
func TestHostedInventoryEmptyAnswerVersusFailure(t *testing.T) {
	ledgerHome(t)
	cfg := Config{Hosts: map[string]Host{"mini": {SSH: "mini"}, "oven": {SSH: "oven"}, "desk": {Local: true}}}
	var states atomic.Value
	empty := hostedTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		states.Store(r.URL.Query()["state"])
		_, _ = w.Write([]byte(`{"data":[],"next_cursor":null}`))
	})
	inv, err := empty.InventoryQuery(context.Background(), cfg, HostedQuery{Host: "mini", States: []string{"running", "queued", "Bad State!"}})
	if err != nil || HostedReason(err) != "" {
		t.Fatalf("empty hosted answer was an error: %v", err)
	}
	if _, covered := inv["mini"]; covered {
		t.Fatal("a host never seen publishing must not be covered by an empty answer")
	}
	if got := states.Load().([]string); !reflect.DeepEqual(got, []string{"running", "queued"}) {
		t.Fatalf("state filter on the wire = %v", got)
	}
	RememberHostedCoverage("mini", "desk")
	inv, err = empty.Inventory(context.Background(), cfg, "mini")
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := inv["mini"]; !ok || len(r.Rows) != 0 || r.Error != "" {
		t.Fatalf("covered host with zero rows = %+v, %t", r, ok)
	}
	if _, ok := inv["desk"]; ok {
		t.Fatal("local hosts are never hosted-covered")
	}
	if _, ok := inv["oven"]; ok {
		t.Fatal("--host mini must not cover oven")
	}

	secretBody := `{"error":"denied for ` + mirrorTestKey + ` at https://kit.internal.example/v1/orders"}`
	for _, tc := range []struct {
		reason  string
		handler http.HandlerFunc
		ctx     time.Duration
	}{
		{"http 401", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401); _, _ = w.Write([]byte(secretBody)) }, 0},
		{"http 403", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(403); _, _ = w.Write([]byte(secretBody)) }, 0},
		{"http 503", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503); _, _ = w.Write([]byte(secretBody)) }, 0},
		{"redirect", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://evil.example/?key="+mirrorTestKey)
			w.WriteHeader(302)
		}, 0},
		{"decode", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`<html>` + mirrorTestKey)) }, 0},
		{"shape", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"next_cursor":null}`)) }, 0},
		{"timeout", func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, 200 * time.Millisecond},
	} {
		h := hostedTestServer(t, tc.handler)
		ctx := context.Background()
		var cancel context.CancelFunc = func() {}
		if tc.ctx > 0 {
			ctx, cancel = context.WithTimeout(ctx, tc.ctx)
		}
		_, err := h.Inventory(ctx, cfg, "mini")
		cancel()
		if err == nil || !errors.Is(err, errHostedOrders) || HostedReason(err) != tc.reason {
			t.Errorf("%s: got %v (reason %q)", tc.reason, err, HostedReason(err))
			continue
		}
		msg := err.Error()
		for _, leak := range []string{mirrorTestKey, "127.0.0.1", "http://", "https://", "evil.example", "kit.internal"} {
			if strings.Contains(msg, leak) {
				t.Errorf("%s: error %q leaks %q", tc.reason, msg, leak)
			}
		}
	}
}

// Hosted show surfaces the order's timeline from the detail endpoint.
func TestHostedShowTimeline(t *testing.T) {
	ledgerHome(t)
	cfg := Config{Hosts: map[string]Host{"mini": {SSH: "mini"}}}
	at := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	h := hostedTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/v1/orders/ledger-run") {
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name": "ledger-run", "host": "mini", "state": "running", "start": at, "status": "working",
			"updates": []kitapi.OrderUpdate{
				{Source: "journal:00000000000000b2", At: at.Add(2 * time.Minute), Outcome: "progress", Text: "tests pass " + mirrorTestKey},
				{Source: "journal:00000000000000a1", At: at.Add(time.Minute), Outcome: "note", Text: "started"},
			},
		})
	})
	r, err := h.Show(context.Background(), cfg, "mini", "ledger-run")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Journal) != 2 || r.Journal[0].Text != "started" || r.Journal[1].Outcome != "progress" {
		t.Fatalf("hosted timeline = %+v", r.Journal)
	}
	if strings.Contains(r.Journal[1].Text, mirrorTestKey) {
		t.Fatal("hosted timeline kept a key")
	}
}

// list never ships order text, applies filters before secondary files, and
// still answers show with the full metadata.
func TestListOmitsAsksFiltersEarlyAndShrinksPayload(t *testing.T) {
	ledgerHome(t)
	const runs = 120
	for i := 0; i < runs; i++ {
		state := "done"
		if i%3 == 0 {
			state = "closed"
		}
		reply := "desk/other"
		if i%10 == 0 {
			reply = "desk/me"
		}
		writeRun(t, fixtureRun{name: fmt.Sprintf("old-run-%03d", i), reply: reply, state: state, asks: 3})
	}
	writeRun(t, fixtureRun{name: "live-run", reply: "desk/me", state: "running", asks: 3})

	// Before: every row carried its asks (the embedded order text).
	full, err := Handle(Request{Action: "list"})
	if err != nil {
		t.Fatal(err)
	}
	var before []Row
	for _, row := range full.Rows {
		var m Meta
		_ = readJSON(filepath.Join(Root(), row.Name, "meta.json"), &m)
		row.Asks = m.Asks
		before = append(before, row)
	}
	oldPayload, _ := json.Marshal(Response{Rows: before, Names: full.Names})
	newPayload, _ := json.Marshal(full)
	for _, row := range full.Rows {
		if len(row.Asks) != 0 {
			t.Fatalf("list row %s carries asks", row.Name)
		}
	}
	if len(newPayload)*5 > len(oldPayload) {
		t.Fatalf("list payload %d bytes is not under a fifth of %d", len(newPayload), len(oldPayload))
	}
	visible, _ := Handle(Request{Action: "list", Filter: &ListFilter{Visible: true}})
	visiblePayload, _ := json.Marshal(visible)
	t.Logf("payload for %d runs: with asks %d bytes; without asks %d bytes; default ls view %d bytes", runs+1, len(oldPayload), len(newPayload), len(visiblePayload))

	show, err := Handle(Request{Action: "show", Name: "old-run-001"})
	if err != nil {
		t.Fatal(err)
	}
	var shown Meta
	if json.Unmarshal([]byte(show.Files["meta.json"]), &shown) != nil || len(shown.Asks) != 3 {
		t.Fatal("show must keep the asks")
	}

	var detailed []string
	var mu sync.Mutex
	listDetailHook = func(name string) { mu.Lock(); detailed = append(detailed, name); mu.Unlock() }
	t.Cleanup(func() { listDetailHook = nil })
	ledgerHome(t)
	for i := 0; i < 30; i++ {
		state := []string{"done", "closed", "done"}[i%3]
		reply := map[bool]string{true: "desk/me", false: "desk/other"}[i%5 == 0]
		writeRun(t, fixtureRun{name: fmt.Sprintf("run-%02d", i), reply: reply, state: state})
	}
	writeRun(t, fixtureRun{name: "live-run", reply: "desk/me", state: "running"})
	open, err := Handle(Request{Action: "list", Filter: &ListFilter{Reply: "desk/me", OpenOnly: true}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, row := range open.Rows {
		got = append(got, row.Name)
		if row.State == StateClosed || row.Reply != "desk/me" {
			t.Fatalf("filtered list returned %s (%s, %s)", row.Name, row.State, row.Reply)
		}
	}
	want := []string{"live-run", "run-00", "run-05", "run-15", "run-20"} // run-10 and run-25 are closed
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("open runs for desk/me = %v, want %v", got, want)
	}
	if !reflect.DeepEqual(detailed, want) {
		t.Fatalf("secondary files read for %v; excluded runs must be skipped", detailed)
	}
	if len(open.Names) != 31 {
		t.Fatalf("names must stay host-wide, got %d", len(open.Names))
	}
	if len(open.Rows) != len(want) {
		t.Fatal("unexpected rows")
	}
	byName, _ := Handle(Request{Action: "list", Filter: &ListFilter{Names: []string{"run-07"}}})
	if len(byName.Rows) != 1 || byName.Rows[0].Name != "run-07" {
		t.Fatalf("names filter = %+v", byName.Rows)
	}
	shown2, _ := Handle(Request{Action: "list", Filter: &ListFilter{Visible: true}})
	for _, row := range shown2.Rows {
		if !VisibleByDefault(row) {
			t.Fatalf("visible filter kept %s (%s)", row.Name, row.State)
		}
	}
	if _, err := HEVDRequest(Request{Action: "list", Filter: &ListFilter{Reply: "x\ny"}}); err == nil {
		t.Fatal("hevd must refuse a malformed filter")
	}
	if q, err := HEVDRequest(Request{Action: "list", Filter: &ListFilter{Reply: "desk/me"}}); err != nil || q.Filter == nil || q.Filter.Reply != "desk/me" {
		t.Fatal("hevd must carry the list filter")
	}
}

func TestListCachesTerminalRowsUntilMutation(t *testing.T) {
	ledgerHome(t)
	dir := writeRun(t, fixtureRun{name: "ended", state: "done"})
	writeRun(t, fixtureRun{name: "busy", state: "running"})
	var detailed []string
	listDetailHook = func(name string) { detailed = append(detailed, name) }
	t.Cleanup(func() { listDetailHook = nil })
	list := func() Response {
		t.Helper()
		detailed = nil
		r, err := Handle(Request{Action: "list"})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first := list()
	if !reflect.DeepEqual(detailed, []string{"busy", "ended"}) {
		t.Fatalf("first list read %v", detailed)
	}
	second := list()
	if !reflect.DeepEqual(detailed, []string{"busy"}) {
		t.Fatalf("terminal row was re-read: %v", detailed)
	}
	if !reflect.DeepEqual(first.Rows, second.Rows) {
		t.Fatal("cached row differs from a fresh one")
	}
	// A fresh process loads the persisted cache.
	listCache.Lock()
	listCache.rows, listCache.loaded = map[string]listCacheEntry{}, false
	listCache.Unlock()
	list()
	if !reflect.DeepEqual(detailed, []string{"busy"}) {
		t.Fatalf("persisted cache not used: %v", detailed)
	}
	// Any change to an input file changes the key.
	time.Sleep(10 * time.Millisecond)
	var result Result
	_ = readJSON(filepath.Join(dir, "result.json"), &result)
	result.PR = "https://github.com/hev/kit/pull/2"
	_ = WriteJSON(filepath.Join(dir, "result.json"), result)
	if r := list(); !reflect.DeepEqual(detailed, []string{"busy", "ended"}) || r.Rows[1].PR != result.PR {
		t.Fatalf("changed result not re-read: %v", detailed)
	}
	// A mutation drops the entry at once.
	list()
	if _, err := Handle(Request{Action: "close", Name: "ended", Note: "done here", Meta: Meta{Sender: "local:test"}}); err != nil {
		t.Fatal(err)
	}
	listCache.Lock()
	_, cached := listCache.rows["ended"]
	listCache.Unlock()
	if cached {
		t.Fatal("close did not invalidate the cached row")
	}
	if r := list(); r.Rows[1].State != StateClosed {
		t.Fatalf("closed run listed as %s", r.Rows[1].State)
	}
	if !exists(filepath.Join(mirrorDirtyDir(), "ended")) {
		t.Fatal("close did not mark the run for host-side mirroring")
	}
	// The cache is bounded.
	old := listCacheMax
	listCacheMax = 4
	t.Cleanup(func() { listCacheMax = old })
	for i := 0; i < 10; i++ {
		storeListRow(fmt.Sprintf("bound-%d", i), "k", Row{})
	}
	listCache.Lock()
	n := len(listCache.rows)
	listCache.Unlock()
	if n > 4 {
		t.Fatalf("cache grew to %d entries", n)
	}
}

func TestListForwardedRunsConcurrentBoundedAndTerminalSkipped(t *testing.T) {
	ledgerHome(t)
	for i := 0; i < 6; i++ {
		writeRun(t, fixtureRun{name: fmt.Sprintf("moved-%d", i), forward: &Host{SSH: fmt.Sprintf("remote-%d", i)}})
	}
	writeRun(t, fixtureRun{name: "moved-hang", forward: &Host{SSH: "remote-hang"}})
	oldRoute, oldTimeout := routeRPC, listForwardTimeout
	t.Cleanup(func() { routeRPC, listForwardTimeout = oldRoute, oldTimeout })
	listForwardTimeout = 300 * time.Millisecond
	var calls atomic.Int32
	var inFlight, peak atomic.Int32
	routeRPC = func(ctx context.Context, h Host, q Request) (Response, error) {
		calls.Add(1)
		n := inFlight.Add(1)
		defer inFlight.Add(-1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		if h.SSH == "remote-hang" {
			<-ctx.Done()
			return Response{}, ctx.Err()
		}
		time.Sleep(150 * time.Millisecond)
		start := time.Now().UTC().Add(-time.Hour)
		m := Meta{Order: Order{Name: q.Name, Host: "remote"}, Start: start}
		result := Result{Start: start, End: start.Add(time.Minute)}
		active := strings.HasSuffix(h.SSH, "-0") // one remote run still going
		if active {
			result = Result{Start: start}
		}
		mb, _ := json.Marshal(m)
		rb, _ := json.Marshal(result)
		return Response{Active: active, Files: map[string]string{"meta.json": string(mb), "result.json": string(rb)}}, nil
	}
	began := time.Now()
	r, err := Handle(Request{Action: "list"})
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(began); elapsed > 900*time.Millisecond {
		t.Fatalf("forwarded lookups took %s; they must run concurrently and be bounded", elapsed)
	}
	if peak.Load() < 2 {
		t.Fatal("forwarded lookups ran one at a time")
	}
	states := map[string]string{}
	for _, row := range r.Rows {
		states[row.Name] = row.State
	}
	if states["moved-0"] != "running" || states["moved-1"] != "done" || states["moved-hang"] != "died" {
		t.Fatalf("forwarded states = %v", states)
	}
	if calls.Load() != 7 {
		t.Fatalf("first list made %d remote calls", calls.Load())
	}
	calls.Store(0)
	if _, err := Handle(Request{Action: "list"}); err != nil {
		t.Fatal(err)
	}
	// Only the live run and the unreachable one are asked again.
	if calls.Load() != 2 {
		t.Fatalf("second list made %d remote calls; ended forwarded runs must be skipped", calls.Load())
	}
}

func TestJournalAppendDetectRedactBound(t *testing.T) {
	ledgerHome(t)
	dir := writeRun(t, fixtureRun{name: "journal-run", state: "running"})
	if err := os.MkdirAll(filepath.Join(dir, "wt", "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	// Detection: HEV_RUN, HEV_ORCHESTRATOR, then the working directory.
	if name, ok := DetectJournalTarget(filepath.Join(dir, "wt", "sub")); !ok || name != "journal-run" {
		t.Fatalf("cwd detection = %q, %t", name, ok)
	}
	if _, ok := DetectJournalTarget(t.TempDir()); ok {
		t.Fatal("detected an order outside the dispatch root")
	}
	t.Setenv("HEV_RUN", "journal-run")
	if name, _ := DetectJournalTarget(""); name != "journal-run" {
		t.Fatal("HEV_RUN not detected")
	}
	t.Setenv("HEV_RUN", "")
	t.Setenv("HEV_ORCHESTRATOR", "release-train")
	if name, _ := DetectJournalTarget(""); name != "o-release-train" {
		t.Fatal("HEV_ORCHESTRATOR not detected")
	}
	t.Setenv("HEV_ORCHESTRATOR", "")

	secrets := []string{mirrorTestKey, "hvl_0123456789abcdefghijklmnopqrstuv", "sk-or-v1-00000000111111112222222233333333", "op://vault/item/field", "/home/operator/private/notes.txt", `C:\Users\operator\secret`}
	e, err := AppendJournal("journal-run", JournalEntry{Kind: "Progress", Head: "ABCDEF1234567", Text: "tests pass; creds " + strings.Join(secrets, " "), Actor: "worker " + mirrorTestKey})
	if err != nil {
		t.Fatal(err)
	}
	if e.Kind != "progress" || e.Head != "abcdef1234567" || e.ID == "" {
		t.Fatalf("entry = %+v", e)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, JournalFile))
	for _, s := range secrets {
		if strings.Contains(string(raw), s) {
			t.Fatalf("journal kept %q", s)
		}
	}
	if !strings.Contains(string(raw), "tests pass") {
		t.Fatal("journal lost the message")
	}
	if !exists(filepath.Join(mirrorDirtyDir(), "journal-run")) {
		t.Fatal("journal append did not mark the order for mirroring")
	}
	long, err := AppendJournal("journal-run", JournalEntry{Text: strings.Repeat("é", 3000)})
	if err != nil || !long.Truncated || len(long.Text) > JournalMaxText {
		t.Fatalf("long entry: %d bytes, truncated %t, %v", len(long.Text), long.Truncated, err)
	}
	for _, bad := range []JournalEntry{
		{Text: strings.Repeat("x", JournalMaxInput+1)},
		{Text: "x", Kind: "Not A Kind"},
		{Text: "x", Head: "not-a-sha"},
		{Text: "   "},
		{Text: "x", Round: -1},
	} {
		if _, err := AppendJournal("journal-run", bad); !errors.Is(err, ErrJournalInput) {
			t.Errorf("accepted %+v: %v", bad.Kind, err)
		}
	}
	if _, err := AppendJournal("missing-run", JournalEntry{Text: "x"}); err == nil {
		t.Fatal("journaled a missing order")
	}
	// Through the RPC, as a remote `hev dispatch journal --name` sends it.
	r, err := Handle(Request{Action: "journal", Name: "journal-run", Journal: &JournalEntry{Kind: "result", Text: "PR opened", Round: 0}})
	if err != nil || r.JournalEntry == nil || r.JournalEntry.Kind != "result" {
		t.Fatalf("journal rpc = %+v, %v", r, err)
	}
	if got := readJournal(dir); len(got) != 3 {
		t.Fatalf("journal has %d entries", len(got))
	}

	// Orchestrator journal, with a round.
	s := applyOrch(t)
	oe, err := AppendJournal("o-"+s.Name, JournalEntry{Kind: "round", Round: 3, Text: "reviewed two PRs"})
	if err != nil {
		t.Fatal(err)
	}
	updates := orchestratorUpdates(s.Name)
	if len(updates) != 1 || updates[0].Source != "journal:"+oe.ID || updates[0].Text != "[round 3] reviewed two PRs" {
		t.Fatalf("orchestrator updates = %+v", updates)
	}
	// The journal file is bounded.
	big := strings.Repeat("y", JournalMaxText)
	var full error
	for i := 0; i < 2000 && full == nil; i++ {
		_, full = AppendJournal("journal-run", JournalEntry{Text: fmt.Sprintf("%d %s", i, big)})
	}
	if !errors.Is(full, ErrJournalFull) {
		t.Fatalf("journal did not stop at its bound: %v", full)
	}
	if info, _ := os.Stat(filepath.Join(dir, JournalFile)); info.Size() > journalMaxBytes {
		t.Fatalf("journal grew to %d bytes", info.Size())
	}
}

func TestMirrorUpdatesProjectJournalStatusReportAndRoundsIdempotently(t *testing.T) {
	ledgerHome(t)
	dir := writeRun(t, fixtureRun{name: "projected", state: "done"})
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("status.md", "- started\n- tests green\n\n- started\ndone\n")
	write("report.md", "\n# Added the widget and tests; PR #1 open.\n\nDetails...\n")
	if _, err := AppendJournal("projected", JournalEntry{Kind: "progress", Text: "halfway"}); err != nil {
		t.Fatal(err)
	}
	m := runMeta(t, "projected")
	count := func(updates []kitapi.OrderUpdate, prefix string) int {
		n := 0
		for _, u := range updates {
			if strings.HasPrefix(u.Source, prefix) {
				n++
			}
		}
		return n
	}
	first := mirrorUpdates(Root(), m)
	second := mirrorUpdates(Root(), m)
	if !reflect.DeepEqual(first, second) {
		t.Fatal("projection is not idempotent")
	}
	if n := count(first, "journal:"); n != 4 { // halfway + three distinct status lines
		t.Fatalf("journal updates = %d: %+v", n, first)
	}
	var statusLines, report int
	for _, u := range first {
		if u.Outcome == "status" {
			statusLines++
		}
		if u.Outcome == "report" {
			report++
			if u.Text != "Added the widget and tests; PR #1 open." {
				t.Fatalf("report summary = %q", u.Text)
			}
		}
	}
	if statusLines != 3 || report != 1 {
		t.Fatalf("status lines %d, report %d", statusLines, report)
	}
	write("status.md", "- started\n- tests green\n\n- started\ndone\n- PR opened\n")
	third := mirrorUpdates(Root(), m)
	if len(third) != len(first)+1 {
		t.Fatalf("one new status line produced %d new updates", len(third)-len(first))
	}
	seen := map[string]bool{}
	for _, u := range third {
		k := updateKey(u)
		if seen[k] {
			t.Fatalf("duplicate update %+v", u)
		}
		seen[k] = true
	}

	s := applyOrch(t)
	for i, text := range []string{"Round one: reviewed.", "Round two: merged #12."} {
		rd := filepath.Join(OrchestratorDir(s.Name), "rounds", fmt.Sprintf("%03d", i+1))
		if err := os.MkdirAll(rd, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rd, "reply.md"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ou := orchestratorUpdates(s.Name)
	if !reflect.DeepEqual(ou, orchestratorUpdates(s.Name)) || count(ou, "round:") != 2 || ou[1].Text != "Round two: merged #12." {
		t.Fatalf("round updates = %+v", ou)
	}
	// show carries the same timeline, oldest first.
	r, err := Handle(Request{Action: "show", Name: "projected"})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Journal) != len(third) {
		t.Fatalf("show journal has %d entries, want %d", len(r.Journal), len(third))
	}
	for i := 1; i < len(r.Journal); i++ {
		if r.Journal[i].At.Before(r.Journal[i-1].At) {
			t.Fatal("show journal is not ordered")
		}
	}
	or, err := Handle(Request{Action: "show", Name: "o-" + s.Name})
	if err != nil || count(or.Journal, "round:") != 2 {
		t.Fatalf("orchestrator show journal = %+v, %v", or.Journal, err)
	}
}

type mirrorCapture struct {
	mu      sync.Mutex
	puts    []kitapi.MirroredOrder
	auth    []string
	fail    int
	sources map[string]int
}

func (c *mirrorCapture) server(t *testing.T) *httptest.Server {
	t.Helper()
	c.sources = map[string]int{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.Path != "/v1/orders/mirror" {
			w.WriteHeader(404)
			return
		}
		var o kitapi.MirroredOrder
		if err := json.NewDecoder(r.Body).Decode(&o); err != nil {
			w.WriteHeader(400)
			return
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.auth = append(c.auth, r.Header.Get("Authorization"))
		if c.fail > 0 {
			c.fail--
			w.WriteHeader(503)
			return
		}
		if len(o.Updates) > 32 {
			w.WriteHeader(400)
			return
		}
		c.puts = append(c.puts, o)
		for _, u := range o.Updates {
			c.sources[u.Source]++
		}
		w.WriteHeader(204)
	}))
	t.Cleanup(s.Close)
	return s
}

func (c *mirrorCapture) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.puts)
}

// hevd publishes with this host's own binding, on transitions and by sweep,
// replays after failures and restarts, and never re-sends acknowledged work.
func TestHostMirrorPublishesReplaysAndStaysQuiet(t *testing.T) {
	ledgerHome(t)
	var c mirrorCapture
	server := c.server(t)
	mirrorConfig(t, fmt.Sprintf("[kit]\napi=%q\nkey=%q\n", server.URL, mirrorTestKey))
	dir := writeRun(t, fixtureRun{name: "hosted-run", state: "done"})
	_ = os.WriteFile(filepath.Join(dir, "status.md"), []byte("- one\n- two\n"), 0600)
	_ = os.WriteFile(filepath.Join(dir, "order.md"), []byte("# Build the thing\n"), 0600)
	if _, err := AppendJournal("hosted-run", JournalEntry{Text: "progress " + mirrorTestKey}); err != nil {
		t.Fatal(err)
	}
	c.fail = 1
	if err := (&HostMirror{}).Pass(context.Background()); err == nil {
		t.Fatal("failed publish reported success")
	}
	if !exists(filepath.Join(mirrorDirtyDir(), "hosted-run")) {
		t.Fatal("failed publish dropped its replay marker")
	}
	if !HostMirrors("") {
		t.Fatal("heartbeat not written")
	}
	// A restarted hevd replays it.
	if err := (&HostMirror{}).Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.count() != 1 || exists(filepath.Join(mirrorDirtyDir(), "hosted-run")) {
		t.Fatalf("replay: %d puts, marker left %t", c.count(), exists(filepath.Join(mirrorDirtyDir(), "hosted-run")))
	}
	c.mu.Lock()
	got := c.puts[0]
	for _, a := range c.auth {
		if a != "Bearer "+mirrorTestKey {
			t.Fatalf("authorization %q is not this host's binding", a)
		}
	}
	c.mu.Unlock()
	if got.Name != "hosted-run" || got.State != "done" || got.Title != "Build the thing" {
		t.Fatalf("snapshot = %+v", got)
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), mirrorTestKey) {
		t.Fatal("published payload carries the key")
	}
	if len(got.Updates) < 4 { // result, journal, two status lines
		t.Fatalf("updates = %+v", got.Updates)
	}
	// Clean terminal records stay quiet across passes and restarts.
	for i := 0; i < 2; i++ {
		if err := (&HostMirror{}).Pass(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if c.count() != 1 {
		t.Fatalf("clean record re-published: %d puts", c.count())
	}
	// A journal entry is one new update in one batch.
	if _, err := AppendJournal("hosted-run", JournalEntry{Kind: "result", Text: "merged"}); err != nil {
		t.Fatal(err)
	}
	if err := (&HostMirror{}).Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	last := c.puts[len(c.puts)-1]
	for src, n := range c.sources {
		if n != 1 {
			t.Errorf("update %s sent %d times", src, n)
		}
	}
	c.mu.Unlock()
	if c.count() != 2 || len(last.Updates) != 1 || last.Updates[0].Outcome != "result" {
		t.Fatalf("incremental publish = %d puts, %+v", c.count(), last.Updates)
	}
	// The verify pass restores a row the service lost.
	old := hostMirrorHosted
	t.Cleanup(func() { hostMirrorHosted = old })
	hostMirrorHosted = func(context.Context, mirrorSignIn, string) (map[string]bool, error) { return map[string]bool{}, nil }
	if err := (&HostMirror{}).Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.count() != 3 {
		t.Fatalf("lost row was not re-published: %d puts", c.count())
	}
}

func TestHostMirrorBoundsBacklogAndBackfill(t *testing.T) {
	ledgerHome(t)
	var c mirrorCapture
	server := c.server(t)
	mirrorConfig(t, fmt.Sprintf("[kit]\napi=%q\nkey=%q\n", server.URL, mirrorTestKey))
	for i := 0; i < 50; i++ {
		dir := writeRun(t, fixtureRun{name: fmt.Sprintf("old-%02d", i), state: "done"})
		// Older than the sweep window: only a backfill publishes them.
		old := time.Now().Add(-30 * 24 * time.Hour)
		_ = os.Chtimes(dir, old, old)
	}
	if err := (&HostMirror{}).Pass(context.Background()); err != nil || c.count() != 0 {
		t.Fatalf("sweep published old records: %d, %v", c.count(), err)
	}
	r, err := Handle(Request{Action: "mirror-backfill"})
	if err != nil || !strings.Contains(r.Message, "queued 50") || !r.HostMirrored {
		t.Fatalf("backfill = %+v, %v", r, err)
	}
	hm := &HostMirror{}
	if err := hm.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.count() != hostMirrorPerPass {
		t.Fatalf("one pass published %d; the bound is %d", c.count(), hostMirrorPerPass)
	}
	if err := hm.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if c.count() != 50 {
		t.Fatalf("backfill finished with %d of 50", c.count())
	}
}

// A host without its own [kit] binding never publishes, whatever is
// queued, and refuses a backfill. The key is only ever this host's.
func TestHostMirrorWithoutBindingNeverPublishes(t *testing.T) {
	ledgerHome(t)
	mirrorConfig(t, "[capture]\n")
	old := hostMirrorPublish
	t.Cleanup(func() { hostMirrorPublish = old })
	hostMirrorPublish = func(context.Context, mirrorSignIn, kitapi.MirroredOrder) error {
		t.Error("published without a binding")
		return nil
	}
	writeRun(t, fixtureRun{name: "unbound", state: "done"})
	MarkMirrorDirty("unbound")
	if err := (&HostMirror{}).Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if HostMirrors("") || exists(mirrorHeartbeatPath()) {
		t.Fatal("unbound host claims to mirror")
	}
	if _, err := Handle(Request{Action: "mirror-backfill"}); err == nil {
		t.Fatal("unbound host accepted a backfill")
	}
	// A request carries no key, so a sender cannot lend one.
	raw, _ := json.Marshal(Request{Action: "mirror-backfill", Journal: &JournalEntry{Text: "x"}, Filter: &ListFilter{}})
	if strings.Contains(string(raw), "key") {
		t.Fatalf("request wire has a key field: %s", raw)
	}
	// A workspace whose binding exists elsewhere in the file is not borrowed.
	mirrorConfig(t, fmt.Sprintf("[workspaces.client.kit]\napi=%q\nkey=%q\n", "https://client.example", mirrorTestKey))
	if err := (&HostMirror{}).Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestOrchestratorMirrorSnapshot(t *testing.T) {
	ledgerHome(t)
	s := applyOrch(t)
	order, ws := readOrchestratorMirror(s.Name)
	if order == nil || order.Name != "o-"+s.Name || order.Host != "test-host" || ws != "hev" {
		t.Fatalf("orchestrator snapshot = %+v, %q", order, ws)
	}
	if !wireLabel.MatchString(order.State) || !mirrorActive(order.State) && order.EndedAt.IsZero() {
		t.Fatalf("orchestrator state %q is not on the hosted vocabulary", order.State)
	}
	for in, want := range map[string]string{"complete": "done", "handed-off": "done", "stopped": "halted", "broken": "failed", "waiting": "running", "paused": "running"} {
		if got := orchestratorWireState(in); got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
	row := (hostedOrder{Row: Row{Meta: Meta{Order: Order{Name: "o-" + s.Name}}}}).row()
	if row.Kind != "orch" {
		t.Fatal("hosted o-NAME rows must list as orchestrators")
	}
}
