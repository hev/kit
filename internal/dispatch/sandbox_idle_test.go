package dispatch

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestRuleSandboxActivityRenewsIdleDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		activity := make(chan struct{}, 1)
		var expired atomic.Bool
		go watchSandboxIdle(ctx, time.Minute, activity, func() { expired.Store(true); cancel() })
		synctest.Wait()
		time.Sleep(45 * time.Second)
		activity <- struct{}{}
		synctest.Wait()
		time.Sleep(45 * time.Second)
		synctest.Wait()
		if expired.Load() {
			t.Fatal("active sandbox expired at its original deadline")
		}
		time.Sleep(16 * time.Second)
		synctest.Wait()
		if !expired.Load() || ctx.Err() == nil {
			t.Fatal("idle sandbox kept running")
		}
	})
}
func TestRuleSandboxStopDoesNotBecomeIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var expired atomic.Bool
		go watchSandboxIdle(ctx, time.Minute, make(chan struct{}), func() { expired.Store(true) })
		synctest.Wait()
		cancel()
		synctest.Wait()
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if expired.Load() {
			t.Fatal("stopped sandbox became an idle timeout")
		}
	})
}

type pendingSandboxDeadline struct{ context.Context }

func (pendingSandboxDeadline) Deadline() (time.Time, bool) {
	return time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), true
}
func TestRuleSandboxSocketDeadlineIsTimeoutBeforeContextTimer(t *testing.T) {
	if !sandboxTimedOut(pendingSandboxDeadline{context.Background()}, errors.New("guest connection ended"), false) {
		t.Fatal("expired socket misclassified before context.Err became visible")
	}
	if sandboxTimedOut(context.Background(), errors.New("unexpected guest EOF"), false) {
		t.Fatal("unexpected disconnect disguised as timeout")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if sandboxTimedOut(ctx, context.Canceled, false) {
		t.Fatal("manual stop disguised as timeout")
	}
}
