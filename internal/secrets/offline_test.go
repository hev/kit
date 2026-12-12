package secrets

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/secrets/fakeazure"
)

// Like cluster counters, a published minute cannot decrease.
type monotonicUsage struct {
	capturedUsage
	peak uint64
}

func (u *monotonicUsage) PublishUsage(counts map[string]map[string]uint64, _ Policy, _ time.Time) error {
	var total uint64
	for _, minutes := range counts {
		for _, n := range minutes {
			total += n
		}
	}
	u.peak = max(u.peak, total)
	u.account = AccountStatus{Visible: true, UsedDay: u.peak, UsedHour: u.peak}
	return nil
}
func (*monotonicUsage) PublishCooldown(string, time.Time) {}

func checkSpend(t *testing.T, c *Cache, u *monotonicUsage, want int) {
	t.Helper()
	s := c.LocalStatus()
	if s.Budget.UsedDay != want || s.Budget.UsedHour != want || u.peak != uint64(want) || s.Requests != want {
		t.Fatalf("want %d, host day/hour %d/%d, account %d, requests %d", want, s.Budget.UsedDay, s.Budget.UsedHour, u.peak, s.Requests)
	}
}

func TestOfflineRetriesPreserveLastClusterRead(t *testing.T) {
	c := fake(t)
	calls := fakeCalls(t)
	setPolicy(t, Policy{Hourly: 1, Daily: 1, CallerMinute: 1, AccountDaily: map[string]int{"op": 1}, AccountHourly: map[string]int{"op": 1}})
	u := &monotonicUsage{}
	c.AttachCluster(u)
	now := time.Now()
	c.now = func() time.Time { return now }
	refs := []Ref{{"HEV_CLUSTER_KEY", "op://example/cluster/token", 0}}
	read := func(cache *Cache) error {
		_, err := cache.ResolveAs(context.Background(), "hevd_cluster", refs)
		return err
	}
	for i, msg := range []string{"lookup api: no such host", "network is unreachable", "no route to host", "i/o timeout", "context deadline exceeded", "connection refused", "dial tcp: lookup api: server misbehaving"} {
		t.Setenv("HEV_FAKE_ERROR", msg+" /private/path "+sentinel+" fake-service-account-token "+refs[0].URI)
		if err := read(c); err != errOffline {
			t.Fatalf("expected sanitized offline error for %s", msg)
		}
		other := New()
		other.op = c.op
		other.now = c.now
		if err := read(other); err != errOffline || len(calls()) != i+1 {
			t.Fatal("backoff must hold across processes")
		}
		checkSpend(t, c, u, 0)
		now = now.Add(offlineBackoff)
	}
	b, err := os.ReadFile(ReadLogPath())
	if err != nil || strings.Count(string(b), "kind=offline ") != len(calls()) {
		t.Fatal("missing offline log events")
	}
	for _, private := range []string{"/private/path", sentinel, "fake-service-account-token", refs[0].URI} {
		if strings.Contains(string(b), private) {
			t.Fatal("offline diagnostic leaked into log")
		}
	}
	if n, err := CountReadLog(time.Time{}); err != nil || n != 0 {
		t.Fatal("offline events counted as requests")
	}
	t.Setenv("HEV_FAKE_ERROR", "")
	if err := read(c); err != nil {
		t.Fatalf("rejoin: %v", err)
	}
	checkSpend(t, c, u, 1)
	if !IsBudgetError(read(c)) {
		t.Fatal("real request must exhaust budget")
	}
}

func TestProviderResponsesRemainCharged(t *testing.T) {
	for _, msg := range []string{"HTTP 401 unauthorized", "HTTP 403 forbidden", "404 not found", "HTTP 503: dial tcp: connection refused", "HTTP 429", "Too many requests: i/o timeout", "unknown failure"} {
		t.Run(msg, func(t *testing.T) {
			c := fake(t)
			u := &monotonicUsage{}
			c.AttachCluster(u)
			t.Setenv("HEV_FAKE_ERROR", msg)
			_, err := c.Resolve(context.Background(), refs())
			limited := strings.Contains(msg, "429") || strings.Contains(msg, "Too many")
			if err == nil || IsRateLimit(err) != limited {
				t.Fatal("incorrect provider outcome")
			}
			if _, ok := ActiveCooldown(time.Now()); ok != limited {
				t.Fatal("incorrect rate limit cooldown")
			}
			checkSpend(t, c, u, 1)
		})
	}
}

