package secrets

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hev/kit/internal/platformops"
)

// Policy is read exclusively from this host's secrets-policy.json. It is
// never accepted from an endpoint or dispatch request. Omitted fields select defaults.
type Policy struct {
	AccountDaily  map[string]int `json:"account_daily,omitempty"`
	AccountHourly map[string]int `json:"account_hourly,omitempty"`
	MeterHost     bool           `json:"meter_host"`
	MeterInterval string         `json:"meter_interval,omitempty"`
	Daily         int            `json:"daily"`
	Hourly        int            `json:"hourly"`
	CallerMinute  int            `json:"caller_minute"`
	DisableStale  bool           `json:"disable_stale"`
	Notify        []string       `json:"notify"`
	Thresholds    []int          `json:"thresholds"`
	// Override is a unique operator-chosen nonce granting one extra operation.
	Override string `json:"override_once"`
}
type Spend struct {
	Pending  string    `json:"pending,omitempty"`
	At       time.Time `json:"at"`
	Caller   string    `json:"caller"`
	Provider string    `json:"provider"`
	Requests int       `json:"requests"`
}
type ledger struct {
	OfflineUntil map[string]time.Time `json:"offline_until,omitempty"`
	Spends       []Spend              `json:"spends"`
	Throttles    int                  `json:"throttles"`
	LastCaller   string               `json:"last_caller,omitempty"`
	Override     string               `json:"override,omitempty"`
	Warnings     map[string]bool      `json:"warnings"`
	Waiters      []budgetWaiter       `json:"waiters,omitempty"`
}

type budgetWaiter struct {
	Caller  string    `json:"caller"`
	Ticket  string    `json:"ticket"`
	Expires time.Time `json:"expires"`
}

type budgetTicketKey struct{}

type BudgetStatus struct {
	Daily        int    `json:"daily"`
	Hourly       int    `json:"hourly"`
	UsedDay      int    `json:"used_day"`
	UsedHour     int    `json:"used_hour"`
	CallerMinute int    `json:"caller_minute"`
	Throttles    int    `json:"throttles"`
	LastCaller   string `json:"last_caller,omitempty"`
	Error        string `json:"error,omitempty"`
}

func policyDir() string {
	if p := os.Getenv("HEV_SECRETS_POLICY"); p != "" {
		return filepath.Dir(p)
	}
	if p := ReadLogPath(); p != "" {
		return filepath.Dir(p)
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".hev", "secrets")
}
func policyPath() string {
	if p := os.Getenv("HEV_SECRETS_POLICY"); p != "" {
		return p
	}
	return filepath.Join(policyDir(), "secrets-policy.json")
}
func hostPolicy() (Policy, error) {
	p := Policy{Daily: 200, Hourly: 40, CallerMinute: 5, Thresholds: []int{50, 80}}
	b, err := os.ReadFile(policyPath())
	if errors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return p, errors.New("secrets policy unreadable")
	}
	if json.Unmarshal(b, &p) != nil {
		return p, errors.New("invalid secrets policy")
	}
	if p.Daily <= 0 || p.Hourly <= 0 || p.CallerMinute <= 0 {
		return p, errors.New("secrets budgets must be positive")
	}
	for _, limits := range []map[string]int{p.AccountDaily, p.AccountHourly} {
		for provider, n := range limits {
			if (provider != "op" && provider != "azkv") || n <= 0 {
				return p, errors.New("invalid account budget")
			}
		}
	}
	if p.MeterInterval != "" {
		d, err := time.ParseDuration(p.MeterInterval)
		if err != nil || d <= 0 {
			return p, errors.New("invalid meter interval")
		}
	}
	for _, n := range p.Thresholds {
		if n <= 0 || n > 100 {
			return p, errors.New("invalid secrets warning threshold")
		}
	}
	return p, nil
}

// withLedger locks across processes, reserves before a request, and fails
// closed on corruption or write failure. No secret, URI or token is stored.
func withLedger(now time.Time, f func(*ledger) error) error {
	return withLedgerContext(context.Background(), now, f)
}

