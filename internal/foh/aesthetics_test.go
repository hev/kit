package foh

import (
	"math"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/hev/kit/internal/cluster"
	"github.com/muesli/termenv"
)

// trueColor renders lipgloss styles as 24-bit SGR for the duration of a test.
func trueColor(t *testing.T) {
	t.Helper()
	prev := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(prev) })
}

// checkFits fails when any rendered row is wider than the terminal.
func checkFits(t *testing.T, label, view string, width int) {
	t.Helper()
	for i, line := range strings.Split(view, "\n") {
		if w := lipgloss.Width(line); w > width {
			t.Fatalf("%s: row %d is %d cells wide at width %d: %q", label, i, w, width, ansi.Strip(line))
		}
	}
}

// inputRowsText returns the plain text of the input block between the two
// horizontal rules above the status bar.
func inputRowsText(view string) []string {
	lines := strings.Split(ansi.Strip(view), "\n")
	var rules []int
	for i, l := range lines {
		if strings.HasPrefix(l, "───") && strings.Trim(l, "─") == "" {
			rules = append(rules, i)
		}
	}
	if len(rules) < 2 {
		return nil
	}
	return lines[rules[len(rules)-2]+1 : rules[len(rules)-1]]
}

func squash(s string) string {
	return strings.NewReplacer(" ", "", "\n", "", "›", "").Replace(s)
}

// Rule: typed input wraps onto further rows at every width ≥ 20. Nothing is
// hidden off the right edge or scrolled off the top while the draft fits in
// the box, long words are hard-wrapped (kept, not lost) and the cursor stays
// in view.
func TestInputWrapsAtEveryWidth(t *testing.T) {
	trueColor(t)
	const sentence = "this is a long sentence with multiple words that should soft wrap "
	word := strings.Repeat("x", 61) + "END"
	for _, width := range []int{20, 33, 40, 80, 120} {
		m, _ := newTestTUI(t, &scripted{})
		m.opts.Color = true
		m.input.Cursor.Style = lipgloss.NewStyle().Foreground(brandCursor)
		m.Update(tea.WindowSizeMsg{Width: width, Height: 40})
		// Type character by character, as a person does: the box must grow
		// without scrolling the first row away.
		for _, r := range sentence + word {
			m.Update(runes(string(r)))
		}
		view := m.View()
		checkFits(t, "input", view, width)
		rows := inputRowsText(view)
		if len(rows) < 2 {
			t.Fatalf("width %d: input did not wrap:\n%s", width, ansi.Strip(view))
		}
		value := m.input.Value()
		if wantRows := inputRows(value, m.input.Width()); wantRows <= maxInputRows {
			if got := squash(strings.Join(rows, "")); got != squash(value) {
				t.Fatalf("width %d: input rows lost text:\n got %q\nwant %q", width, got, squash(value))
			}
			if !strings.Contains(rows[0], "this") {
				t.Fatalf("width %d: first row scrolled away: %q", width, rows)
			}
		} else if !strings.Contains(squash(strings.Join(rows, "")), "END") {
			t.Fatalf("width %d: tail of a tall draft not visible: %q", width, rows)
		}
		if !strings.Contains(view, cursorSGR) {
			t.Fatalf("width %d: cursor not visible", width)
		}
		// Rule's other side: a short draft stays on one row.
		m.input.Reset()
		typeText(m, "hi")
		m.syncInputHeight()
		if got := inputRowsText(m.View()); len(got) != 1 || !strings.Contains(got[0], "hi") {
			t.Fatalf("width %d: short draft did not collapse to one row: %q", width, got)
		}
	}
}

