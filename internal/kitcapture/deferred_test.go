package kitcapture_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/hev/kit/internal/kitcapture"
	"github.com/hev/kit/internal/layer"
	"github.com/hev/kit/internal/trace"
	"github.com/hev/kit/pkg/kitapi/kitapitest"
)

// drainAll alternates drains and requeues, as the daemon's Drainer does
// once the API answers, until nothing is queued or deferred.
func drainAll(t *testing.T, a *kitcapture.Archive, srv *kitapitest.Server) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < 20; i++ {
		if _, err := a.Outbox.Drain(ctx, srv.Client(key), nil); err != nil {
			t.Fatalf("drain: %v", err)
		}
		if _, err := a.Requeue(ctx); err != nil {
			t.Fatalf("requeue: %v", err)
		}
		pending, _ := a.Outbox.Pending()
		d, _ := a.Outbox.Deferred()
		if len(pending) == 0 && d.Sessions == 0 && !d.Overflow {
			return
		}
	}
	t.Fatal("outbox and deferred ledger never emptied")
}

// serverHas asserts the server holds what the local archive holds for id:
// the session row, every block and every chunk.
func serverHas(t *testing.T, a *kitcapture.Archive, srv *kitapitest.Server, id string) {
	t.Helper()
	rows, err := srv.Traces.ListSessionRows(-1, []any{"session_id", "In", []string{id}})
	if err != nil || len(rows) != 1 {
		t.Errorf("server sessions for %s = %d, %v", id, len(rows), err)
	}
	local, _ := a.Store.ListBlockRows(id)
	remote, _ := srv.Traces.ListBlockRows(id)
	if len(local) == 0 || len(remote) != len(local) {
		t.Errorf("blocks for %s: server %d, local %d", id, len(remote), len(local))
	}
	lc, _ := a.Store.SessionRows(id)
	rc, _ := srv.Traces.SessionRows(id)
	if len(lc) == 0 || len(rc) != len(lc) {
		t.Errorf("chunks for %s: server %d, local %d", id, len(rc), len(lc))
	}
}

// Rule: a batch the full outbox refuses is never lost. Its sessions are
// recorded durably, and once the API drains they reach the server from the
// archive. Sessions that queued normally are not recorded.
func TestFullOutboxLosesNothing(t *testing.T) {
	srv := kitapitest.New(t, key, ada)
	a := newArchive(t)
	a.Outbox.MaxBatches = 4
	a.Outbox.Logger = slog.New(slog.NewTextHandler(&syncBuffer{}, nil))
	srv.SetDown(true)

	capture(t, a, "s1", "fits")             // 3 batches queued
	capture(t, a, "s2", "partly refused")   // sessions queued, blocks and chunks refused
	capture(t, a, "s3", "refused outright") // all refused
	if n, _ := a.Outbox.Refused(); n == 0 {
		t.Fatal("nothing was refused; the test does not exercise a full outbox")
	}
	d, err := a.Outbox.Deferred()
	if err != nil {
		t.Fatal(err)
	}
	if d.Sessions != 2 || d.Refused == 0 || d.Since.IsZero() {
		t.Fatalf("deferred = %+v, want s2 and s3 recorded", d)
	}
	// The ledger survives a restart: a fresh Outbox on the same directory
	// reads it.
	reopened, err := kitcapture.OpenOutbox(filepath.Dir(filepath.Dir(a.Outbox.Dir())), ada.TeamID)
	if err != nil {
		t.Fatal(err)
	}
	if d2, _ := reopened.Deferred(); d2.Sessions != 2 {
		t.Fatalf("reopened ledger = %+v", d2)
	}

	// While the API is down, nothing is requeued (the drain fails first).
	if _, err := a.Outbox.Drain(context.Background(), srv.Client(key), nil); err == nil {
		t.Fatal("drain against a down API succeeded")
	}
	srv.SetDown(false)
	drainAll(t, a, srv)
	for _, id := range []string{"s1", "s2", "s3"} {
		serverHas(t, a, srv, id)
	}
}

