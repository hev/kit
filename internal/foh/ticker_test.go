package foh

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// fg is the 24-bit foreground SGR lipgloss emits for c (it rounds through
// its own colour space, so derive it rather than hard-coding the hex).
func fg(t *testing.T, c lipgloss.Color) string {
	t.Helper()
	trueColor(t)
	sgr := regexp.MustCompile(`38;2;\d+;\d+;\d+m`).FindString(lipgloss.NewStyle().Foreground(c).Render("x"))
	if sgr == "" {
		t.Fatalf("no truecolor SGR for %v", c)
	}
	return sgr
}

// tickerTUI has a known context window (sonnet: 100k of 1M = 10%).
func tickerTUI(t *testing.T, color bool) *TUI {
	t.Helper()
	m, agent := newTestTUI(t, &scripted{})
	m.opts.Color = color
	if err := agent.setModel("claude-sonnet-5.5"); err != nil {
		t.Fatal(err)
	}
	m.applyEvent(Event{Kind: EventUsage, Model: "claude-sonnet-5.5", Usage: Usage{PromptTokens: 100_000}})
	return m
}

func lastRow(view string) string {
	lines := strings.Split(view, "\n")
	return lines[len(lines)-1]
}

func kinds(items []tickerItem) []tickerKind {
	out := make([]tickerKind, len(items))
	for i, it := range items {
		out[i] = it.kind
	}
	return out
}

// Rule: the ticker rotates context bar → peer message → unacknowledged
// steers → live thinking, one item at a time, advancing only on its own tick.
func TestTickerRotationOrderAndTimer(t *testing.T) {
	m := tickerTUI(t, false)
	m.recordPeer("←", "foh-kit-6", "can you look at the deploy?")
	m.watchedSteers = []watchedSteer{{Target: "kit-run-a", ID: "s1", Body: "use staging", State: "queued"}}
	m.addReasoning("Checking the order before editing")
	items := m.tickerItems(time.Now())
	want := []tickerKind{tickerContext, tickerPeer, tickerSteer, tickerThinking}
	if fmt.Sprint(kinds(items)) != fmt.Sprint(want) {
		t.Fatalf("rotation order = %v, want %v", kinds(items), want)
	}
	marks := []string{"10% context", "peers ← foh-kit-6: can you look", "steer → kit-run-a: use staging · queued", "thinking Checking the order"}
	for round := range 2 {
		for i, mark := range marks {
			row := lastRow(plain(m))
			if !strings.Contains(row, mark) {
				t.Fatalf("round %d item %d: ticker %q, want %q", round, i, row, mark)
			}
			// Exactly one item at a time.
			for j, other := range marks {
				if j != i && strings.Contains(row, other) {
					t.Fatalf("ticker shows two items: %q", row)
				}
			}
			// Anything other than the ticker's own tick leaves it in place.
			m.Update(shimmerTickMsg{})
			m.Update(chromeMsg{})
			if row2 := lastRow(plain(m)); row2 != row {
				t.Fatalf("ticker advanced without its tick: %q → %q", row, row2)
			}
			if _, cmd := m.Update(tickerTickMsg{}); cmd == nil {
				t.Fatal("ticker stopped while it still has items to rotate")
			}
		}
	}
}

// Rule: the ticker schedules one tick at a time while there are two or more
// items, and none when idle with a single item or nothing.
func TestTickerTicksOnlyWhenRotating(t *testing.T) {
	m := tickerTUI(t, false)
	m.tickerPending = false
	if cmd := m.ensureTicker(); cmd != nil {
		t.Fatal("a lone context bar must not tick")
	}
	if _, cmd := m.Update(tickerTickMsg{}); cmd != nil || m.tickerPending {
		t.Fatal("a tick with one item must stop the ticker")
	}
	m.recordPeer("←", "foh-kit-6", "ping")
	if cmd := m.ensureTicker(); cmd == nil || !m.tickerPending {
		t.Fatal("two items must start the ticker")
	}
	if cmd := m.ensureTicker(); cmd != nil {
		t.Fatal("a second tick was scheduled while one is pending")
	}
	// The peer message ages out: back to one item, and the next tick stops.
	m.peerAt = time.Now().Add(-tickerPeerWindow - time.Second)
	if _, cmd := m.Update(tickerTickMsg{}); cmd != nil || m.tickerPending {
		t.Fatal("ticker kept ticking with a single item left")
	}
	if !strings.Contains(lastRow(plain(m)), "10% context") {
		t.Fatalf("stale peer message still on the ticker: %q", lastRow(plain(m)))
	}
}

