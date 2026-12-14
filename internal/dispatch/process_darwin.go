//go:build darwin

package dispatch

import (
	"errors"
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"
)

const darwinKernelNative = true

var (
	darwinSysctlKinfoProcSlice = unix.SysctlKinfoProcSlice
	darwinSysctlQueryErrorHook func(pid int) error
	darwinKillProbe            = func(pid int, sig syscall.Signal) error { return unixKillProbe(pid, sig) }
)

func probeProcessSignalZero(pid int) error {
	if !validProcessPID(pid) {
		return syscall.EINVAL
	}
	return darwinKillProbe(pid, 0)
}

func darwinKernelProcessStat(pid int) (identity string, alive bool, err error) {
	if !validProcessPID(pid) {
		return "", false, fmt.Errorf("out-of-range Darwin PID %d", pid)
	}
	var procs []unix.KinfoProc
	if darwinSysctlQueryErrorHook != nil {
		err = darwinSysctlQueryErrorHook(pid)
	}
	if err == nil {
		procs, err = darwinSysctlKinfoProcSlice("kern.proc.pid", pid)
	}
	if err != nil {
		if errors.Is(probeProcessSignalZero(pid), syscall.ESRCH) {
			return "", false, errProcessExited
		}
		return "", false, fmt.Errorf("Darwin sysctl kern.proc.pid %d query failed: %s", pid, err.Error())
	}
	if len(procs) == 0 {
		if errors.Is(probeProcessSignalZero(pid), syscall.ESRCH) {
			return "", false, errProcessExited
		}
		return "", false, fmt.Errorf("Darwin sysctl returned empty result while pid %d is still present", pid)
	}
	if len(procs) != 1 {
		return "", false, fmt.Errorf("unexpected Darwin process slice count %d for pid %d", len(procs), pid)
	}
	info := procs[0]
	if int(info.Proc.P_pid) != pid {
		return "", false, fmt.Errorf("Darwin sysctl pid mismatch: got %d, want %d", info.Proc.P_pid, pid)
	}
	if info.Proc.P_stat == 0 {
		return "", false, fmt.Errorf("Darwin sysctl invalid stat 0 for pid %d", pid)
	}
	const darwinSZOMB = 5
	start := info.Proc.P_starttime
	if start.Sec <= 0 || start.Usec < 0 || start.Usec >= 1000000 {
		if info.Proc.P_stat == darwinSZOMB {
			return "", false, errProcessExited
		}
		return "", false, fmt.Errorf("missing Darwin process creation identity")
	}
	id, ok := formatTaggedUTCProcessIdentityMicro(int64(start.Sec), int64(start.Usec))
	if !ok {
		if info.Proc.P_stat == darwinSZOMB {
			return "", false, errProcessExited
		}
		return "", false, fmt.Errorf("invalid Darwin process creation identity")
	}
	// P_stat == 5 is SZOMB on Darwin: positively confirmed exited zombie.
	return id, info.Proc.P_stat != darwinSZOMB, nil
}
