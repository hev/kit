package foh

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// scripted is a Provider that answers from a script and records requests.
type scripted struct {
	mu       sync.Mutex
	replies  []ChatResult
	requests []ChatRequest
}

func (s *scripted) Stream(_ context.Context, req ChatRequest, onDelta func(Delta)) (ChatResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, req)
	if len(s.replies) == 0 {
		return ChatResult{}, fmt.Errorf("script exhausted")
	}
	r := s.replies[0]
	s.replies = s.replies[1:]
	if r.Content != "" && onDelta != nil {
		onDelta(Delta{Text: r.Content})
	}
	r.Model = req.Model
	return r, nil
}

func (s *scripted) ID() string { return "scripted" }

func call(id, name, args string) ToolCall {
	return ToolCall{ID: id, Type: "function", Function: FunctionCall{Name: name, Arguments: args}}
}

func readSession(t *testing.T, path string) []Record {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []Record
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var r Record
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("bad jsonl line %q: %v", sc.Text(), err)
		}
		out = append(out, r)
	}
	return out
}

func noHev(context.Context, []string, string) ([]byte, error) {
	return nil, fmt.Errorf("hev not available in tests")
}

func TestLoopMultiTurnTools(t *testing.T) {
	home := isolateHome(t)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("alpha\nbeta\n"), 0o644)
	p := &scripted{replies: []ChatResult{
		{ToolCalls: []ToolCall{call("c1", "read_file", `{"path":"notes.txt"}`)}},
		{ToolCalls: []ToolCall{call("c2", "edit_file", `{"path":"notes.txt","old_string":"beta","new_string":"gamma"}`), call("c3", "grep", `{"pattern":"gam"}`)}},
		{Content: "done: beta is now gamma", Usage: Usage{PromptTokens: 30, CompletionTokens: 5, TotalTokens: 35}},
		{Content: "second turn"},
	}}
	session, err := OpenSession("")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(session.Path) != filepath.Join(home, ".hev", "foh", "sessions") {
		t.Fatalf("session path = %s", session.Path)
	}
	a := NewAgent(p, NewToolset(dir, noHev), "test/a", "SYSTEM")
	a.Session = session
	var kinds []EventKind
	if err := a.Run(context.Background(), "rename beta", func(ev Event) { kinds = append(kinds, ev.Kind) }); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "notes.txt")); string(b) != "alpha\ngamma\n" {
		t.Fatalf("file = %q", b)
	}
	if len(p.requests) != 3 {
		t.Fatalf("requests = %d", len(p.requests))
	}
	last := p.requests[2].Messages
	if last[0].Role != "system" || last[0].Content != "SYSTEM" {
		t.Fatalf("system message = %+v", last[0])
	}
	var tools []string
	for _, m := range last {
		if m.Role == "tool" {
			tools = append(tools, m.ToolCallID+"="+strings.SplitN(m.Content, "\n", 2)[0])
		}
	}
	if strings.Join(tools, ";") != "c1=alpha;c2=edited notes.txt (1 replacement(s));c3=notes.txt:2:gamma" {
		t.Fatalf("tool results = %q", tools)
	}
	if kinds[len(kinds)-1] != EventDone {
		t.Fatalf("events = %v", kinds)
	}
	// A second user turn continues the same thread.
	if err := a.Run(context.Background(), "again", nil); err != nil {
		t.Fatal(err)
	}
	if n := len(p.requests[3].Messages); n != len(last)+2 { // + final answer + new user message
		t.Fatalf("history not kept: %d messages", n)
	}
	session.Close()
	recs := readSession(t, session.Path)
	var usage *Usage
	for _, r := range recs {
		if r.Type == "assistant" && r.Content == "done: beta is now gamma" {
			usage = r.Usage
		}
	}
	if usage == nil || usage.TotalTokens != 35 {
		t.Fatalf("usage not recorded: %+v", recs)
	}
}