// Rule: with nothing but an unknown context %, the ticker row is blank (not
// 0%), the bar never claims a value it does not know, and nothing ticks.
func TestTickerUnknownContextIsBlank(t *testing.T) {
	m, _ := newTestTUI(t, &scripted{})
	m.applyEvent(Event{Kind: EventUsage, Model: DefaultModel, Usage: Usage{PromptTokens: 5_000}})
	if items := m.tickerItems(time.Now()); len(items) != 0 {
		t.Fatalf("unknown context produced ticker items: %v", kinds(items))
	}
	if row := lastRow(plain(m)); strings.TrimSpace(row) != "" {
		t.Fatalf("ticker row not blank: %q", row)
	}
	if m.ensureTicker() != nil {
		t.Fatal("empty ticker ticks")
	}
	// The other side: a peer message alone shows, without a bar.
	m.recordPeer("→", "foh-kit-6", "pong")
	row := lastRow(plain(m))
	if !strings.Contains(row, "peers → foh-kit-6: pong") || strings.Contains(row, "%") || strings.Contains(row, "█") {
		t.Fatalf("peer-only ticker: %q", row)
	}
}

// Rule: every ticker item fits on one row at 20, 80 and 120 columns; the
// view keeps the same height whatever the ticker shows, so it never wraps.
func TestTickerFitsWidth(t *testing.T) {
	for _, color := range []bool{false, true} {
		m := tickerTUI(t, color)
		long := strings.Repeat("a very long peer message ", 20)
		m.recordPeer("←", "foh-kit-with-a-long-session-name", long)
		m.watchedSteers = []watchedSteer{{Target: "kit-run-" + strings.Repeat("x", 80), ID: "s1", Level: "urgent", Body: long, State: "delivered"}}
		m.addReasoning(strings.Repeat("thinking\nabout 界 things ", 40))
		for _, width := range []int{20, 80, 120} {
			m.Update(tea.WindowSizeMsg{Width: width, Height: 30})
			for range len(m.tickerItems(time.Now())) {
				view := m.View()
				checkFits(t, fmt.Sprintf("ticker color=%v", color), view, width)
				if h := lipgloss.Height(view); h != 30 {
					t.Fatalf("width %d: view is %d rows, want 30 (ticker wrapped?)", width, h)
				}
				if row := lastRow(view); strings.TrimSpace(ansi.Strip(row)) == "" {
					t.Fatalf("width %d: ticker item rendered blank", width)
				}
				m.Update(tickerTickMsg{})
			}
		}
	}
}

// Rule: the bar has filled and empty cells and moves mint → amber → rose
// past 60% and 85%.
func TestTickerContextColour(t *testing.T) {
	sgrMint, sgrAmber, sgrRose := fg(t, hlMint), fg(t, hlAmber), fg(t, hlRose)
	m, _ := newTestTUI(t, &scripted{})
	m.opts.Color = true
	for _, tc := range []struct {
		pct        float64
		want       string
		notA, notB string
	}{
		{0.5, sgrMint, sgrAmber, sgrRose},
		{10, sgrMint, sgrAmber, sgrRose},
		{59, sgrMint, sgrAmber, sgrRose},
		{60, sgrAmber, sgrMint, sgrRose},
		{84, sgrAmber, sgrMint, sgrRose},
		{85, sgrRose, sgrMint, sgrAmber},
		{100, sgrRose, sgrMint, sgrAmber},
	} {
		bar := m.contextBar(tc.pct, 60)
		if !strings.Contains(bar, tc.want) || strings.Contains(bar, tc.notA) || strings.Contains(bar, tc.notB) {
			t.Fatalf("%v%%: wrong colour in %q", tc.pct, bar)
		}
	}
	m.opts.Color = false
	for pct, want := range map[float64]string{
		50:  "██████░░░░░░ 50% context",
		0.4: "░░░░░░░░░░░░ <1% context",
		99:  "███████████░ 99% context",
		100: "████████████ 100% context",
	} {
		if got := m.contextBar(pct, 60); got != want {
			t.Fatalf("%v%%: %q, want %q", pct, got, want)
		}
	}
	// Narrow rows drop the bar before the number.
	if got := m.contextBar(42, 14); got != "42% context" {
		t.Fatalf("narrow bar: %q", got)
	}
}

