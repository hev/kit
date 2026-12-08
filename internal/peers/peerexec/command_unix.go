//go:build unix

package peerexec

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func configure(cmd *exec.Cmd, inventory bool) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if inventory {
			// The Go listing handles SIGTERM and cancels its active lookups,
			// which each have a separate process group.
			if err := cmd.Process.Signal(syscall.SIGTERM); err == nil {
				time.Sleep(250 * time.Millisecond)
			}
		}
		return killGroup(cmd)
	}
}

func killGroup(cmd *exec.Cmd) error {
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