func withLedgerContext(ctx context.Context, now time.Time, f func(*ledger) error) error {
	dir := policyDir()
	if err := platformops.MkdirAll(dir, 0700); err != nil {
		return err
	}
	lock := filepath.Join(dir, "budget.lock")
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		unlock, err := platformops.LockPath(lock, true)
		if err == nil {
			defer unlock()
			break
		}
		if !platformops.IsLockBusy(err) {
			return err
		}
		if err := waitForBudget(ctx, 20*time.Millisecond); err != nil {
			return err
		}
	}
	path := filepath.Join(dir, "budget.json")
	l := ledger{Warnings: map[string]bool{}}
	b, err := os.ReadFile(path)
	if err == nil {
		if json.Unmarshal(b, &l) != nil {
			return errors.New("secrets budget ledger corrupt; operator repair required")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if l.Warnings == nil {
		l.Warnings = map[string]bool{}
	}
	keep := l.Spends[:0]
	for _, s := range l.Spends {
		// A crashed caller may have reached the provider. Charge it after
		// the bounded subprocess/HTTP deadline plus cleanup time.
		if now.Sub(s.At) >= 2*time.Minute {
			s.Pending = ""
		}
		if now.Sub(s.At) < 24*time.Hour {
			keep = append(keep, s)
		}
	}
	l.Spends = keep
	waiters := l.Waiters[:0]
	for _, waiter := range l.Waiters {
		if now.Before(waiter.Expires) {
			waiters = append(waiters, waiter)
		}
	}
	l.Waiters = waiters
	if err := ctx.Err(); err != nil {
		return err
	}
	result := f(&l)
	b, err = json.Marshal(l)
	if err != nil {
		return err
	}
	if err := platformops.WriteFileAtomic(path, b, 0600); err != nil {
		return errors.New("cannot persist secrets budget; request refused")
	}
	return result
}
func budgetView(p Policy, l *ledger, now time.Time) BudgetStatus {
	s := BudgetStatus{Daily: p.Daily, Hourly: p.Hourly, CallerMinute: p.CallerMinute, Throttles: l.Throttles, LastCaller: l.LastCaller}
	for _, v := range l.Spends {
		s.UsedDay += v.Requests
		if now.Sub(v.At) < time.Hour {
			s.UsedHour += v.Requests
		}
	}
	return s
}

// IsBudgetError works through an older endpoint which preserves only Error.
func IsBudgetError(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "secrets budget:")
}
func reserve(now time.Time, caller, provider string, n int) error {
	return reserveWith(now, caller, provider, n, nil)
}
func reserveWith(now time.Time, caller, provider string, n int, c *Cache) error {
	return reserveWithContext(context.Background(), now, caller, provider, n, c)
}

const callerThrottleMessage = "secrets budget: caller throttled; wait for the rolling window or raise host policy"

type callerThrottle struct{ retryAt time.Time }

func (*callerThrottle) Error() string { return callerThrottleMessage }

func waitForBudget(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}

func reserveWithContext(ctx context.Context, now time.Time, caller, provider string, n int, c *Cache) error {
	return reserveSpend(ctx, now, caller, provider, n, c, "")
}

const offlineBackoff = 30 * time.Second

var errOffline = errors.New("secret provider unreachable (network error)")

// Pending spends hold local capacity without incrementing irreversible
// cluster counters. Settle by ID even if callers and timestamps coincide.
func settleSpend(now time.Time, id string, reached int, offline bool, c *Cache) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := withLedgerContext(ctx, now, func(l *ledger) error {
		for i, s := range l.Spends {
			if s.Pending != id || id == "" {
				continue
			}
			if offline {
				if l.OfflineUntil == nil {
					l.OfflineUntil = make(map[string]time.Time)
				}
				l.OfflineUntil[s.Provider] = now.Add(offlineBackoff)
			}
			if reached == 0 {
				l.Spends = slices.Delete(l.Spends, i, i+1)
			} else {
				l.Spends[i].Pending = ""
				l.Spends[i].Requests = reached
			}
			return nil
		}
		return errors.New("missing reservation")
	})
	if err != nil {
		return errors.New("secrets budget: cannot settle provider reservation")
	}
	if c != nil {
		c.PublishCluster()
	}
	return nil
}

