package foh

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// The ticker is the row under the status bar. It shows one item at a time:
// the context-window bar, then the latest peer message, unacknowledged
// steers and live thinking, rotating on a timer while there is more than one.

const (
	tickerInterval   = 4500 * time.Millisecond
	tickerPeerWindow = 5 * time.Minute // how long a peer message stays "recent"
	tickerMaxSteers  = 3
	tickerBarCells   = 12
	thinkTailBytes   = 512
	// maxReasoningBytes bounds the reasoning text kept for one thinking line.
	maxReasoningBytes = 64 << 10
)

type tickerKind int

const (
	tickerContext tickerKind = iota
	tickerPeer
	tickerSteer
	tickerThinking
)

type tickerItem struct {
	kind tickerKind
	text string
	pct  float64 // tickerContext
}

type tickerTickMsg struct{}

func tickerTick() tea.Cmd {
	return tea.Tick(tickerInterval, func(time.Time) tea.Msg { return tickerTickMsg{} })
}

// tickerItems lists what the ticker can show now, in rotation order.
func (m *TUI) tickerItems(now time.Time) []tickerItem {
	var items []tickerItem
	if pct, ok := m.contextPercent(); ok {
		items = append(items, tickerItem{kind: tickerContext, pct: pct})
	}
	if m.peerActivity != "" && (m.peerBusy || now.Sub(m.peerAt) < tickerPeerWindow) {
		items = append(items, tickerItem{kind: tickerPeer, text: strings.TrimPrefix(m.peerActivity, "⇄ ")})
	}
	steers := m.watchedSteers
	if len(steers) > tickerMaxSteers {
		steers = steers[len(steers)-tickerMaxSteers:]
	}
	for _, s := range steers {
		text := fmt.Sprintf("→ %s: %s · %s", s.Target, s.Body, s.State)
		if s.Level != "" && s.Level != "note" {
			text = "[" + s.Level + "] " + text
		}
		items = append(items, tickerItem{kind: tickerSteer, text: text})
	}
	if m.thinkTail != "" {
		// Reasoning summaries arrive as Markdown; the ticker is plain text.
		items = append(items, tickerItem{kind: tickerThinking, text: strings.ReplaceAll(m.thinkTail, "**", "")})
	}
	return items
}

// ensureTicker schedules the next rotation when there is something to rotate
// and no tick is pending. One item, or none, never ticks.
func (m *TUI) ensureTicker() tea.Cmd {
	if m.tickerPending || len(m.tickerItems(time.Now())) < 2 {
		return nil
	}
	m.tickerPending = true
	return tickerTick()
}

// advanceTicker moves to the next item and keeps ticking only while more
// than one item remains.
func (m *TUI) advanceTicker() tea.Cmd {
	m.tickerPending = false
	n := len(m.tickerItems(time.Now()))
	if n < 2 {
		m.tickerIdx = 0
		return nil
	}
	m.tickerIdx = (m.tickerIdx + 1) % n
	m.tickerPending = true
	return tickerTick()
}

// tickerLine renders the current item on one row no wider than width, or ""
// when there is nothing to show.
func (m *TUI) tickerLine(width int) string {
	items := m.tickerItems(time.Now())
	if len(items) == 0 || width <= 0 {
		return ""
	}
	it := items[m.tickerIdx%len(items)]
	var line string
	switch it.kind {
	case tickerContext:
		line = m.contextBar(it.pct, width)
	case tickerPeer:
		line = m.tickerLabeled("peers", familyStyle("hev_peers"), it.text, width, false)
	case tickerSteer:
		line = m.tickerLabeled("steer", familyStyle("hev_steer"), it.text, width, false)
	case tickerThinking:
		line = m.tickerLabeled("thinking", thinkLabelStyle, it.text, width, true)
	}
	return " " + ansi.Truncate(line, width, "…")
}

var thinkLabelStyle = lipgloss.NewStyle().Bold(true).Foreground(hlLavender)

