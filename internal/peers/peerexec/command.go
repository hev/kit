// Package peerexec configures cancellation for inventory subprocesses.
package peerexec

import (
	"context"
	"errors"
	"os/exec"
	"time"
)

// Command bounds pipe draining as well as process execution. An inventory
// child gets a short grace period to cancel its own lookup groups.
func Command(ctx context.Context, inventory bool, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 100 * time.Millisecond
	configure(cmd, inventory)
	return cmd
}

// Run also cleans up when the leader exits before a descendant releases its
// pipes. In that case os/exec can return ErrWaitDelay without calling Cancel.
func Run(cmd *exec.Cmd) error {
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		_ = killGroup(cmd)
	}
	return err
}