func reserveSpend(ctx context.Context, now time.Time, caller, provider string, n int, c *Cache, id string) error {
	p, err := hostPolicy()
	if err != nil {
		return fmt.Errorf("secrets budget: %v", err)
	}
	caller = sanitizeField(caller, 96)
	ticket, _ := ctx.Value(budgetTicketKey{}).(string)
	err = withLedgerContext(ctx, now, func(l *ledger) error {
		if until := l.OfflineUntil[provider]; now.Before(until) && until.Sub(now) <= offlineBackoff {
			return errOffline
		}
		s := budgetView(p, l, now)
		used := 0
		var oldest time.Time
		for _, v := range l.Spends {
			if v.Caller == caller && now.Sub(v.At) < time.Minute {
				used += v.Requests
				if oldest.IsZero() || v.At.Before(oldest) {
					oldest = v.At
				}
			}
		}
		reason := ""
		if used+n > p.CallerMinute {
			reason = "caller throttled"
		}
		if s.UsedHour+n > p.Hourly {
			reason = "host hourly allowance exhausted"
		}
		if s.UsedDay+n > p.Daily {
			reason = "host daily allowance exhausted"
		}
		if c != nil {
			if account := c.accountReason(l, p, now, provider, n); account != "" {
				l.Throttles++
				l.LastCaller = caller
				return fmt.Errorf("secrets budget: %s", account)
			}
		}
		override := reason != "" && p.Override != "" && p.Override != l.Override
		if reason != "" && reason != "caller throttled" && !override {
			l.Throttles++
			l.LastCaller = caller
			return fmt.Errorf("secrets budget: %s; wait for the rolling window or raise host policy", reason)
		}
		if override {
			l.Override = p.Override
			l.Waiters = slices.DeleteFunc(l.Waiters, func(w budgetWaiter) bool {
				return w.Caller == caller && w.Ticket == ticket
			})
		} else {
			var retryAt time.Time
			if reason == "caller throttled" {
				l.Throttles++
				l.LastCaller = caller
				if n > p.CallerMinute || oldest.IsZero() {
					return errors.New(callerThrottleMessage)
				}
				retryAt = oldest.Add(time.Minute)
			}
			if retryAt, err := l.admitCaller(now, caller, ticket, retryAt); err != nil {
				return err
			} else if !retryAt.IsZero() {
				return &callerThrottle{retryAt: retryAt}
			}
		}
		l.Spends = append(l.Spends, Spend{At: now, Caller: caller, Provider: provider, Requests: n, Pending: id})
		if id == "" && c != nil && c.clusterUsage() != nil {
			_ = c.publishLedger(l, p, now)
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errOffline) {
			return err
		}
		if !IsBudgetError(err) {
			err = fmt.Errorf("secrets budget: %v", err)
		}
		LogReadProvider(now, provider, caller, "throttle", nil, "throttled")
	}
	return err
}

// admitCaller keeps waiting opted-in reads in registration order across
// processes. Tickets only hold a place, never reserve or spend budget. A
// short lease after the next retry lets canceled or crashed callers expire
// without a cleanup process or a credential read.
func (l *ledger) admitCaller(now time.Time, caller, ticket string, retryAt time.Time) (time.Time, error) {
	if ticket == "" {
		return retryAt, nil
	}
	first, own := -1, -1
	for i, waiter := range l.Waiters {
		if waiter.Caller != caller {
			continue
		}
		if first < 0 {
			first = i
		}
		if waiter.Ticket == ticket {
			own = i
			break
		}
	}
	if retryAt.IsZero() {
		if first < 0 {
			return time.Time{}, nil
		}
		if own == first {
			l.Waiters = append(l.Waiters[:own], l.Waiters[own+1:]...)
			return time.Time{}, nil
		}
		// There is budget now, but an older waiter gets the first chance.
		retryAt = now.Add(100 * time.Millisecond)
	}
	expires := now.Add(time.Minute)
	if retryAt.Before(expires) {
		expires = retryAt
	}
	expires = expires.Add(3 * time.Second)
	if own >= 0 {
		l.Waiters[own].Expires = expires
	} else {
		const maxBudgetWaiters = 64
		if len(l.Waiters) >= maxBudgetWaiters {
			return time.Time{}, errors.New("secrets budget: caller queue is full")
		}
		l.Waiters = append(l.Waiters, budgetWaiter{Caller: caller, Ticket: ticket, Expires: expires})
	}
	return retryAt, nil
}

func budgetStatus(now time.Time) BudgetStatus {
	p, err := hostPolicy()
	if err != nil {
		return BudgetStatus{Error: err.Error()}
	}
	var s BudgetStatus
	err = withLedger(now, func(l *ledger) error { s = budgetView(p, l, now); return nil })
	if err != nil {
		s.Error = err.Error()
	}
	return s
}

// warnings records crossings before invoking the configured argv (no shell).
// Each threshold is rearmed once usage falls below it. Reservations and this
// state survive restart. Notification failure is visible in status.
func (c *Cache) warnings(ctx context.Context, s Status) {
	p, err := hostPolicy()
	if err != nil || len(p.Notify) == 0 {
		return
	}
	events := []string{}
	err = withLedger(c.now(), func(l *ledger) error {
		b := budgetView(p, l, c.now())
		levels := map[string]int{"host-day": 100 * b.UsedDay / p.Daily, "host-hour": 100 * b.UsedHour / p.Hourly}
		if p.MeterHost {
			for _, a := range s.Accounts {
				if a.Daily > 0 {
					levels["account-"+a.Provider+"-day"] = int(100 * a.UsedDay / uint64(a.Daily))
				}
				if a.Hourly > 0 {
					levels["account-"+a.Provider+"-hour"] = int(100 * a.UsedHour / uint64(a.Hourly))
				}
			}
		}
		for _, q := range s.Quota {
			if c.clusterUsage() != nil && !p.MeterHost {
				continue
			}
			if q.Limit != nil && *q.Limit > 0 {
				used := q.Used
				if used == nil && q.Remaining != nil {
					v := *q.Limit - *q.Remaining
					used = &v
				}
				if used != nil {
					levels[q.Type+"-"+q.Action] = int(100 * *used / *q.Limit)
				}
			}
		}
		for k, v := range levels {
			for _, t := range p.Thresholds {
				key := fmt.Sprintf("%s-%d", k, t)
				if v >= t {
					if !l.Warnings[key] {
						events = append(events, key)
					}
					l.Warnings[key] = true
				} else {
					delete(l.Warnings, key)
				}
			}
		}
		return nil
	})
	if err != nil {
		return
	}
	sort.Strings(events)
	for _, e := range events {
		nc, cancel := context.WithTimeout(ctx, 10*time.Second)
		cmd := exec.CommandContext(nc, p.Notify[0], append(p.Notify[1:], e)...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
		err := cmd.Run()
		cancel()
		if err != nil {
			c.mu.Lock()
			c.notifyError = "secrets notify command failed"
			c.mu.Unlock()
		}
	}
}

// DirectReservation tracks a legacy layer-key call until op exits.
type DirectReservation struct{ id string }

func ReserveDirect(now time.Time, caller string) (DirectReservation, error) {
	r := DirectReservation{id: rand.Text()}
	return r, reserveSpend(context.Background(), now, caller, "op", 3, nil, r.id)
}

// Finish releases an unreachable call and retains the usual three-request
// cost for any provider response.
func (r DirectReservation) Finish(at time.Time, failed bool, stderr string, ctxErr error) (offline bool, err error) {
	offline = failed && opOffline(strings.ToLower(refPattern.ReplaceAllString(stderr, "")), ctxErr)
	n := 3
	if offline {
		n = 0
	}
	return offline, settleSpend(at, r.id, n, offline, nil)
}
