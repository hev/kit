//go:build windows

package kit

import "os/exec"

// setProcessGroup keeps exec's default cancellation (kill the started
// process) on Windows.
func setProcessGroup(*exec.Cmd) {}