// Rule: Requeue resolves a session only after its batches are queued. At a
// full outbox it queues nothing and keeps every entry; with room it
// resolves them.
func TestRequeueKeepsEntriesWithoutRoom(t *testing.T) {
	srv := kitapitest.New(t, key, ada)
	a := newArchive(t)
	a.Outbox.MaxBatches = 3
	a.Outbox.Logger = slog.New(slog.NewTextHandler(&syncBuffer{}, nil))
	srv.SetDown(true)
	capture(t, a, "s1", "fills the outbox")
	capture(t, a, "s2", "refused")
	n, err := a.Requeue(context.Background())
	if err != nil || n != 0 {
		t.Fatalf("requeue at the bound = %d, %v", n, err)
	}
	if d, _ := a.Outbox.Deferred(); d.Sessions != 1 {
		t.Fatalf("deferred after a requeue without room = %+v", d)
	}
	if p, _ := a.Outbox.Pending(); len(p) != 3 {
		t.Fatalf("pending = %d, want 3 (requeue must not exceed the bound)", len(p))
	}
	srv.SetDown(false)
	drainAll(t, a, srv)
	serverHas(t, a, srv, "s2")
}

// Rule: a refused delete is queued again as a delete, so a session deleted
// while the outbox was full is deleted on the server too.
func TestRequeueDelete(t *testing.T) {
	srv := kitapitest.New(t, key, ada)
	a := newArchive(t)
	capture(t, a, "gone", "deleted later")
	drainAll(t, a, srv)
	a.Outbox.MaxBatches = 1
	a.Outbox.Logger = slog.New(slog.NewTextHandler(&syncBuffer{}, nil))
	if err := a.Outbox.Enqueue(kitcapture.KindSessions, []byte(`{"rows":[]}`)); err != nil {
		t.Fatal(err) // occupies the only slot
	}
	if err := a.DeleteSessionArchive("gone"); err != nil {
		t.Fatalf("delete at a full outbox: %v", err)
	}
	if d, _ := a.Outbox.Deferred(); d.Sessions != 1 {
		t.Fatalf("deferred = %+v", d)
	}
	a.Outbox.MaxBatches = 0 // default bound
	drainAll(t, a, srv)
	if rows, _ := srv.Traces.ListSessionRows(-1, nil); len(rows) != 0 {
		t.Fatalf("server still holds %d sessions after a requeued delete", len(rows))
	}
}

