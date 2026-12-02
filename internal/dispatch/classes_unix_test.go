//go:build !windows

package dispatch

import (
	"os"
	"path/filepath"
	"testing"
)

// fakeLiveLaunches publishes an owned PID record without starting a worker.
func fakeLiveLaunches(t *testing.T) func(string) {
	t.Helper()
	old, oldAmend := runLauncher, amendLaunch
	t.Cleanup(func() { runLauncher, amendLaunch = old, oldAmend })
	runLauncher = func(dir, _ string) error { return writePID(dir) }
	amendLaunch = runLauncher
	return func(name string) {
		dir := filepath.Join(Root(), name)
		if err := os.Remove(filepath.Join(dir, "supervisor.json")); err != nil {
			t.Fatal(err)
		}
		if err := WriteJSON(filepath.Join(dir, "result.json"), Result{ExitCode: 0, End: timeNowUTC()}); err != nil {
			t.Fatal(err)
		}
	}
}

func liveFixture(t *testing.T, name string) {
	t.Helper()
	dir := filepath.Join(Root(), name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writePID(dir); err != nil {
		t.Fatal(err)
	}
}
