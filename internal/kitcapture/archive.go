package kitcapture

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/hev/kit/internal/filearchive"
	"github.com/hev/kit/internal/layer"
	"github.com/hev/kit/internal/trace"
)

// Archive is the capture target of a signed-in machine: the local file
// archive, with every change also queued for the kit API. Reads are the
// local archive's.
type Archive struct {
	*filearchive.Store
	Outbox *Outbox
	// AuthorID and AuthorName label session rows, as on a Layer client;
	// the kit API overwrites them from the key.
	AuthorID, AuthorName string
}

// New wraps the local archive files with outbox.
func New(files *filearchive.Store, outbox *Outbox) *Archive {
	return &Archive{Store: files, Outbox: outbox}
}

// Write stores chunks locally and queues them.
func (a *Archive) Write(rows []layer.Row) (layer.WriteResult, error) {
	res, err := a.Store.Write(rows)
	if err != nil {
		return res, err
	}
	return res, a.deferFull(KindChunks, sessionIDsOfChunks(rows), EnqueueRows(a.Outbox, KindChunks, rows))
}

// WriteBlocks stores blocks locally and queues them.
func (a *Archive) WriteBlocks(rows []trace.BlockRow) (layer.WriteResult, error) {
	res, err := a.Store.WriteBlocks(rows)
	if err != nil {
		return res, err
	}
	a.Outbox.images.remember(rows)
	return res, a.deferFull(KindBlocks, sessionIDsOfBlocks(rows), EnqueueRows(a.Outbox, KindBlocks, rows))
}

// WriteSessions stores session rows locally, then queues the rows as the
// local archive now holds them: the archive merges a write into what it
// had (outcomes, summaries), and the API, which upserts whole rows, must
// get the merged row.
func (a *Archive) WriteSessions(rows []trace.SessionRow) (layer.WriteResult, error) {
	if a.AuthorID != "" {
		rows = append([]trace.SessionRow(nil), rows...)
		for i := range rows {
			rows[i].AuthorID, rows[i].AuthorName = a.AuthorID, a.AuthorName
		}
	}
	res, err := a.Store.WriteSessions(rows)
	if err != nil {
		return res, err
	}
	return res, a.queueSessions(idsOf(rows))
}

// PatchSessionSummaries patches locally and queues the patched rows.
func (a *Archive) PatchSessionSummaries(rows []trace.SessionRow) (layer.WriteResult, error) {
	res, err := a.Store.PatchSessionSummaries(rows)
	if err != nil || res.RowsUpserted == 0 {
		return res, err
	}
	return res, a.queueSessions(idsOf(rows))
}

// DeleteSessionArchive deletes locally and queues the delete.
func (a *Archive) DeleteSessionArchive(id string) error {
	if err := a.Store.DeleteSessionArchive(id); err != nil {
		return err
	}
	return a.deferFull(KindDelete, []string{id}, a.Outbox.EnqueueDelete(id))
}

func idsOf(rows []trace.SessionRow) []string {
	ids := make([]string, 0, len(rows))
	for _, r := range rows {
		id := r.ID
		if id == "" {
			id = r.SessionID
		}
		ids = append(ids, id)
	}
	return ids
}

// queueSessions queues the stored rows for ids.
func (a *Archive) queueSessions(ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	stored, err := a.Store.ListSessionRows(-1, []any{"id", "In", ids})
	if err != nil {
		return err
	}
	return a.deferFull(KindSessions, ids, EnqueueRows(a.Outbox, KindSessions, stored))
}

// PatchOutcomes patches locally and queues the patched row.
func (a *Archive) PatchOutcomes(ctx context.Context, row trace.SessionRow) error {
	if err := a.Store.PatchOutcomes(ctx, row); err != nil {
		return err
	}
	return a.queueSessions(idsOf([]trace.SessionRow{row}))
}

// deferFull keeps capture going when the outbox is full without losing the
// batch: the rows are in the local archive, and their sessions go into the
// deferred ledger so Requeue queues them again once the outbox drains. A
// batch that cannot be recorded either is an error the capture cycle
// reports. EnqueueRows stops at the first refusal, so the ledger names
// every session of the call, not only the refused batch's.
func (a *Archive) deferFull(kind string, sessionIDs []string, err error) error {
	if !errors.Is(err, ErrFull) {
		return err
	}
	if derr := a.Outbox.Defer(kind, sessionIDs); derr != nil {
		return errors.Join(err, derr)
	}
	return nil
}

// Codex can use the transcript filename plus line number as a fallback
// turn ID. Keep joins stable without sending the local path to the service.
func hostedTurnID(id string) string {
	if !strings.ContainsAny(id, "/\\") {
		return id
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
}

// Project only the outgoing copy. Local indexing still needs source paths.
// Apply this at enqueue so imports and deferred rows follow the same rule.
func hostedRows[T any](rows []T) []T {
	switch batch := any(rows).(type) {
	case []layer.Row:
		out := slices.Clone(batch)
		for i := range out {
			out[i].SourcePath = ""
			out[i].TurnUUID = hostedTurnID(out[i].TurnUUID)
			out[i].ParentUUID = hostedTurnID(out[i].ParentUUID)
		}
		return any(out).([]T)
	case []trace.BlockRow:
		out := slices.Clone(batch)
		for i := range out {
			out[i].TurnUUID = hostedTurnID(out[i].TurnUUID)
		}
		return any(out).([]T)
	}
	return rows
}