func TestLoopSteeringBetweenToolCalls(t *testing.T) {
	isolateHome(t)
	dir := t.TempDir()
	p := &scripted{replies: []ChatResult{
		{ToolCalls: []ToolCall{call("c1", "deploy", `{"env":"prod"}`), call("c2", "deploy", `{"env":"prod-2"}`)}},
		{Content: "switched to staging"},
	}}
	tools := NewToolset(dir, noHev)
	a := NewAgent(p, tools, "test/a", "")
	var ran []string
	tools.Register(Tool{Spec: FunctionSpec{Name: "deploy", Parameters: schema(`{"type":"object"}`)},
		Run: func(_ context.Context, raw json.RawMessage) ToolResult {
			ran = append(ran, string(raw))
			// The user steers while the first call is running.
			if !a.Steer("stop, use staging instead") {
				t.Error("steer refused")
			}
			return ToolResult{Content: "deployed"}
		}})
	var steered []string
	if err := a.Run(context.Background(), "deploy", func(ev Event) {
		if ev.Kind == EventSteer {
			steered = append(steered, ev.Text)
		}
	}); err != nil {
		t.Fatal(err)
	}
	// Refused: the call after the steer must not run.
	if len(ran) != 1 {
		t.Fatalf("ran %d calls: %v", len(ran), ran)
	}
	if len(steered) != 1 || steered[0] != "stop, use staging instead" {
		t.Fatalf("steer events = %v", steered)
	}
	msgs := p.requests[1].Messages
	n := len(msgs)
	// Kept: every tool call is answered, then the steer follows as a user message.
	if msgs[n-3].ToolCallID != "c1" || msgs[n-3].Content != "deployed" ||
		msgs[n-2].ToolCallID != "c2" || !strings.HasPrefix(msgs[n-2].Content, "skipped") ||
		msgs[n-1].Role != "user" || msgs[n-1].Content != SteerPrefix+"stop, use staging instead" {
		t.Fatalf("thread after steer = %+v", msgs[n-3:])
	}
}

func TestLoopSteerAfterFinalAnswerContinues(t *testing.T) {
	isolateHome(t)
	p := &scripted{replies: []ChatResult{{Content: "first"}, {Content: "after steer"}}}
	a := NewAgent(p, NewToolset(t.TempDir(), noHev), "m", "")
	a.Steer("also check the board")
	if err := a.Run(context.Background(), "go", nil); err != nil {
		t.Fatal(err)
	}
	if len(p.requests) != 2 || p.requests[1].Messages[len(p.requests[1].Messages)-1].Content != SteerPrefix+"also check the board" {
		t.Fatalf("requests = %+v", p.requests)
	}
}

func TestSessionTraceRedaction(t *testing.T) {
	isolateHome(t)
	dir := t.TempDir()
	// Refused: the key reaching a tool's environment or output, and the key
	// or a bearer token in any saved record. Kept: everything else.
	t.Setenv("OPENROUTER_API_KEY", testKey)
	p := &scripted{replies: []ChatResult{
		{ToolCalls: []ToolCall{call("c1", "bash", `{"command":"echo key=[$OPENROUTER_API_KEY] visible-output"}`)}},
		{Content: "the header was Authorization: Bearer tok_abcdefghijklmnop and model x/y"},
	}}
	session, err := OpenSession("", testKey)
	if err != nil {
		t.Fatal(err)
	}
	a := NewAgent(p, NewToolset(dir, noHev, testKey), "x/y", "")
	a.Session = session
	if err := a.Run(context.Background(), "my key is "+testKey+", keep the word pineapple", nil); err != nil {
		t.Fatal(err)
	}
	session.Close()
	raw, _ := os.ReadFile(session.Path)
	text := string(raw)
	for _, leak := range []string{testKey, "tok_abcdefghijklmnop"} {
		if strings.Contains(text, leak) {
			t.Fatalf("session leaks %q:\n%s", leak, text)
		}
	}
	for _, keep := range []string{"pineapple", "visible-output", "key=[]", "model x/y", redacted} {
		if !strings.Contains(text, keep) {
			t.Fatalf("session lost %q:\n%s", keep, text)
		}
	}
	// The provider saw the scrubbed tool result too.
	for _, m := range p.requests[1].Messages {
		if m.Role == "tool" && strings.Contains(m.Content, testKey) {
			t.Fatal("key sent to the model in a tool result")
		}
	}
}

