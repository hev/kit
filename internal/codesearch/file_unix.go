//go:build !windows

package codesearch

import (
	"os"
	"syscall"
)

// A FIFO swapped in between inspection and open must not hang a scanner.
const readFlags = os.O_RDONLY | syscall.O_NONBLOCK

func singleLink(_ *os.File, info os.FileInfo) (bool, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Nlink == 0 {
		return false, ErrScan
	}
	return stat.Nlink == 1, nil
}
