package foh

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/hev/kit/internal/cluster"
)

func newTestTUI(t *testing.T, p Provider) (*TUI, *Agent) {
	t.Helper()
	isolateHome(t)
	a := NewAgent(p, NewToolset(t.TempDir(), noHev), DefaultModel, "SYS")
	m := NewTUI(TUIOptions{
		Agent: a, Version: "v0.7.0-test", Cwd: "/work/kit", Workspace: "hev",
		Composer: PromptComposer{Cwd: t.TempDir()},
	})
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 50})
	return m, a
}

func key(t tea.KeyType) tea.KeyMsg { return tea.KeyMsg{Type: t} }
func runes(s string) tea.KeyMsg    { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)} }
func plain(m *TUI) string          { return ansi.Strip(m.View()) }
func typeText(m *TUI, s string)    { m.Update(runes(s)) }
func submit(m *TUI, s string) tea.Cmd {
	typeText(m, s)
	_, cmd := m.Update(key(tea.KeyEnter))
	return cmd
}

func TestTUISplash(t *testing.T) {
	m, _ := newTestTUI(t, &scripted{})
	v := plain(m)
	for _, want := range []string{"hev kit", "v0.7.0-test", "/work/kit", "workspace  hev", DefaultModel, "/prompt", "/help", "hev kit runs without permissions.", "compute."} {
		if !strings.Contains(v, want) {
			t.Fatalf("splash missing %q:\n%s", want, v)
		}
	}
	// The mascot sits left of the metadata (ASCII here: no color option).
	first := strings.Split(v, "\n")[0]
	if !strings.Contains(first, "@") || !strings.Contains(first, "hev kit") || strings.Index(first, "@") > strings.Index(first, "hev kit") {
		t.Fatalf("mascot not left of header: %q", first)
	}
	// Color mode renders the truecolor mascot at this width.
	m.opts.Color = true
	if !strings.Contains(m.View(), "\x1b[38;2;") {
		t.Fatal("color splash has no truecolor mascot")
	}
	// Mascot stays in the scroll pane after a message is added.
	m.system("hello")
	if !strings.Contains(plain(m), "hev kit runs without permissions.") {
		t.Fatalf("splash disappeared from scroll pane after entry:\n%s", plain(m))
	}
}

// drain runs cmds until the turn finishes, feeding messages back to Update.
func drain(t *testing.T, m *TUI, cmd tea.Cmd) {
	t.Helper()
	queue := []tea.Cmd{}
	if cmd != nil {
		queue = append(queue, cmd)
	}
	for i := 0; len(queue) > 0 && i < 200; i++ {
		c := queue[0]
		queue = queue[1:]
		msg := c()
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, sub := range batch {
				if sub != nil {
					queue = append(queue, sub)
				}
			}
			continue
		}
		if _, tick := msg.(shimmerTickMsg); tick {
			continue
		}
		if _, tick := msg.(watchTickMsg); tick {
			continue
		}
		_, next := m.Update(msg)
		if _, done := msg.(agentDoneMsg); done {
			return
		}
		if evs, ok := msg.(agentEventsMsg); ok && evs.done {
			return
		}
		if next != nil {
			queue = append(queue, next)
		}
	}
	if m.busy {
		t.Fatal("turn did not finish")
	}
}