// Rule: shrinking a tall draft never leaves its first rows hidden above blank
// ones; growing past the cap scrolls vertically with the cursor in view.
func TestInputScrollsVerticallyAndRecovers(t *testing.T) {
	trueColor(t)
	m, _ := newTestTUI(t, &scripted{})
	m.opts.Color = true
	m.input.Cursor.Style = lipgloss.NewStyle().Foreground(brandCursor)
	m.Update(tea.WindowSizeMsg{Width: 30, Height: 40})
	for i := range 12 {
		typeText(m, "row"+string(rune('a'+i))+" ")
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(strings.Repeat("y", 20))})
	}
	if m.input.Height() != maxInputRows {
		t.Fatalf("height = %d, want cap %d", m.input.Height(), maxInputRows)
	}
	view := m.View()
	checkFits(t, "tall input", view, 30)
	if !strings.Contains(view, cursorSGR) {
		t.Fatal("cursor scrolled out of a tall draft")
	}
	m.input.Reset()
	typeText(m, "short one ")
	m.syncInputHeight()
	rows := inputRowsText(m.View())
	if len(rows) != 1 || !strings.Contains(rows[0], "short one") {
		t.Fatalf("shrunk draft hidden behind a stale scroll offset: %q", rows)
	}
}

func TestTextareaRowsMatchesTextarea(t *testing.T) {
	m, _ := newTestTUI(t, &scripted{})
	for _, width := range []int{20, 37, 80} {
		m.Update(tea.WindowSizeMsg{Width: width, Height: 60})
		for _, v := range []string{"a", strings.Repeat("ab ", 30), strings.Repeat("z", 150), "one\ntwo\n" + strings.Repeat("w", width-4), strings.Repeat("界", 40)} {
			m.input.SetValue(v)
			m.input.SetHeight(60)
			want := len(strings.Split(strings.TrimRight(ansi.Strip(m.input.View()), " \n"), "\n"))
			got := inputRows(v, m.input.Width())
			// The textarea view pads to its height; trailing blank rows past
			// the content are prompts only.
			if got < want {
				t.Fatalf("width %d value %q: counted %d rows, textarea drew %d", width, v, got, want)
			}
			if got > want+1 {
				t.Fatalf("width %d value %q: counted %d rows, textarea drew only %d", width, v, got, want)
			}
		}
	}
}

func longReplyTUI(t *testing.T, color bool) *TUI {
	t.Helper()
	m, _ := newTestTUI(t, &scripted{})
	m.opts.Color = color
	url := "https://example.com/" + strings.Repeat("segment", 30)
	m.entries = append(m.entries,
		entry{kind: entryUser, text: "please read " + strings.Repeat("Q", 150) + " and also a long sentence that keeps going past the edge of a narrow terminal"},
		entry{kind: entryAssistant, text: "Here is a link " + url + " and prose that wraps.\n\n```go\nfunc main() { fmt.Println(\"" + strings.Repeat("long code line ", 20) + "\") }\n```\n\n- a list item that is long enough to wrap around a narrow terminal width easily\n\n| a | b |\n|---|---|\n| " + strings.Repeat("cell ", 30) + " | x |"},
		entry{kind: entryTool, text: "bash " + strings.Repeat("--flag ", 30), detail: strings.Repeat("o", 200)},
		entry{kind: entryCard, card: &Card{Tool: "hev_dispatch", Action: "send", Summary: strings.Repeat("summary words ", 20), Body: strings.Repeat("b", 300) + "\nsecond", OK: false}},
		entry{kind: entrySystem, text: helpText},
		entry{kind: entryError, text: "upstream failed: " + strings.Repeat("E", 120)},
	)
	return m
}

// Rule: every transcript row (assistant markdown, code, tool output, cards,
// notices, errors, user echo, splash) fits the viewport at every width and
// after a resize, and wrapped text is kept.
func TestTranscriptNeverExceedsViewport(t *testing.T) {
	for _, color := range []bool{false, true} {
		m := longReplyTUI(t, color)
		for _, width := range []int{20, 40, 80, 120, 57} {
			m.Update(tea.WindowSizeMsg{Width: width, Height: 400})
			checkFits(t, "transcript", m.View(), width)
			m.expandCards = !m.expandCards
			checkFits(t, "transcript (cards toggled)", m.View(), width)
			m.busy = true
			checkFits(t, "busy transcript", m.View(), width)
			m.busy = false
		}
		// What must be kept: the user's long word survives wrapping in full.
		m.Update(tea.WindowSizeMsg{Width: 40, Height: 400})
		if !strings.Contains(squash(ansi.Strip(m.View())), strings.Repeat("Q", 150)) {
			t.Fatal("wrapped user echo lost characters")
		}
		if !strings.Contains(squash(ansi.Strip(m.View())), "upstreamfailed:"+strings.Repeat("E", 120)) {
			t.Fatal("wrapped error lost characters")
		}
	}
}

