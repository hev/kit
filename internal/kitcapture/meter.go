package kitcapture

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/hev/kit/pkg/kitapi"
)

// meterEvery is how often a drain logs its upload rate at INFO.
const meterEvery = time.Minute

// uploadMeter totals a drain's ingest requests between two INFO lines: a
// fixed set of counters, so it never grows however long the drain runs.
type uploadMeter struct {
	mu                    sync.Mutex
	since                 time.Time
	requests, failed      int
	rows, bytes           int
	total, slowest        time.Duration
	inFlight, maxInFlight int
}

func (m *uploadMeter) begin() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.since.IsZero() {
		m.since = time.Now()
	}
	m.inFlight++
	m.maxInFlight = max(m.maxInFlight, m.inFlight)
}

func (m *uploadMeter) end(rows, bytes int, d time.Duration, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inFlight--
	m.requests++
	m.total += d
	m.slowest = max(m.slowest, d)
	if err != nil {
		m.failed++
		return
	}
	m.rows += rows
	m.bytes += bytes
}

// flush logs and resets the totals when meterEvery has passed since the
// first request they count, or at once when force is set.
func (m *uploadMeter) flush(o *Outbox, pending int, force bool) {
	m.mu.Lock()
	if m.requests == 0 || (!force && time.Since(m.since) < meterEvery) {
		m.mu.Unlock()
		return
	}
	window := time.Since(m.since)
	mean := m.total / time.Duration(m.requests)
	args := []any{
		"requests", m.requests, "failed", m.failed, "rows", m.rows, "bytes", m.bytes,
		"mean_ms", mean.Milliseconds(), "slowest_ms", m.slowest.Milliseconds(),
		"max_in_flight", m.maxInFlight, "window_s", int(window.Seconds()), "pending", pending,
	}
	m.since, m.requests, m.failed, m.rows, m.bytes = time.Time{}, 0, 0, 0, 0
	m.total, m.slowest, m.maxInFlight = 0, 0, m.inFlight
	m.mu.Unlock()
	o.logger().Info("kit outbox upload rate", args...)
}

// postSync sends one ingest request and meters it: a DEBUG line per request
// (kind, rows, bytes, duration, outcome) and the drain's INFO totals.
func (o *Outbox) postSync(ctx context.Context, c *kitapi.Client, kind string, rows int, body []byte, p kitapi.SyncProgress) (int, []int, error) {
	o.meter.begin()
	start := time.Now()
	n, rejected, err := c.PostSyncBatch(ctx, kind, body, p)
	d := time.Since(start)
	o.meter.end(rows, len(body), d, err)
	o.logger().Debug("kit outbox upload", "kind", kind, "rows", rows, "bytes", len(body),
		"ms", d.Milliseconds(), "rejected", len(rejected), "outcome", uploadOutcome(err))
	return n, rejected, err
}

// uploadOutcome names a request's result without its error text.
func uploadOutcome(err error) string {
	var e *kitapi.Error
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, kitapi.ErrUnauthorized):
		return "http_" + strconv.Itoa(http.StatusUnauthorized)
	case errors.As(err, &e):
		return "http_" + strconv.Itoa(e.Status)
	}
	return "transport"
}