func TestTUITurnAndHevCards(t *testing.T) {
	p := &scripted{replies: []ChatResult{
		{ToolCalls: []ToolCall{call("c1", "hev_dispatch", `{"action":"ls"}`), call("c2", "glob", `{"pattern":"*.none"}`)}},
		{Content: "Two runs are active."},
	}}
	m, a := newTestTUI(t, p)
	var calls []hevCall
	a.Tools = NewToolset(t.TempDir(), fakeHev(&calls, `{"runs":[{"name":"a"},{"name":"b"}]}`, nil))
	drain(t, m, submit(m, "what is running?"))
	v := plain(m)
	for _, want := range []string{"you › what is running?", "◆ hev dispatch ls", "dispatch ls · 2 runs", "· glob *.none", "Two runs are active."} {
		if !strings.Contains(v, want) {
			t.Fatalf("transcript missing %q:\n%s", want, v)
		}
	}
	// A generic tool is not drawn with a hev card badge.
	for _, line := range strings.Split(v, "\n") {
		if strings.Contains(line, "glob") && strings.Contains(line, "◆") {
			t.Fatalf("generic tool rendered as a hev card: %q", line)
		}
	}
	// Long card bodies are collapsed to one line and expand with Ctrl+O.
	body := strings.Repeat("line\n", 30)
	m.applyEvent(Event{Kind: EventToolStart, Call: call("c9", "hev_board", `{"action":"search"}`)})
	m.applyEvent(Event{Kind: EventToolResult, Call: call("c9", "hev_board", `{}`), Result: ToolResult{Card: &Card{Tool: "hev_board", Action: "search", Summary: "board search · 30", Body: body, OK: true}}})
	if !strings.Contains(plain(m), "(30 lines · Ctrl+O)") {
		t.Fatalf("card body not collapsed:\n%s", plain(m))
	}
	m.Update(key(tea.KeyCtrlO))
	if strings.Contains(plain(m), "(30 lines · Ctrl+O)") {
		t.Fatal("Ctrl+O did not expand")
	}
}

func TestTUISteerWhileBusy(t *testing.T) {
	m, a := newTestTUI(t, &scripted{})
	m.busy = true
	typeText(m, "use staging")
	m.Update(key(tea.KeyEnter))
	if got := a.takeSteers(); len(got) != 1 || got[0] != "use staging" {
		t.Fatalf("steer = %v", got)
	}
	if !strings.Contains(plain(m), "steer queued") {
		t.Fatal("no steer notice")
	}
}

func TestTUISlashCommands(t *testing.T) {
	m, a := newTestTUI(t, &scripted{})
	submit(m, "/help")
	if !strings.Contains(plain(m), "/reload") {
		t.Fatal("/help")
	}
	submit(m, "/prompt")
	if v := plain(m); !strings.Contains(v, "system prompt: hosted profile kit-default-v1") {
		t.Fatalf("/prompt:\n%s", v)
	}
	submit(m, "/reload")
	if !strings.Contains(a.System(), "hev kit") {
		t.Fatalf("/reload system = %q", a.System())
	}
	a.append(Message{Role: "user", Content: "x"})
	submit(m, "/clear")
	if len(a.History()) != 0 || len(m.entries) != 0 {
		t.Fatal("/clear")
	}
	submit(m, "/bogus")
	if !strings.Contains(plain(m), "unknown command /bogus") {
		t.Fatal("unknown command")
	}
	if cmd := submit(m, "/quit"); cmd == nil {
		t.Fatal("/quit returned no command")
	} else if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatal("/quit did not quit")
	}
}

func TestFuzzyScore(t *testing.T) {
	if fuzzyScore("gpt", "openai/gpt-5") <= fuzzyScore("gpt", "google/gemini-pro-turbo") {
		t.Fatal("contiguous word-start match must rank higher")
	}
	if fuzzyScore("xyz", "openai/gpt-5") != -1 || fuzzyScore("", "anything") != 0 {
		t.Fatal("non-match / empty")
	}
}

func TestTUIBackgroundGrid(t *testing.T) {
	lines := []string{"", "", " hello", "", "", "", ""}
	out := applyBackgroundGrid(lines, 40)
	// Row 2 has text " hello" (len 6) + margin 3 -> first dot at col 12.
	if !strings.HasPrefix(out[2], " hello") || !strings.Contains(out[2], "·") {
		t.Fatalf("expected grid dots to the right of text on row 2, got %q", out[2])
	}
	// Row 6 is blank and matches rowStep=4, rowOff=2 -> full dot row.
	if !strings.Contains(out[6], "·") {
		t.Fatalf("expected grid dots on blank row 6, got %q", out[6])
	}
	// Non-grid rows stay untouched.
	if out[0] != "" || out[3] != "" {
		t.Fatalf("non-grid rows modified: row0=%q row3=%q", out[0], out[3])
	}
}