func TestOverlaysFitViewport(t *testing.T) {
	m, _ := newTestTUI(t, &scripted{})
	m.opts.Color = true
	for _, width := range []int{20, 40, 80} {
		m.Update(tea.WindowSizeMsg{Width: width, Height: 30})
		m.peers = &peersOverlay{filtered: []peerRow{{Session: "foh-kit-7", Agent: "claude", State: "idle", Cwd: "/a/very/long/path/that/keeps/going/and/going"}}}
		checkFits(t, "peers overlay", m.View(), width)
		m.peers = nil
		m.steerer = &steerOverlay{filtered: []steerTargetRow{{Name: "kit-foh-aesthetics", Host: "oven", Kind: "run", State: "running"}}}
		checkFits(t, "steer overlay", m.View(), width)
		m.steerer = nil
	}
}

const cursorSGR = "38;2;255;107;51"

var orangeSGR = regexp.MustCompile(`[34]8;2;(?:226;88;34|255;107;51)[m;]`)

// Rule: brand orange appears only as the input cursor. Every other state
// (splash, spinner, replies, errors, notices, chrome, pickers) is orange-free,
// and the cursor itself is orange.
func TestOrangeOnlyOnCursor(t *testing.T) {
	trueColor(t)
	m, _ := newTestTUI(t, &scripted{})
	m.opts.Color = true
	m.input.Cursor.Style = lipgloss.NewStyle().Foreground(brandCursor)
	m.chrome = ChromeSnapshot{Members: []cluster.Member{
		{Facts: cluster.Facts{Name: "mini", OS: "darwin", Dispatch: true}, State: "alive"},
		{Facts: cluster.Facts{Name: "tower", OS: "linux"}, State: "dead"},
	}}
	check := func(label string) {
		t.Helper()
		view := m.View()
		found := orangeSGR.FindAllStringIndex(view, -1)
		if len(found) != 1 {
			t.Fatalf("%s: %d orange sequences, want exactly the cursor:\n%q", label, len(found), view)
		}
		input := m.input.View()
		if !orangeSGR.MatchString(input) {
			t.Fatalf("%s: the input cursor is not orange", label)
		}
		// With the cursor recolored, nothing orange remains anywhere.
		saved := m.input.Cursor.Style
		m.input.Cursor.Style = lipgloss.NewStyle().Foreground(hlCyan)
		if rest := m.View(); orangeSGR.MatchString(rest) {
			t.Fatalf("%s: orange outside the cursor: %q", label, orangeSGR.FindString(rest))
		}
		m.input.Cursor.Style = saved
	}
	check("splash")
	m.busy = true
	m.frame = 3
	check("busy spinner")
	m.busy = false
	m.entries = append(m.entries,
		entry{kind: entryUser, text: "hi"},
		entry{kind: entryAssistant, text: "# Title\n\nUse `hev dispatch` here.\n\n```c\n#include <stdio.h>\nint x;\n```"},
		entry{kind: entryCard, card: &Card{Tool: "hev_dispatch", Action: "ls", Summary: "2 runs", OK: true}},
		entry{kind: entryCard, card: &Card{Tool: "hev_board", Action: "search", Summary: "failed", OK: false, Body: "boom"}},
		entry{kind: entryTool, text: "bash ls", running: true},
		entry{kind: entrySystem, text: "a notice"},
		entry{kind: entryError, text: "an error"},
	)
	m.frame = 5
	check("reply, cards, notice, error")
	m.applyEvent(Event{Kind: EventUsage, Model: DefaultModel, Usage: Usage{PromptTokens: 100, CompletionTokens: 10}})
	check("chrome bar with usage")
	m.peers = &peersOverlay{filtered: []peerRow{{Session: "foh-kit-7", Agent: "claude", State: "idle"}, {Session: "two"}}}
	check("peers picker")
	m.peers = nil
	m.steerer = &steerOverlay{filtered: []steerTargetRow{{Name: "run-a", Host: "oven"}, {Name: "run-b"}}}
	check("steer picker")
	m.steerer = nil
	m.resumer = &resumePicker{}
	check("resume picker")
	m.resumer = nil

	// Round 2 states: quiet tool lines, thinking, family colours, ticker.
	m.entries = nil
	m.applyEvent(Event{Kind: EventToolStart, Call: call("t1", "bash", `{"command":"ls"}`)})
	m.applyEvent(Event{Kind: EventToolResult, Call: call("t1", "bash", ``), Result: ToolResult{Content: "a\nb"}})
	m.applyEvent(Event{Kind: EventToolStart, Call: call("t2", "read_file", `{"path":"x"}`)})
	m.applyEvent(Event{Kind: EventToolResult, Call: call("t2", "read_file", ``), Result: ToolResult{Content: "boom", IsError: true}})
	for _, tool := range []string{"hev_dispatch", "hev_steer", "hev_peers", "hev_status", "hev_traces", "hev_board", "web_search"} {
		m.entries = append(m.entries,
			entry{kind: entryCard, card: &Card{Tool: tool, Action: "ls", Summary: "ok", OK: true, Body: "x"}},
			entry{kind: entryCard, card: &Card{Tool: tool, Action: "ls", Summary: "failed", Body: "y"}})
	}
	m.entries = append(m.entries, entry{kind: entryAssistant, text: "Run `hev steer` or hev peers send, then hev traces search and hev board."})
	m.applyEvent(Event{Kind: EventReasoning, Text: "**Plan**\nthink"})
	m.applyEvent(Event{Kind: EventReasoningDone, Elapsed: 2 * time.Second})
	m.applyEvent(Event{Kind: EventReasoning, Text: "live reasoning"})
	check("collapsed tool lines, cards and thinking")
	m.expandCards = true
	check("expanded tool lines, cards and thinking")
	m.expandCards = false
	m.recordPeer("←", "foh-kit-6", "ping")
	m.watchedSteers = []watchedSteer{{Target: "run-a", ID: "s1", Level: "urgent", Body: "stop", State: "queued"}}
	for _, prompt := range []int{100, 700_000, 900_000} {
		m.applyEvent(Event{Kind: EventUsage, Model: "claude-sonnet-5.5", Usage: Usage{PromptTokens: prompt}})
		for range m.tickerItems(time.Now()) {
			check("ticker")
			m.Update(tickerTickMsg{})
		}
	}
	m.peerBusy = true
	check("ticker with a busy peer")

	// Errors are rose, selection lavender and the spinner cyan.
	if !strings.Contains(errStyle.Render("x"), "243;139;168") {
		t.Fatal("errors are not rose")
	}
	if !strings.Contains(selectStyle.Render("›"), ";190;254m") {
		t.Fatal("selection is not lavender")
	}
	if !strings.Contains(renderShimmer("thinking", 0, true), "125;196;228") {
		t.Fatal("spinner is not cyan")
	}
}