// Rule: a finished tool call is one line: green ● on success, rose ● on
// failure, the name in its family colour and a one-line summary cut with …;
// output stays hidden until Ctrl+O; a running call keeps its spinner.
func TestToolCallsCollapsed(t *testing.T) {
	sgrMint, sgrRose, sgrCyan := fg(t, hlMint), fg(t, hlRose), fg(t, hlCyan)
	output := `{"runs": [` + "\n" + strings.Repeat(`  {"name": "kit-run", "state": "running"},`+"\n", 10) + "]}"
	for _, width := range []int{20, 80, 120} {
		m, _ := newTestTUI(t, &scripted{})
		m.opts.Color = true
		m.Update(tea.WindowSizeMsg{Width: width, Height: 80})
		m.applyEvent(Event{Kind: EventToolStart, Call: call("b1", "bash", `{"command":"ls -la /tmp && cat `+strings.Repeat("x", 120)+`"}`)})
		if v := m.View(); !strings.Contains(v, sgrCyan) || !strings.ContainsAny(ansi.Strip(v), strings.Join(brailleFrames, "")) {
			t.Fatalf("width %d: running tool lost its spinner", width)
		}
		m.applyEvent(Event{Kind: EventToolResult, Call: call("b1", "bash", ``), Result: ToolResult{Content: output}})
		m.applyEvent(Event{Kind: EventToolStart, Call: call("b2", "read_file", `{"path":"missing.txt"}`)})
		m.applyEvent(Event{Kind: EventToolResult, Call: call("b2", "read_file", ``), Result: ToolResult{Content: "open missing.txt: no such file\nmore detail", IsError: true}})
		ok, failed := m.renderEntry(&m.entries[0], width-2, false), m.renderEntry(&m.entries[1], width-2, false)
		for label, line := range map[string]string{"success": ok, "failure": failed} {
			if strings.Contains(line, "\n") {
				t.Fatalf("width %d: %s tool line is not one line: %q", width, label, ansi.Strip(line))
			}
		}
		if !strings.Contains(ok, sgrMint+"●") || strings.Contains(ok, sgrRose) {
			t.Fatalf("width %d: success dot not green: %q", width, ok)
		}
		if !strings.Contains(failed, sgrRose+"●") || strings.Contains(failed, sgrMint+"●") {
			t.Fatalf("width %d: failure dot not rose: %q", width, failed)
		}
		if !strings.Contains(ok, sgrCyan) {
			t.Fatalf("width %d: bash name not in the default family colour: %q", width, ok)
		}
		if p := ansi.Strip(ok); !strings.HasPrefix(p, "● ") {
			t.Fatalf("width %d: %q", width, p)
		} else if width >= 80 && (!strings.HasPrefix(p, "● bash ls -la /tmp") || !strings.HasSuffix(p, "…")) {
			t.Fatalf("width %d: summary not truncated with …: %q", width, p)
		}
		v := ansi.Strip(m.View())
		checkFits(t, "collapsed tools", m.View(), width)
		if strings.Contains(v, `"state"`) || strings.Contains(v, "more line") || strings.Contains(v, "no such file") {
			t.Fatalf("width %d: collapsed view shows output:\n%s", width, v)
		}
		m.Update(key(tea.KeyCtrlO))
		v = ansi.Strip(m.View())
		checkFits(t, "expanded tools", m.View(), width)
		if strings.Count(v, `{"name"`) != 10 || !strings.Contains(v, "│ open missing") || !strings.Contains(v, "│ more detail") {
			t.Fatalf("width %d: expanded view lacks output:\n%s", width, v)
		}
	}
}

