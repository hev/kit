//go:build !windows && !darwin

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
		cmd := exec.CommandContext(ctx, "/bin/ps", "-p", strconv.Itoa(pid), "-o", "lstart=")
		env := make([]string, 0, len(os.Environ())+3)
		for _, entry := range os.Environ() {
			key, _, _ := strings.Cut(entry, "=")
			switch {
			case strings.EqualFold(key, "TZ"),
				strings.EqualFold(key, "LC_ALL"),
				strings.EqualFold(key, "LC_TIME"),
				strings.EqualFold(key, "LANG"):
				continue
			}
			env = append(env, entry)
		}
		cmd.Env = append(env, "LC_ALL=C", "LANG=C", "TZ=UTC")
		b, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		raw := strings.TrimSpace(string(b))
		ts, err := time.ParseInLocation(time.ANSIC, raw, time.UTC)
		if err != nil {
			t.Fatalf("parse UTC ps lstart %q: %v", raw, err)
		}
		created = "utc:" + ts.UTC().Format("2006-01-02T15:04:05Z")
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
