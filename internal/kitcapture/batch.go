package kitcapture

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/hev/kit/internal/layer"
	"github.com/hev/kit/pkg/kitapi"
)

const (
	drainWorkers  = 4
	batchEnvelope = len(`{"rows":[]}`)
)

type sessionKey [16]byte

// uploadRows is the most rows one request of kind may carry. Chunk rows are
// embedded on ingest, so they stay under the store's embedding batch limit;
// blocks and sessions are not embedded and use the published contract cap.
// inspect still accepts queued files up to kitapi.MaxBatchRows, and post
// splits older, larger chunk files before sending them.
func uploadRows(kind string) int {
	if kind == KindChunks {
		return layer.MaxEmbeddedWriteRows
	}
	return kitapi.MaxBatchRows
}

// combineLimit is the most rows and bytes one upload request of kind may
// carry, whether it combines several queued files or is one part of a file
// too large to send whole. The ingest server spends its time per row: blocks
// measured about 0.19 s per row on top of about 2 s per request (1 row
// 2.3 s, 34 rows / 283 KB 9.2-10 s, 120 rows / 1 MiB 24.5 s), against a
// 25 s server budget and hevd's 30 s request budget. 32 rows or 256 KiB keeps
// a blocks request near 9 s by either measure, so it finishes well under
// 15 s and an in-client retry still fits the 30 s budget. Sessions and chunks
// have no per-row measurement yet (one row: 3.9 s and 2.4 s) and are written
// row by row the same way, so they take the same limit until they do; chunks
// stay under the embedding cap either way. Whatever a limit misjudges, post
// halves a request that timed out instead of resending it whole.
func combineLimit(kind string) (rows, bytes int) {
	return min(32, uploadRows(kind)), 256 << 10
}

// oversized reports whether b alone exceeds its kind's request limit, so
// post must send it as several parts. One row over the byte limit goes as is.
func (b *queuedBatch) oversized() bool {
	maxRows, maxBytes := combineLimit(b.kind)
	return b.rows > maxRows || b.rows > 1 && b.bytes > maxBytes
}

// shrinkable reports whether a failed request may succeed smaller: it ran
// out of time (hevd's request budget, or the server's, as 503/504) while
// the drain itself is still live. Refusals, auth and billing are not size.
func shrinkable(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var e *kitapi.Error
	return errors.As(err, &e) && (e.Status == http.StatusServiceUnavailable || e.Status == http.StatusGatewayTimeout)
}

type queuedBatch struct {
	name, kind       string
	bytes, rows      int
	activity         int64
	sessions         []sessionKey
	orderKeys        []sessionKey
	invalid          bool
	segment, waiting int
	after            []*queuedBatch
	finished         bool
}

func keyFor(id string) sessionKey {
	sum := sha256.Sum256([]byte(id))
	return sessionKey(sum[:16])
}

// readBatch bounds reads even for old or damaged outbox files.
func (o *Outbox) readBatch(name string) ([]byte, error) {
	f, err := os.Open(filepath.Join(o.dir, name))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, kitapi.MaxBatchBytes+1))
}

