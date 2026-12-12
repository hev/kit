package choose

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func validConfig(endpoint string) Config {
	return Config{Enabled: true, Endpoint: endpoint, Candidates: []string{"codex", "agy/gemini-4-neon-medium"}, Fallback: "codex"}
}

func TestValidateKeepsOnlySupportedEndpointsDurationsAndCandidates(t *testing.T) {
	for _, scheme := range []string{"http", "https"} {
		cfg := validConfig(scheme + "://gateway.example/v1/choose")
		for _, duration := range []string{"", "1ms", "60s"} {
			cfg.Timeout = duration
			if err := cfg.Validate(); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, mutate := range []func(*Config){
		func(c *Config) { c.Endpoint = "file:///private/v1/choose" },
		func(c *Config) { c.Endpoint = "https://user:secret@gateway.example/v1/choose" },
		func(c *Config) { c.Endpoint = "https://gateway.example/other" },
		func(c *Config) { c.Timeout = "0s" },
		func(c *Config) { c.Timeout = "-1s" },
		func(c *Config) { c.Timeout = "60.001s" },
		func(c *Config) { c.Candidates = nil },
		func(c *Config) { c.Candidates = []string{"auto", "codex/", "other/model"} },
		func(c *Config) { c.Fallback = "codex/auto" },
	} {
		cfg := validConfig("https://gateway.example/v1/choose")
		mutate(&cfg)
		if err := cfg.Validate(); err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "/private") {
			t.Fatalf("invalid or unsafe validation result: %v", err)
		}
	}
}

func TestRouteKeepsExactCandidatesAndFallsBackWithSafeDiagnostics(t *testing.T) {
	const token = "private-test-bearer"
	t.Setenv("CHOOSE_TEST_TOKEN", token)
	for _, tc := range []struct {
		name    string
		body    string
		status  int
		timeout bool
		want    string
		reason  string
	}{
		{"exact", `{"choice":"agy/gemini-4-neon-medium","model":"hev-choose","confidence":0.9}`, 200, false, "agy/gemini-4-neon-medium", ""},
		{"unlisted", `{"choice":"agy/gemini-4-neon-medium "}`, 200, false, "codex", "unlisted"},
		{"server-error", token + " /home/private/config.toml", 500, false, "codex", "unsuccessful"},
		{"timeout", "", 200, true, "codex", "timed out"},
		{"oversized", strings.Repeat(" ", maxBody+1), 200, false, "codex", "unreadable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/choose" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer "+token {
					t.Error("invalid choose HTTP request")
				}
				var request struct {
					Mode string
					RouteRequest
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Mode != "route" ||
					request.Prompt != "task [redacted]" || request.Context != "rules\n\nextra" || len(request.Candidates) != 2 {
					t.Error("invalid route payload")
				}
				if tc.timeout {
					select {
					case <-r.Context().Done():
					case <-time.After(time.Second):
					}
					return
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer s.Close()
			cfg := validConfig(s.URL + "/v1/choose")
			cfg.TokenEnv, cfg.Rules = "CHOOSE_TEST_TOKEN", "rules"
			if tc.timeout {
				cfg.Timeout = "100ms"
			}
			result, err := (&Client{Config: cfg}).Route(t.Context(), RouteRequest{Prompt: "task " + token, Context: "extra"})
			if err != nil || result.Choice != tc.want || result.Fallback != (tc.reason != "") ||
				!strings.Contains(result.FallbackReason, tc.reason) || strings.Contains(result.FallbackReason, token) ||
				strings.Contains(result.FallbackReason, "/home/private") {
				t.Fatalf("invalid route result: %+v, %v", result, err)
			}
			if !result.Fallback && (result.Model != "hev-choose" || result.Confidence != 0.9 || result.FallbackReason != "") {
				t.Fatalf("lost decision metadata: %+v", result)
			}
		})
	}
}

func TestConfigLoadKeepsKnownSettingsAndRefusesUnknownSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("HEV_CONFIG", path)
	input := "[kit]\nkey='hev_test-sign-in'\n[unrelated]\nkey=true\n[choose]\nenabled=true\nendpoint='https://gateway.example/v1/choose'\ncandidates=['codex']\n"
	for _, test := range []struct {
		extra string
		valid bool
	}{{"", true}, {"typo=true\n", false}, {"timeout=''\n", false}, {"token_env=123\n", false}} {
		if err := os.WriteFile(path, []byte(input+test.extra), 0600); err != nil {
			t.Fatal(err)
		}
		client, err := Load()
		if (err == nil) != test.valid {
			t.Fatalf("load result: %v", err)
		}
		if test.valid {
			if key, err := client.token(); err != nil || key != "hev_test-sign-in" {
				t.Fatal("missing signed-in bearer")
			}
		}
	}
}

func TestCandidateEffortRequiresConcreteModelAndCompatibleHarness(t *testing.T) {
	for _, tc := range []struct{ value, h, m, e string }{
		{"codex", "codex", "", ""}, {"claude/opus", "claude", "opus", ""},
		{"agy/neon/high", "agy", "neon", "high"}, {"codex/gpt-6.3-astra/persistent", "codex", "gpt-6.3-astra", "persistent"},
	} {
		h, m, e, ok := Candidate(tc.value)
		if !ok || h != tc.h || m != tc.m || e != tc.e {
			t.Errorf("%s parsed as %q %q %q (%v)", tc.value, h, m, e, ok)
		}
	}
	for _, value := range []string{"codex/m/bogus", "codex//high", "codex/auto/high", "codex/m/", "codex/m/high/max", "claude/opus/persistent", "agy/m/persistent", "grok/m/persistent", "pi/m/persistent", "opencode/m/persistent", "auto/m/persistent", "codex/m/private-secret"} {
		for _, fallback := range []bool{false, true} {
			c := validConfig("https://example.org/v1/choose")
			if fallback {
				c.Fallback = value
			} else {
				c.Candidates = []string{value}
			}
			if err := c.Validate(); err == nil || strings.Contains(err.Error(), "private-secret") {
				t.Errorf("unsafe or missing validation error for %q (fallback %v)", value, fallback)
			}
		}
	}
}