type offlineTransport func(*http.Request) (*http.Response, error)

func (f offlineTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestAzureOnlyChargesResponsesBeforeTransportFailure(t *testing.T) {
	for _, failAt := range []string{"sign-in", "first", "second"} {
		t.Run(failAt, func(t *testing.T) {
			kvEnv(t)
			c := New()
			u := &monotonicUsage{}
			c.AttachCluster(u)
			now := time.Now()
			c.now = func() time.Time { return now }
			p := c.provider("azkv").(*azureKV)
			p.client.Transport = offlineTransport(func(r *http.Request) (*http.Response, error) {
				if failAt == "sign-in" || (failAt == "first" && r.Method == "GET") || strings.HasSuffix(r.URL.Path, "/second") {
					return nil, errors.New("/private/path " + fakeazure.AccessToken)
				}
				return http.DefaultTransport.RoundTrip(r)
			})
			batch := append(kvRefs(), Ref{"SECOND", "azkv://example-vault/second", 0})
			if _, err := c.Resolve(context.Background(), batch); err != errOffline {
				t.Fatal("expected sanitized offline failure")
			}
			want := 0
			if failAt == "second" {
				want = 1
			}
			checkSpend(t, c, u, want)
			p.client.Transport = nil
			now = now.Add(offlineBackoff)
			if _, err := c.Resolve(context.Background(), kvRefs()); err != nil {
				t.Fatal(err)
			}
			checkSpend(t, c, u, want+1)
		})
	}
}

func TestPendingSpendHoldsAccountCapacityWithoutPublishing(t *testing.T) {
	c := fake(t)
	u := &monotonicUsage{}
	c.AttachCluster(u)
	setPolicy(t, Policy{Daily: 10, Hourly: 10, CallerMinute: 10, AccountHourly: map[string]int{"op": 2}})
	now := time.Now()
	hold := func(id string) error { return reserveSpend(context.Background(), now, "worker", "op", 1, c, id) }
	for _, id := range []string{"a", "b"} {
		if err := hold(id); err != nil {
			t.Fatal(err)
		}
	}
	c.PublishCluster()
	if err := hold("c"); !IsBudgetError(err) || u.peak != 0 {
		t.Fatal("pending requests must hold capacity locally only")
	}
	if err := settleSpend(now, "b", 0, true, c); err != nil {
		t.Fatal(err)
	}
	if err := settleSpend(now, "a", 1, false, c); err != nil {
		t.Fatal(err)
	}
	if u.peak != 1 || budgetStatus(now).UsedDay != 1 {
		t.Fatal("one refund must preserve the other spend")
	}
}

func TestOfflineMeterAndDirectReadReleaseCapacity(t *testing.T) {
	c := fake(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	c.op = t.TempDir() + "/missing-op"
	s := c.Status(context.Background())
	if s.Budget.UsedDay != 0 || s.Requests != 0 || strings.Contains(s.QuotaUnavailable, "missing-op") {
		t.Fatal("unstarted meter must be free and sanitized")
	}
	if n, err := CountReadLog(time.Time{}); err != nil || n != 0 {
		t.Fatal("offline meter counted")
	}
	if _, err := ReserveDirect(now, "layer"); err != errOffline {
		t.Fatal("direct read must respect meter backoff")
	}
	for _, msg := range []string{"dial tcp: no such host", "HTTP 429"} {
		now = now.Add(offlineBackoff)
		r, err := ReserveDirect(now, "layer")
		if err != nil {
			t.Fatal(err)
		}
		offline, err := r.Finish(now, true, msg, nil)
		if err != nil || offline != (msg != "HTTP 429") {
			t.Fatal("wrong direct outcome")
		}
	}
	if b := budgetStatus(now); b.UsedDay != 3 || b.UsedHour != 3 {
		t.Fatal("only the rate limit should be charged")
	}
}