// Rule: an online cluster host renders mint; an offline one keeps a distinct
// non-green color.
func TestClusterOnlineIsGreen(t *testing.T) {
	trueColor(t)
	const mint, amber = "38;2;89;201;16", "38;2;243;174;5"
	online := renderChrome(ChromeSnapshot{Members: []cluster.Member{{Facts: cluster.Facts{Name: "mini", OS: "darwin"}, State: "alive"}}}, true)
	if !strings.Contains(online, mint) || orangeSGR.MatchString(online) {
		t.Fatalf("online host is not mint: %q", online)
	}
	offline := renderChrome(ChromeSnapshot{Members: []cluster.Member{{Facts: cluster.Facts{Name: "tower", OS: "linux"}, State: "dead"}}}, true)
	if strings.Contains(offline, mint) || !strings.Contains(offline, amber) {
		t.Fatalf("offline host must be amber, not mint: %q", offline)
	}
}

func usageBar(t *testing.T, model string, catalog []GatewayModel, usages ...Usage) string {
	t.Helper()
	m, agent := newTestTUI(t, &scripted{})
	if err := agent.setModel(model); err != nil {
		t.Fatal(err)
	}
	m.setCatalog(catalog)
	for _, u := range usages {
		m.applyEvent(Event{Kind: EventUsage, Model: model, Usage: u})
	}
	return ansi.Strip(m.statusChromeBar(160))
}

