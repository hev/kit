package foh

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// captureGateway records raw request bodies and answers like a current
// gateway: it acknowledges the profile on hev core and streams one reply.
type captureGateway struct {
	mu     sync.Mutex
	bodies []map[string]json.RawMessage
	reqs   []ChatRequest
	reply  func(w http.ResponseWriter, req ChatRequest)
}

func (g *captureGateway) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var raw map[string]json.RawMessage
		var req ChatRequest
		if json.Unmarshal(b, &raw) != nil || json.Unmarshal(b, &req) != nil {
			t.Errorf("bad request body %s", b)
		}
		g.mu.Lock()
		g.bodies = append(g.bodies, raw)
		g.reqs = append(g.reqs, req)
		g.mu.Unlock()
		if g.reply != nil {
			g.reply(w, req)
			return
		}
		if req.PromptProfile != "" {
			w.Header().Set(promptProfileHeader, req.PromptProfile)
		}
		w.Header().Set("X-Hev-Model", req.Model)
		sse(w, `{"model":"us.amazon.ergo-1.0","choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`)
	}
}

func coreAliases() []string {
	return []string{"hev-core", "hev-core-summarize", "hev-core-mantle", "hev-core-outer", "hev-core-inner", "hev-core-mantle-0-0", "hev-core-inner-0-0"}
}

