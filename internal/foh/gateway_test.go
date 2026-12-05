package foh

import (
	"context"
	"encoding/json"

	"fmt"
	"io"
	"net/http"
	"net/http/httptest"

	"strings"
	"sync"
	"sync/atomic"

	"testing"
	"time"
)

const testKey = "hev_0123456789abcdef0123456789abcdef"

// isolateHome points HOME (and the Windows profile) at a temp dir.
func isolateHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HEV_CONFIG", "")
	t.Setenv("HEV_FOH_SESSIONS_DIR", "")
	for _, k := range []string{"OPENROUTER_API_KEY", "HEV_API_KEY", "HEV_KIT_SERVICE", "HEV_FOH_MODEL", "HEV_FOH_BASE_URL", "CODEX_HOME", "HEV_WORKSPACE", "CLAUDE_CONFIG_DIR", "HEV_FOH_CODEX_BASE_URL"} {
		t.Setenv(k, "")
	}
	return home
}

// sse answers like a current gateway, which acknowledges the hev core
// profile. Tests of an older gateway write their stream without it.
func sse(w http.ResponseWriter, chunks ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set(promptProfileHeader, GatewayPromptProfile)
	for _, c := range chunks {
		fmt.Fprintf(w, "data: %s\n\n", c)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func TestStreamTextDeltas(t *testing.T) {
	var gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/inference/chat/completions" {
			t.Errorf("path %s", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set(promptProfileHeader, GatewayPromptProfile)
		fmt.Fprint(w, ": processing\n\n")
		sse(w,
			`{"model":"us.amazon.ergo-1.0","choices":[{"delta":{"content":"Hel"}}]}`,
			`{"choices":[{"delta":{"content":"lo"}}]}`,
			`not json`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13,"prompt_tokens_details":{"cached_tokens":4,"cache_write_tokens":3},"completion_tokens_details":{"reasoning_tokens":1}}}`)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, testKey)
	var deltas []string
	res, err := c.Stream(context.Background(), ChatRequest{Messages: []Message{{Role: "user", Content: "hi"}}}, func(d Delta) {
		deltas = append(deltas, d.Text)
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(deltas, "") != "Hello" || res.Content != "Hello" || res.FinishReason != "stop" {
		t.Fatalf("deltas=%q res=%+v", deltas, res)
	}
	if res.Usage != (Usage{PromptTokens: 11, CompletionTokens: 2, TotalTokens: 13, CachedTokens: 4, CacheWriteTokens: 3, ReasoningTokens: 1}) || res.Model != DefaultModel {
		t.Fatalf("usage/model = %+v %q", res.Usage, res.Model)
	}
	if gotAuth != "Bearer "+testKey {
		t.Fatalf("auth header = %q", gotAuth)
	}
	var body map[string]any
	if json.Unmarshal([]byte(gotBody), &body) != nil || body["stream"] != true || body["model"] != DefaultModel {
		t.Fatalf("request body = %s", gotBody)
	}
}

func TestStreamToolCallAssembly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sse(w,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"read_file","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"hev_status","arguments":"{}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"pa"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"th\":\"a.txt\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`)
	}))
	defer srv.Close()
	var started []string
	res, err := NewClient(srv.URL, testKey).Stream(context.Background(), ChatRequest{}, func(d Delta) {
		if d.ToolName != "" {
			started = append(started, d.ToolName)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.ToolCalls) != 2 {
		t.Fatalf("calls = %+v", res.ToolCalls)
	}
	a, b := res.ToolCalls[0], res.ToolCalls[1]
	if a.ID != "call_a" || a.Function.Name != "read_file" || a.Function.Arguments != `{"path":"a.txt"}` {
		t.Fatalf("call a = %+v", a)
	}
	if b.ID != "call_b" || b.Function.Name != "hev_status" || b.Function.Arguments != "{}" {
		t.Fatalf("call b = %+v", b)
	}
	if strings.Join(started, ",") != "read_file,hev_status" || res.FinishReason != "tool_calls" {
		t.Fatalf("started=%v finish=%q", started, res.FinishReason)
	}
}

func TestStreamTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set(promptProfileHeader, GatewayPromptProfile)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	c := NewClient(srv.URL, testKey)
	c.Timeout = 150 * time.Millisecond
	start := time.Now()
	_, err := c.Stream(context.Background(), ChatRequest{}, nil)
	if err == nil || !ErrTimeout(err) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("timeout not enforced")
	}
	if strings.Contains(err.Error(), testKey) {
		t.Fatal("key in timeout error")
	}
}