func TestLoopWithGatewayClient(t *testing.T) {
	isolateHome(t)
	var mu sync.Mutex
	var models []string
	step := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req ChatRequest
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		models = append(models, req.Model)
		step++
		n := step
		mu.Unlock()
		if n == 1 {
			sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"t1","function":{"name":"glob","arguments":"{\"pattern\":\"*.md\"}"}}]}}]}`)
			return
		}
		sse(w, `{"choices":[{"delta":{"content":"found it"}}]}`, `{"choices":[],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`)
	}))
	defer srv.Close()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "README.md"), []byte("x"), 0o644)
	a := NewAgent(NewClient(srv.URL, testKey), NewToolset(dir, noHev), DefaultModel, "")
	var text strings.Builder
	if err := a.Run(context.Background(), "find docs", func(ev Event) {
		if ev.Kind == EventText {
			text.WriteString(ev.Text)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if text.String() != "found it" || strings.Join(models, ",") != DefaultModel+","+DefaultModel {
		t.Fatalf("text=%q models=%v", text.String(), models)
	}
	h := a.History()
	if h[2].Role != "tool" || h[2].Content != "README.md" {
		t.Fatalf("history = %+v", h)
	}
}

func TestPromptCompositionAndReload(t *testing.T) {
	home := isolateHome(t)
	cwd := t.TempDir()
	os.WriteFile(filepath.Join(cwd, "AGENTS.md"), []byte("AGENTS RULES"), 0o644)
	os.WriteFile(filepath.Join(cwd, "MISSION.md"), []byte("MISSION TEXT"), 0o644)
	userPath := filepath.Join(home, ".config", "hev", "foh-prompt.md")
	os.MkdirAll(filepath.Dir(userPath), 0o700)
	os.WriteFile(userPath, []byte("USER CUSTOM v1"), 0o644)
	extra := filepath.Join(t.TempDir(), "extra.md")
	os.WriteFile(extra, []byte("EXTRA PROMPT"), 0o644)
	c := PromptComposer{Cwd: cwd, ConfigPrompt: "CONFIG INLINE", ExtraPath: extra}
	parts, err := c.Parts()
	if err != nil {
		t.Fatal(err)
	}
	var labels []string
	for _, p := range parts {
		labels = append(labels, p.Label+":"+p.Source)
	}
	if strings.Join(labels, ",") != "base:built-in,workspace:AGENTS.md,workspace:MISSION.md,user:foh-prompt.md,config:[foh].system_prompt,extra:--prompt" {
		t.Fatalf("parts = %v", labels)
	}
	s, _ := c.Compose()
	order := []string{"hev kit", "AGENTS RULES", "MISSION TEXT", "USER CUSTOM v1", "CONFIG INLINE", "EXTRA PROMPT"}
	last := -1
	for _, want := range order {
		i := strings.Index(s, want)
		if i <= last {
			t.Fatalf("%q out of order in:\n%s", want, s)
		}
		last = i
	}

	// Reload picks up edits.
	a := NewAgent(&scripted{}, nil, "m", s)
	os.WriteFile(userPath, []byte("USER CUSTOM v2"), 0o644)
	s2, _ := c.Compose()
	a.SetSystem(s2)
	if !strings.Contains(a.System(), "USER CUSTOM v2") || strings.Contains(a.System(), "USER CUSTOM v1") {
		t.Fatal("reload did not replace the prompt")
	}

	// A config prompt that names a file reads the file.
	cfgFile := filepath.Join(home, "p.md")
	os.WriteFile(cfgFile, []byte("FROM CONFIG FILE"), 0o644)
	if s, _ := (PromptComposer{ConfigPrompt: cfgFile}).Compose(); !strings.Contains(s, "FROM CONFIG FILE") {
		t.Fatal("config prompt file not read")
	}
	// A config path that does not exist is skipped, not sent as text.
	if s, _ := (PromptComposer{ConfigPrompt: "~/missing/prompt.md"}).Compose(); strings.Contains(s, "missing") {
		t.Fatal("missing config path sent as prompt text")
	}
	// A missing --prompt file is an error without the local path.
	_, err = PromptComposer{ExtraPath: filepath.Join(home, "nope.md")}.Parts()
	if err == nil || strings.Contains(err.Error(), home) {
		t.Fatalf("missing --prompt = %v", err)
	}
}

func TestHistoryBounded(t *testing.T) {
	a := NewAgent(&scripted{}, nil, "m", "")
	for i := 0; i < MaxHistory; i++ {
		a.append(Message{Role: "user", Content: "u"}, Message{Role: "assistant", ToolCalls: []ToolCall{call("x", "t", "{}")}}, Message{Role: "tool", ToolCallID: "x"})
	}
	h := a.History()
	if len(h) > MaxHistory || h[0].Role != "user" {
		t.Fatalf("history len=%d first=%s", len(h), h[0].Role)
	}
}

func TestSessionPruneAndCap(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < 5; i++ {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("00000000000000000000000%03d.jsonl", i)), nil, 0o600)
	}
	pruneSessions(dir, 3)
	m, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	if len(m) != 3 || filepath.Base(m[0]) != "00000000000000000000000002.jsonl" {
		t.Fatalf("pruned = %v", m)
	}
	s, err := OpenSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.written = MaxSessionBytes - 10
	s.Write(Record{Type: "user", Content: strings.Repeat("x", 100)})
	s.Write(Record{Type: "user", Content: "after"})
	s.Close()
	recs := readSession(t, s.Path)
	if len(recs) != 1 || recs[0].Type != "truncated" {
		t.Fatalf("records = %+v", recs)
	}
}

func TestGatewayStaticPromptAndNativeTurnTrace(t *testing.T) {
	isolateHome(t)
	requests := make(chan ChatRequest, 3)
	var step atomic.Int32
	hvl := "hvl_" + strings.Repeat("H", 32)
	legacy := "hk_" + strings.Repeat("K", 32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req ChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		select {
		case requests <- req:
		default:
			t.Error("unexpected extra inference request")
			http.Error(w, "unexpected extra request", http.StatusBadRequest)
			return
		}
		w.Header().Set("X-Hev-Model", "ergo")
		w.Header().Set("X-Hev-Adapter", "workspace-adapter "+hvl)
		w.Header().Set(promptProfileHeader, GatewayPromptProfile)
		switch step.Add(1) {
		case 1:
			sse(w, `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"sent","function":{"name":"hev_dispatch","arguments":"{\"action\":\"send\",\"name\":\"one\",\"repo\":\"kit\",\"body\":\"Task\"}"}},{"index":1,"id":"refused","function":{"name":"hev_dispatch","arguments":"{\"action\":\"send\",\"name\":\"two\",\"repo\":\"kit\",\"body\":\"Task\"}"}}]},"finish_reason":"tool_calls"}]}`)
		case 2:
			sse(w, `{"choices":[{"delta":{"content":"The run was queued."}}]}`)
		default:
			sse(w, fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}]}`, "safe text "+testKey[:12]),
				fmt.Sprintf(`{"choices":[{"delta":{"content":%q}}]}`, testKey[12:]+" "+hvl+" "+legacy),
				`{"choices":[],"usage":{"prompt_tokens":6143,"completion_tokens":17,"total_tokens":6160,"prompt_tokens_details":{"cached_tokens":6121,"cache_write_tokens":18},"completion_tokens_details":{"reasoning_tokens":16}}}`)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	for file, content := range map[string]string{"AGENTS.md": "agent rules", "MISSION.md": "mission", "skill.md": "static skill"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	system, err := (PromptComposer{Cwd: dir, ExtraPath: filepath.Join(dir, "skill.md")}).Compose()
	if err != nil {
		t.Fatal(err)
	}
	dispatches := 0
	tools := NewToolset(dir, func(_ context.Context, args []string, _ string) ([]byte, error) {
		if len(args) < 2 || args[0] != "dispatch" {
			t.Fatalf("unexpected tool command %v", args)
		}
		dispatches++
		if dispatches == 2 {
			return nil, fmt.Errorf("order refused")
		}
		return []byte(`{"name":"one","host":"oven"}`), nil
	})
	agent := NewAgent(NewClient(srv.URL, testKey), tools, DefaultModel, system)
	agent.Session, err = OpenSession(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Session.Close()
	hostLabel := "first-host"
	agent.LiveContext = func() WorkspaceContext { return WorkspaceContext{Host: hostLabel, Cwd: dir} }
	if err := agent.run(context.Background(), "dispatch now", "peers: 1", nil); err != nil {
		t.Fatal(err)
	}
	hostLabel = "second-host"
	var output strings.Builder
	if err := agent.run(context.Background(), "check again", "peers: 2", func(ev Event) {
		if ev.Kind == EventText {
			output.WriteString(ev.Text)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 3 {
		t.Fatalf("gateway received %d requests", len(requests))
	}
	first, followup, second := <-requests, <-requests, <-requests
	staticSpec, _ := json.Marshal(first.Tools)
	for _, req := range []ChatRequest{first, followup, second} {
		gotSpec, _ := json.Marshal(req.Tools)
		if string(gotSpec) != string(staticSpec) {
			t.Fatal("tool specs changed")
		}
		// hev core: the gateway owns the system prompt; the client sends none.
		for _, m := range req.Messages {
			if m.Role == "system" || strings.Contains(m.Content, "agent rules") || strings.Contains(m.Content, "[Current workspace context]") {
				t.Fatalf("hev core request carried client prompt text: %+v", m)
			}
		}
		if req.PromptProfile != GatewayPromptProfile || req.WorkspaceContext == nil || req.WorkspaceContext.Model != DefaultModel {
			t.Fatalf("hev core request missing profile or context: %q %+v", req.PromptProfile, req.WorkspaceContext)
		}
		if req.WorkspaceContext.Project != filepath.Base(dir) {
			t.Fatalf("project = %q, want the cwd base name only", req.WorkspaceContext.Project)
		}
	}
	if first.WorkspaceContext.Host != "first-host" || strings.Join(first.WorkspaceContext.Activity, ";") != "peers: 1" ||
		second.WorkspaceContext.Host != "second-host" || strings.Join(second.WorkspaceContext.Activity, ";") != "peers: 2" ||
		first.Messages[0].Content != "dispatch now" || second.Messages[0].Content != "dispatch now" ||
		second.Messages[len(second.Messages)-1].Content != "check again" {
		t.Fatal("live state was missing, stale, or mutated the user history")
	}
	if output.String() != "safe text [REDACTED] [REDACTED] [REDACTED]" {
		t.Fatal("gateway output failed to preserve text or redact credentials")
	}
	if err := agent.Session.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(agent.Session.Path)
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{testKey, hvl, legacy, "ergo", "workspace-adapter"} {
		if strings.Contains(string(data), token) {
			t.Fatalf("session trace exposed %q", token)
		}
	}
	records := readSession(t, agent.Session.Path)
	last := records[len(records)-1]
	wantUsage := Usage{PromptTokens: 6143, CompletionTokens: 17, TotalTokens: 6160, CachedTokens: 6121, CacheWriteTokens: 18, ReasoningTokens: 16}
	// An upstream identity in X-Hev-Model and the hev core adapter never reach the trace.
	if last.Type != "assistant" || last.Turn != 2 || last.Model != DefaultModel || last.GatewayModel != "" ||
		last.GatewayAdapter != "" || last.Usage == nil || *last.Usage != wantUsage {
		t.Fatalf("missing request telemetry: %+v usage=%+v", last, last.Usage)
	}
	links := 0
	for _, rec := range records {
		if rec.DispatchOrderID != "" {
			links++
			if rec.DispatchOrderID != "oven/one" || rec.Turn != 1 || rec.Type != "tool" || rec.IsError {
				t.Fatalf("incorrect dispatch link: %+v", rec)
			}
		}
	}
	if links != 1 {
		t.Fatalf("trace linked %d successful dispatches, want one", links)
	}
}
