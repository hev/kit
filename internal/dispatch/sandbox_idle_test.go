package dispatch

import (
	"context"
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
