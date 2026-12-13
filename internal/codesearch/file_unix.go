//go:build !windows

package codesearch

import (
	"os"
	"syscall"
)

// A FIFO swapped in between inspection and open must not hang a scanner.
const readFlags = os.O_RDONLY | syscall.O_NONBLOCK

func singleLink(_ *os.File, info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Nlink == 1
}