// Rule: every hev core alias carries prompt_profile and workspace_context and
// no client system message; the user/assistant/tool history is sent as is.
func TestGatewayProfileForEveryCoreAlias(t *testing.T) {
	isolateHome(t)
	g := &captureGateway{}
	srv := httptest.NewServer(g.handler(t))
	defer srv.Close()
	history := []Message{
		{Role: "user", Content: "list peers"},
		{Role: "assistant", ToolCalls: []ToolCall{call("c1", "hev_peers", `{"action":"ls"}`)}},
		{Role: "tool", ToolCallID: "c1", Name: "hev_peers", Content: "one peer"},
	}
	for _, alias := range coreAliases() {
		agent := NewAgent(NewClient(srv.URL, testKey), nil, alias, "LOCAL SYSTEM PROMPT")
		agent.LiveContext = func() WorkspaceContext {
			return WorkspaceContext{Host: "mini", Workspace: "hev", KitVersion: "v0.8.0", Cwd: "/Users/someone/src/kit",
				DocsURL: "https://hevkit.com/docs", LLMsTxtURL: "https://hevkit.com/llms.txt", Time: "2026-12-05T02:00:00Z"}
		}
		agent.LoadHistory(history)
		res, err := agent.Provider.Stream(context.Background(), agent.requestFor(alias, agent.LiveContext()), nil)
		if err != nil {
			t.Fatalf("%s: %v", alias, err)
		}
		if res.Model != alias || res.GatewayModel != alias {
			t.Fatalf("%s: response identity %q / %q, want the public alias", alias, res.Model, res.GatewayModel)
		}
	}
	if len(g.bodies) != len(coreAliases()) {
		t.Fatalf("requests = %d", len(g.bodies))
	}
	for i, raw := range g.bodies {
		alias := coreAliases()[i]
		if string(raw["prompt_profile"]) != `"kit-default-v1"` {
			t.Fatalf("%s: prompt_profile = %s", alias, raw["prompt_profile"])
		}
		var wc map[string]any
		if err := json.Unmarshal(raw["workspace_context"], &wc); err != nil {
			t.Fatalf("%s: workspace_context = %s", alias, raw["workspace_context"])
		}
		want := map[string]any{"host": "mini", "workspace": "hev", "kit_version": "v0.8.0", "model": alias, "project": "kit",
			"docs_url": "https://hevkit.com/docs", "llms_txt_url": "https://hevkit.com/llms.txt", "time": "2026-12-05T02:00:00Z"}
		if len(wc) != len(want) {
			t.Fatalf("%s: workspace_context fields = %v", alias, wc)
		}
		for k, v := range want {
			if wc[k] != v {
				t.Fatalf("%s: workspace_context[%s] = %v, want %v", alias, k, wc[k], v)
			}
		}
		req := g.reqs[i]
		for _, m := range req.Messages {
			if m.Role == "system" || m.Role == "developer" {
				t.Fatalf("%s: sent a %s message", alias, m.Role)
			}
		}
		if len(req.Messages) != len(history) || req.Messages[0].Content != "list peers" || req.Messages[2].Content != "one peer" ||
			req.Messages[1].ToolCalls[0].ID != "c1" {
			t.Fatalf("%s: history changed: %+v", alias, req.Messages)
		}
		if strings.Contains(string(mustJSON(raw)), "LOCAL SYSTEM PROMPT") || strings.Contains(string(mustJSON(raw)), "/Users/someone") {
			t.Fatalf("%s: local prompt or path leaked into the request", alias)
		}
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

// Rule: aliases outside hev core keep the local composed prompt and the live
// context in the newest user message, and never send the profile fields.
func TestDirectAliasKeepsLocalPrompt(t *testing.T) {
	isolateHome(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("agent rules"), 0o600)
	system, err := (PromptComposer{Cwd: dir}).Compose()
	if err != nil {
		t.Fatal(err)
	}
	g := &captureGateway{}
	srv := httptest.NewServer(g.handler(t))
	defer srv.Close()
	agent := NewAgent(NewClient(srv.URL, testKey), nil, "claude-opus-5.5", system)
	agent.LiveContext = func() WorkspaceContext { return WorkspaceContext{Host: "mini", Cwd: dir} }
	if err := agent.Run(context.Background(), "hello", nil); err != nil {
		t.Fatal(err)
	}
	raw, req := g.bodies[0], g.reqs[0]
	if _, ok := raw["prompt_profile"]; ok {
		t.Fatal("non-core request sent prompt_profile")
	}
	if _, ok := raw["workspace_context"]; ok {
		t.Fatal("non-core request sent workspace_context")
	}
	if req.Messages[0].Role != "system" || req.Messages[0].Content != system || !strings.Contains(system, "agent rules") {
		t.Fatalf("system message = %+v", req.Messages[0])
	}
	if want := "[Current workspace context]\nhost: mini\ncwd: " + dir + "\n\n[User message]\nhello"; req.Messages[1].Content != want {
		t.Fatalf("user message = %q", req.Messages[1].Content)
	}
	if agent.UsesGatewayProfile() {
		t.Fatal("non-core alias reported as gateway-managed")
	}
	if agent.History()[0].Content != "hello" {
		t.Fatal("live context persisted in history")
	}
}

// Rule: the client refuses to put a system or developer message on the hev
// core path, and strips stray profile fields from non-core requests.
func TestStreamGuardsProfileBoundary(t *testing.T) {
	isolateHome(t)
	g := &captureGateway{}
	srv := httptest.NewServer(g.handler(t))
	defer srv.Close()
	c := NewClient(srv.URL, testKey)
	for _, role := range []string{"system", "developer"} {
		_, err := c.Stream(context.Background(), ChatRequest{Model: "hev-core-mantle", Messages: []Message{{Role: role, Content: "SECRET PROMPT"}, {Role: "user", Content: "hi"}}}, nil)
		if err == nil || !strings.Contains(err.Error(), "gateway manages") || strings.Contains(err.Error(), "SECRET PROMPT") {
			t.Fatalf("%s message on hev core: err = %v", role, err)
		}
	}
	if len(g.bodies) != 0 {
		t.Fatal("refused request reached the gateway")
	}
	wc := WorkspaceContext{Host: "mini"}
	if _, err := c.Stream(context.Background(), ChatRequest{Model: "claude-opus-5.5", PromptProfile: GatewayPromptProfile, WorkspaceContext: &wc,
		Messages: []Message{{Role: "system", Content: "local"}, {Role: "user", Content: "hi"}}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := g.bodies[0]["prompt_profile"]; ok {
		t.Fatal("non-core request kept prompt_profile")
	}
	if _, ok := g.bodies[0]["workspace_context"]; ok {
		t.Fatal("non-core request kept workspace_context")
	}
	// A caller that forgets the profile on hev core still gets it.
	if _, err := c.Stream(context.Background(), ChatRequest{Model: "hev-core", Messages: []Message{{Role: "user", Content: "hi"}}}, nil); err != nil {
		t.Fatal(err)
	}
	if string(g.bodies[1]["prompt_profile"]) != `"kit-default-v1"` {
		t.Fatal("hev core request without an explicit profile did not name kit-default-v1")
	}
}

// Rule: a gateway that refuses the profile, or answers without applying it,
// fails the turn clearly; there is no retry with a client system prompt.
func TestProfileFailuresAreExplicit(t *testing.T) {
	isolateHome(t)
	cases := map[string]func(w http.ResponseWriter, req ChatRequest){
		"refused": func(w http.ResponseWriter, _ ChatRequest) {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"invalid_prompt_profile","message":"unknown profile for us.amazon.ergo-1.0 arn:aws:bedrock:us-east-1:123:inference-profile/x"}`))
		},
		"system refused": func(w http.ResponseWriter, _ ChatRequest) {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"error":"system_message_not_allowed","message":"no"}`))
		},
		"older gateway": func(w http.ResponseWriter, _ ChatRequest) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"served without a profile\"}}]}\n\ndata: [DONE]\n\n"))
		},
	}
	for name, reply := range cases {
		g := &captureGateway{reply: reply}
		srv := httptest.NewServer(g.handler(t))
		agent := NewAgent(NewClient(srv.URL, testKey), nil, "hev-core-outer", "LOCAL SYSTEM PROMPT")
		session, err := OpenSession(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		agent.Session = session
		var text strings.Builder
		err = agent.Run(context.Background(), "hi", func(ev Event) {
			if ev.Kind == EventText {
				text.WriteString(ev.Text)
			}
		})
		srv.Close()
		session.Close()
		if err == nil || !strings.Contains(err.Error(), GatewayPromptProfile) || !strings.Contains(err.Error(), "does not fall back") {
			t.Fatalf("%s: err = %v", name, err)
		}
		if text.Len() != 0 {
			t.Fatalf("%s: unprofiled text reached the UI: %q", name, text.String())
		}
		if len(g.reqs) != 1 {
			t.Fatalf("%s: %d requests; a profile failure must not be retried", name, len(g.reqs))
		}
		for _, m := range g.reqs[0].Messages {
			if m.Role == "system" {
				t.Fatalf("%s: fell back to a client system prompt", name)
			}
		}
		trace, _ := os.ReadFile(session.Path)
		for _, leak := range []string{"ergo", "arn:aws", "LOCAL SYSTEM PROMPT"} {
			if strings.Contains(err.Error(), leak) || strings.Contains(string(trace), leak) {
				t.Fatalf("%s: %q leaked in error or trace", name, leak)
			}
		}
	}
}

