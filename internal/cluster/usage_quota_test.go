package cluster

import (
	"encoding/json"
	"github.com/hev/kit/internal/usage"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRuleUsageIPCIsCachedOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", t.TempDir())
	if cachedUsage("hev") != nil {
		t.Fatal("missing cache should be absent")
	}
	dir := filepath.Join(home, ".hev", "state")
	os.MkdirAll(dir, 0700)
	s := usage.Snapshot{Workspace: "hev", Harnesses: []usage.Harness{{Harness: "agy", Status: "ok", SampledAt: time.Now(), Buckets: []usage.Bucket{{ID: "five", Window: "5h", Remaining: 12, Active: true}}}}}
	raw, _ := json.Marshal(s)
	os.WriteFile(filepath.Join(dir, "usage-hev.json"), raw, 0600)
	got := cachedUsage("")
	if got == nil || !got.LowQuota || len(got.Warnings) != 1 {
		t.Fatalf("%+v", got)
	}
	if cachedUsage("other") != nil {
		t.Fatal("cross-workspace cache")
	}
}
