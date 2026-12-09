package usage

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var testNow = time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

func agyJSON() string {
	return `{"command":{"data":{"groups":[{"id":"gemini","buckets":[{"id":"five","name":"Gemini","window":"5h","remaining_fraction":0.2,"reset_time":"2026-12-09T00:00:00Z"},{"id":"week","window":"weekly","remaining_fraction":0.21,"reset_time":"2026-12-09T00:00:00Z"}]},{"id":"third","buckets":[{"id":"inactive","window":"weekly","remaining_fraction":0,"reset_time":"1970-01-01T00:00:00Z"}]}]}}}`
}
func TestRuleAgyThresholdAndEpoch(t *testing.T) {
	h := parseAgy([]byte(agyJSON()), testNow)
	s := Snapshot{Workspace: "test", Harnesses: []Harness{h}}
	normalize(&s, 20, testNow)
	b := s.Harnesses[0].Buckets
	if len(b) != 3 || b[0].Remaining != 20 || b[0].Used != 80 || !b[0].Low || b[1].Low || b[2].Low || b[2].ResetAt != "" || b[2].Active || b[2].Remaining != 0 || b[2].Group != "third" {
		t.Fatalf("unexpected buckets: %+v", b)
	}
	for _, raw := range []string{`not-json`, `{}`, `{"command":{"data":{"groups":[{"buckets":[{"id":"bad"}]}]}}}`} {
		if got := parseAgy([]byte(raw), testNow); got.Status != "error" {
			t.Fatalf("malformed accepted: %+v", got)
		}
	}
}
func TestRuleCodexActiveExpiredMissing(t *testing.T) {
	for _, expired := range []bool{false, true} {
		t.Run(fmt.Sprint(expired), func(t *testing.T) {
			reset := testNow.Add(time.Hour)
			if expired {
				reset = testNow.Add(-time.Hour)
			}
			raw := fmt.Sprintf("{\"payload\":{\"rate_limits\":{\"primary\":{\"used_percent\":88,\"window_minutes\":300,\"resets_at\":%d},\"secondary\":null}}}\n", reset.Unix())
			h := parseCodex(context.Background(), strings.NewReader(raw), testNow, testNow)
			s := Snapshot{Harnesses: []Harness{h}}
			normalize(&s, 20, testNow)
			b := s.Harnesses[0].Buckets[0]
			want := 12.
			if expired {
				want = 100
			}
			if b.Remaining != want || b.Used != 100-want || b.Low == expired || b.ResetAt != reset.Format(time.RFC3339) {
				t.Fatalf("bucket: %+v", b)
			}
			if Check(s, "codex", 20) != map[bool]int{true: 0, false: 1}[expired] {
				t.Fatal("expired quota should be available and replenished")
			}
		})
	}
	if h := sampleCodex(context.Background(), Options{Home: t.TempDir()}, testNow); h.Status != "unavailable" {
		t.Fatal(h)
	}
}
func TestRuleCodexNewestAndLastEvent(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".codex", "sessions", "2026", "12")
	os.MkdirAll(dir, 0700)
	for i, used := range []int{10, 90} {
		path := filepath.Join(dir, fmt.Sprintf("rollout-%d.jsonl", i))
		raw := fmt.Sprintf("{\"payload\":{\"rate_limits\":{\"primary\":{\"used_percent\":%d,\"window_minutes\":300}}}}\n", used)
		os.WriteFile(path, []byte(raw), 0600)
		os.Chtimes(path, testNow.Add(time.Duration(i)*time.Second), testNow.Add(time.Duration(i)*time.Second))
	}
	h := sampleCodex(context.Background(), Options{Home: home}, testNow)
	if h.Status != "ok" || h.Buckets[0].Remaining != 10 {
		t.Fatal(h)
	}
}
func installAgy(t *testing.T, body string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX subprocess fixture")
	}
	bin := t.TempDir()
	if e := os.WriteFile(filepath.Join(bin, "agy"), []byte("#!/bin/sh\n"+body), 0700); e != nil {
		t.Fatal(e)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}