func checkNoTokenAccounting(t *testing.T, bar string) {
	t.Helper()
	for _, banned := range []string{" in /", " out", "cached", "$0.000", " 0%", "gateway", "effort"} {
		if strings.Contains(bar, banned) {
			t.Fatalf("status bar shows %q: %q", banned, bar)
		}
	}
}

// Rule: the bar shows an estimated session cost and the last request's share
// of the context window, omitting either one when it is unknown, and never
// token counts or cache hit rate.
func TestStatusBarPriceAndContext(t *testing.T) {
	u := Usage{PromptTokens: 100_000, CompletionTokens: 2_000, CachedTokens: 60_000}

	// Known price, unknown context: hev core.
	bar := usageBar(t, "hev-core", nil, u)
	// (40k×$1 + 60k×$0.03 + 2k×$3) / 1M = $0.0478
	if !strings.Contains(bar, "~$0.048 · hev-core") || strings.Contains(bar, "context") {
		t.Fatalf("hev-core bar: %q", bar)
	}
	checkNoTokenAccounting(t, bar)

	// Known price and context: curated model, built-in window.
	bar = usageBar(t, "claude-sonnet-5.5", nil, u)
	if !strings.Contains(bar, "10% context · claude-sonnet-5.5") || !strings.Contains(bar, "~$0.") {
		t.Fatalf("curated bar: %q", bar)
	}
	checkNoTokenAccounting(t, bar)

	// Catalog context_length fills in hev core's window.
	bar = usageBar(t, "hev-core", []GatewayModel{{ID: "hev-core", ContextLength: 200_000}}, u)
	if !strings.Contains(bar, "~$0.048 · 50% context · hev-core") {
		t.Fatalf("catalog context bar: %q", bar)
	}

	// Unknown price, known context: only the context meter.
	bar = usageBar(t, "mystery-model", []GatewayModel{{ID: "mystery-model", ContextLength: 400_000}}, u)
	if strings.Contains(bar, "$") || !strings.Contains(bar, "25% context · mystery-model") {
		t.Fatalf("unknown-price bar: %q", bar)
	}
	checkNoTokenAccounting(t, bar)

	// Unknown price and context: just the model.
	bar = usageBar(t, "mystery-model", nil, u)
	if strings.Contains(bar, "$") || strings.Contains(bar, "%") || !strings.HasSuffix(bar, "  mystery-model") {
		t.Fatalf("unknown bar: %q", bar)
	}
	checkNoTokenAccounting(t, bar)

	// Nothing used yet: no estimate at all.
	bar = usageBar(t, "hev-core", nil)
	if strings.Contains(bar, "$") || strings.Contains(bar, "%") {
		t.Fatalf("idle bar: %q", bar)
	}

	// Costs accumulate across the session; tiny ones are never $0.000.
	bar = usageBar(t, "hev-core", nil, Usage{PromptTokens: 10, CompletionTokens: 1}, Usage{PromptTokens: 10})
	if !strings.Contains(bar, "<$0.001") {
		t.Fatalf("tiny cost bar: %q", bar)
	}
	bar = usageBar(t, "hev-core", nil, u, u)
	if !strings.Contains(bar, "~$0.096") {
		t.Fatalf("session total bar: %q", bar)
	}
}

func TestStatusBarMarksPartialCost(t *testing.T) {
	m, _ := newTestTUI(t, &scripted{})
	m.applyEvent(Event{Kind: EventUsage, Model: "hev-core", Usage: Usage{PromptTokens: 100_000}})
	m.applyEvent(Event{Kind: EventUsage, Model: "mystery-model", Usage: Usage{PromptTokens: 100_000}})
	if bar := ansi.Strip(m.statusChromeBar(160)); !strings.Contains(bar, "~$0.100+") {
		t.Fatalf("a session with unpriced requests must mark its cost as partial: %q", bar)
	}
}

