package secrets

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/hev/kit/internal/platformops"
)

// MetricsSnapshot excludes provider identities, caller details and credential checks.
type MetricsSnapshot struct {
	Budget                   BudgetStatus
	Batches, Hits, Throttles int
	CooldownUntil            time.Time
	Meter                    *MeterReading
}

// Metrics reads only local state. In particular LocalStatus would probe credentials,
// import peer quota and take the cross-process budget write lock.
func (c *Cache) Metrics() *MetricsSnapshot {
	c.mu.Lock()
	now := c.now()
	op := c.state["op"]
	s := &MetricsSnapshot{Batches: op.batches, Hits: op.hits, Throttles: op.rateLimited, CooldownUntil: op.reset}
	meter := c.designatedMeter
	c.mu.Unlock()
	if info, err := os.Lstat(policyPath()); err == nil && (!info.Mode().IsRegular() || info.Size() > 1<<20) {
		s.Budget.Error = "invalid policy"
		return s
	}
	p, err := hostPolicy()
	if err != nil {
		s.Budget.Error = "invalid policy"
		return s
	}
	if p.MeterHost {
		s.Meter = meter
	}
	// The ledger is atomically replaced. A missing ledger is an unused budget.
	var l ledger
	path := filepath.Join(policyDir(), "budget.json")
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		b, err := platformops.ReadPrivateFile(path, 4<<20)
		if err != nil || json.Unmarshal(b, &l) != nil {
			s.Budget.Error = "invalid ledger"
			return s
		}
	}
	s.Budget = BudgetStatus{Hourly: p.Hourly, Daily: p.Daily}
	for _, v := range l.Spends {
		age := now.Sub(v.At)
		if age < 0 || v.At.IsZero() || v.Requests < 0 || v.Requests > 1<<20 {
			s.Budget.Error = "invalid spend"
			return s
		}
		if age < 24*time.Hour {
			s.Budget.UsedDay += v.Requests
		}
		if age < time.Hour {
			s.Budget.UsedHour += v.Requests
		}
	}
	return s
}
