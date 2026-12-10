//go:build !windows

package sandbox

import (
	"errors"
	"os"
	"syscall"
)

func tryRemoteLock(f *os.File) (bool, error) {
	e := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(e, syscall.EWOULDBLOCK) || errors.Is(e, syscall.EAGAIN) {
		return false, nil
	}
	return e == nil, e
}