func TestTUIInputWrapAndSinglePromptCaret(t *testing.T) {
	m, _ := newTestTUI(t, &scripted{})
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 24})
	m.input.SetValue("line one\nline two")
	m.syncInputHeight()
	if m.input.Height() < 2 {
		t.Fatalf("height = %d, want >= 2", m.input.Height())
	}
	view := ansi.Strip(m.input.View())
	if strings.Count(view, "›") != 1 {
		t.Fatalf("expected single top caret, got:\n%s", view)
	}
	// Long sentence must word-wrap and grow height automatically.
	m.input.SetValue("this is a long sentence with multiple words that should soft wrap across lines")
	m.syncInputHeight()
	if m.input.Height() < 2 {
		t.Fatalf("wrapped height = %d, want >= 2", m.input.Height())
	}
}

func TestHevDocsMultiSiteResolution(t *testing.T) {
	ts := NewToolset(t.TempDir(), nil)
	site, base, err := ts.docsBaseURL("layer")
	if err != nil || site != "layer" || base != DefaultLayerDocsURL {
		t.Fatalf("layer = %q %q %v", site, base, err)
	}
	site, base, err = ts.docsBaseURL("mind")
	if err != nil || site != "mind" || base != DefaultMindDocsURL {
		t.Fatalf("mind = %q %q %v", site, base, err)
	}
	if _, _, err := ts.docsBaseURL("evil"); err == nil {
		t.Fatal("expected unknown site error")
	}
}

func TestTUIToolCallsHaveNoBoxOutline(t *testing.T) {
	m, _ := newTestTUI(t, &scripted{})
	m.opts.Color = true
	m.applyEvent(Event{Kind: EventToolStart, Call: call("c1", "hev_dispatch", `{"action":"ls"}`)})
	m.applyEvent(Event{Kind: EventToolResult, Call: call("c1", "hev_dispatch", `{}`), Result: ToolResult{
		Card: &Card{Tool: "hev_dispatch", Action: "ls", Summary: "2 runs", Body: "a\nb\nc", OK: true},
	}})
	m.applyEvent(Event{Kind: EventToolStart, Call: call("c2", "bash", `{"command":"echo hi"}`)})
	m.applyEvent(Event{Kind: EventToolResult, Call: call("c2", "bash", `{}`), Result: ToolResult{Content: "hi"}})

	checkNoBox := func(label, s string) {
		t.Helper()
		for _, ch := range []string{"╭", "╮", "╰", "╯", "┌", "┐", "└", "┘"} {
			if strings.Contains(s, ch) {
				t.Fatalf("%s rendered box-outline char %q:\n%s", label, ch, s)
			}
		}
	}
	checkNoBox("collapsed", plain(m))
	m.Update(key(tea.KeyCtrlO))
	checkNoBox("expanded", plain(m))
}

func TestTUIWaitEventCoalescesText(t *testing.T) {
	ch := make(chan Event, 8)
	ch <- Event{Kind: EventText, Text: "hel"}
	ch <- Event{Kind: EventText, Text: "lo "}
	ch <- Event{Kind: EventText, Text: "world"}
	ch <- Event{Kind: EventToolStart, Call: call("c1", "glob", `{}`)}
	ch <- Event{Kind: EventText, Text: "after"}
	close(ch)

	msg := waitEvent(ch)()
	batch, ok := msg.(agentEventsMsg)
	if !ok {
		t.Fatalf("got %T, want agentEventsMsg", msg)
	}
	if !batch.done {
		t.Fatal("expected done=true when channel closed in batch")
	}
	if len(batch.evs) != 3 {
		t.Fatalf("len(evs) = %d, want 3: %#v", len(batch.evs), batch.evs)
	}
	if batch.evs[0].Kind != EventText || batch.evs[0].Text != "hello world" {
		t.Fatalf("evs[0] = %#v, want merged text", batch.evs[0])
	}
	if batch.evs[1].Kind != EventToolStart {
		t.Fatalf("evs[1] = %#v, want EventToolStart", batch.evs[1])
	}
	if batch.evs[2].Kind != EventText || batch.evs[2].Text != "after" {
		t.Fatalf("evs[2] = %#v, want trailing text", batch.evs[2])
	}
}

