//go:build !windows

package dispatch

import (
	"os/exec"
	"testing"
)

func isolateTestProcesses() func() {
	// Unit tests exercise admission without starting the test executable.
	runLauncher = func(string, string) error { return nil }
	amendLaunch = runLauncher
	return func() {}
}

// Keep shared crash tests on the same owned-child helper as Windows.
func startTestChild(t *testing.T, c *exec.Cmd) {
	t.Helper()
	setupChild(c)
	kill, err := startChild(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if c.ProcessState == nil {
			kill()
			_ = c.Wait()
		}
	})
}