func TestRuleAgyErrorsAreBoundedAndRedacted(t *testing.T) {
	for _, body := range []string{"echo 'Bearer secret-token /Users/private/home sk-test-key' >&2; exit 1", "echo malformed", "while :; do :; done"} {
		t.Run(body[:4], func(t *testing.T) {
			installAgy(t, body)
			start := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			h := sampleAgy(ctx, Options{}, testNow)
			if h.Status != "error" || time.Since(start) > 2*time.Second {
				t.Fatal(h)
			}
			raw, _ := json.Marshal(h)
			for _, secret := range []string{"secret-token", "/Users/private", "sk-test-key", "Bearer"} {
				if strings.Contains(string(raw), secret) {
					t.Fatalf("leaked %s", secret)
				}
			}
		})
	}
}
func TestRuleCacheRefreshAndReadOnly(t *testing.T) {
	home := t.TempDir()
	counter := filepath.Join(home, "counter")
	t.Setenv("USAGE_COUNTER", counter)
	installAgy(t, "echo run >> \"$USAGE_COUNTER\"\nprintf '%s' '"+strings.ReplaceAll(agyJSON(), "2026-12-09", "2099-12-09")+"'")
	o := Options{Home: home, Workspace: "test", Threshold: 20}
	s, e := Sample(context.Background(), o)
	if e != nil || s.Harnesses[0].Status != "ok" {
		t.Fatalf("%+v %v", s, e)
	}
	if _, e = Sample(context.Background(), o); e != nil {
		t.Fatal(e)
	}
	b, _ := os.ReadFile(counter)
	if strings.Count(string(b), "run") != 1 {
		t.Fatal("fresh cache sampled")
	}
	before := string(b)
	if _, e = ReadCached(home, "test", 10, time.Now()); e != nil {
		t.Fatal(e)
	}
	b, _ = os.ReadFile(counter)
	if string(b) != before {
		t.Fatal("cache read sampled")
	}
	o.Refresh = true
	if _, e = Sample(context.Background(), o); e != nil {
		t.Fatal(e)
	}
	b, _ = os.ReadFile(counter)
	if strings.Count(string(b), "run") != 2 {
		t.Fatal("refresh failed to sample")
	}
	st, _ := os.Stat(cachePath(home, "test"))
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0600 {
		t.Fatal(st.Mode())
	}
	cached, e := ReadCached(home, "test", 20, time.Now().Add(2*TTL))
	if e != nil || !cached.Harnesses[0].Stale {
		t.Fatal("stale cache not marked")
	}
	if e = os.WriteFile(cachePath(home, "test"), make([]byte, maxBytes+1), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e = ReadCached(home, "test", 20, time.Now()); e == nil {
		t.Fatal("unbounded cache accepted")
	}
}
func TestRuleCheckExitCodes(t *testing.T) {
	for _, tc := range []struct {
		remaining float64
		status    string
		stale     bool
		selector  string
		want      int
	}{{21, "ok", false, "agy", 0}, {20, "ok", false, "agy/five", 1}, {0, "ok", false, "", 1}, {21, "unavailable", false, "agy", 2}, {21, "ok", true, "agy", 2}, {21, "ok", false, "codex", 2}, {21, "ok", false, "agy/missing", 2}} {
		s := Snapshot{Harnesses: []Harness{{Harness: "agy", Status: tc.status, Stale: tc.stale, Buckets: []Bucket{{ID: "five", Remaining: tc.remaining, Active: true}}}}}
		if got := Check(s, tc.selector, 20); got != tc.want {
			t.Fatalf("%+v got %d", tc, got)
		}
	}
}
func TestRuleClaudeExplicitRefreshAndHTTPFailures(t *testing.T) {
	home := t.TempDir()
	o := Options{Home: home}
	if h := sampleClaude(context.Background(), o, testNow); h.Status != "unavailable" {
		t.Fatal(h)
	}
	dir := filepath.Join(home, ".claude")
	os.MkdirAll(dir, 0700)
	os.WriteFile(filepath.Join(dir, "usage.json"), []byte(`{"five_hour":{"utilization":90,"resets_at":"2099-01-01T00:00:00Z"},"seven_day":null}`), 0600)
	if h := sampleClaude(context.Background(), o, testNow); h.Status != "ok" || h.Buckets[0].Remaining != 10 {
		t.Fatal(h)
	}
	o.Refresh = true
	if h := sampleClaude(context.Background(), o, testNow); h.Status != "unavailable" {
		t.Fatal("refresh must require credentials", h)
	}
	for _, code := range []int{200, 429, 401, 500} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer secret-token" {
					t.Error("missing auth")
				}
				w.WriteHeader(code)
				fmt.Fprint(w, `{"five_hour":{"utilization":80,"resets_at":"2099-01-01T00:00:00Z"}}`)
			}))
			defer server.Close()
			h := fetchClaude(context.Background(), server.Client(), server.URL, "secret-token", testNow)
			want := map[int]string{200: "ok", 429: "rate_limited", 401: "unavailable", 500: "error"}[code]
			if h.Status != want {
				t.Fatal(h)
			}
			raw, _ := json.Marshal(h)
			if strings.Contains(string(raw), "secret-token") {
				t.Fatal("token leaked")
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	h := fetchClaude(ctx, &http.Client{}, "http://127.0.0.1:1/private", "secret-token", testNow)
	raw, _ := json.Marshal(h)
	if h.Status != "error" || strings.Contains(string(raw), "127.0.0.1") || strings.Contains(string(raw), "secret-token") {
		t.Fatal(string(raw))
	}
}
func TestRuleLabelsAndCachedErrorsCannotLeak(t *testing.T) {
	h := parseAgy([]byte(strings.ReplaceAll(agyJSON(), "Gemini", "/Users/private/token")), testNow)
	h.Error = "Authorization: Bearer secret-token C:\\Users\\secret"
	s := Snapshot{Workspace: "test", Harnesses: []Harness{h}}
	normalize(&s, 20, testNow)
	raw, _ := json.Marshal(s)
	for _, secret := range []string{"/Users/", "Bearer", "secret-token", "C:"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal(string(raw))
		}
	}
}

