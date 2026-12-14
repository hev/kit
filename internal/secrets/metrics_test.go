package secrets

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMetricsDesignatedMeterRestartAndNoProviderCalls(t *testing.T) {
	c := fake(t)
	calls := filepath.Join(t.TempDir(), "calls")
	t.Setenv("HEV_FAKE_CALLS", calls)
	t.Setenv("HEV_FAKE_ARRAY", "1")
	p := Policy{MeterHost: true, Daily: 100, Hourly: 50, CallerMinute: 5, Thresholds: []int{80}}
	setPolicy(t, p)
	for range 2 {
		if _, err := c.Resolve(t.Context(), refs()); err != nil {
			t.Fatal(err)
		}
	}
	c.Status(t.Context())
	before, err := os.ReadFile(calls)
	if err != nil || strings.Count(string(before), "\n") != 2 {
		t.Fatal("expected one fake read and one fake quota check", err)
	}
	s := c.Metrics()
	if s.Batches != 1 || s.Hits != 2 || s.Meter == nil || s.Budget.UsedDay != 2 {
		t.Fatalf("unexpected snapshot %+v", s)
	}
	fresh := New()
	fresh.loadMeter()
	for range 5 {
		s = fresh.Metrics()
		if s.Batches != 0 || s.Hits != 0 || s.Meter == nil || s.Budget.UsedDay != 2 {
			t.Fatalf("restart snapshot %+v", s)
		}
	}
	p.MeterHost = false
	setPolicy(t, p)
	if c.Metrics().Meter != nil {
		t.Fatal("former meter still emitted")
	}
	p.MeterHost = true
	setPolicy(t, p)
	fresh = New()
	fresh.quota = c.quota
	fresh.quotaSuccessAt = c.quotaSuccessAt
	if fresh.Metrics().Meter != nil {
		t.Fatal("undesignated quota emitted")
	}
	if err := os.WriteFile(filepath.Join(policyDir(), "budget.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if fresh.Metrics().Budget.Error == "" {
		t.Fatal("corrupt budget accepted")
	}
	after, err := os.ReadFile(calls)
	if err != nil || string(before) != string(after) {
		t.Fatal("metrics invoked provider")
	}
}
