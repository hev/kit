package kitcapture

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/hev/kit/pkg/kitapi"
)

// Drainer empties the outbox in the background: at once, after every Kick,
// and every interval. After a failure it waits longer each time (up to
// MaxBackoff) before trying again, so a long outage costs one request per
// few minutes, not one per scan.
type Drainer struct {
	Outbox     *Outbox
	Client     *kitapi.Client
	Logger     *slog.Logger
	Interval   time.Duration
	MaxBackoff time.Duration
	// Requeue, when set, queues deferred sessions again from the archive
	// (Archive.Requeue) and reports how many. It runs after a drain that
	// emptied the outbox, and during a long drain, checking at most once
	// per RequeueEvery, as soon as the outbox is below its requeue watermark,
	// so a backlog that takes hours to send does not hold deferred
	// sessions back until it is gone.
	Requeue func(context.Context) (int, error)
	// RequeueEvery spaces the checks a long drain makes between its waves
	// (default one minute): each reads the ledger and scans the outbox.
	RequeueEvery time.Duration

	kick chan struct{}
	once sync.Once
	mu   sync.Mutex
	last DrainResult
	err  error
}

func (d *Drainer) init() {
	d.once.Do(func() { d.kick = make(chan struct{}, 1) })
}

// Kick asks for a drain soon (a capture cycle just queued rows).
func (d *Drainer) Kick() {
	d.init()
	select {
	case d.kick <- struct{}{}:
	default:
	}
}

// Last is the most recent drain's result and error.
func (d *Drainer) Last() (DrainResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.last, d.err
}

// Run drains until ctx ends.
func (d *Drainer) Run(ctx context.Context) {
	d.init()
	interval := d.Interval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	maxBackoff := d.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = 5 * time.Minute
	}
	wait := time.Duration(0)
	failures := 0
	for {
		if wait > 0 && !d.sleep(ctx, wait, failures == 0) {
			return
		}
		res, err := d.Outbox.Drain(ctx, d.Client, d.requeueWhileDraining(ctx))
		if ctx.Err() != nil {
			return
		}
		d.mu.Lock()
		if !errors.Is(err, ErrDrainBusy) {
			d.last, d.err = res, err
		}
		d.mu.Unlock()
		switch {
		case err == nil:
			if failures > 0 && d.Logger != nil {
				d.Logger.Info("hevmind.com service API reachable again; outbox drained", "sent", res.Sent)
			}
			failures, wait = 0, min(interval, time.Second)
			d.requeue(ctx)
		case errors.Is(err, ErrDrainBusy):
			failures, wait = 0, min(interval, time.Second)
		case kitapi.ReadOnly(err):
			// The team is read-only for billing. Keep everything queued and
			// check back now and then; uploads resume once it pays.
			if d.Logger != nil {
				d.Logger.Warn(BillingNotice(res.Pending), "err", err, "retry_in", maxBackoff)
			}
			failures++
			wait = Jitter(maxBackoff)
		case errors.Is(err, ErrTeamMismatch), errors.Is(err, ErrNoTeam):
			if d.Logger != nil {
				d.Logger.Error("kit outbox not sent: the kit key is for another team; batches stay queued", "err", err, "pending", res.Pending)
			}
			failures++
			wait = Jitter(maxBackoff)
		case errors.Is(err, kitapi.ErrUnauthorized):
			if d.Logger != nil {
				d.Logger.Error("hevmind.com service API rejected the kit key; captured rows stay queued until `hev login`", "pending", res.Pending)
			}
			failures++
			wait = Jitter(maxBackoff)
		default:
			failures++
			wait = RetryWait(failures, maxBackoff)
			if d.Logger != nil {
				d.Logger.Warn("hevmind.com service API unavailable; rows stay in the outbox", "err", err, "pending", res.Pending, "retry_in", wait)
			}
		}
	}
}

func (d *Drainer) requeue(ctx context.Context) {
	if d.Requeue == nil {
		return
	}
	n, err := d.Requeue(ctx)
	if err != nil && ctx.Err() == nil && d.Logger != nil {
		d.Logger.Warn("kit outbox: could not queue deferred sessions again from the archive; they stay recorded", "err", err)
	} else if n > 0 && d.Logger != nil {
		d.Logger.Info("kit outbox: queued deferred sessions again from the archive", "sessions", n)
	}
}

// requeueWhileDraining is the progress hook for one drain: after a wave,
// if RequeueEvery has passed since the last try, the ledger names work and
// the outbox is below its requeue watermark, it requeues. Requeued files
// are new names, so the drain's next refresh picks them up behind any
// older file of the same session.
func (d *Drainer) requeueWhileDraining(ctx context.Context) func(DrainResult) {
	if d.Requeue == nil {
		return nil
	}
	every := d.RequeueEvery
	if every <= 0 {
		every = time.Minute
	}
	var last time.Time
	return func(DrainResult) {
		if ctx.Err() != nil || time.Since(last) < every {
			return
		}
		last = time.Now()
		st, err := d.Outbox.Deferred()
		if err != nil || (st.Sessions == 0 && !st.Overflow) || !d.Outbox.hasRoom() {
			return
		}
		d.requeue(ctx)
	}
}

// RetryWait is the wait after the nth consecutive failed drain: 1s doubling
// per failure, capped at maxBackoff, with jitter so a fleet of machines
// that lost the API together does not retry in step. It is always in
// (0, maxBackoff].
func RetryWait(failures int, maxBackoff time.Duration) time.Duration {
	return Jitter(min(maxBackoff, time.Second<<min(max(failures, 1)-1, 16)))
}

// Jitter is a uniformly random duration in [d/2, d] (d when d < 2ns).
func Jitter(d time.Duration) time.Duration {
	if d < 2 {
		return d
	}
	return d/2 + time.Duration(rand.Int64N(int64(d-d/2)+1))
}

// sleep waits for wait, or less if kicked while healthy; it reports false
// when ctx ended. While backing off from a failure a kick is ignored.
func (d *Drainer) sleep(ctx context.Context, wait time.Duration, healthy bool) bool {
	t := time.NewTimer(wait)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
			return true
		case <-d.kick:
			if healthy {
				return true
			}
		}
	}
}

// BillingNotice is the one-line diagnostic for a hevmind.com service API 402: the team is
// read-only for billing, so captured batches wait locally.
func BillingNotice(pending int) string {
	return fmt.Sprintf("hevmind.com service team is read-only for billing (HTTP 402 billing_read_only): %d batches kept queued on this machine; capture continues locally and uploads resume once the team's billing is settled", pending)
}