// Rule: a failed hev card collapses to one rose-dotted line like any tool;
// its body shows only when expanded.
func TestFailedCardCollapsed(t *testing.T) {
	sgrRose := fg(t, hlRose)
	m, _ := newTestTUI(t, &scripted{})
	m.opts.Color = true
	c := &Card{Tool: "hev_dispatch", Action: "send", Summary: "failed: exit 1", Body: "line one\nline two", OK: false}
	line := m.renderCard(c, 118, false)
	if strings.Contains(line, "\n") || strings.Contains(line, "line one") || !strings.Contains(line, sgrRose+"●") {
		t.Fatalf("failed card: %q", line)
	}
	m.expandCards = true
	if v := ansi.Strip(m.renderCard(c, 118, false)); !strings.Contains(v, "│ line one") || !strings.Contains(v, "│ line two") {
		t.Fatalf("expanded failed card: %q", v)
	}
}

// reasoner streams reasoning, then an answer.
type reasoner struct {
	reasoning []string
	tokens    int
}

func (r *reasoner) ID() string { return "reasoner" }

func (r *reasoner) Stream(_ context.Context, req ChatRequest, onDelta func(Delta)) (ChatResult, error) {
	for _, s := range r.reasoning {
		onDelta(Delta{Reasoning: s})
	}
	onDelta(Delta{Text: "The answer."})
	return ChatResult{Model: req.Model, Content: "The answer.", Usage: Usage{PromptTokens: 10, ReasoningTokens: r.tokens}}, nil
}

func thoughtLine(v string) string {
	for _, l := range strings.Split(v, "\n") {
		if strings.Contains(l, "Thought for") {
			return strings.TrimSpace(l)
		}
	}
	return ""
}

var thoughtRe = `○ Thought for \d+\.\ds`

// Rule: reasoning renders "○ Thought for Ns (first line…)" before the answer,
// collapsed and expandable to the full text; timing alone renders
// "○ Thought for Ns" with no parentheses; no reasoning, no line.
func TestThinkingLine(t *testing.T) {
	t.Run("text", func(t *testing.T) {
		m, _ := newTestTUI(t, &reasoner{reasoning: []string{"**Planning the fix**\n\n", "First read the order, then ", "edit tui.go."}})
		drain(t, m, submit(m, "fix it"))
		v := plain(m)
		line := thoughtLine(v)
		if !matches(thoughtRe+` \(Planning the fix…\)$`, line) {
			t.Fatalf("thinking line = %q", line)
		}
		if strings.Index(v, "Thought for") > strings.Index(v, "The answer.") {
			t.Fatal("thinking line after the answer")
		}
		if strings.Contains(v, "edit tui.go") {
			t.Fatal("collapsed thinking shows the full reasoning")
		}
		m.Update(key(tea.KeyCtrlO))
		if v := plain(m); !strings.Contains(v, "│ First read the order, then edit tui.go.") {
			t.Fatalf("expanded thinking lacks the reasoning:\n%s", v)
		}
		if n := strings.Count(plain(m), "Thought for"); n != 1 {
			t.Fatalf("%d thinking lines, want 1", n)
		}
	})
	t.Run("timing only", func(t *testing.T) {
		m, _ := newTestTUI(t, &reasoner{tokens: 120})
		drain(t, m, submit(m, "fix it"))
		v := plain(m)
		if line := thoughtLine(v); !matches(thoughtRe+`$`, line) {
			t.Fatalf("timing-only thinking line = %q", line)
		}
		if strings.Index(v, "Thought for") > strings.Index(v, "The answer.") {
			t.Fatal("thinking line after the answer")
		}
	})
	t.Run("none", func(t *testing.T) {
		m, _ := newTestTUI(t, &reasoner{})
		drain(t, m, submit(m, "fix it"))
		if v := plain(m); strings.Contains(v, "Thought for") || strings.Contains(v, "○") {
			t.Fatalf("thinking line without reasoning:\n%s", v)
		}
	})
}

