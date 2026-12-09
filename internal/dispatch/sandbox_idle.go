package dispatch

import (
	"context"
	"errors"
	"time"
)

// Activity, rather than elapsed run age, renews a sandbox's idle allowance.
// The enclosing order deadline remains a separate hard lifetime bound.
func watchSandboxIdle(ctx context.Context, idle time.Duration, activity <-chan struct{}, expired func()) {
	timer := time.NewTimer(idle)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-activity:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(idle)
		case <-timer.C:
			expired()
			return
		}
	}
}

func sandboxTimedOut(ctx context.Context, err error, idle bool) bool {
	if idle || errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return true
	}
	// Socket deadlines can wake the reader before context's timer goroutine has
	// published Err. The shared deadline is authoritative in that narrow race.
	end, ok := ctx.Deadline()
	return ok && !time.Now().Before(end)
}
