package metrics

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/cluster"
	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/secrets"
)

func TestHostMetricsDryRun(t *testing.T) {
	now := time.Unix(1800000000, 0)
	used, limit := int64(35), int64(100)
	row := secrets.QuotaRow{Type: "account", Action: "read_write", Used: &used, Limit: &limit, Reset: now.Add(time.Hour).UTC().Format(time.RFC3339)}
	meter := &secrets.MeterReading{CheckedAt: now.Add(-10 * time.Second), Quota: []secrets.QuotaRow{row}}
	n := uint64(5)
	src := Sources{Self: "oven", Now: func() time.Time { return now },
		Host: func() HostSnapshot {
			return HostSnapshot{Started: now.Add(-time.Minute), Errors: 2, Recoveries: &n, FreeBytes: &n, UploadFailures: &n, Backlog: intPtr(2),
				Dispatch: dispatch.MetricsSnapshot{Queued: intPtr(1), Running: intPtr(2), Capacity: intPtr(3), Failed: intPtr(4)}}
		},
		SecretsStatus: func() *secrets.MetricsSnapshot {
			return &secrets.MetricsSnapshot{Batches: 3, Hits: 7, Throttles: 1, CooldownUntil: now.Add(time.Second), Meter: meter, Budget: secrets.BudgetStatus{Error: "op://private/path"}}
		}}
	body := FormatPrometheus(Collect(t.Context(), Config{Placement: []string{"other"}}, src))
	t.Log("\n" + body)
	want := map[string]string{
		"daemon_start_time_seconds": "1799999940", "daemon_uptime_seconds": "60", "daemon_errors": "2",
		"secrets_op_batches": "3", "secrets_op_cache_hits": "7", "secrets_op_throttles": "1", "secrets_op_cooldown_seconds": "1",
		"secrets_op_account_used": "35", "secrets_op_account_limit": "100", "secrets_op_account_remaining": "65", "secrets_op_account_used_pct": "35",
		"secrets_op_account_reset_timestamp_seconds": "1800003600", "secrets_op_account_sample_age_seconds": "10",
		"dispatch_queued": "1", "dispatch_running": "2", "dispatch_capacity": "3", "dispatch_failed": "4", "dispatch_recoveries": "5",
		"storage_free_bytes": "5", "trace_backlog": "2", "trace_upload_failures": "5",
	}
	for name, v := range want {
		line := "hev_" + name + `{member="oven"} ` + v + "\n"
		if strings.Count(body, line) != 1 || strings.Count(body, "# TYPE hev_"+name+" gauge\n") != 1 {
			t.Errorf("missing or repeated %q", line)
		}
	}
	if strings.Contains(body, "private") || strings.Count(body, "# TYPE ") != len(want) {
		t.Fatal("unexpected data")
	}
	for _, tc := range []struct {
		name    string
		rows    []secrets.QuotaRow
		age     time.Duration
		ageOnly bool
	}{
		{"missing", nil, 0, false}, {"duplicate", []secrets.QuotaRow{row, row}, 0, false},
		{"token", []secrets.QuotaRow{{Type: "token", Action: "read_write", Limit: &limit, Used: &used}}, 0, false},
		{"bad sum", []secrets.QuotaRow{{Type: "account", Action: "read_write", Limit: &limit, Used: &used, Remaining: &used}}, 0, false},
		{"future", []secrets.QuotaRow{row}, -time.Minute, false},
		{"stale", []secrets.QuotaRow{row}, 24 * time.Hour, true},
		{"expired", []secrets.QuotaRow{{Type: "account", Action: "read_write", Limit: &limit, Remaining: &used, Reset: now.UTC().Format(time.RFC3339)}}, time.Minute, true},
		{"bad reset", []secrets.QuotaRow{{Type: "account", Action: "read_write", Limit: &limit, Used: &used, Reset: "op://private/path"}}, 0, true},
	} {
		meter.Quota = tc.rows
		meter.CheckedAt = now.Add(-tc.age)
		b := FormatPrometheus(Collect(t.Context(), Config{}, src))
		if strings.Contains(b, "account_sample_age") != tc.ageOnly || strings.Contains(b, "account_used") || strings.Contains(b, "private") {
			t.Errorf("%s: unexpected quota or leak", tc.name)
		}
	}
}

func TestMetricsNoDuplicateMembersOrMissingObservations(t *testing.T) {
	src := Sources{Self: "oven", Members: func(_ context.Context) []cluster.Member {
		return []cluster.Member{{Facts: cluster.Facts{Name: "oven"}, State: "alive"}, {Facts: cluster.Facts{Name: "oven"}, State: "alive"}}
	}, Host: func() HostSnapshot { return HostSnapshot{} }}
	b := FormatPrometheus(Collect(t.Context(), Config{}, src))
	if strings.Count(b, "hev_cluster_member_alive{") != 1 || strings.Count(b, "# TYPE ") != 2 {
		t.Fatal(b)
	}
}