// Rule: while reasoning streams it feeds the ticker, not the transcript; when
// it ends the ticker drops it and the transcript gets the line.
func TestLiveThinkingFeedsTicker(t *testing.T) {
	m, _ := newTestTUI(t, &scripted{})
	m.busy = true
	m.applyEvent(Event{Kind: EventReasoning, Text: "**Looking at the ticker**\ncode path"})
	v := plain(m)
	if !strings.Contains(lastRow(v), "thinking Looking at the ticker code path") || strings.Contains(v, "Thought for") {
		t.Fatalf("live thinking:\n%s", v)
	}
	// The transcript keeps its working spinner while the model reasons.
	if !strings.Contains(v, m.activeVerb()) {
		t.Fatalf("live thinking hid the working spinner:\n%s", v)
	}
	m.applyEvent(Event{Kind: EventReasoningDone, Elapsed: 13400 * time.Millisecond})
	v = plain(m)
	if strings.Contains(lastRow(v), "thinking") || thoughtLine(v) != "○ Thought for 13.4s (Looking at the ticker…)" {
		t.Fatalf("finished thinking:\n%s", v)
	}
	// Interrupted reasoning still closes with its elapsed time.
	m.applyEvent(Event{Kind: EventReasoning, Text: "second"})
	m.endThinking()
	if m.liveThinking() != nil || m.thinkTail != "" {
		t.Fatal("endThinking left reasoning live")
	}
	if formatThought(125*time.Second) != "2m 05s" || formatThought(1500*time.Millisecond) != "1.5s" {
		t.Fatal("formatThought")
	}
}

// Rule: the stored reasoning and the ticker tail are bounded.
func TestReasoningBounded(t *testing.T) {
	m, _ := newTestTUI(t, &scripted{})
	chunk := strings.Repeat("界", 1000)
	for range 100 {
		m.applyEvent(Event{Kind: EventReasoning, Text: chunk})
	}
	e := m.liveThinking()
	if e == nil || len(e.text) > maxReasoningBytes || len(m.thinkTail) > thinkTailBytes {
		t.Fatalf("reasoning unbounded: %d / %d bytes", len(e.text), len(m.thinkTail))
	}
	if !strings.HasSuffix(e.text, "界") || !strings.HasSuffix(m.thinkTail, "界") || !strings.HasPrefix(m.thinkTail, "界") {
		t.Fatal("bounded reasoning split a rune")
	}
}