func TestRuleProfileSelectionAndHarnessFailureIsolation(t *testing.T) {
	home := t.TempDir()
	profile := filepath.Join(home, "agy-profile")
	t.Setenv("USAGE_PROFILE", profile)
	t.Setenv("GEMINI_API_KEY", "another-workspace-key")
	t.Setenv("GOOGLE_API_KEY", "another-workspace-key")
	t.Setenv("APPDATA", "/another/workspace")
	installAgy(t, `[ "$HOME" = "$USAGE_PROFILE" ] || exit 1
[ "$1" = usage ] && [ "$2" = --json ] || exit 1
[ -z "$GEMINI_API_KEY" ] && [ -z "$GOOGLE_API_KEY" ] || exit 1
[ "$APPDATA" = "$HOME/AppData/Roaming" ] || exit 1
printf '%s' '`+strings.ReplaceAll(agyJSON(), "2026-12-09", "2099-12-09")+`'`)
	s, e := Sample(context.Background(), Options{Home: home, AgyHome: profile, Workspace: "test", Threshold: 20})
	if e != nil || s.Harnesses[0].Status != "ok" {
		t.Fatalf("%+v %v", s, e)
	}
	// An agy error cannot discard an available local Codex quota.
	installAgy(t, "exit 1")
	dir := filepath.Join(home, ".codex", "sessions")
	if e = os.MkdirAll(dir, 0700); e != nil {
		t.Fatal(e)
	}
	raw := `{"payload":{"rate_limits":{"primary":{"used_percent":10,"window_minutes":300}}}}` + "\n"
	if e = os.WriteFile(filepath.Join(dir, "rollout.jsonl"), []byte(raw), 0600); e != nil {
		t.Fatal(e)
	}
	s, e = Sample(context.Background(), Options{Home: home, Workspace: "test", Refresh: true, Threshold: 20})
	if e != nil || s.Harnesses[0].Status != "error" || s.Harnesses[1].Status != "ok" || s.Harnesses[1].Buckets[0].Remaining != 90 {
		t.Fatalf("%+v %v", s, e)
	}
}
func TestRuleCacheCannotLeakInjectedSecrets(t *testing.T) {
	home := t.TempDir()
	for _, value := range []string{"Bearer secret-token", "/tmp/private/key", "C:\\Users\\private", "AIzaAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", "ghp_abcdefghijklmnopqrstuvwxyz1234567890"} {
		s := Snapshot{Workspace: "test", Harnesses: []Harness{{Harness: "agy", Status: value, Error: value, SampledAt: testNow, Buckets: []Bucket{{ID: value, Group: value, Name: value, Window: value, ResetAt: value, Active: true}}}}}
		if e := writeCache(home, s); e != nil {
			t.Fatal(e)
		}
		got, e := ReadCached(home, "test", 20, testNow)
		if e != nil {
			t.Fatal(e)
		}
		raw, _ := json.Marshal(got)
		if strings.Contains(string(raw), value) {
			t.Fatalf("cache leaked %q", value)
		}
	}
}

func TestRuleLocalReadRefusesSpecialAndOversizedFiles(t *testing.T) {
	dir := t.TempDir()
	if _, e := readBounded(dir); e == nil {
		t.Fatal("directory accepted")
	}
	path := filepath.Join(dir, "large")
	if e := os.WriteFile(path, make([]byte, maxBytes+1), 0600); e != nil {
		t.Fatal(e)
	}
	if _, e := readBounded(path); e == nil {
		t.Fatal("oversized file accepted")
	}
	link := filepath.Join(dir, "link")
	if e := os.Symlink(path, link); e == nil {
		if _, e := readBounded(link); e == nil {
			t.Fatal("symlink accepted")
		}
	}
}

func TestRuleOnlyCodexAssumesReplenishmentAfterReset(t *testing.T) {
	for _, name := range []string{"agy", "claude", "codex"} {
		s := Snapshot{Harnesses: []Harness{{Harness: name, Status: "ok", SampledAt: testNow, Buckets: []Bucket{{Remaining: 10, Active: true, ResetAt: testNow.Add(-time.Hour).Format(time.RFC3339)}}}}}
		normalize(&s, 20, testNow)
		b := s.Harnesses[0].Buckets[0]
		want := 10.
		if name == "codex" {
			want = 100
		}
		if b.Remaining != want || b.Low {
			t.Fatalf("%s: %+v", name, b)
		}
	}
}