// Rule: gateway errors and stream frames never carry upstream model or
// provider identity to the UI; public aliases and ordinary text are kept.
func TestGatewayErrorsHideUpstreamIdentity(t *testing.T) {
	isolateHome(t)
	leaks := []string{"ergo", "us.amazon.ergo-1.0", "arn:aws:bedrock", "bedrock-runtime.us-east-1.amazonaws.com"}
	for _, reply := range []func(w http.ResponseWriter, req ChatRequest){
		func(w http.ResponseWriter, _ ChatRequest) {
			w.WriteHeader(http.StatusBadGateway)
			w.Write([]byte(`{"error":"upstream_error","message":"us.amazon.ergo-1.0 via arn:aws:bedrock:us-east-1:1:inference-profile/p at https://bedrock-runtime.us-east-1.amazonaws.com failed (Ergo)"}`))
		},
		func(w http.ResponseWriter, req ChatRequest) {
			w.Header().Set(promptProfileHeader, req.PromptProfile)
			sse(w, `{"error":{"message":"ergo throttled at bedrock-runtime.us-east-1.amazonaws.com arn:aws:bedrock:us-east-1:1:x"}}`)
		},
	} {
		g := &captureGateway{reply: reply}
		srv := httptest.NewServer(g.handler(t))
		_, err := NewClient(srv.URL, testKey).Stream(context.Background(), ChatRequest{Model: "hev-core-inner", Messages: []Message{{Role: "user", Content: "hi"}}}, nil)
		srv.Close()
		if err == nil {
			t.Fatal("expected an error")
		}
		for _, leak := range leaks {
			if strings.Contains(strings.ToLower(err.Error()), leak) {
				t.Fatalf("error exposed %q: %v", leak, err)
			}
		}
	}
	// Kept: public alias names and ordinary error text.
	if got := scrubUpstream("hev-core-mantle is over budget for workspace hev"); got != "hev-core-mantle is over budget for workspace hev" {
		t.Fatalf("scrubUpstream changed safe text: %q", got)
	}
}

