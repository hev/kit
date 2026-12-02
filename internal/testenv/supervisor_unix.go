//go:build !windows

package testenv

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// LiveSupervisor reserves a test run using the test process as its owner.
// Callers must not exercise signal delivery against the fixture.
func LiveSupervisor(t *testing.T, dir string) {
	t.Helper()
	pid := os.Getpid()
	var created string
	if runtime.GOOS == "linux" {
		b, err := os.ReadFile("/proc/self/stat")
		if err != nil {
			t.Fatal(err)
		}
		created = strings.Fields(string(b)[strings.LastIndexByte(string(b), ')')+1:])[19]
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		b, err := exec.CommandContext(ctx, "/bin/ps", "-p", strconv.Itoa(pid), "-o", "lstart=").Output()
		if err != nil {
			t.Fatal(err)
		}
		created = strings.TrimSpace(string(b))
	}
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
