package kitcapture

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/hev/kit/internal/layer"
	"github.com/hev/kit/internal/trace"
)

// requeueBatch is how many deferred sessions one Requeue call handles.
const requeueBatch = 100

type requeueItem struct {
	id    string
	kinds []string
	gen   int64 // ledger generation of the entry; 0 for an overflow walk
	walk  bool
}

// hasRoom reports whether the outbox is below the requeue watermark (three
// quarters of either bound), so requeued sessions never crowd out capture.
func (o *Outbox) hasRoom() bool {
	u, err := o.scanUsage()
	if err != nil {
		return false
	}
	maxN, maxB := o.limits()
	return u.batches < maxN*3/4 && u.bytes < maxB*3/4
}

// Requeue queues sessions the outbox once refused again, reading their rows
// from the local archive, for at most requeueBatch sessions and only while
// the outbox has room. It returns how many sessions it queued. A session
// leaves the ledger only after its batches are durably queued and only if
// no new refusal named it meanwhile, so a crash or a full outbox at any
// point leaves it to be queued again (a repeat is an idempotent upsert).
func (a *Archive) Requeue(ctx context.Context) (int, error) {
	o := a.Outbox
	var items []requeueItem
	var overflow bool
	var cursor string
	var walkGen int64
	if err := o.withLedger(false, func(l *deferredLedger) error {
		ids := make([]string, 0, len(l.Sessions))
		for id := range l.Sessions {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids[:min(len(ids), requeueBatch)] {
			e := l.Sessions[id]
			items = append(items, requeueItem{id: id, kinds: e.Kinds, gen: e.Gen})
		}
		overflow, cursor, walkGen = l.Overflow, l.Cursor, l.Walk
		return nil
	}); err != nil {
		return 0, err
	}
	if len(items) == 0 && !overflow {
		return 0, nil
	}
	walkDone := false
	if overflow && len(items) < requeueBatch {
		all, err := a.archiveIDs()
		if err != nil {
			return 0, err
		}
		var ids []string
		for _, id := range all {
			if walkKey(id) > cursor {
				ids = append(ids, id)
			}
		}
		take := min(len(ids), requeueBatch-len(items))
		for _, id := range ids[:take] {
			items = append(items, requeueItem{id: id, kinds: []string{KindAll}, walk: true})
		}
		walkDone = take == len(ids)
	}
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.id)
	}
	sessions, err := a.Store.ListSessionRows(-1, []any{"Or", []any{
		[]any{"id", "In", ids}, []any{"session_id", "In", ids},
	}})
	if err != nil {
		return 0, err
	}
	byID := map[string][]trace.SessionRow{}
	for _, r := range sessions {
		byID[r.SessionID] = append(byID[r.SessionID], r)
		if r.ID != r.SessionID {
			byID[r.ID] = append(byID[r.ID], r)
		}
	}
	queued := 0
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return queued, err
		}
		if !o.hasRoom() {
			return queued, nil
		}
		if err := a.requeueSession(it, byID[it.id]); errors.Is(err, ErrFull) {
			return queued, nil
		} else if err != nil {
			return queued, err
		}
		if err := o.resolve(it, walkGen); err != nil {
			return queued, err
		}
		queued++
	}
	if walkDone {
		if err := o.withLedger(true, func(l *deferredLedger) error {
			// A refusal past the bound during the walk restarted it.
			if l.Overflow && l.Walk == walkGen {
				l.Overflow, l.Cursor = false, ""
			}
			return nil
		}); err != nil {
			return queued, err
		}
	}
	return queued, nil
}

// resolve takes a requeued session off the ledger, or moves the overflow
// walk's cursor past it.
func (o *Outbox) resolve(it requeueItem, walkGen int64) error {
	return o.withLedger(true, func(l *deferredLedger) error {
		if it.walk {
			if l.Overflow && l.Walk == walkGen {
				l.Cursor = walkKey(it.id)
			}
			return nil
		}
		if e, ok := l.Sessions[it.id]; ok && e.Gen == it.gen {
			delete(l.Sessions, it.id)
		}
		return nil
	})
}