// tickerLabeled renders "label text" on one row. Live thinking keeps its
// newest words, so it is cut from the left.
func (m *TUI) tickerLabeled(label string, style lipgloss.Style, text string, width int, keepTail bool) string {
	text = oneLine(text)
	avail := width - ansi.StringWidth(label) - 1
	shimmer := m.peerBusy && label == "peers"
	if shimmer {
		avail -= 2 // spinner and its space
	}
	if avail < 1 {
		return ansi.Truncate(label, width, "…")
	}
	if keepTail {
		text = truncateLeft(text, avail)
	} else {
		text = ansi.Truncate(text, avail, "…")
	}
	if !m.opts.Color {
		if shimmer {
			return label + " " + renderShimmer(text, m.frame, false)
		}
		return label + " " + text
	}
	if shimmer {
		return style.Render(label) + " " + renderShimmer(text, m.frame, true)
	}
	return style.Render(label) + " " + sysStyle.Render(text)
}

// truncateLeft keeps the last width cells of s, marking the cut with "…".
func truncateLeft(s string, width int) string {
	if ansi.StringWidth(s) <= width {
		return s
	}
	if width <= 1 {
		return "…"
	}
	runes := []rune(s)
	w := 0
	i := len(runes)
	for i > 0 {
		rw := ansi.StringWidth(string(runes[i-1]))
		if w+rw > width-1 {
			break
		}
		w += rw
		i--
	}
	return "…" + string(runes[i:])
}

// contextColor moves mint → amber → rose as the window fills.
func contextColor(pct float64) lipgloss.Color {
	switch {
	case pct >= 85:
		return hlRose
	case pct >= 60:
		return hlAmber
	default:
		return hlMint
	}
}

// contextBar draws filled/empty cells and "NN% context", shrinking the bar
// to fit narrow rows.
func (m *TUI) contextBar(pct float64, width int) string {
	label := contextLabel(pct)
	cells := min(tickerBarCells, width-ansi.StringWidth(label)-1)
	if cells < 3 {
		return label
	}
	filled := int(pct/100*float64(cells) + 0.5)
	filled = max(0, min(cells, filled))
	if pct > 0 && pct < 100 && filled == cells {
		filled = cells - 1 // only a full window fills the bar
	}
	on, off := strings.Repeat("█", filled), strings.Repeat("░", cells-filled)
	if !m.opts.Color {
		return on + off + " " + label
	}
	c := contextColor(pct)
	return lipgloss.NewStyle().Foreground(c).Render(on) +
		lipgloss.NewStyle().Foreground(brandRule).Render(off) + " " +
		lipgloss.NewStyle().Foreground(c).Render(label)
}

// notePeer shows a peer exchange (or failure) on the ticker.
func (m *TUI) notePeer(text string) {
	m.peerActivity = text
	m.peerAt = time.Now()
}

// --- thinking ---

// liveThinking is the current request's reasoning entry while it streams.
func (m *TUI) liveThinking() *entry {
	for i := len(m.entries) - 1; i >= max(0, min(m.stepStart, len(m.entries))); i-- {
		if e := &m.entries[i]; e.kind == entryThinking && e.running {
			return e
		}
	}
	return nil
}

func (m *TUI) addReasoning(text string) {
	e := m.liveThinking()
	if e == nil {
		m.entries = append(m.entries, entry{kind: entryThinking, running: true, started: time.Now()})
		e = &m.entries[len(m.entries)-1]
	}
	if room := maxReasoningBytes - len(e.text); room > 0 {
		e.text += clipBytes(text, room)
	}
	m.thinkTail = tailBytes(m.thinkTail+text, thinkTailBytes)
}

// doneReasoning closes the live reasoning entry. A model that shares no
// reasoning text still gets a "Thought for Ns" line, placed before the
// request's answer text.
func (m *TUI) doneReasoning(elapsed time.Duration) {
	m.thinkTail = ""
	if e := m.liveThinking(); e != nil {
		e.running = false
		e.elapsed = elapsed
		return
	}
	at := max(0, min(m.stepStart, len(m.entries)))
	m.entries = append(m.entries[:at], append([]entry{{kind: entryThinking, elapsed: elapsed}}, m.entries[at:]...)...)
}

// endThinking closes reasoning cut short by an interrupt or a turn's end.
func (m *TUI) endThinking() {
	m.thinkTail = ""
	for i := range m.entries {
		if e := &m.entries[i]; e.kind == entryThinking && e.running {
			e.running = false
			e.elapsed = time.Since(e.started)
		}
	}
}

