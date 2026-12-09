package dispatch

import (
	"context"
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