// requeueSession queues one session's deferred kinds from the archive in
// capture order: a refused delete first, then chunks, blocks and the
// session row last so a session never arrives before its blocks.
func (a *Archive) requeueSession(it requeueItem, sessions []trace.SessionRow) error {
	o := a.Outbox
	want := func(kind string) bool { return containsKind(it.kinds, kind) }
	// A delete is replayed even beside KindAll; the archive rows queued
	// after it are whatever the session holds now (none, unless it was
	// captured again after the delete).
	if want(KindDelete) && it.id != "" {
		if err := o.enqueue(KindDelete, deleteBody(it.id), true); err != nil {
			return err
		}
	}
	if want(KindChunks) {
		// Exact read: this also finds sessionless chunks (id "") and
		// instruction-<version> chunks, which have no session row.
		chunks, err := a.Store.ChunkRowsOf(it.id)
		if err != nil {
			return err
		}
		if err := enqueueRows(o, KindChunks, chunks, true); err != nil {
			return err
		}
	}
	if it.id == "" {
		return nil // sessionless rows are chunks only
	}
	if want(KindBlocks) {
		blocks, err := a.Store.ListBlockRows(it.id)
		if err != nil {
			return err
		}
		if err := enqueueRows(o, KindBlocks, blocks, true); err != nil {
			return err
		}
	}
	if want(KindSessions) && len(sessions) > 0 {
		if err := enqueueRows(o, KindSessions, sessions, true); err != nil {
			return err
		}
	}
	return nil
}

// archiveIDs lists, sorted and distinct, every id the archive holds rows
// for: session rows, and chunk or block files with no session row
// (instruction chunks, and "" for chunks that name no session). The
// overflow walk and DeferSince go over all of them, so no archived row is
// out of their reach.
func (a *Archive) archiveIDs() ([]string, error) {
	rows, err := a.Store.ListSessionRows(-1, nil)
	if err != nil {
		return nil, err
	}
	ids, err := a.Store.RowSessionIDs()
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		ids = append(ids, sessionIDOf(r))
	}
	sort.Strings(ids)
	return compactStrings(ids), nil
}

// walkKey orders an id for the overflow walk's cursor. The cursor starts
// at "", so the empty id (sessionless chunks) walks as "\x00", which no
// real session id is and which sorts before all of them.
func walkKey(id string) string {
	if id == "" {
		return "\x00"
	}
	return id
}

func sessionIDOf(r trace.SessionRow) string {
	if r.SessionID != "" {
		return r.SessionID
	}
	return r.ID
}

func compactStrings(s []string) []string {
	out := s[:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// sessionIDsOfChunks names the sessions of chunk rows ("" for a row with
// none, which Defer turns into an overflow walk).
func sessionIDsOfChunks(rows []layer.Row) []string {
	return uniqueIDs(len(rows), func(i int) string { return rows[i].SessionID })
}

func sessionIDsOfBlocks(rows []trace.BlockRow) []string {
	return uniqueIDs(len(rows), func(i int) string { return rows[i].SessionID })
}

func uniqueIDs(n int, at func(int) string) []string {
	seen := map[string]bool{}
	var out []string
	for i := 0; i < n; i++ {
		id := at(i)
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// DeferSince records every archive session with activity at or after since
// in the deferred ledger, to be queued again from the archive once the
// outbox drains. It recovers batches an older kit refused at a full outbox
// without recording them. It returns how many sessions it recorded.
func (a *Archive) DeferSince(since time.Time) (int, error) {
	rows, err := a.Store.ListSessionRows(-1, nil)
	if err != nil {
		return 0, err
	}
	cut := since.UnixMilli()
	var ids []string
	hasRow := map[string]bool{}
	for _, r := range rows {
		id := sessionIDOf(r)
		hasRow[id] = true
		if max(r.End, r.Start) >= cut {
			ids = append(ids, id)
		}
	}
	// Rows with no session row (instruction chunks, sessionless chunks,
	// blocks whose session row never landed) are dated by their chunks; one
	// with no readable time is recorded, to be safe.
	others, err := a.Store.RowSessionIDs()
	if err != nil {
		return 0, err
	}
	for _, id := range others {
		if hasRow[id] {
			continue
		}
		recent, err := a.chunksSince(id, since)
		if err != nil {
			return 0, err
		}
		if recent {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	ids = compactStrings(ids)
	if len(ids) == 0 {
		return 0, nil
	}
	return len(ids), a.Outbox.deferSessions(KindAll, ids, false)
}

// chunksSince reports whether id has a chunk stamped at or after since, or
// a chunk (or no chunk) whose time cannot be read.
func (a *Archive) chunksSince(id string, since time.Time) (bool, error) {
	chunks, err := a.Store.ChunkRowsOf(id)
	if err != nil || len(chunks) == 0 {
		return err == nil, err
	}
	for _, c := range chunks {
		ts, err := time.Parse(time.RFC3339Nano, c.TS)
		if err != nil || !ts.Before(since) {
			return true, nil
		}
	}
	return false, nil
}