// Rule: workspace_context carries only bounded, non-secret labels. Secret
// values, absolute paths, bad URLs and oversized values are omitted; safe
// values are kept.
func TestWorkspaceContextSanitized(t *testing.T) {
	big := strings.Repeat("x", maxActivityItem+1)
	in := WorkspaceContext{
		Host:       "host " + testKey,
		Workspace:  "hev",
		KitVersion: strings.Repeat("v", maxContextLabel+1),
		Model:      "scope/work/hev-core-outer",
		Cwd:        "/Users/someone/private/kit",
		DocsURL:    "https://user:pass@hevkit.com/docs",
		LLMsTxtURL: "file:///etc/passwd",
		Time:       "yesterday",
		Activity: []string{
			"cluster activity: 2 running",
			"open /Users/someone/.ssh/id_ed25519",
			`see C:\Users\someone\secrets.txt`,
			"token sk-or-v1-" + strings.Repeat("a", 64),
			"OPENROUTER_API_KEY=" + testKey,
			big,
			"watched dispatches: mini/kit-a, mini/kit-b",
		},
	}
	got := in.Sanitized(testKey)
	if got.Host != "" || got.KitVersion != "" || got.DocsURL != "" || got.LLMsTxtURL != "" || got.Time != "" {
		t.Fatalf("unsafe fields kept: %+v", got)
	}
	if got.Workspace != "hev" || got.Model != "hev-core-outer" || got.Project != "kit" {
		t.Fatalf("safe fields dropped: %+v", got)
	}
	if strings.Join(got.Activity, ";") != "cluster activity: 2 running;watched dispatches: mini/kit-a, mini/kit-b" {
		t.Fatalf("activity = %q", got.Activity)
	}
	raw, _ := json.Marshal(got)
	for _, leak := range []string{testKey, "/Users/", `C:\`, "sk-or-v1", "id_ed25519", "cwd"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("workspace_context leaked %q: %s", leak, raw)
		}
	}

	// Bounded: at most maxContextActivity lines and maxWorkspaceCtx bytes.
	var many []string
	for i := 0; i < 50; i++ {
		many = append(many, strings.Repeat("a", maxActivityItem-1))
	}
	bounded := WorkspaceContext{Workspace: "hev", Activity: many}.Sanitized()
	if len(bounded.Activity) > maxContextActivity || bounded.size() > maxWorkspaceCtx || bounded.Workspace != "hev" {
		t.Fatalf("context not bounded: %d lines, %d bytes", len(bounded.Activity), bounded.size())
	}
	safe := WorkspaceContext{Host: "mini", DocsURL: "https://hevkit.com/docs", Time: "2026-12-05T02:00:00+01:00"}.Sanitized()
	if safe.Host != "mini" || safe.DocsURL != "https://hevkit.com/docs" || safe.Time != "2026-12-05T01:00:00Z" {
		t.Fatalf("safe values not kept: %+v", safe)
	}
}

// Rule: /prompt on hev core names the gateway profile and shows only the
// context sent; /reload says the local prompt is not sent there. Direct
// aliases keep the composed-prompt view.
func TestPromptCommandsTruthfulPerPath(t *testing.T) {
	isolateHome(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("agent rules"), 0o600)
	composer := PromptComposer{Cwd: dir}
	system, _ := composer.Compose()
	agent := NewAgent(&scripted{}, nil, "hev-core-mantle", system)
	agent.LiveContext = func() WorkspaceContext {
		return WorkspaceContext{Host: "mini", Workspace: "hev", Cwd: dir, Time: "2026-12-05T02:00:00Z"}
	}
	m := NewTUI(TUIOptions{Agent: agent, Composer: composer})
	m.command("/prompt")
	last := m.entries[len(m.entries)-1]
	if !strings.Contains(last.text, "hosted profile kit-default-v1") || strings.Contains(last.detail, "agent rules") ||
		strings.Contains(last.detail, dir) || !strings.Contains(last.detail, `"host": "mini"`) || !strings.Contains(last.detail, `"model": "hev-core-mantle"`) {
		t.Fatalf("hev core /prompt = %q\n%s", last.text, last.detail)
	}
	m.command("/reload")
	if last = m.entries[len(m.entries)-1]; !strings.Contains(last.text, "hev core does not send it") {
		t.Fatalf("hev core /reload = %q", last.text)
	}
	if err := agent.setModel("claude-opus-5.5"); err != nil {
		t.Fatal(err)
	}
	m.command("/prompt")
	if last = m.entries[len(m.entries)-1]; !strings.HasPrefix(last.text, "system prompt: base(built-in") || last.detail != system {
		t.Fatalf("direct /prompt = %q", last.text)
	}
	m.command("/reload")
	if last = m.entries[len(m.entries)-1]; !strings.HasPrefix(last.text, "⟳ system prompt reloaded") {
		t.Fatalf("direct /reload = %q", last.text)
	}
}
