//go:build !windows && !darwin

package dispatch

import "errors"

const darwinKernelNative = false

func darwinKernelProcessStat(_ int) (string, bool, error) {
	return "", false, errors.New("darwin sysctl unavailable on this platform")
}
