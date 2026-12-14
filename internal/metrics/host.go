package metrics

import (
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/secrets"
)

type HostSnapshot struct {
	Started                               time.Time
	Errors                                uint64
	Dispatch                              dispatch.MetricsSnapshot
	Recoveries, FreeBytes, UploadFailures *uint64
	Backlog                               *int
}

type gauge func(string, float64)

func (s HostSnapshot) collect(now time.Time, add gauge) {
	if !s.Started.IsZero() && !now.Before(s.Started) {
		add(MetricDaemonStartTimeSeconds, float64(s.Started.Unix()))
		add(MetricDaemonUptimeSeconds, now.Sub(s.Started).Seconds())
		add(MetricDaemonErrors, float64(s.Errors))
	}
	for name, n := range map[string]*int{
		MetricDispatchQueued: s.Dispatch.Queued, MetricDispatchRunning: s.Dispatch.Running,
		MetricDispatchCapacity: s.Dispatch.Capacity, MetricDispatchFailed: s.Dispatch.Failed, MetricTraceBacklog: s.Backlog,
	} {
		if n != nil {
			add(name, float64(*n))
		}
	}
	for name, n := range map[string]*uint64{
		MetricDispatchRecoveries: s.Recoveries, MetricStorageFreeBytes: s.FreeBytes, MetricTraceUploadFailures: s.UploadFailures,
	} {
		if n != nil {
			add(name, float64(*n))
		}
	}
}

func collectSecrets(now time.Time, s *secrets.MetricsSnapshot, add gauge) {
	b := s.Budget
	if b.Error == "" && b.Hourly > 0 && b.Daily > 0 && b.UsedHour >= 0 && b.UsedDay >= b.UsedHour {
		add(MetricSecretsOPUsedHourly, float64(b.UsedHour))
		add(MetricSecretsOPHourlyPct, percentage(b.UsedHour, b.Hourly))
		add(MetricSecretsOPUsedDaily, float64(b.UsedDay))
		add(MetricSecretsOPDailyPct, percentage(b.UsedDay, b.Daily))
	}
	add(MetricSecretsOPBatches, float64(s.Batches))
	add(MetricSecretsOPCacheHits, float64(s.Hits))
	add(MetricSecretsOPThrottles, float64(s.Throttles))
	add(MetricSecretsOPCooldownSeconds, max(0, s.CooldownUntil.Sub(now).Seconds()))
	m := s.Meter
	if m == nil || len(m.Quota) > 64 || m.CheckedAt.IsZero() || now.Before(m.CheckedAt) {
		return
	}
	var q *secrets.QuotaRow
	for i := range m.Quota {
		row := &m.Quota[i]
		if row.Type != "account" || row.Action != "read_write" {
			continue
		}
		if q != nil {
			return // ambiguous windows
		}
		q = row
	}
	if q == nil || q.Limit == nil || *q.Limit <= 0 || *q.Limit > 1<<53 || (q.Used == nil && q.Remaining == nil) {
		return
	}
	limit := *q.Limit
	var used int64
	if q.Used != nil {
		used = *q.Used
	} else {
		used = limit - *q.Remaining
	}
	if used < 0 || used > limit || (q.Remaining != nil && *q.Remaining != limit-used) {
		return
	}
	age := now.Sub(m.CheckedAt)
	add(MetricSecretsOPAccountSampleAgeSeconds, age.Seconds())
	reset, err := time.Parse(time.RFC3339, q.Reset)
	if age >= 24*time.Hour || (q.Reset != "" && (err != nil || !reset.After(now))) {
		return
	}
	if err == nil {
		add(MetricSecretsOPAccountResetTimestampSeconds, float64(reset.Unix()))
	}
	add(MetricSecretsOPAccountUsed, float64(used))
	add(MetricSecretsOPAccountLimit, float64(limit))
	add(MetricSecretsOPAccountRemaining, float64(limit-used))
	add(MetricSecretsOPAccountUsedPct, 100*float64(used)/float64(limit))
}
