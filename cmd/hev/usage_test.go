package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/usage"
)

func TestUsageRuleCLIJSONThresholdAndCheck(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HEV_WORKSPACE_HOST_HOME", home)
	t.Setenv("HEV_CONFIG", filepath.Join(home, "config.toml"))
	t.Setenv("HEV_WORKSPACE", "hev")
	if e := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[workspaces.hev]\ndir = '"+filepath.ToSlash(home)+"'\n"), 0600); e != nil {
		t.Fatal(e)
	}
	state := filepath.Join(home, ".hev", "state")
	os.MkdirAll(state, 0700)
	snapshot := usage.Snapshot{Workspace: "hev", Harnesses: []usage.Harness{{Harness: "agy", Status: "ok", SampledAt: time.Now(), Buckets: []usage.Bucket{{ID: "five", Window: "5h", Remaining: 20, Active: true}}}, {Harness: "claude", Status: "unavailable", SampledAt: time.Now(), Buckets: []usage.Bucket{}}}}
	raw, _ := json.Marshal(snapshot)
	os.WriteFile(filepath.Join(state, "usage-hev.json"), raw, 0600)
	for _, tc := range []struct {
		args []string
		code int
	}{{[]string{"check", "agy", "--min-remaining", "19"}, 0}, {[]string{"check", "agy/five", "--min-remaining", "20"}, 1}, {[]string{"check", "claude"}, 2}, {[]string{"check", "missing"}, 2}} {
		cmd := newUsageCmd()
		cmd.SetArgs(tc.args)
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		err := cmd.Execute()
		code := 0
		if err != nil {
			e, ok := err.(*commandExit)
			if !ok {
				t.Fatal(err)
			}
			code = e.code
		}
		if code != tc.code {
			t.Fatalf("%v: got %d want %d", tc.args, code, tc.code)
		}
	}
	cmd := newUsageCmd()
	cmd.SetArgs([]string{"--json", "--threshold", "19"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	var got usage.Snapshot
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.LowQuota || got.Threshold != 19 || got.Warnings == nil {
		t.Fatal(out.String())
	}
	// Brief's usage hook reads cache only even with an agy executable unavailable.
	t.Setenv("PATH", t.TempDir())
	warnings := cachedUsageWarnings()
	if len(warnings) != 1 || !strings.Contains(warnings[0], "agy 5h 20%") {
		t.Fatal(warnings)
	}
}
func TestUsageRuleBriefOnlyShowsWarningsWhenLow(t *testing.T) {
	for _, warnings := range [][]string{nil, {"agy 5h 12%"}} {
		var out bytes.Buffer
		writeStatusBrief(&out, statusBrief{usageWarnings: warnings})
		if strings.Contains(out.String(), "LowQuota:") != (len(warnings) > 0) {
			t.Fatal(out.String())
		}
	}
}