// Rule: the gateway forwards reasoning_content and string reasoning as
// reasoning deltas before the answer, ignores other shapes, and redacts keys
// in reasoning like answer text.
func TestStreamReasoningDeltas(t *testing.T) {
	half := len(testKey) / 2
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sse(w,
			`{"choices":[{"delta":{"reasoning_content":"Plan: "}}]}`,
			`{"choices":[{"delta":{"reasoning":"use `+testKey[:half]+`"}}]}`,
			`{"choices":[{"delta":{"reasoning":"`+testKey[half:]+` then"}}]}`,
			`{"choices":[{"delta":{"reasoning":{"type":"summary","text":"ignored"}}}]}`,
			`{"choices":[{"delta":{"content":"Done."}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	var seq []string
	res, err := NewClient(srv.URL, testKey).Stream(context.Background(), ChatRequest{}, func(d Delta) {
		if d.Reasoning != "" {
			seq = append(seq, "r:"+d.Reasoning)
		}
		if d.Text != "" {
			seq = append(seq, "t:"+d.Text)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(seq, "|")
	if strings.Contains(joined, testKey) || strings.Contains(joined, testKey[:half]) || strings.Contains(joined, "ignored") {
		t.Fatalf("reasoning leaked: %q", joined)
	}
	reasoning, text := "", ""
	for i, s := range seq {
		if strings.HasPrefix(s, "t:") {
			text += s[2:]
			continue
		}
		if text != "" {
			t.Fatalf("reasoning delta %d after answer text: %q", i, joined)
		}
		reasoning += s[2:]
	}
	if !strings.HasPrefix(reasoning, "Plan: use ") || !strings.HasSuffix(reasoning, " then") || text != "Done." || res.Content != "Done." {
		t.Fatalf("reasoning=%q text=%q content=%q", reasoning, text, res.Content)
	}
}

// Rule: the loop emits one EventReasoningDone per request that reasoned —
// before the answer text when reasoning streamed, after the stream when only
// reasoning tokens were counted — and none otherwise.
func TestLoopReasoningEvents(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    *reasoner
		want string
	}{
		{"text", &reasoner{reasoning: []string{"a", "b"}}, "R R D T U"},
		{"tokens", &reasoner{tokens: 5}, "T D U"},
		{"none", &reasoner{}, "T U"},
	} {
		isolateHome(t)
		a := NewAgent(tc.p, NewToolset(t.TempDir(), noHev), DefaultModel, "SYS")
		var got []string
		_ = a.Run(context.Background(), "hi", func(ev Event) {
			switch ev.Kind {
			case EventReasoning:
				got = append(got, "R")
			case EventReasoningDone:
				got = append(got, "D")
			case EventText:
				got = append(got, "T")
			case EventUsage:
				got = append(got, "U")
			}
		})
		if s := strings.Join(got, " "); s != tc.want {
			t.Fatalf("%s: events %q, want %q", tc.name, s, tc.want)
		}
	}
}

// Rule: one family map colours tool names: steer + dispatch, peers + status,
// traces + board, and a default for bash, files and anything unknown.
func TestToolFamilyColours(t *testing.T) {
	sgrMauve, sgrTeal, sgrBlue, sgrCyan, sgrLavender := fg(t, hlMauve), fg(t, hlTeal), fg(t, hlBlue), fg(t, hlCyan), fg(t, hlLavender)
	families := map[string][]string{
		sgrMauve: {"hev_dispatch", "hev_steer", "hev dispatch send", "hev steer"},
		sgrTeal:  {"hev_peers", "hev_status", "hev peers ls", "hev status"},
		sgrBlue:  {"hev_board", "hev_traces", "hev board search", "hev traces"},
		sgrCyan:  {"bash", "read_file", "edit_file", "grep", "web_search", "hev secrets", "mystery"},
	}
	all := []string{sgrMauve, sgrTeal, sgrBlue, sgrCyan}
	m, _ := newTestTUI(t, &scripted{})
	m.opts.Color = true
	for colour, tools := range families {
		for _, tool := range tools {
			for label, out := range map[string]string{
				"name":  m.toolName(tool, tool),
				"card":  m.renderCard(&Card{Tool: tool, Action: "ls", Summary: "ok", OK: true}, 200, false),
				"badge": styleHevCommands("run " + "hev " + strings.TrimPrefix(strings.TrimPrefix(tool, "hev_"), "hev ") + " now"),
			} {
				if label == "badge" && !strings.HasPrefix(tool, "hev") {
					continue
				}
				if label == "badge" && colour == sgrCyan && !hevCmdRe.MatchString(ansi.Strip(out)) {
					continue
				}
				if !strings.Contains(out, colour) {
					t.Fatalf("%s %s: want %q in %q", label, tool, colour, out)
				}
				for _, other := range all {
					if other != colour && strings.Contains(out, other) {
						t.Fatalf("%s %s: carries another family's colour %q: %q", label, tool, other, out)
					}
				}
			}
		}
	}
	// Ticker labels: peers teal, steers mauve, thinking lavender.
	m.recordPeer("←", "foh-kit-6", "hi")
	m.watchedSteers = []watchedSteer{{Target: "run", ID: "s", Body: "b", State: "queued"}}
	m.addReasoning("hmm")
	for _, want := range []string{sgrTeal + "peers", sgrMauve + "steer", sgrLavender + "thinking"} {
		row := m.tickerLine(118)
		if !strings.Contains(row, want) {
			t.Fatalf("ticker label %q missing: %q", want, row)
		}
		m.Update(tickerTickMsg{})
	}
}

func matches(pattern, s string) bool {
	return regexp.MustCompile(pattern).MatchString(s)
}

// Rule: /help names the key that expands tool output and thinking.
func TestHelpDocumentsExpandKey(t *testing.T) {
	m, _ := newTestTUI(t, &scripted{})
	m.Update(tea.WindowSizeMsg{Width: 200, Height: 80})
	if strings.Contains(plain(m), "expand or collapse tool output") {
		t.Fatal("help text shown before /help")
	}
	submit(m, "/help")
	if !strings.Contains(plain(m), "Ctrl+O                    expand or collapse tool output, thinking and hev cards") {
		t.Fatalf("/help does not document Ctrl+O:\n%s", plain(m))
	}
}
