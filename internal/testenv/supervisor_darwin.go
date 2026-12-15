//go:build darwin

package testenv

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// LiveSupervisor reserves a test run using the test process as its owner.
// Callers must not exercise signal delivery against the fixture.
func LiveSupervisor(t *testing.T, dir string) {
	t.Helper()
	pid := os.Getpid()
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		t.Fatal(err)
	}
	if len(procs) != 1 || int(procs[0].Proc.P_pid) != pid || procs[0].Proc.P_stat == 0 || procs[0].Proc.P_stat == 5 {
		t.Fatalf("unexpected Darwin kinfo_proc for pid %d: len=%d", pid, len(procs))
	}
	start := procs[0].Proc.P_starttime
	if start.Sec <= 0 || start.Usec < 0 || start.Usec >= 1000000 {
		t.Fatalf("invalid Darwin process creation time: %+v", start)
	}
	ts := time.Unix(int64(start.Sec), int64(start.Usec)*1000).UTC()
	created := "utc:" + ts.Format("2006-01-02T15:04:05.000000Z")
	body, err := json.Marshal(struct {
		PID     int    `json:"pid"`
		Created string `json:"created"`
	}{pid, created})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "supervisor.json"), body, 0600); err != nil {
		t.Fatal(err)
	}
}