func TestErrorRedaction(t *testing.T) {
	hvl := "hvl_" + strings.Repeat("T", 32)
	legacy := "hk_" + strings.Repeat("Z", 32)
	// The server echoes the key and its bearer header back in an error body.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprintf(w, `{"error":{"message":"bad keys %s %s %s; header was %s; model foo/bar not found"}}`, testKey, hvl, legacy, r.Header.Get("Authorization"))
	}))
	defer srv.Close()
	_, err := NewClient(srv.URL, testKey).Stream(context.Background(), ChatRequest{}, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	// Refused: the key and the bearer token.
	if strings.Contains(msg, testKey) || strings.Contains(msg, "0123456789abcdef") || strings.Contains(msg, hvl[4:]) || strings.Contains(msg, legacy[3:]) {
		t.Fatalf("secret leaked: %s", msg)
	}
	// Kept: status and the non-secret explanation.
	if !strings.Contains(msg, "401") || !strings.Contains(msg, "model foo/bar not found") || !strings.Contains(msg, redacted) {
		t.Fatalf("lost context: %s", msg)
	}
	// A mid-stream error chunk is scrubbed too.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sse(w, fmt.Sprintf(`{"error":{"message":"upstream rejected Bearer %s for anthropic/x"}}`, testKey))
	}))
	defer srv2.Close()
	_, err = NewClient(srv2.URL, testKey).Stream(context.Background(), ChatRequest{}, nil)
	if err == nil || strings.Contains(err.Error(), testKey) || !strings.Contains(err.Error(), "anthropic/x") {
		t.Fatalf("stream error = %v", err)
	}
}

func TestScrubBothSides(t *testing.T) {
	for _, s := range []string{
		"Authorization: Bearer abc.def-ghi_jkl",
		"bearer eyJhbGciOiJIUzI1NiJ9.payload",
		"key sk-or-v1-aaaaaaaaaaaaaaaaaaaaaaaa",
		"sk-ant-api03-bbbbbbbbbbbbbbbbbbbbbbbb",
		"api_key=supersecretvalue123",
		`"apiKey": "x"` + " HEV_SECRET_VALUE",
	} {
		out := Scrub(s, "HEV_SECRET_VALUE")
		for _, leak := range []string{"abc.def-ghi_jkl", "eyJhbGciOiJIUzI1NiJ9", "aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb", "supersecretvalue123", "HEV_SECRET_VALUE"} {
			if strings.Contains(out, leak) {
				t.Errorf("Scrub(%q) = %q leaks %q", s, out, leak)
			}
		}
	}
	for _, keep := range []string{
		"anthropic/claude-sonnet-5.5 returned 404",
		"read ./docs/foh-harness.md: no such file",
		"the bearer of bad news",
		"tokens: 1234 prompt, 56 completion",
		"sk-short",
	} {
		if got := Scrub(keep); got != keep {
			t.Errorf("Scrub(%q) = %q, want unchanged", keep, got)
		}
	}
}

func TestScrubKitAndLayerTokensBothSides(t *testing.T) {
	hevPayload := strings.Repeat("a1B2", 8)
	hvlPayload := strings.Repeat("Z9y8", 8)
	hkPayload := strings.Repeat("Ab9_-1", 7) + "A"
	skOrPayload := strings.Repeat("deadbeef", 8)

	tokens := []struct {
		name, token, payload string
	}{
		{"hev", "hev_" + hevPayload, hevPayload},
		{"hvl", "hvl_" + hvlPayload, hvlPayload},
		{"hk", "hk_" + hkPayload, hkPayload},
		{"hk-21", "hk_abCD0123_sample-value", "abCD0123_sample-value"},
		{"sk-or-v1", "sk-or-v1-" + skOrPayload, skOrPayload},
	}

	// Scrub must catch all token formats even when the raw key is NOT passed as an argument.
	for _, tc := range tokens {
		samples := []string{
			tc.token,
			"plain text error with " + tc.token + " inside",
			fmt.Sprintf(`{"error":{"message":"rejected %s"},"key":"%s"}`, tc.token, tc.token),
			fmt.Sprintf(`curl --key=%s -H "Authorization: Bearer %s" https://kit.hevmind.com/v1/inference`, tc.token, tc.token),
			fmt.Sprintf("https://kit.hevmind.com/v1/inference?token=%s&foo=bar", tc.token),
			fmt.Sprintf("HTTP 401: invalid credential %s", tc.token),
			"auth=Bearer%20" + tc.token,
			"q=a%3D" + tc.token + "%26b=1",
			"GET /x?a=1%26" + tc.token,
			"q=" + tc.token + "%26" + tc.token,
		}
		for _, in := range samples {
			out := Scrub(in)
			if strings.Contains(out, tc.token) || strings.Contains(out, tc.payload) {
				t.Errorf("Scrub(%q) = %q leaked %s", in, out, tc.name)
			}
			if !strings.Contains(out, redacted) {
				t.Errorf("Scrub(%q) = %q missing %s", in, out, redacted)
			}
			if Scrub(out) != out {
				t.Errorf("Scrub(%q) not idempotent: %q -> %q", in, out, Scrub(out))
			}
		}
		if got := Scrub("q=a%3D" + tc.token + "%26b=1"); got != "q=a%3D"+redacted+"%26b=1" {
			t.Errorf("Scrub pct delimiter %s = %q, want %q", tc.name, got, "q=a%3D"+redacted+"%26b=1")
		}
	}

	// Underscore-adjacent and back-to-back exact 32-char hev_/hvl_ tokens preserve surrounding delimiters.
	hevToken := "hev_" + hevPayload
	hvlToken := "hvl_" + hvlPayload
	for _, uc := range []struct{ in, want string }{
		{"X_" + hevToken, "X_" + redacted},
		{hevToken + "_x", redacted + "_x"},
		{"X_" + hevToken + "_x", "X_" + redacted + "_x"},
		{"X_" + hvlToken + "_y", "X_" + redacted + "_y"},
		{hevToken + "_" + hevToken, redacted + "_" + redacted},
		{hevToken + "_" + hvlToken, redacted + "_" + redacted},
		{hevToken + " " + hvlToken, redacted + " " + redacted},
	} {
		got := Scrub(uc.in)
		if got != uc.want {
			t.Errorf("Scrub(%q) = %q, want %q", uc.in, got, uc.want)
		}
		if Scrub(got) != got {
			t.Errorf("Scrub(%q) not idempotent", uc.in)
		}
	}

	// Permitted/preserved side: Prometheus metrics, tool names, env var names, and wordmark prose.
	for _, keep := range []string{
		"hev_cluster_agents_working",
		"hev_dispatch_runs_total",
		"hev_dispatch",
		"hev_board_post",
		"my_hev_metric",
		"HEV_API_KEY",
		"HEVLAYER_API_KEY",
		"hev_ kit",
		"hev_abcdefghijklmnopqrstuvwxyz_suffix",
		"hev_abcdefghijklmnopqrstuvwxyz_total",
		"hvl_abcdefghijklmnopqrstuvwxyz_metric",
		"foo%20hev_abcdefghijklmnopqrstuvwxyz_total",
		"foo%20hev_dispatch",
		"hk_word",
		"hk_short_id",
		"metrics: hev_cluster_agents_working and hev_dispatch_runs_total via hev_dispatch / hev_board_post",
		"set HEV_API_KEY or HEVLAYER_API_KEY in hev_ kit",
	} {
		if got := Scrub(keep); got != keep {
			t.Errorf("Scrub(%q) = %q, want unchanged", keep, got)
		}
	}
}

