//go:build !windows && !darwin

package dispatch

import (
	"errors"
	"syscall"
)

const darwinKernelNative = false

var darwinSysctlQueryErrorHook func(pid int) error

func probeProcessSignalZero(pid int) error {
	if !validProcessPID(pid) {
		return syscall.EINVAL
	}
	return unixKillProbe(pid, 0)
}

func darwinKernelProcessStat(_ int) (string, bool, error) {
	return "", false, errors.New("darwin sysctl unavailable on this platform")
}