// formatThought renders a reasoning duration: 13.4s, or 2m 05s past a minute.
func formatThought(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	d = d.Round(time.Second)
	return fmt.Sprintf("%dm %02ds", int(d/time.Minute), int(d%time.Minute/time.Second))
}

// reasoningSummary is the first line of the reasoning without Markdown
// emphasis, and whether more text follows it.
func reasoningSummary(text string) (string, bool) {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for i, l := range lines {
		l = strings.TrimSpace(strings.Trim(strings.TrimSpace(l), "*#_`"))
		if l != "" {
			return oneLine(l), strings.TrimSpace(strings.Join(lines[i+1:], "\n")) != ""
		}
	}
	return "", false
}

// renderThinking draws "○ Thought for 13.4s (summary…)", plus the full
// reasoning under it when expanded. Live reasoning shows on the ticker
// instead, so it renders nothing here.
func (m *TUI) renderThinking(e *entry, width int) string {
	if e.running {
		return ""
	}
	dot, head := "○", "Thought for "+formatThought(e.elapsed)
	header := dot + " " + head
	if m.opts.Color {
		header = dimStyle.Render(dot) + " " + sysStyle.Render(head)
	}
	if summary, more := reasoningSummary(e.text); summary != "" {
		if avail := width - lipgloss.Width(header) - 3; avail >= 4 {
			if more && ansi.StringWidth(summary) < avail {
				summary += "…"
			}
			header += dimStyle.Render(" (" + ansi.Truncate(summary, avail, "…") + ")")
		}
	}
	header = ansi.Truncate(header, width, "…")
	body := strings.TrimSpace(e.text)
	if !m.expandCards || body == "" {
		return header
	}
	bar := "  │ "
	if m.opts.Color {
		bar = dimStyle.Render(bar)
	}
	var b strings.Builder
	b.WriteString(header)
	for _, l := range strings.Split(wrapBlock(body, max(1, width-4)), "\n") {
		b.WriteString("\n" + bar + dimStyle.Render(l))
	}
	return b.String()
}

// oneLine collapses whitespace, newlines included, so text fits one row.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// clipBytes cuts s to at most n bytes on a rune boundary.
func clipBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// tailBytes keeps the last n bytes of s, starting on a rune boundary.
func tailBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}

// --- tool families ---

// toolFamily groups tools that share a colour: steer with dispatch, peers
// with status, traces with board, and everything else (bash, files, web).
type toolFamily int

const (
	familyDefault toolFamily = iota
	familyDispatch
	familyPeers
	familyKnowledge
)

// toolFamilies maps a tool's bare name (hev_steer, hev steer, steer) to its
// family. Names not listed are familyDefault.
var toolFamilies = map[string]toolFamily{
	"dispatch":    familyDispatch,
	"d":           familyDispatch,
	"steer":       familyDispatch,
	"orchestrate": familyDispatch,
	"peers":       familyPeers,
	"status":      familyPeers,
	"s":           familyPeers,
	"cluster":     familyPeers,
	"nodes":       familyPeers,
	"traces":      familyKnowledge,
	"board":       familyKnowledge,
	"docs":        familyKnowledge,
}

var familyColors = map[toolFamily]lipgloss.Color{
	familyDefault:   hlCyan,
	familyDispatch:  hlMauve,
	familyPeers:     hlTeal,
	familyKnowledge: hlBlue,
}

// familyOf names the family of a tool: "hev_dispatch", "hev dispatch send",
// "dispatch" and "bash" all resolve.
func familyOf(tool string) toolFamily {
	name := strings.TrimSpace(tool)
	if rest, ok := strings.CutPrefix(name, "hev_"); ok {
		name = rest
	} else if rest, ok := strings.CutPrefix(name, "hev "); ok {
		name = strings.TrimSpace(rest)
	}
	if f := strings.Fields(name); len(f) > 0 {
		name = f[0]
	}
	return toolFamilies[name]
}

func familyStyle(tool string) lipgloss.Style {
	return lipgloss.NewStyle().Bold(true).Foreground(familyColors[familyOf(tool)])
}