// Rule: cached input bills at the cached rate; curated models carry the
// gateway margin and switch to long-context rates past 272k prompt tokens.
func TestGatewayPriceRules(t *testing.T) {
	near := func(got, want float64) bool { return math.Abs(got-want) < 1e-9 }
	core, ok := gatewayPrice("hev-core-mantle")
	if !ok {
		t.Fatal("hev core tier unpriced")
	}
	cold := core.usd(Usage{PromptTokens: 1_000_000})
	warm := core.usd(Usage{PromptTokens: 1_000_000, CachedTokens: 1_000_000})
	if !near(cold, 1.00) || !near(warm, 0.03) {
		t.Fatalf("core cached rate: cold %v warm %v", cold, warm)
	}
	// Core bills cache writes at the input rate.
	if got := core.usd(Usage{PromptTokens: 1_000_000, CacheWriteTokens: 1_000_000}); !near(got, 1.00) {
		t.Fatalf("core cache write = %v", got)
	}

	sonnet, ok := gatewayPrice("claude-sonnet-5.5")
	if !ok {
		t.Fatal("curated alias unpriced")
	}
	// $2/M input + 15% margin; cached $0.1/M + 15%; writes $2.5/M + 15%.
	if got := sonnet.usd(Usage{PromptTokens: 1_000_000}); !near(got, 2.30) {
		t.Fatalf("sonnet input = %v", got)
	}
	if got := sonnet.usd(Usage{PromptTokens: 1_000_000, CachedTokens: 1_000_000}); !near(got, 0.115) {
		t.Fatalf("sonnet cached = %v", got)
	}
	if got := sonnet.usd(Usage{PromptTokens: 1_000_000, CacheWriteTokens: 1_000_000}); !near(got, 2.875) {
		t.Fatalf("sonnet cache write = %v", got)
	}

	astra, ok := gatewayPrice("gpt-6.2-astra")
	if !ok {
		t.Fatal("gpt-6.2-astra unpriced")
	}
	// At the threshold: standard rates ($8/M in, $40/M out).
	if got := astra.usd(Usage{PromptTokens: gatewayLongContext, CompletionTokens: 1_000}); !near(got, (272_000*8.0+1_000*40.0)/1e6*1.15) {
		t.Fatalf("astra standard = %v", got)
	}
	// Past it: long rates (2× input, 1.5× output).
	if got := astra.usd(Usage{PromptTokens: gatewayLongContext + 1, CompletionTokens: 1_000}); !near(got, (272_001*16.0+1_000*60.0)/1e6*1.15) {
		t.Fatalf("astra long = %v", got)
	}

	for _, unknown := range []string{"mystery-model", "openai/gpt-6.2-astra", "", "claude-sonnet-5-5"} {
		if _, ok := gatewayPrice(unknown); ok {
			t.Fatalf("%q must be unpriced", unknown)
		}
	}
	// Scoped models price by their alias.
	if modelAlias(scopedModelPrefix+"team/claude-opus-5.5") != "claude-opus-5.5" {
		t.Fatal("scoped alias not stripped")
	}
}

// Rule: the bar reads `model · effort`, or just the model with no effort set,
// with no provider, gateway or literal "effort".
func TestStatusBarModelAndEffort(t *testing.T) {
	m, agent := newTestTUI(t, &scripted{})
	if err := agent.SetEffort("high"); err != nil {
		t.Fatal(err)
	}
	bar := ansi.Strip(m.statusChromeBar(120))
	if !strings.HasSuffix(bar, "  hev-core · high") {
		t.Fatalf("bar with effort: %q", bar)
	}
	checkNoTokenAccounting(t, bar)
	if err := agent.SetEffort(""); err != nil {
		t.Fatal(err)
	}
	bar = ansi.Strip(m.statusChromeBar(120))
	if !strings.HasSuffix(bar, "  hev-core") || strings.Contains(bar, "·  ") {
		t.Fatalf("bar without effort: %q", bar)
	}
	checkNoTokenAccounting(t, bar)
	// The splash, palette and help drop gateway wording too.
	m.Update(tea.WindowSizeMsg{Width: 200, Height: 80})
	submit(m, "/help")
	typeText(m, "/")
	if v := plain(m); strings.Contains(strings.ToLower(v), "gateway") {
		t.Fatalf("user chrome mentions the gateway:\n%s", v)
	}
	for _, c := range slashCommands {
		if strings.Contains(strings.ToLower(c.Summary), "gateway") {
			t.Fatalf("%s summary mentions the gateway: %q", c.Name, c.Summary)
		}
	}
}
