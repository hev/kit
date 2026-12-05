//go:build windows

package imagine

import "os/exec"

// setProcessGroup keeps exec's default cancellation (kill the started
// process) on Windows.
func setProcessGroup(*exec.Cmd) {}