func TestTUIStreamingMarkdownCacheAndThrottle(t *testing.T) {
	m, _ := newTestTUI(t, &scripted{})
	m.busy = true
	m.applyEvent(Event{Kind: EventText, Text: "first chunk"})
	v1 := plain(m)
	if !strings.Contains(v1, "first chunk") {
		t.Fatalf("initial stream text missing:\n%s", v1)
	}
	// Immediate second delta within throttle window reuses cached render.
	m.applyEvent(Event{Kind: EventText, Text: " second chunk"})
	v2 := plain(m)
	if strings.Contains(v2, "second chunk") {
		t.Fatalf("expected streaming markdown render to throttle within %v", streamMarkdownInterval)
	}
	// Once the interval elapses, streaming render refreshes.
	m.entries[len(m.entries)-1].cacheAt = time.Now().Add(-streamMarkdownInterval - time.Millisecond)
	if !strings.Contains(plain(m), "second chunk") {
		t.Fatal("streaming markdown did not refresh after throttle interval")
	}
	// Completing the turn always flushes immediately regardless of throttle.
	m.applyEvent(Event{Kind: EventText, Text: " final chunk"})
	m.busy = false
	if !strings.Contains(plain(m), "final chunk") {
		t.Fatal("final text did not flush when turn finished")
	}
}

