package kitcapture

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/hev/kit/internal/platformops"
)

// The deferred ledger is how a full outbox never loses a batch. When the
// outbox refuses a batch (ErrFull), its rows are already in the local
// archive; the ledger records which sessions they belong to, durably, in
// .deferred.json beside the batches. Once the API drains the outbox, the
// drainer re-reads those sessions from the archive and queues them again
// (Archive.Requeue). Rows are upserts by id, so sending a session's full
// current state again is safe even when part of it was sent before.
//
// The ledger is bounded by MaxDeferredSessions. Past the bound it stops
// naming sessions and sets Overflow, which asks Requeue to walk every
// session in the archive, in id order, from a resume cursor (Cursor).

// MaxDeferredSessions bounds how many sessions the ledger names.
const MaxDeferredSessions = 50_000

// maxDeferredDeletes is how far past MaxDeferredSessions the ledger still
// names a refused delete. A delete cannot fold into the overflow walk: the
// walk reads the archive, and a deleted session is no longer in it. Past
// this hard bound Defer returns ErrLedgerFull, which capture reports.
const maxDeferredDeletes = 10_000

// ErrLedgerFull is Defer's answer when even a delete cannot be named.
var ErrLedgerFull = errors.New("kit outbox deferred ledger is full")

// KindAll marks a deferred session whose row kinds (chunks, blocks and the
// session row) should all be queued again from the archive: a seed from
// `hev d requeue`, or an overflow walk. It never stands for a delete,
// which the archive cannot replay and the ledger records by itself.
const KindAll = "all"

type deferredEntry struct {
	Kinds []string `json:"kinds"`
	// Gen is the ledger generation that last touched the entry. Requeue
	// resolves an entry only if no refusal touched it after Requeue read
	// the session from the archive.
	Gen int64 `json:"gen"`
}

type deferredLedger struct {
	Version  int       `json:"version"`
	Gen      int64     `json:"gen"`
	Since    time.Time `json:"since,omitzero"`
	Overflow bool      `json:"overflow,omitempty"`
	Cursor   string    `json:"cursor,omitempty"`
	// Walk counts overflow restarts; a walk advances Cursor only while
	// Walk is unchanged.
	Walk     int64                    `json:"walk,omitempty"`
	Sessions map[string]deferredEntry `json:"sessions"`
	Refused  int64                    `json:"refused_batches"`
	LastAt   time.Time                `json:"last_refused_at,omitzero"`
}

func (l *deferredLedger) empty() bool { return !l.Overflow && len(l.Sessions) == 0 }

// DeferredState summarises the ledger for status lines.
type DeferredState struct {
	Sessions int       // sessions waiting to be queued again from the archive
	Overflow bool      // every archive session will be queued again
	Since    time.Time // oldest unresolved refusal
	Refused  int64     // batches refused since the ledger was last empty
	LastAt   time.Time // last refusal
}

func (o *Outbox) deferredPath() string { return filepath.Join(o.dir, ".deferred.json") }

func (o *Outbox) withLedger(write bool, fn func(*deferredLedger) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	unlock, err := lockFile(ctx, filepath.Join(o.dir, ".deferred.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	l := &deferredLedger{Version: 1, Sessions: map[string]deferredEntry{}}
	raw, err := os.ReadFile(o.deferredPath())
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(raw, l); err != nil {
			// A damaged ledger must not stop capture or forget work: treat
			// it as an overflow, which re-walks the whole archive.
			l = &deferredLedger{Version: 1, Sessions: map[string]deferredEntry{}, Overflow: true, Since: time.Now().UTC()}
		}
		if l.Sessions == nil {
			l.Sessions = map[string]deferredEntry{}
		}
	}
	if err := fn(l); err != nil {
		return err
	}
	if !write {
		return nil
	}
	if l.empty() {
		l.Since, l.Refused, l.LastAt, l.Cursor = time.Time{}, 0, time.Time{}, ""
	}
	body, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return platformops.WriteFileAtomic(o.deferredPath(), body, 0o600)
}

// Defer records that a batch of kind for sessionIDs was not queued. An
// empty id (rows with no session) cannot be named, so it turns the ledger
// into an overflow walk. It is called only after the rows are in the local
// archive.
func (o *Outbox) Defer(kind string, sessionIDs []string) error {
	return o.deferSessions(kind, sessionIDs, true)
}

func (o *Outbox) deferSessions(kind string, sessionIDs []string, refused bool) error {
	return o.withLedger(true, func(l *deferredLedger) error {
		now := time.Now().UTC()
		l.Gen++
		if refused {
			l.Refused++
			l.LastAt = now
		}
		if l.Since.IsZero() {
			l.Since = now
		}
		for _, id := range sessionIDs {
			if id == "" {
				o.overflow(l)
				continue
			}
			e, ok := l.Sessions[id]
			if !ok && len(l.Sessions) >= MaxDeferredSessions {
				if kind != KindDelete {
					o.overflow(l)
					continue
				}
				if len(l.Sessions) >= MaxDeferredSessions+maxDeferredDeletes {
					return ErrLedgerFull
				}
			}
			if !containsKind(e.Kinds, kind) {
				e.Kinds = append(e.Kinds, kind)
				sort.Strings(e.Kinds)
			}
			e.Gen = l.Gen
			l.Sessions[id] = e
		}
		return nil
	})
}

// overflow restarts the full archive walk: a session the walk already
// passed may have been refused again.
func (o *Outbox) overflow(l *deferredLedger) {
	if !l.Overflow {
		o.logger().Error("kit outbox deferred ledger is at its bound; every archive session will be queued again once the API drains", "max_sessions", MaxDeferredSessions)
	}
	l.Overflow = true
	l.Cursor = ""
	l.Walk++
}

// containsKind reports whether kinds asks for kind. KindAll covers the
// archive's row kinds but not a delete: a delete must be recorded, and
// replayed, by name.
func containsKind(kinds []string, kind string) bool {
	for _, k := range kinds {
		if k == kind || (k == KindAll && kind != KindDelete) {
			return true
		}
	}
	return false
}

// Deferred reports the ledger.
func (o *Outbox) Deferred() (DeferredState, error) {
	var s DeferredState
	err := o.withLedger(false, func(l *deferredLedger) error {
		s = DeferredState{Sessions: len(l.Sessions), Overflow: l.Overflow, Since: l.Since, Refused: l.Refused, LastAt: l.LastAt}
		return nil
	})
	return s, err
}