func rowsJSON(body []byte) ([]byte, error) {
	var envelope struct {
		Rows json.RawMessage `json:"rows"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, err
	}
	if len(envelope.Rows) == 0 || envelope.Rows[0] != '[' {
		return nil, errors.New("missing rows array")
	}
	return envelope.Rows, nil
}

func (o *Outbox) inspect(name string) (*queuedBatch, error) {
	b := &queuedBatch{name: name, kind: kindOf(name)}
	body, err := o.readBatch(name)
	if err != nil {
		return nil, err
	}
	b.bytes = len(body)
	if len(body) > kitapi.MaxBatchBytes {
		b.invalid = true
		return b, nil
	}
	if b.kind == KindDelete {
		var row struct {
			SessionID string `json:"session_id"`
		}
		b.invalid = json.Unmarshal(body, &row) != nil || row.SessionID == ""
		if !b.invalid {
			b.sessions = []sessionKey{keyFor(row.SessionID)}
		}
		return b, nil
	}
	if b.kind != KindSessions && b.kind != KindBlocks && b.kind != KindChunks {
		b.invalid = true
		return b, nil
	}
	raw, err := rowsJSON(body)
	if err != nil {
		b.invalid = true
		return b, nil
	}
	type rowMetadata struct {
		SessionID string `json:"session_id"`
		ID        string `json:"id"`
		TS        string `json:"ts"`
		Start     int64  `json:"start"`
		End       int64  `json:"end"`
	}
	var rows []rowMetadata
	// Read at most one row past the cap, even if a file contains millions
	// of tiny JSON objects.
	dec := json.NewDecoder(bytes.NewReader(raw))
	_, _ = dec.Token() // rowsJSON already verified the array.
	for dec.More() && len(rows) <= kitapi.MaxBatchRows {
		rows = append(rows, rowMetadata{})
		if err := dec.Decode(&rows[len(rows)-1]); err != nil {
			b.invalid = true
			return b, nil
		}
	}
	if len(rows) > kitapi.MaxBatchRows {
		b.invalid = true
		return b, nil
	}
	b.rows = len(rows)
	sessions := make(map[sessionKey]bool)
	keys := make(map[sessionKey]bool)
	for _, r := range rows {
		b.activity = max(b.activity, r.Start, r.End)
		if t, err := time.Parse(time.RFC3339Nano, r.TS); err == nil {
			b.activity = max(b.activity, t.UnixMilli())
		}
		if r.SessionID != "" {
			k := keyFor(r.SessionID)
			if !sessions[k] {
				b.sessions = append(b.sessions, k)
				sessions[k] = true
			}
		}
		// Session keys preserve ordering across kinds. Row IDs also cover
		// legacy rows lacking a session ID.
		id := r.SessionID
		if id == "" {
			id = r.ID
		}
		if id != "" {
			k := keyFor(id)
			if !keys[k] {
				b.orderKeys = append(b.orderKeys, k)
				keys[k] = true
			}
		}
	}
	return b, nil
}

type upload struct {
	files       []*queuedBatch
	bytes, rows int
}

// fits reports whether b can join u's request without passing its kind's
// combineLimit. A file over the limit alone never combines; post splits it.
func (u *upload) fits(b *queuedBatch) bool {
	first := u.files[0]
	maxRows, maxBytes := combineLimit(first.kind)
	return !first.invalid && !b.invalid && first.kind != KindDelete &&
		first.kind == b.kind && first.rows > 0 && b.rows > 0 && u.bytes+b.bytes <= maxBytes &&
		u.rows+b.rows <= maxRows
}

func (u *upload) add(b *queuedBatch) {
	u.files = append(u.files, b)
	u.bytes += b.bytes
	u.rows += b.rows
}

// combine copies existing row encodings without changing their JSON values.
func (o *Outbox) combine(files []*queuedBatch) ([]byte, error) {
	if len(files) == 1 {
		return o.readBatch(files[0].name)
	}
	var body bytes.Buffer
	body.WriteString(`{"rows":[`)
	for _, b := range files {
		raw, err := o.readBatch(b.name)
		if err != nil {
			return nil, err
		}
		raw, err = rowsJSON(raw)
		if err != nil {
			return nil, err
		}
		rows := bytes.TrimSpace(raw[1 : len(raw)-1])
		if len(rows) == 0 {
			continue
		}
		if body.Len() > batchEnvelope-2 {
			body.WriteByte(',')
		}
		body.Write(rows)
	}
	body.WriteString(`]}`)
	if body.Len() > kitapi.MaxBatchBytes {
		return nil, errors.New("combined trace batch exceeds byte limit")
	}
	return body.Bytes(), nil
}

type uploadResult struct {
	sent, failed int
	rows         int
}

func (o *Outbox) post(ctx context.Context, c *kitapi.Client, files []*queuedBatch, p kitapi.SyncProgress) (uploadResult, error) {
	var result uploadResult
	b := files[0]
	if b.invalid {
		return o.refuse(b, "invalid or oversized trace batch")
	}
	if len(files) == 1 && b.oversized() {
		return o.postSplit(ctx, c, b, p)
	}
	body, err := o.combine(files)
	if err != nil {
		return result, errors.New("could not read a queued trace batch")
	}
	var rejected []int
	if b.kind == KindDelete {
		var row struct {
			SessionID string `json:"session_id"`
		}
		if json.Unmarshal(body, &row) != nil || row.SessionID == "" {
			return o.refuse(b, "invalid delete batch")
		}
		deleteCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err = c.DeleteSession(deleteCtx, row.SessionID)
		cancel()
		var e *kitapi.Error
		if errors.As(err, &e) && e.Status == http.StatusNotFound {
			err = nil
		}
	} else {
		p.Scanning = o.isScanning()
		rows := 0
		for _, f := range files {
			rows += f.rows
		}
		result.rows, rejected, err = o.postSync(ctx, c, b.kind, rows, body, p)
	}
	if err != nil && len(files) > 1 && shrinkable(ctx, err) {
		// The combined request ran out of time. Resending the same body
		// would time out again, so send each half (down to one file) in
		// queue order. Each half is a new body with its own stable key; no
		// file is removed until the request carrying it answered 2xx.
		return o.postHalves(ctx, c, files, p)
	}
	if err != nil {
		var e *kitapi.Error
		if !errors.As(err, &e) || e.Status/100 != 4 || kitapi.Retryable(err) || kitapi.ReadOnly(err) {
			return result, safeDrainError(err)
		}
		if len(files) == 1 {
			return o.refuse(b, refusal(e, ""))
		}
		// A refusal of the combined request does not establish that any
		// individual file is bad. Bisect until the refusal is isolated.
		return o.postHalves(ctx, c, files, p)
	}
	badRows := make(map[int]bool, len(rejected))
	total := 0
	for _, file := range files {
		total += file.rows
	}
	for _, i := range rejected {
		if i < 0 || i >= total {
			return uploadResult{}, &kitapi.Error{Status: http.StatusBadGateway, Message: "invalid rejected row index"}
		}
		badRows[i] = true
	}
	offset := 0
	for _, file := range files {
		bad := false
		for i := offset; i < offset+file.rows; i++ {
			bad = bad || badRows[i]
		}
		offset += file.rows
		if bad {
			if err := o.fail(file, "Club Kit API refused one or more rows"); err != nil {
				return result, err
			}
			result.failed++
			continue
		}
		if err := os.Remove(filepath.Join(o.dir, file.name)); err != nil {
			return result, errors.New("could not remove an accepted trace batch")
		}
		result.sent++
	}
	return result, nil
}

// postHalves sends files as two requests, the earlier half first, and stops
// at the first error so later files stay queued behind it.
func (o *Outbox) postHalves(ctx context.Context, c *kitapi.Client, files []*queuedBatch, p kitapi.SyncProgress) (uploadResult, error) {
	mid := len(files) / 2
	left, err := o.post(ctx, c, files[:mid], p)
	if err != nil {
		return left, err
	}
	right, err := o.post(ctx, c, files[mid:], p)
	return uploadResult{left.sent + right.sent, left.failed + right.failed, left.rows + right.rows}, err
}

// splitRows cuts rows into consecutive parts of at most maxRows rows and
// maxBytes bytes of request body each. A row too large for maxBytes alone
// is a part of its own. The cut depends only on the rows, so a retry after
// a restart sends the same bodies under the same idempotency keys.
func splitRows(rows []json.RawMessage, maxRows, maxBytes int) [][]json.RawMessage {
	var parts [][]json.RawMessage
	start, size := 0, batchEnvelope
	for i, row := range rows {
		n := len(row) + 1
		if i > start && (i-start >= maxRows || size+n > maxBytes) {
			parts = append(parts, rows[start:i])
			start, size = i, batchEnvelope
		}
		size += n
	}
	if start < len(rows) {
		parts = append(parts, rows[start:])
	}
	return parts
}

func rowsBody(rows []json.RawMessage) []byte {
	var body bytes.Buffer
	body.WriteString(`{"rows":[`)
	for i, row := range rows {
		if i > 0 {
			body.WriteByte(',')
		}
		body.Write(row)
	}
	body.WriteString(`]}`)
	return body.Bytes()
}

// postSplit sends one queued file over its kind's combineLimit (a chunk file
// queued before the embedding cap, or a large blocks file) as several
// requests in row order, and removes the file only after every request
// answered 2xx. Rows are upserts by ID, so a retry after a transient failure
// may safely resend earlier parts.
func (o *Outbox) postSplit(ctx context.Context, c *kitapi.Client, b *queuedBatch, p kitapi.SyncProgress) (uploadResult, error) {
	var result uploadResult
	raw, err := o.readBatch(b.name)
	if err != nil {
		return result, errors.New("could not read a queued trace batch")
	}
	if raw, err = rowsJSON(raw); err != nil {
		return o.refuse(b, "invalid or oversized trace batch")
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil || len(rows) != b.rows {
		return o.refuse(b, "invalid or oversized trace batch")
	}
	maxRows, maxBytes := combineLimit(b.kind)
	bad := false
	first := 0
	for _, part := range splitRows(rows, maxRows, maxBytes) {
		n, partBad, err := o.postPart(ctx, c, b.kind, part, p)
		result.rows += n
		bad = bad || partBad
		if err != nil {
			var e *kitapi.Error
			if !errors.As(err, &e) || e.Status/100 != 4 || kitapi.Retryable(err) || kitapi.ReadOnly(err) {
				return result, safeDrainError(err)
			}
			// The server numbers rows within the request; name the part.
			return o.refuse(b, refusal(e, fmt.Sprintf("rows %d-%d of %d", first, first+len(part)-1, len(rows))))
		}
		first += len(part)
	}
	if bad {
		if err := o.fail(b, "Club Kit API refused one or more rows"); err != nil {
			return result, err
		}
		result.failed++
		return result, nil
	}
	if err := os.Remove(filepath.Join(o.dir, b.name)); err != nil {
		return result, errors.New("could not remove an accepted trace batch")
	}
	result.sent++
	return result, nil
}

// postPart sends one part of a split file. A part that runs out of time is
// sent again as two halves in row order, down to one row.
func (o *Outbox) postPart(ctx context.Context, c *kitapi.Client, kind string, part []json.RawMessage, p kitapi.SyncProgress) (int, bool, error) {
	p.Scanning = o.isScanning()
	n, rejected, err := o.postSync(ctx, c, kind, len(part), rowsBody(part), p)
	if err != nil && len(part) > 1 && shrinkable(ctx, err) {
		mid := len(part) / 2
		left, leftBad, err := o.postPart(ctx, c, kind, part[:mid], p)
		if err != nil {
			return left, leftBad, err
		}
		right, rightBad, err := o.postPart(ctx, c, kind, part[mid:], p)
		return left + right, leftBad || rightBad, err
	}
	if err != nil {
		return 0, false, err
	}
	for _, i := range rejected {
		if i < 0 || i >= len(part) {
			return 0, false, &kitapi.Error{Status: http.StatusBadGateway, Message: "invalid rejected row index"}
		}
	}
	return n, len(rejected) > 0, nil
}

func (o *Outbox) refuse(b *queuedBatch, reason string) (uploadResult, error) {
	if err := o.fail(b, reason); err != nil {
		return uploadResult{}, err
	}
	return uploadResult{failed: 1}, nil
}

var (
	refusalCode   = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
	refusalDetail = regexp.MustCompile(`^[A-Za-z0-9 _:;,.()'"=-]{1,200}$`)
)

// refusal is the failed/ note for a non-retryable 4xx: the status, and the
// server's error code and detail when they have the shape of the ingest
// API's own (a code like invalid_rows, a detail like "row 3: needs an id"),
// so a refusal can be traced to the rule that made it. Anything else, a
// proxy's page or text naming a path, is left out: the note is kept on
// disk and logged. part names the rows a split file sent in the request.
func refusal(e *kitapi.Error, part string) string {
	why := strconv.Itoa(e.Status)
	if refusalCode.MatchString(e.Message) {
		why += " " + e.Message
		if refusalDetail.MatchString(e.Detail) {
			why += ": " + e.Detail
		}
	}
	if part != "" {
		why += "; " + part
	}
	return "Club Kit API refused trace batch (HTTP " + why + ")"
}

func (o *Outbox) fail(b *queuedBatch, reason string) error {
	dest := filepath.Join(o.dir, "failed", b.name)
	_ = os.WriteFile(dest+".error", []byte(reason+"\n"), 0o600)
	if err := os.Rename(filepath.Join(o.dir, b.name), dest); err != nil {
		_ = os.Remove(dest + ".error")
		return errors.New("could not move a refused trace batch to failed/")
	}
	o.logger().Warn("kit outbox: kept a refused trace batch in failed/; it is not sent again by itself",
		"file", b.name, "kind", b.kind, "rows", b.rows, "bytes", b.bytes, "reason", reason)
	return nil
}

func safeDrainError(err error) error {
	var e *kitapi.Error
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, kitapi.ErrUnauthorized):
		return kitapi.ErrUnauthorized
	case errors.As(err, &e):
		safe := &kitapi.Error{Status: e.Status, RetryAfter: e.RetryAfter}
		if kitapi.ReadOnly(err) {
			safe.Message = "billing_read_only"
		}
		return safe
	default:
		return errors.New("Club Kit API request failed")
	}
}