func TestGatewayTargetAndCredentialBoundary(t *testing.T) {
	isolateHome(t)
	var mu sync.Mutex
	var requests []ChatRequest
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/inference/chat/completions" {
			t.Errorf("wrong gateway path %q", r.URL.Path)
		}
		var req ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		mu.Lock()
		requests = append(requests, req)
		mu.Unlock()
		sse(w, `{"choices":[{"delta":{"content":"OK"}}]}`)
	}))
	defer gateway.Close()

	ctx := context.Background()
	t.Setenv("OPENROUTER_API_KEY", "unused-provider-key")
	if _, err := (Config{}).Gateway(ctx); err != ErrNoAPIKey {
		t.Fatalf("legacy provider key selected: %v", err)
	}
	for _, prefix := range []string{"hev_", "hvl_"} {
		key := prefix + strings.Repeat("a", 32)
		t.Setenv("HEV_API_KEY", key)
		client, err := (Config{BaseURL: gateway.URL + "/v1/inference/"}).Gateway(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, model := range []string{"", summaryModel} {
			if _, err := client.Stream(ctx, ChatRequest{Model: model}, nil); err != nil {
				t.Fatal(err)
			}
		}
		for _, target := range []string{"https://openrouter.ai", "https://API.OPENROUTER.AI.", "https://api.openai.com",
			"http://gateway.example", gateway.URL + "?q=" + key, gateway.URL + "#fragment"} {
			if _, err := (Config{BaseURL: target}).Gateway(ctx); err == nil || strings.Contains(err.Error(), key) {
				t.Errorf("unsafe target accepted or error leaked the key")
			}
		}
		if _, err := client.Stream(ctx, ChatRequest{Model: "other/provider"}, nil); err == nil {
			t.Fatal("accepted a non-Ergo alias")
		}
	}
	for _, tc := range []struct{ key, want string }{
		{"hk_" + strings.Repeat("z", 32), "legacy"},
		{"unrecognized-gateway-credential", "requires a Club Kit or Layer key"},
	} {
		t.Setenv("HEV_API_KEY", tc.key)
		_, err := (Config{BaseURL: gateway.URL}).Gateway(ctx)
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), tc.key) {
			t.Fatal("expected a scrubbed credential refusal")
		}
		if _, err := NewClient(gateway.URL, tc.key).Stream(ctx, ChatRequest{}, nil); err == nil {
			t.Fatal("low-level client accepted a refused credential")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 4 || requests[0].Model != DefaultModel || requests[1].Model != summaryModel ||
		requests[2].Model != DefaultModel || requests[3].Model != summaryModel {
		t.Fatalf("gateway received unexpected requests: %+v", requests)
	}
}

func TestGatewayRefusesRedirectsBeforeForwardingCredentials(t *testing.T) {
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/elsewhere", http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	c := NewClient(redirect.URL, testKey)
	c.HTTP = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return nil }}
	_, err := c.Stream(context.Background(), ChatRequest{}, nil)
	if err == nil || !strings.Contains(err.Error(), "redirect refused") || hits.Load() != 0 {
		t.Fatalf("expected redirect refusal, got %v, target hits %d", err, hits.Load())
	}
}