// Rule: rows that name no session cannot be recorded by session, so they
// turn the ledger into a walk over every archive session, which ends once
// the walk has queued them all.
func TestOverflowWalksArchive(t *testing.T) {
	srv := kitapitest.New(t, key, ada)
	a := newArchive(t)
	capture(t, a, "w1", "one")
	capture(t, a, "w2", "two")
	drainAll(t, a, srv)
	a.Outbox.MaxBatches = 1
	a.Outbox.Logger = slog.New(slog.NewTextHandler(&syncBuffer{}, nil))
	if err := a.Outbox.Enqueue(kitcapture.KindSessions, []byte(`{"rows":[]}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Write([]layer.Row{{ID: "orphan", Text: "no session"}}); err != nil {
		t.Fatal(err)
	}
	if d, _ := a.Outbox.Deferred(); !d.Overflow {
		t.Fatalf("deferred = %+v, want an overflow walk", d)
	}
	before := srv.Requests("POST /v1/traces/sessions")
	a.Outbox.MaxBatches = 0
	drainAll(t, a, srv)
	if d, _ := a.Outbox.Deferred(); d.Overflow || d.Sessions != 0 {
		t.Fatalf("walk did not finish: %+v", d)
	}
	if srv.Requests("POST /v1/traces/sessions") == before {
		t.Fatal("the walk sent no session rows")
	}
}

// Rule: a damaged ledger never forgets work: it reads as an overflow walk.
func TestDamagedLedgerWalks(t *testing.T) {
	a := newArchive(t)
	if err := os.WriteFile(filepath.Join(a.Outbox.Dir(), ".deferred.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := a.Outbox.Deferred()
	if err != nil || !d.Overflow {
		t.Fatalf("damaged ledger = %+v, %v", d, err)
	}
}

// Rule: DeferSince records sessions active at or after the time and not
// older ones.
func TestDeferSince(t *testing.T) {
	a := newArchive(t)
	old := time.Now().Add(-48 * time.Hour).UnixMilli()
	if _, err := a.WriteSessions([]trace.SessionRow{{ID: "old", SessionID: "old", Harness: "claude", Start: old, End: old}}); err != nil {
		t.Fatal(err)
	}
	capture(t, a, "new", "recent")
	n, err := a.DeferSince(time.Now().Add(-time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("DeferSince = %d, %v; want only the recent session", n, err)
	}
	d, _ := a.Outbox.Deferred()
	if d.Sessions != 1 || d.Refused != 0 {
		t.Fatalf("deferred = %+v (a seed is not a refusal)", d)
	}
}

// Rule: Stats measures the bound and the oldest batch, and NearFull fires
// at 90% of a bound and not below.
func TestStats(t *testing.T) {
	a := newArchive(t)
	a.Outbox.MaxBatches = 10
	for i := 0; i < 8; i++ {
		if err := a.Outbox.Enqueue(kitcapture.KindSessions, []byte(`{"rows":[]}`)); err != nil {
			t.Fatal(err)
		}
	}
	st, err := a.Outbox.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if st.Batches != 8 || st.Queued != 8 || st.MaxBatches != 10 || st.MaxBytes != kitcapture.DefaultMaxBytes {
		t.Fatalf("stats = %+v", st)
	}
	if age := time.Since(st.Oldest); age < 0 || age > time.Minute {
		t.Fatalf("oldest = %v", st.Oldest)
	}
	if st.NearFull() {
		t.Fatal("80% reported near full")
	}
	if err := a.Outbox.Enqueue(kitcapture.KindSessions, []byte(`{"rows":[]}`)); err != nil {
		t.Fatal(err)
	}
	if st, _ = a.Outbox.Stats(); !st.NearFull() {
		t.Fatal("90% not reported near full")
	}
}

// Rule: every drain retry wait is positive, at most the cap, at least half
// the uncapped exponential step, and jittered.
func TestRetryWaitBounds(t *testing.T) {
	maxBackoff := 5 * time.Minute
	for failures := -1; failures <= 100; failures++ {
		base := min(maxBackoff, time.Second<<min(max(failures, 1)-1, 16))
		seen := map[time.Duration]bool{}
		for i := 0; i < 50; i++ {
			w := kitcapture.RetryWait(failures, maxBackoff)
			if w <= 0 || w > maxBackoff || w < base/2 || w > base {
				t.Fatalf("RetryWait(%d) = %v, want in [%v, %v]", failures, w, base/2, base)
			}
			seen[w] = true
		}
		if len(seen) < 2 {
			t.Fatalf("RetryWait(%d) is not jittered: %v", failures, seen)
		}
	}
}

// Rule: the daemon's drainer requeues deferred sessions by itself once the
// API answers again.
func TestDrainerRequeues(t *testing.T) {
	srv := kitapitest.New(t, key, ada)
	a := newArchive(t)
	a.Outbox.MaxBatches = 3
	a.Outbox.Logger = slog.New(slog.NewTextHandler(&syncBuffer{}, nil))
	srv.SetDown(true)
	capture(t, a, "d1", "queued")
	capture(t, a, "d2", "refused")
	srv.SetDown(false)
	c := srv.Client(key)
	d := &kitcapture.Drainer{Outbox: a.Outbox, Client: c, Interval: 10 * time.Millisecond, MaxBackoff: 20 * time.Millisecond, Requeue: a.Requeue}
	a.Outbox.Notify = d.Kick
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { d.Run(ctx); close(done) }()
	for {
		p, _ := a.Outbox.Pending()
		st, _ := a.Outbox.Deferred()
		if len(p) == 0 && st.Sessions == 0 {
			if rows, _ := srv.Traces.ListSessionRows(-1, nil); len(rows) == 2 {
				break
			}
		}
		if ctx.Err() != nil {
			t.Fatalf("drainer did not requeue: pending %d, deferred %+v", len(p), st)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	serverHas(t, a, srv, "d2")
}