func TestTUITerminalNoiseFilteredFromInput(t *testing.T) {
	m, _ := newTestTUI(t, &scripted{})

	// Refused: leaked SGR mouse, OSC color report, CSI focus/DA/CPR, and stray Alt sequences.
	noise := []tea.KeyMsg{
		{Type: tea.KeyRunes, Runes: []rune("[<64;45;12M")},
		{Type: tea.KeyRunes, Runes: []rune("64;45;12m")},
		{Type: tea.KeyRunes, Runes: []rune("11;rgb:1111/1111/1111")},
		{Type: tea.KeyRunes, Runes: []rune("[?62;1;2c")},
		{Type: tea.KeyRunes, Runes: []rune("[12;34R")},
		{Type: tea.KeyRunes, Runes: []rune("[I")},
		{Type: tea.KeyRunes, Runes: []rune("O"), Alt: true},
		// Split OSC: ESC ] 11;rgb:1111/1111/1111 ESC \
		{Type: tea.KeyRunes, Runes: []rune("]"), Alt: true},
		{Type: tea.KeyRunes, Runes: []rune("1")},
		{Type: tea.KeyRunes, Runes: []rune("1")},
		{Type: tea.KeyRunes, Runes: []rune(";rgb:1111/1111/1111")},
		{Type: tea.KeyRunes, Runes: []rune(`\`), Alt: true},
		// Split CSI: ESC [ ? 6 2 ; 1 c
		{Type: tea.KeyRunes, Runes: []rune("["), Alt: true},
		{Type: tea.KeyRunes, Runes: []rune("?62;1")},
		{Type: tea.KeyRunes, Runes: []rune("c")},
	}
	for _, msg := range noise {
		m.Update(msg)
	}
	if got := m.input.Value(); got != "" {
		t.Fatalf("terminal noise leaked into input: %q", got)
	}

	// Kept: normal typing and bracketed paste.
	typeText(m, "hello [1, 2] rgb(1,2,3)")
	if got := m.input.Value(); got != "hello [1, 2] rgb(1,2,3)" {
		t.Fatalf("normal typing was dropped: %q", got)
	}
	m.input.Reset()
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("[<64;45;12M"), Paste: true})
	if got := m.input.Value(); got != "[<64;45;12M" {
		t.Fatalf("explicit bracketed paste was dropped: %q", got)
	}
}

func TestTUIFooterDoesNotDuplicateMainShimmer(t *testing.T) {
	m, _ := newTestTUI(t, &scripted{})
	n := 2
	m.chrome = ChromeSnapshot{
		Members: []cluster.Member{
			{
				Facts: cluster.Facts{Name: "mini", OS: "darwin", Dispatch: true, Activity: &cluster.Activity{AgentsWorking: &n}},
				State: "alive",
			},
		},
	}
	m.busy = true
	m.thinkVerb = "traversing the bowl…"

	v := plain(m)
	if count := strings.Count(v, m.thinkVerb); count != 1 {
		t.Fatalf("expected shimmer verb once (main area only), got %d:\n%s", count, v)
	}
	footer := ansi.Strip(m.statusChromeBar(120))
	if strings.Contains(footer, m.thinkVerb) {
		t.Fatalf("footer duplicated main shimmer: %q", footer)
	}
	if !strings.Contains(footer, "peers 2") || !strings.Contains(footer, "mini") {
		t.Fatalf("footer lost cluster counts while busy: %q", footer)
	}

	// With no cluster chrome, busy footer shows plain hint (no shimmer verb).
	m.chrome = ChromeSnapshot{}
	footerEmpty := ansi.Strip(m.statusChromeBar(120))
	if strings.Contains(footerEmpty, m.thinkVerb) {
		t.Fatalf("empty-chrome footer duplicated shimmer: %q", footerEmpty)
	}
	if !strings.Contains(footerEmpty, "Enter steers") {
		t.Fatalf("empty-chrome busy footer missing steer hint: %q", footerEmpty)
	}
}

func TestTUITextOnlyAndGatewayStatus(t *testing.T) {
	p := &scripted{replies: []ChatResult{{Content: "ack"}}}
	m, _ := newTestTUI(t, p)
	m.Update(key(tea.KeyCtrlM))
	if cmd := submit(m, "/model openai/gpt"); cmd != nil || !strings.Contains(plain(m), "unsupported FOH model") || m.opts.Agent.Model() != DefaultModel {
		t.Fatal("provider-qualified model changed the active alias")
	}
	typeText(m, "Describe ")
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Paste: true, Runes: []rune("data:image/png;base64,cG5n")})
	if m.input.Value() != "Describe " || !strings.Contains(plain(m), "hev kit accepts text only") || strings.Contains(strings.ToLower(plain(m)), "ergo") {
		t.Fatal("image paste changed the draft or failed to show a refusal")
	}
	m.input.Reset()
	if cmd := submit(m, "/model claude-sonnet-5.5"); cmd != nil || m.opts.Agent.Model() != "claude-sonnet-5.5" {
		t.Fatal("gateway alias did not become active")
	}
	const link = "this image: ![photo](https://example.com/photo.png)"
	m.input.Reset()
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Paste: true, Runes: []rune(link)})
	if m.input.Value() != link {
		t.Fatal("pasted markdown link was rejected")
	}
	_, cmd := m.Update(key(tea.KeyEnter))
	drain(t, m, cmd)
	if len(p.requests) != 1 || p.requests[0].Model != "claude-sonnet-5.5" || p.requests[0].Messages[len(p.requests[0].Messages)-1].Content != link {
		t.Fatal("markdown link did not reach the selected gateway alias")
	}
	m.applyEvent(Event{Kind: EventUsage, Model: "claude-sonnet-5.5", Usage: Usage{PromptTokens: 100, CompletionTokens: 12, CachedTokens: 75}})
	if got := ansi.Strip(m.statusChromeBar(80)); !strings.Contains(got, "<$0.001 · <1% context · claude-sonnet-5.5") || strings.Contains(got, "cached") {
		t.Fatalf("status does not show the cost and context estimate: %q", got)
	}
}

func TestTUIEscInterruptsInferenceAndKeepsPrompt(t *testing.T) {
	started, canceled := make(chan struct{}), make(chan struct{})
	var requests atomic.Int32
	labels := make(chan turnLabel, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/labels" {
			var label turnLabel
			if err := json.NewDecoder(r.Body).Decode(&label); err != nil {
				t.Error(err)
			}
			labels <- label
			w.WriteHeader(http.StatusNoContent)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		if requests.Add(1) > 1 {
			sse(w, `{"choices":[{"delta":{"content":"next answer"}}]}`, "[DONE]")
			return
		}
		sse(w, `{"choices":[{"delta":{"content":"partial answer"}}]}`)
		close(started)
		<-r.Context().Done()
		close(canceled)
	}))
	defer server.Close()
	client := NewClient(server.URL, testKey)
	client.Timeout = 8 * time.Second
	m, _ := newTestTUI(t, client)
	cmd := submit(m, "first prompt")
	m.Update(submit(m, "/bad runaway stream")())
	select {
	case label := <-labels:
		if label.Turn != 1 || label.SessionID == "" || label.Verdict != "bad" {
			t.Fatalf("label did not target the active turn: %+v", label)
		}
	default:
		t.Fatal("active turn label did not reach the gateway")
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("inference stream did not start")
	}

	for _, introducer := range []rune{']', '['} {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{introducer}, Alt: true})
		m.Update(key(tea.KeyEsc))
		if m.interrupted {
			t.Fatal("terminal escape absorption interrupted the turn")
		}
	}
	m.Update(key(tea.KeyEsc))
	if !m.interrupted || m.quitting || !strings.Contains(plain(m), "turn interrupted") {
		t.Fatal("Esc must acknowledge interruption immediately without quitting")
	}
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("gateway stream was not canceled")
	}
	drain(t, m, cmd)
	typeText(m, "/bad")
	m.Update(key(tea.KeyEsc))
	if m.busy || m.quitting || len(m.matchingCommands()) != 0 || m.input.Value() != "/bad" {
		t.Fatal("idle Esc should dismiss typeahead and preserve the draft")
	}
	m.input.Reset()
	drain(t, m, submit(m, "next prompt"))
	if !strings.Contains(plain(m), "next answer") {
		t.Fatal("prompt was unusable after interruption")
	}
}

func TestTUIEscStopsRunningToolAndSkipsRemainingCalls(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a POSIX shell command")
	}
	p := &scripted{replies: []ChatResult{
		{ToolCalls: []ToolCall{
			call("one", "bash", `{"command":"echo running > started; sleep 30 & wait","timeout_seconds":10}`),
			call("two", "bash", `{"command":"echo unexpected > skipped"}`),
		}},
		{Content: "ready again"},
	}}
	m, agent := newTestTUI(t, p)
	cmd := submit(m, "run tools")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(agent.Tools.Cwd, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			m.cancel()
			drain(t, m, cmd)
			t.Fatal("tool did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	start := time.Now()
	m.Update(key(tea.KeyEsc))
	drain(t, m, cmd)
	if m.busy || time.Since(start) >= 3*time.Second {
		t.Fatal("tool did not stop promptly after Esc")
	}
	if _, err := os.Stat(filepath.Join(agent.Tools.Cwd, "skipped")); !os.IsNotExist(err) {
		t.Fatalf("subsequent tool call was not skipped: %v", err)
	}
	history := agent.history
	if len(history) != 4 || history[2].ToolCallID != "one" || history[3].ToolCallID != "two" {
		t.Fatal("interruption left unmatched tool calls in history")
	}
	drain(t, m, submit(m, "continue"))
	if !strings.Contains(plain(m), "ready again") {
		t.Fatal("prompt was unusable after canceling a tool")
	}
}
