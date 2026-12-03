package foh

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
)

// TUIOptions configures the meta-harness TUI.
type TUIOptions struct {
	Agent       *Agent
	HevCommands []HevSlashCommand
	Composer    PromptComposer
	Version     string
	Cwd         string
	Workspace   string
	Color       bool
}

type entryKind int

const (
	entryUser entryKind = iota
	entryAssistant
	entryTool
	entryCard
	entrySystem
	entryError
)

type entry struct {
	kind    entryKind
	text    string
	detail  string
	card    *Card
	callID  string
	running bool

	cacheText   string
	cacheWidth  int
	cacheColor  bool
	cacheRender string
	cacheAt     time.Time
}

type escAbsorbMode int

const (
	escNone escAbsorbMode = iota
	escOSC
	escCSI
)

// TUI is the Bubble Tea model for hev kit.
type TUI struct {
	opts   TUIOptions
	width  int
	height int
	input  textarea.Model

	entries       []entry
	busy          bool
	interrupted   bool
	paletteHidden bool
	labelSession  string
	thinkVerb     string
	frame         int
	scroll        int
	cmdCursor     int
	cmdStart      int
	hevRunning    int
	hevContext    []Message
	cancel        context.CancelFunc
	events        chan Event
	expandCards   bool

	splashCache string
	splashWidth int
	splashColor bool
	splashModel string

	escMode  escAbsorbMode
	escUntil time.Time

	chrome        ChromeSnapshot
	watched       []watchedRun
	watchedSteers []watchedSteer
	peerActivity  string
	peerBusy      bool
	peerLog       []peerExchange
	pendingAuto   []string
	pastedTexts   map[string]string
	pendingImages []ImageAttachment
	clipReading   bool
	callArgs      map[string]struct{ tool, action, args string }
	usage         Usage
	resumer       *resumePicker
	peers         *peersOverlay
	steerer       *steerOverlay
	quitting      bool
	nativePeer    *nativePeers
}

type resumePicker struct {
	query    string
	cursor   int
	loading  bool
	all      []ResumeSession
	filtered []ResumeSession
	note     string
}

type resumeListMsg struct {
	sessions []ResumeSession
}

type resumeLoadedMsg struct {
	session ResumeSession
	msgs    []Message
	err     error
}

type agentEventMsg struct{ ev Event }
type agentEventsMsg struct {
	evs  []Event
	done bool
}
type agentDoneMsg struct{ err error }
type shimmerTickMsg struct{}

// NewTUI builds the TUI model.
func NewTUI(opts TUIOptions) *TUI {
	in := textarea.New()
	in.Placeholder = "Ask hev kit…  (Shift+Enter newline · /help)"
	in.SetPromptFunc(2, func(lineIdx int) string {
		if lineIdx == 0 {
			return "› "
		}
		return "  "
	})
	in.ShowLineNumbers = false
	in.CharLimit = 32 << 10
	in.SetHeight(1)
	in.SetWidth(96)
	// Keep the input clean and unboxed; horizontal rules frame it in View().
	in.FocusedStyle.CursorLine = lipgloss.NewStyle()
	in.BlurredStyle.CursorLine = lipgloss.NewStyle()
	in.FocusedStyle.Prompt = lipgloss.NewStyle().Bold(true).Foreground(accent)
	in.BlurredStyle.Prompt = dimStyle
	if opts.Color {
		in.Cursor.Style = lipgloss.NewStyle().Foreground(accent)
	}
	in.KeyMap.InsertNewline.SetEnabled(false)
	in.Focus()
	return &TUI{
		opts:     opts,
		input:    in,
		width:    100,
		height:   40,
		callArgs: map[string]struct{ tool, action, args string }{},
	}
}

// Init loads cluster chrome in the background.
func (m *TUI) Init() tea.Cmd {
	return tea.Batch(textarea.Blink, m.fetchChrome(), m.scheduleChrome(), m.pollPeers())
}

func (m *TUI) fetchChrome() tea.Cmd {
	return func() tea.Msg { return chromeMsg{snap: loadChrome()} }
}

func (m *TUI) scheduleChrome() tea.Cmd {
	return tea.Tick(chromeTick(), func(time.Time) tea.Msg { return chromeTickMsg{} })
}

func wrappedVisualLines(line string, width int) int {
	if width <= 0 || line == "" {
		return 1
	}
	wrapped := ansi.Wordwrap(line, width, "")
	hard := ansi.Hardwrap(wrapped, width, true)
	n := strings.Count(hard, "\n") + 1
	if n < 1 {
		return 1
	}
	return n
}

func (m *TUI) syncInputHeight() {
	lines := strings.Split(m.input.Value(), "\n")
	w := max(10, m.input.Width())
	visual := 0
	for _, l := range lines {
		visual += wrappedVisualLines(l, w)
	}
	if li := m.input.LineInfo(); li.Height > visual {
		visual = li.Height
	}
	h := max(1, min(8, visual))
	m.input.SetHeight(h)
}

func shimmerTick() tea.Cmd {
	return tea.Tick(80*time.Millisecond, func(time.Time) tea.Msg { return shimmerTickMsg{} })
}

const maxEventBatch = 64

func waitEvent(ch <-chan Event) tea.Cmd {
	return func() tea.Msg {
		ev, ok := <-ch
		if !ok {
			return agentDoneMsg{}
		}
		evs := []Event{ev}
		done := false
		for i := 1; i < maxEventBatch; i++ {
			select {
			case next, ok := <-ch:
				if !ok {
					done = true
					return agentEventsMsg{evs: evs, done: done}
				}
				if next.Kind == EventText && evs[len(evs)-1].Kind == EventText {
					evs[len(evs)-1].Text += next.Text
					continue
				}
				evs = append(evs, next)
			default:
				return agentEventsMsg{evs: evs}
			}
		}
		return agentEventsMsg{evs: evs, done: done}
	}
}

// Update handles keys, agent events and overlays.
func (m *TUI) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case nativePeerTick:
		return m, m.receivePeers(msg)
	case clipboardImageMsg:
		m.clipReading = false
		if msg.err != nil {
			m.entries = append(m.entries, entry{kind: entryError, text: msg.err.Error()})
		} else {
			m.addPendingImage(msg.att)
		}
		return m, nil
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.input.SetWidth(max(10, msg.Width-2))
		m.syncInputHeight()
		return m, nil
	case chromeMsg:
		m.chrome = msg.snap
		return m, nil
	case chromeTickMsg:
		return m, tea.Batch(m.fetchChrome(), m.scheduleChrome())
	case watchTickMsg:
		if len(m.watched) == 0 {
			return m, nil
		}
		return m, m.pollWatched()
	case watchPollMsg:
		var cmds []tea.Cmd
		if len(msg.results) > 0 {
			doneSet := map[string]bool{}
			for _, wr := range msg.results {
				doneSet[wr.Run.Label()] = true
				summary := fmt.Sprintf("%s · %s", wr.Run.Label(), wr.State)
				if wr.PR != "" {
					summary += " · " + wr.PR
				}
				m.entries = append(m.entries, entry{
					kind: entryCard,
					card: &Card{Tool: "hev_dispatch", Action: "done", Summary: summary, Body: wr.Report, OK: wr.State == "done"},
				})
				m.pendingAuto = append(m.pendingAuto, formatWatchPrompt(wr))
			}
			kept := m.watched[:0]
			for _, w := range m.watched {
				if !doneSet[w.Label()] {
					kept = append(kept, w)
				}
			}
			m.watched = kept
			if !m.busy && len(m.pendingAuto) > 0 {
				next := m.pendingAuto[0]
				m.pendingAuto = m.pendingAuto[1:]
				cmds = append(cmds, m.startAutoTurn(next))
			}
		}
		if len(m.watched) > 0 {
			cmds = append(cmds, m.scheduleWatch())
		}
		return m, tea.Batch(cmds...)
	case resumeListMsg:
		if m.resumer != nil {
			m.resumer.loading = false
			m.resumer.all = msg.sessions
			m.refilterResume()
		}
		return m, nil
	case peersListMsg:
		if m.peers != nil {
			m.peers.loading = false
			if msg.err != nil {
				m.peers.note = msg.err.Error()
			} else {
				m.peers.all = msg.rows
				m.peers.note = ""
				m.refilterPeers()
			}
		}
		return m, nil
	case peerSendMsg:
		if msg.err != nil {
			m.peerActivity = fmt.Sprintf("⇄ ✗ %s: %s", msg.target, truncateLine(msg.err.Error(), 48))
		} else {
			m.recordPeer("→", msg.target, msg.body)
		}
		return m, nil
	case peerBgDoneMsg:
		m.peerBusy = false
		if msg.err != nil {
			m.peerActivity = fmt.Sprintf("⇄ ✗ %s: %s", msg.sender, truncateLine(msg.err.Error(), 48))
		} else if msg.replyTo != "" {
			m.recordPeer("→", msg.replyTo, msg.replyBody)
		}
		return m, m.deliverPeerBackground()
	case steerListMsg:
		if m.steerer != nil {
			m.steerer.loading = false
			if msg.err != nil {
				m.steerer.note = msg.err.Error()
			} else {
				m.steerer.all = msg.rows
				m.steerer.note = ""
				m.refilterSteer()
			}
		}
		return m, nil
	case steerSendMsg:
		if msg.err != nil {
			m.peerActivity = fmt.Sprintf("↪ ✗ steer %s: %s", msg.target, truncateLine(msg.err.Error(), 60))
			m.entries = append(m.entries, entry{kind: entryError, text: fmt.Sprintf("steer %s failed: %s", msg.target, msg.err.Error())})
			return m, nil
		}
		tag := "→"
		if msg.level != "" && msg.level != "note" {
			tag = "[" + msg.level + "] →"
		}
		suffix := "queued"
		if msg.id != "" {
			suffix = "queued (" + msg.id + ")"
		}
		m.recordPeer(tag, msg.target, msg.body+" · "+suffix)
		if msg.id != "" {
			return m, m.trackSteer(watchedSteer{Target: msg.target, ID: msg.id, Level: msg.level, Body: msg.body, State: "queued"})
		}
		return m, nil
	case steerPollTickMsg:
		if len(m.watchedSteers) == 0 {
			return m, nil
		}
		return m, m.pollWatchedSteers()
	case steerPollMsg:
		kept := m.watchedSteers[:0]
		for _, ws := range m.watchedSteers {
			st := msg.updates[ws.ID]
			if st == "acked" {
				m.recordPeer("✓ acked", ws.Target, ws.Body+" ("+ws.ID+")")
				continue
			}
			if st != "" && st != ws.State {
				ws.State = st
				m.recordPeer("↪ "+st, ws.Target, ws.Body+" ("+ws.ID+")")
			}
			kept = append(kept, ws)
		}
		m.watchedSteers = kept
		if len(m.watchedSteers) > 0 {
			return m, m.scheduleSteerPoll()
		}
		return m, nil
	case hevSlashDoneMsg:
		if msg.background {
			m.hevRunning--
		}
		m.finishHevSlash(msg)
		return m, nil
	case hevSlashTickMsg:
		if m.hevRunning == 0 {
			return m, nil
		}
		m.frame++
		return m, hevSlashTick()
	case cardSummaryMsg:
		for i := len(m.entries) - 1; i >= 0; i-- {
			if m.entries[i].callID == msg.callID && m.entries[i].kind == entryCard && m.entries[i].card != nil {
				m.entries[i].card.Summary = msg.summary
				break
			}
		}
		return m, nil
	case resumeLoadedMsg:
		if msg.err != nil {
			m.entries = append(m.entries, entry{kind: entryError, text: "resume failed: " + msg.err.Error()})
			return m, nil
		}
		m.opts.Agent.LoadHistory(msg.msgs)
		m.entries = nil
		m.scroll = 0
		m.system(fmt.Sprintf("↺ resumed [%s] %s · %d messages (%s)", msg.session.Harness, truncateLine(msg.session.ID, 16), len(msg.msgs), msg.session.ShortDir()))
		start := 0
		if len(msg.msgs) > 20 {
			start = len(msg.msgs) - 20
			m.system(fmt.Sprintf("… showing last 20 of %d messages (full history loaded into context)", len(msg.msgs)))
		}
		for _, msgItem := range msg.msgs[start:] {
			if msgItem.Role == "user" {
				m.entries = append(m.entries, entry{kind: entryUser, text: msgItem.Content})
			} else {
				m.entries = append(m.entries, entry{kind: entryAssistant, text: msgItem.Content})
			}
		}
		return m, nil
	case shimmerTickMsg:
		if !m.busy && !m.peerBusy {
			return m, nil
		}
		m.frame++
		// Rotate the alpine verb every ~10s (125 ticks @ 80ms) on long turns.
		if m.busy && m.frame%125 == 0 {
			m.thinkVerb = pickAlpineVerb()
		}
		return m, shimmerTick()
	case labelDoneMsg:
		m.system(string(msg))
		return m, nil
	case agentEventMsg:
		var cmds []tea.Cmd
		if wcmd := m.applyEvent(msg.ev); wcmd != nil {
			cmds = append(cmds, wcmd)
		}
		cmds = append(cmds, waitEvent(m.events))
		return m, tea.Batch(cmds...)
	case agentEventsMsg:
		var cmds []tea.Cmd
		for _, ev := range msg.evs {
			if wcmd := m.applyEvent(ev); wcmd != nil {
				cmds = append(cmds, wcmd)
			}
		}
		if msg.done {
			doneCmd := m.finishAgentTurn()
			if doneCmd != nil {
				cmds = append(cmds, doneCmd)
			}
		} else if m.events != nil {
			cmds = append(cmds, waitEvent(m.events))
		}
		return m, tea.Batch(cmds...)
	case agentDoneMsg:
		return m, m.finishAgentTurn()
	case tea.MouseMsg:
		switch msg.Button {
		case tea.MouseButtonWheelUp:
			m.scroll += 3
		case tea.MouseButtonWheelDown:
			m.scroll = max(0, m.scroll-3)
		}
		return m, nil
	case tea.KeyMsg:
		if msg.Type == tea.KeyEsc && m.busy {
			return m.updateKeys(msg)
		}
		if m.resumer != nil {
			return m.updateResumePicker(msg)
		}
		if m.peers != nil {
			return m.updatePeersOverlay(msg)
		}
		if m.steerer != nil {
			return m.updateSteerOverlay(msg)
		}
		return m.updateKeys(msg)
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return m, cmd
}

func (m *TUI) finishAgentTurn() tea.Cmd {
	m.setBusy(false)
	m.interrupted = false
	clear(m.callArgs)
	m.events = nil
	m.opts.Agent.append(m.hevContext...)
	m.hevContext = nil
	if m.cancel != nil {
		m.cancel()
		m.cancel = nil
	}
	if cmd := m.finishPeerSteer(); cmd != nil {
		return cmd
	}
	if len(m.pendingAuto) > 0 {
		next := m.pendingAuto[0]
		m.pendingAuto = m.pendingAuto[1:]
		return m.startAutoTurn(next)
	}
	return nil
}

var (
	// Terminal response/escape fragments that Bubble Tea v1 can split out of
	// SGR mouse tracking, OSC color queries, CSI device attributes, CPR, or
	// focus reports and deliver as plain KeyRunes.
	sgrMouseNoiseRe = regexp.MustCompile(`^(?:\[?<)?\d+;\d+;\d+[Mm](?:\[?<\d+;\d+;\d+[Mm])*$`)
	oscRGBNoiseRe   = regexp.MustCompile(`rgb:[0-9a-fA-F]{2,4}/[0-9a-fA-F]{2,4}/[0-9a-fA-F]{2,4}`)
	csiNoiseRe      = regexp.MustCompile(`^(?:\[\?[0-9;]+[a-zA-Z]|\[[0-9;]+[RuMm]|\[[IO])$`)
)

const escAbsorbWindow = 100 * time.Millisecond

// absorbTerminalNoise drops leaked terminal escape/report sequences (OSC color
// reports, split SGR mouse wheel events, CSI DA/CPR/focus reports, and stray
// unbound Alt+key introducers) before they can be inserted into the textarea.
func (m *TUI) absorbTerminalNoise(msg tea.KeyMsg, now time.Time) bool {
	if msg.Paste {
		m.escMode = escNone
		return false
	}
	// Handle active split-escape absorption (ESC ] ... or ESC [ ...).
	if m.escMode != escNone {
		if now.After(m.escUntil) {
			m.escMode = escNone
		} else {
			switch m.escMode {
			case escOSC:
				if msg.Type == tea.KeyCtrlG || msg.Type == tea.KeyEsc {
					m.escMode = escNone
					return true
				}
				if msg.Alt && msg.Type == tea.KeyRunes && len(msg.Runes) == 1 && msg.Runes[0] == '\\' {
					m.escMode = escNone
					return true
				}
				if msg.Type == tea.KeyRunes && isOSCBody(msg.Runes) {
					m.escUntil = now.Add(escAbsorbWindow)
					return true
				}
				m.escMode = escNone
			case escCSI:
				if msg.Type == tea.KeyEsc {
					m.escMode = escNone
					return true
				}
				if msg.Type == tea.KeyRunes && len(msg.Runes) > 0 {
					allParam := true
					finalFound := false
					for i, r := range msg.Runes {
						if isCSIParam(r) {
							continue
						}
						if i == len(msg.Runes)-1 && r >= '@' && r <= '~' {
							finalFound = true
							allParam = false
							continue
						}
						allParam = false
						finalFound = false
						break
					}
					if allParam {
						m.escUntil = now.Add(escAbsorbWindow)
						return true
					}
					if finalFound {
						m.escMode = escNone
						return true
					}
				}
				m.escMode = escNone
			}
		}
	}
	if msg.Alt && msg.Type == tea.KeyRunes {
		if len(msg.Runes) == 1 {
			switch msg.Runes[0] {
			case ']':
				m.escMode = escOSC
				m.escUntil = now.Add(escAbsorbWindow)
				return true
			case '[':
				m.escMode = escCSI
				m.escUntil = now.Add(escAbsorbWindow)
				return true
			case 'b', 'f', 'd', 'c', 'l', 'u', '<', '>':
				// Known bubbles/textarea Alt editing bindings.
				return false
			default:
				// Stray unbound Alt+<rune> (e.g. ESC \ or ESC O): textarea's
				// default branch would otherwise insert the raw rune.
				return true
			}
		}
		return true
	}
	if msg.Type == tea.KeyRunes && len(msg.Runes) >= 2 {
		s := string(msg.Runes)
		if sgrMouseNoiseRe.MatchString(s) || oscRGBNoiseRe.MatchString(s) || csiNoiseRe.MatchString(s) {
			return true
		}
	}
	return false
}

func isOSCBody(rs []rune) bool {
	if len(rs) == 0 {
		return false
	}
	for _, r := range rs {
		if r < 0x21 || r > 0x7e {
			return false
		}
	}
	return true
}

func isCSIParam(r rune) bool {
	return (r >= '0' && r <= '9') || r == ';' || r == ':' || r == '?' || r == '<' || r == '>' || r == '=' || r == '!' || r == '"'
}

func (m *TUI) updateKeys(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	if msg.Paste {
		if handled := m.handlePaste(string(msg.Runes)); handled {
			return m, nil
		}
	}
	switch {
	case msg.Type == tea.KeyCtrlV:
		return m, m.readClipboardImage()
	case msg.Type == tea.KeyEsc:
		if m.absorbTerminalNoise(msg, time.Now()) {
			return m, nil
		}
		// Idle with attachments pending: Esc removes them.
		if !m.busy && len(m.pendingImages) > 0 {
			m.system(fmt.Sprintf("removed %d attached image(s)", len(m.pendingImages)))
			m.pendingImages = nil
			return m, nil
		}
		m.paletteHidden = true
		m.cmdCursor, m.cmdStart = 0, 0
		if m.busy && m.cancel != nil && !m.interrupted {
			m.interrupted = true
			m.resumer, m.peers, m.steerer = nil, nil, nil
			m.cancel()
			for i := range m.entries {
				e := &m.entries[i]
				if e.running && e.callID != "" {
					e.running = false
					e.detail = "interrupted"
					if e.card != nil {
						e.card.Summary = "interrupted"
					}
				}
			}
			m.scroll = 0
			m.system("turn interrupted")
		}
		return m, nil
	case msg.Type == tea.KeyCtrlC:
		if m.busy && m.cancel != nil {
			m.cancel()
			m.system("turn cancelled")
			return m, nil
		}
		m.quitting = true
		return m, tea.Quit
	case msg.Type == tea.KeyCtrlO:
		m.expandCards = !m.expandCards
		return m, nil
	case msg.Type == tea.KeyPgUp:
		m.scroll += max(3, m.height/2)
		return m, nil
	case msg.Type == tea.KeyPgDown:
		m.scroll = max(0, m.scroll-max(3, m.height/2))
		return m, nil
	case msg.Type == tea.KeyEnd && m.scroll > 0:
		m.scroll = 0
		return m, nil
	case msg.Type == tea.KeyUp && len(m.matchingCommands()) > 0:
		matches := m.matchingCommands()
		m.moveCommandCursor(-1, len(matches))
		return m, nil
	case msg.Type == tea.KeyDown && len(m.matchingCommands()) > 0:
		matches := m.matchingCommands()
		m.moveCommandCursor(1, len(matches))
		return m, nil
	case msg.Type == tea.KeyTab && len(m.matchingCommands()) > 0:
		matches := m.matchingCommands()
		sel := matches[min(m.cmdCursor, len(matches)-1)]
		fill := sel.Name
		if sel.TakesArg {
			fill += " "
		}
		m.input.SetValue(fill)
		m.input.CursorEnd()
		m.cmdCursor, m.cmdStart = 0, 0
		m.syncInputHeight()
		return m, nil
	case msg.String() == "shift+enter" || msg.String() == "alt+enter" || (msg.Alt && msg.Type == tea.KeyEnter) || msg.Type == tea.KeyCtrlJ:
		m.input.InsertString("\n")
		m.syncInputHeight()
		return m, nil
	case msg.Type == tea.KeyEnter: // also Ctrl+M: terminals send the same byte
		display := strings.TrimLeftFunc(m.input.Value(), unicode.IsSpace)
		images := m.pendingImages
		if display == "" && len(images) == 0 {
			return m, nil
		}
		// Resolve slash-command prefix (e.g. "/dis" -> "/dispatch") when selecting from typeahead.
		if matches := m.matchingCommands(); len(matches) > 0 {
			sel := matches[min(m.cmdCursor, len(matches)-1)]
			display = sel.Name
		}
		text := expandPastedTokens(display, m.pastedTexts)
		// Refusals keep the draft and its attachments so the user can fix them.
		if !m.acceptText(text) {
			return m, nil
		}
		isCommand := strings.HasPrefix(text, "/") || strings.HasPrefix(text, ":")
		if len(images) > 0 && !isCommand {
			if m.busy {
				m.system("images cannot be sent as a steer; wait for the turn to finish")
				return m, nil
			}
			if err := m.opts.Agent.CheckInput(strings.TrimSpace(text), images); err != nil {
				m.entries = append(m.entries, entry{kind: entryError, text: err.Error()})
				return m, nil
			}
		}
		m.input.Reset()
		m.pastedTexts = nil
		m.paletteHidden = false
		m.cmdCursor, m.cmdStart = 0, 0
		m.scroll = 0
		m.syncInputHeight()
		if isCommand {
			// Commands such as /model run with attachments still pending.
			return m, m.command(text)
		}
		m.pendingImages = nil
		text = strings.TrimSpace(text)
		if len(images) > 0 {
			return m, m.startImageTurn(strings.TrimSpace(display), text, images)
		}
		// Incoming peer messages pasted by `peers send`: always show in the
		// lower status bar; background (agent-only) by default, or interrupt
		// the main user thread when tagged [interrupt] / [urgent].
		if sender, body, interrupt, ok := parsePeerMessage(text); ok {
			m.recordPeer("←", sender, body)
			if interrupt {
				m.system(fmt.Sprintf("⇄ [interrupt] from %s: %s", sender, body))
				if m.busy {
					m.pendingAuto = append(m.pendingAuto, text)
					return m, nil
				}
				return m, m.startAutoTurn(text)
			}
			return m, m.startBackgroundPeerTurn(sender, text)
		}
		if m.interrupted {
			m.input.SetValue(text)
			m.input.CursorEnd()
			m.syncInputHeight()
			return m, nil
		}
		if m.busy {
			if m.opts.Agent.Steer(text) {
				m.entries = append(m.entries, entry{kind: entrySystem, text: "↪ steer queued: lands at the next tool boundary", detail: text})
			} else {
				m.system("steer queue full; wait for the turn to finish")
			}
			return m, nil
		}
		return m, m.startTurn(text)
	}
	if m.absorbTerminalNoise(msg, time.Now()) {
		return m, nil
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	m.paletteHidden = false
	m.cmdCursor, m.cmdStart = 0, 0
	m.syncInputHeight()
	return m, cmd
}

// handlePaste attaches a pasted image file path, collapses a long paste into
// a placeholder, and refuses image bytes. It reports whether it consumed msg.
func (m *TUI) handlePaste(raw string) bool {
	if att, ok, err := loadImageFile(raw); ok {
		if err != nil {
			m.entries = append(m.entries, entry{kind: entryError, text: err.Error()})
		} else {
			m.addPendingImage(att)
		}
		return true
	}
	if !m.acceptText(raw) {
		return true
	}
	if !shouldCollapsePaste(raw) || len(m.pastedTexts) >= maxPendingPastes {
		return false
	}
	norm := normalizePasteText(raw)
	if m.pastedTexts == nil {
		m.pastedTexts = map[string]string{}
	}
	token := makePastePlaceholder(norm, m.pastedTexts)
	m.pastedTexts[token] = norm
	m.input.InsertString(token)
	m.cmdCursor, m.cmdStart = 0, 0
	m.syncInputHeight()
	return true
}

type clipboardImageMsg struct {
	att ImageAttachment
	err error
}

// readClipboardImage reads the clipboard off the UI goroutine.
func (m *TUI) readClipboardImage() tea.Cmd {
	if m.clipReading {
		return nil
	}
	if len(m.pendingImages) >= maxPendingImages {
		m.entries = append(m.entries, entry{kind: entryError, text: fmt.Sprintf("at most %d images may be attached to one message", maxPendingImages)})
		return nil
	}
	m.clipReading = true
	read := clipboardImageReader
	return func() tea.Msg {
		att, err := read(context.Background())
		return clipboardImageMsg{att: att, err: err}
	}
}

func (m *TUI) addPendingImage(att ImageAttachment) {
	if len(m.pendingImages) >= maxPendingImages {
		m.entries = append(m.entries, entry{kind: entryError, text: fmt.Sprintf("at most %d images may be attached to one message", maxPendingImages)})
		return
	}
	m.pendingImages = append(m.pendingImages, att)
}

func (m *TUI) acceptText(text string) bool {
	if err := validateTextInput(text); err != nil {
		m.entries = append(m.entries, entry{kind: entryError, text: err.Error()})
		return false
	}
	return true
}

func (m *TUI) system(text string) {
	m.entries = append(m.entries, entry{kind: entrySystem, text: text})
}

// parsePeerMessage detects `[peer message from SENDER ...]\nBODY` pasted by
// `peers send` and extracts the sender, first body line, and whether it is
// tagged to interrupt the user's main thread ([interrupt] or [urgent]).
func parsePeerMessage(text string) (sender, body string, interrupt, ok bool) {
	if !strings.HasPrefix(text, "[peer message from ") {
		return "", "", false, false
	}
	head, rest, found := strings.Cut(text, "\n")
	inner := strings.TrimPrefix(head, "[peer message from ")
	if idx := strings.IndexAny(inner, " (]"); idx > 0 {
		sender = inner[:idx]
	} else {
		sender = strings.TrimRight(inner, "]")
	}
	lowRest := strings.ToLower(strings.TrimSpace(rest))
	if strings.HasPrefix(lowRest, "[interrupt]") || strings.HasPrefix(lowRest, "[urgent]") {
		interrupt = true
	}
	if found {
		body = firstLine(rest, 80)
	}
	if body == "" {
		body = "message"
	}
	return sender, body, interrupt, sender != ""
}

type slashCmd struct {
	Name     string
	Summary  string
	TakesArg bool
	Group    string
}

var slashCommands = []slashCmd{
	{Name: "/bad", Summary: "label the turn bad with a reason", TakesArg: true},
	{Name: "/good", Summary: "label the turn gold with an optional note", TakesArg: true},
	{Name: "/pin", Summary: "pin an evaluation rule for the turn", TakesArg: true},
	{Name: "/baddog", Summary: "alias for /bad", TakesArg: true},
	{Name: "/gooddog", Summary: "alias for /good", TakesArg: true},
	{Name: "/dispatch", Summary: "plan & send a dispatch order (watched automatically)", TakesArg: true},
	{Name: "/steer", Summary: "steer a BOH run or orchestrator (--urgent|--halt|--redirect)", TakesArg: true},
	{Name: "/peers", Summary: "list live peers, view exchanges, or /peers TARGET MSG", TakesArg: true},
	{Name: "/resume", Summary: "resume a local session (hev, claude, codex, agy, pi)", TakesArg: true},
	{Name: "/model", Summary: "select a gateway model alias", TakesArg: true},
	{Name: "/prompt", Summary: "show the composed system prompt"},
	{Name: "/reload", Summary: "recompose the system prompt"},
	{Name: "/clear", Summary: "start a new thread"},
	{Name: "/help", Summary: "show shortcuts and commands"},
	{Name: "/quit", Summary: "exit hev kit"},
}

const commandPaletteRows = 8

func (m *TUI) moveCommandCursor(delta, count int) {
	m.cmdCursor = (m.cmdCursor + delta + count) % count
	if m.cmdCursor < m.cmdStart {
		m.cmdStart = m.cmdCursor
	} else if m.cmdCursor >= m.cmdStart+commandPaletteRows {
		m.cmdStart = m.cmdCursor - commandPaletteRows + 1
	}
}

func (m *TUI) paletteCommands() []slashCmd {
	commands := append([]slashCmd(nil), slashCommands...)
	seen := make(map[string]bool, len(commands)+len(m.opts.HevCommands))
	for _, command := range commands {
		seen[command.Name] = true
	}
	for _, group := range []string{"Cluster:", "Other:"} {
		for _, command := range m.opts.HevCommands {
			name := "/" + command.Name
			if seen[name] || (group == "Cluster:") != (command.Group == "cluster") {
				continue
			}
			seen[name] = true
			commands = append(commands, slashCmd{Name: name, Summary: command.Summary, TakesArg: command.TakesArg, Group: group})
		}
	}
	return commands
}

// matchingCommands returns command suggestions when the input is typing a
// slash or vim-style colon command (starts with "/" or ":" and has no whitespace yet).
func (m *TUI) matchingCommands() []slashCmd {
	if m.paletteHidden {
		return nil
	}
	raw := m.input.Value()
	if (!strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, ":")) || strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return nil
	}
	prefixChar := raw[:1]
	q := strings.ToLower(strings.TrimPrefix(raw, prefixChar))
	if q == "" {
		return m.paletteCommands()
	}
	// Vim quit shortcuts (:q, :q!, :wq) resolve directly to /quit.
	if prefixChar == ":" && (q == "q" || q == "q!" || q == "wq" || q == "qa" || q == "qa!") {
		for _, sc := range slashCommands {
			if sc.Name == "/quit" {
				return []slashCmd{sc}
			}
		}
	}
	var exact, prefix, fuzzy []slashCmd
	for _, sc := range m.paletteCommands() {
		bare := strings.TrimPrefix(sc.Name, "/")
		if bare == q {
			exact = append(exact, sc)
		} else if strings.HasPrefix(bare, q) {
			prefix = append(prefix, sc)
		} else if fuzzyScore(q, bare) >= 0 {
			fuzzy = append(fuzzy, sc)
		}
	}
	return append(append(exact, prefix...), fuzzy...)
}

func (m *TUI) renderCommandSuggestions(width int) string {
	matches := m.matchingCommands()
	if len(matches) == 0 {
		return ""
	}
	cur := min(m.cmdCursor, len(matches)-1)
	start := min(m.cmdStart, cur)
	start = max(start, cur-commandPaletteRows+1)
	end := min(start+commandPaletteRows, len(matches))
	var lines []string
	group := ""
	for i := start; i < end; i++ {
		sc := matches[i]
		name := fmt.Sprintf("%-12s", sc.Name)
		desc := sc.Summary
		if sc.Group != group && sc.Group != "" {
			desc = sc.Group + " " + desc
		}
		group = sc.Group
		row := "  " + name + " " + desc
		if i == cur {
			row = "› " + name + " " + desc
		}
		row = ansi.Truncate(row, max(1, width-2), "…")
		if m.opts.Color {
			if i == cur {
				row = hevCmdStyle.Render(row)
			} else {
				row = dimStyle.Render(row)
			}
		}
		lines = append(lines, row)
	}
	if hidden := len(matches) - (end - start); hidden > 0 {
		lines = append(lines, dimStyle.Render(ansi.Truncate(fmt.Sprintf("… %d more · type to filter", hidden), max(1, width-2), "…")))
	}
	return lipgloss.NewStyle().Padding(0, 1).Render(strings.Join(lines, "\n"))
}

var helpText = `Enter send (steers while a turn runs) · Shift+Enter newline · PgUp/PgDn or wheel scroll
Ctrl+V attach clipboard image · paste or drop an image path to attach · Esc removes attachments
Images (PNG/JPEG/GIF/WebP, 8 per message, 10 MiB each) need an image-capable model: ` + strings.Join(ImageCapableAliases(), ", ") + `
/dispatch [task]          plan & send a dispatch order (watched automatically)
/peers [target message]   list live peers & exchanges, or message a peer directly
/resume [query]           resume a local session from hev, claude, codex, agy or pi
/model <alias>            select a gateway model alias
/bad <reason>             label the turn bad (alias /baddog)
/good [note]              label the turn gold (alias /gooddog)
/pin <rule>               pin an evaluation rule for the turn
Esc                       interrupt the active turn or close slash suggestions
/prompt                   show composed system prompt
/reload                   recompose the prompt       /clear   new thread       /help  this help
/quit                     exit                       Ctrl+O   expand hev cards  Ctrl+C cancel / quit
Type / to browse hev CLI commands. Use ↑/↓ to select and Tab to complete.`

func (m *TUI) command(text string) tea.Cmd {
	name, rawArg := text, ""
	if i := strings.IndexFunc(text, unicode.IsSpace); i >= 0 {
		name, rawArg = text[:i], text[i:]
	}
	arg := strings.TrimSpace(rawArg)
	if strings.HasPrefix(name, ":") {
		name = "/" + strings.TrimPrefix(name, ":")
	}
	switch name {
	case "/bad", "/baddog", "/good", "/gooddog", "/pin":
		return m.labelTurn(name, arg)
	case "/steer":
		if arg == "" {
			return m.openSteerOverlay("")
		}
		level := "note"
		for _, flag := range []struct{ pref, lvl string }{
			{"--urgent ", "urgent"}, {"--halt ", "halt"}, {"--redirect ", "redirect"}, {"--note ", "note"},
		} {
			if strings.HasPrefix(arg, flag.pref) {
				level = flag.lvl
				arg = strings.TrimSpace(strings.TrimPrefix(arg, flag.pref))
				break
			}
		}
		if target, body, hasBody := strings.Cut(arg, " "); hasBody && strings.TrimSpace(body) != "" && looksLikeSteerTarget(strings.TrimSpace(target), m.watched) {
			return m.sendSteerDirect(strings.TrimSpace(target), level, strings.TrimSpace(body))
		}
		if !strings.Contains(arg, " ") && !looksLikeSteerTarget(arg, m.watched) {
			return m.openSteerOverlay(arg)
		}
		// Natural-language steer request: let the agent resolve the active BOH target and call hev_steer.
		prompt := fmt.Sprintf("Steer request (level=%s): %s\n\nFind the matching active run or orchestrator via hev_dispatch ls, send the steer via hev_steer send (report the receipt ID and delivery mode), and verify receipt.", level, arg)
		return m.startTurn(prompt)
	case "/peers":
		interrupt := false
		if strings.HasPrefix(arg, "--interrupt ") {
			interrupt = true
			arg = strings.TrimSpace(strings.TrimPrefix(arg, "--interrupt "))
		}
		if target, body, hasBody := strings.Cut(arg, " "); hasBody && strings.TrimSpace(body) != "" {
			msg := strings.TrimSpace(body)
			if interrupt {
				msg = "[interrupt] " + msg
			}
			return m.sendPeerDirect(strings.TrimSpace(target), msg)
		}
		return m.openPeersOverlay(arg)
	case "/resume":
		if m.busy {
			m.system("wait for the current turn to finish before /resume")
			return nil
		}
		return m.openResumePicker(arg)
	case "/dispatch":
		if m.busy {
			m.system("wait for the current turn to finish before /dispatch")
			return nil
		}
		if arg == "" {
			return m.startTurn("Show active and recent dispatched runs using hev_dispatch ls, and ask what I'd like to dispatch.")
		}
		prompt := "Dispatch plan request: " + arg + "\n\n" +
			"If this is a simple smoke/test order, compose a concrete order (with ## Acceptance) and dispatch it now via hev_dispatch send. " +
			"If this is an involved task, draft the full order plan (host, repo, base, harness, ## Acceptance) and confirm with me before sending."
		return m.startTurn(prompt)
	case "/model":
		if m.busy {
			m.system("wait for the current turn to finish before /model")
			return nil
		}
		if arg == "" {
			m.system("Use /model <alias> to select a gateway model. The default is " + DefaultModel + ".")
		} else if err := m.opts.Agent.setModel(arg); err != nil {
			m.system(err.Error())
		} else {
			m.system("model set to " + m.opts.Agent.Model())
		}
	case "/prompt":
		parts, err := m.opts.Composer.Parts()
		if err != nil {
			m.entries = append(m.entries, entry{kind: entryError, text: err.Error()})
			return nil
		}
		var srcs []string
		for _, p := range parts {
			srcs = append(srcs, fmt.Sprintf("%s(%s, %d B)", p.Label, p.Source, len(p.Text)))
		}
		m.entries = append(m.entries, entry{kind: entrySystem, text: "system prompt: " + strings.Join(srcs, " + "), detail: m.opts.Agent.System()})
	case "/reload":
		s, err := m.opts.Composer.Compose()
		if err != nil {
			m.entries = append(m.entries, entry{kind: entryError, text: err.Error()})
			return nil
		}
		m.opts.Agent.SetSystem(s)
		m.system(fmt.Sprintf("⟳ system prompt reloaded (%d bytes)", len(s)))
	case "/clear":
		if m.busy {
			m.system("wait for the turn to finish before /clear")
			return nil
		}
		m.opts.Agent.Reset()
		m.entries = nil
	case "/help":
		m.entries = append(m.entries, entry{kind: entrySystem, text: "help", detail: helpText})
	case "/quit", "/exit", "/q", "/q!", "/wq", "/qa", "/qa!":
		m.quitting = true
		if m.cancel != nil {
			m.cancel()
		}
		return tea.Quit
	default:
		for _, command := range m.opts.HevCommands {
			if name == "/"+command.Name {
				return m.runHevSlash(command, rawArg)
			}
		}
		m.system("unknown command " + name + " (try /help)")
	}
	return nil
}

func (m *TUI) startTurn(text string) tea.Cmd {
	m.entries = append(m.entries, entry{kind: entryUser, text: text})
	return m.runAgentTurn(text)
}

func (m *TUI) startAutoTurn(text string) tea.Cmd {
	return m.runAgentTurn(text)
}

// startImageTurn shows the draft with image markers and sends the images.
func (m *TUI) startImageTurn(display, text string, images []ImageAttachment) tea.Cmd {
	m.entries = append(m.entries, entry{kind: entryUser, text: strings.TrimSpace(display + " " + imageMarkers(images))})
	return m.runAgentTurnWithImages(text, images)
}

func (m *TUI) runAgentTurn(text string) tea.Cmd {
	return m.runAgentTurnWithImages(text, nil)
}

func (m *TUI) runAgentTurnWithImages(text string, images []ImageAttachment) tea.Cmd {
	m.setBusy(true)
	m.thinkVerb = pickAlpineVerb()
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	ch := make(chan Event, 256)
	m.events = ch
	agent := m.opts.Agent
	var workspace []string
	if status := renderChrome(m.chrome, false); status != "" {
		workspace = append(workspace, "cluster activity: "+status)
	}
	if len(m.watched) > 0 {
		var orders []string
		for _, run := range m.watched {
			orders = append(orders, run.Label())
		}
		workspace = append(workspace, "watched dispatches: "+strings.Join(orders, ", "))
	}
	live := Scrub(strings.Join(workspace, "\n"), ProviderSecrets(agent.Provider)...)
	turn := agent.nextTurn()
	go func() {
		defer close(ch)
		_ = agent.runTurn(ctx, turn, text, images, live, func(ev Event) {
			select {
			case ch <- ev:
			case <-ctx.Done():
			}
		})
	}()
	return tea.Batch(waitEvent(ch), shimmerTick())
}

func (m *TUI) scheduleWatch() tea.Cmd {
	return tea.Tick(watchInterval(), func(time.Time) tea.Msg { return watchTickMsg{} })
}

func (m *TUI) pollWatched() tea.Cmd {
	runs := append([]watchedRun(nil), m.watched...)
	var execFn HevRunner
	if m.opts.Agent != nil && m.opts.Agent.Tools != nil {
		execFn = m.opts.Agent.Tools.Hev
	}
	return func() tea.Msg {
		return watchPollMsg{results: pollWatchedRuns(runs, execFn)}
	}
}

func (m *TUI) trackWatched(run watchedRun) tea.Cmd {
	for _, w := range m.watched {
		if w.Label() == run.Label() {
			return nil
		}
	}
	first := len(m.watched) == 0
	m.watched = append(m.watched, run)
	m.system("◉ dispatched to " + run.Label() + " — watching for completion")
	if first {
		return m.scheduleWatch()
	}
	return nil
}

func (m *TUI) clearWatched(name, host string) {
	kept := m.watched[:0]
	for _, w := range m.watched {
		if w.Name == name && (host == "" || w.Host == "" || w.Host == host) {
			continue
		}
		kept = append(kept, w)
	}
	m.watched = kept
}

func (m *TUI) last(kind entryKind) *entry {
	if n := len(m.entries); n > 0 && m.entries[n-1].kind == kind {
		return &m.entries[n-1]
	}
	return nil
}

func (m *TUI) applyEvent(ev Event) tea.Cmd {
	if m.interrupted {
		switch ev.Kind {
		case EventToolStart, EventError:
			return nil
		case EventToolResult:
			if _, visible := m.callArgs[ev.Call.ID]; !visible {
				return nil
			}
		}
	}
	switch ev.Kind {
	case EventText:
		if e := m.last(entryAssistant); e != nil {
			e.text += ev.Text
		} else {
			m.entries = append(m.entries, entry{kind: entryAssistant, text: ev.Text})
		}
	case EventToolStart:
		action := argField(ev.Call.Function.Arguments, "action")
		if m.callArgs != nil {
			m.callArgs[ev.Call.ID] = struct{ tool, action, args string }{ev.Call.Function.Name, action, ev.Call.Function.Arguments}
		}
		if IsHevTool(ev.Call.Function.Name) {
			m.entries = append(m.entries, entry{kind: entryCard, callID: ev.Call.ID, running: true,
				card: &Card{Tool: ev.Call.Function.Name, Action: action, Summary: "running…"}})
		} else if ev.Call.Function.Name == "bash" {
			if htool, hact, ok := detectBashHevCommand(ev.Call.Function.Arguments); ok {
				if m.callArgs != nil {
					m.callArgs[ev.Call.ID] = struct{ tool, action, args string }{htool, hact, ev.Call.Function.Arguments}
				}
				m.entries = append(m.entries, entry{kind: entryCard, callID: ev.Call.ID, running: true,
					card: &Card{Tool: htool, Action: hact, Summary: "running…"}})
			} else {
				m.entries = append(m.entries, entry{kind: entryTool, callID: ev.Call.ID, running: true, text: ev.Call.Function.Name + " " + argsSummary(ev.Call.Function.Arguments)})
			}
		} else {
			m.entries = append(m.entries, entry{kind: entryTool, callID: ev.Call.ID, running: true, text: ev.Call.Function.Name + " " + argsSummary(ev.Call.Function.Arguments)})
		}
	case EventToolResult:
		for i := len(m.entries) - 1; i >= 0; i-- {
			e := &m.entries[i]
			if e.callID != ev.Call.ID {
				continue
			}
			e.running = false
			if e.kind == entryCard && ev.Result.Card != nil {
				e.card = ev.Result.Card
			} else if e.kind == entryCard && e.card != nil {
				// Promoted `bash hev ...` card.
				e.card.OK = !ev.Result.IsError
				e.card.Body = strings.TrimSpace(ev.Result.Content)
				if ev.Result.IsError {
					e.card.Summary = "failed: " + firstLine(ev.Result.Content, 80)
				} else {
					e.card.Summary = summarize(e.card.Tool, e.card.Action, ev.Result.Content)
				}
			} else {
				e.detail = ev.Result.Content
				if ev.Result.IsError {
					e.text += "  ✗"
				}
			}
			break
		}
		if info, ok := m.callArgs[ev.Call.ID]; ok {
			delete(m.callArgs, ev.Call.ID)
			var cmds []tea.Cmd
			if info.tool == "hev_dispatch" && info.action == "send" && !ev.Result.IsError {
				if run, ok := extractDispatchedRun(info.args, ev.Result.Content); ok {
					if c := m.trackWatched(run); c != nil {
						cmds = append(cmds, c)
					}
				}
			} else if info.tool == "hev_dispatch" && info.action == "show" && !ev.Result.IsError {
				var a hevArgs
				if json.Unmarshal([]byte(info.args), &a) == nil && a.Name != "" {
					if _, done := parseShowResponse(watchedRun{Name: a.Name, Host: a.Host}, []byte(ev.Result.Content)); done {
						m.clearWatched(a.Name, a.Host)
					}
				}
			} else if info.tool == "hev_peers" && info.action == "send" && !ev.Result.IsError {
				var a hevArgs
				if json.Unmarshal([]byte(info.args), &a) == nil && a.Target != "" {
					m.recordPeer("→", a.Target, a.Message)
					// Keep peer exchanges out of the main scroll trace; surface them in the status bar.
					for i := len(m.entries) - 1; i >= 0; i-- {
						if m.entries[i].callID == ev.Call.ID {
							m.entries = append(m.entries[:i], m.entries[i+1:]...)
							break
						}
					}
					return nil
				}
			} else if info.tool == "hev_steer" && info.action == "send" && !ev.Result.IsError {
				var a hevArgs
				if json.Unmarshal([]byte(info.args), &a) == nil && a.Target != "" {
					tag := "→"
					if a.Level != "" && a.Level != "note" {
						tag = "[" + a.Level + "] →"
					}
					id := extractSteerID(ev.Result.Content)
					suffix := "queued"
					if id != "" {
						suffix = "queued (" + id + ")"
					}
					m.recordPeer(tag, a.Target, a.Message+" · "+suffix)
					for i := len(m.entries) - 1; i >= 0; i-- {
						if m.entries[i].callID == ev.Call.ID {
							m.entries = append(m.entries[:i], m.entries[i+1:]...)
							break
						}
					}
					if id != "" {
						return m.trackSteer(watchedSteer{Target: a.Target, ID: id, Level: a.Level, Body: a.Message, State: "queued"})
					}
					return nil
				}
			}
			// Kick off an async small-model summary for kept hev cards (including promoted `bash hev ...` cards).
			if (IsHevTool(info.tool) || strings.HasPrefix(info.tool, "hev ")) && !ev.Result.IsError {
				if c := m.summarizeCardAsync(ev.Call.ID, info.tool, info.action, ev.Result.Content); c != nil {
					cmds = append(cmds, c)
				}
			}
			if len(cmds) > 0 {
				return tea.Batch(cmds...)
			}
		}
	case EventUsage:
		m.usage = ev.Usage
	case EventSteer:
		if m.nativePeer != nil && m.nativePeer.steering == ev.Text {
			m.nativePeer.steering = ""
		}
		m.system("↪ steer injected: " + ev.Text)
	case EventError:
		m.entries = append(m.entries, entry{kind: entryError, text: ev.Err.Error()})
	}
	return nil
}

func argField(args, key string) string {
	var v map[string]any
	if json.Unmarshal([]byte(args), &v) != nil {
		return ""
	}
	s, _ := v[key].(string)
	return s
}

func argsSummary(args string) string {
	var v map[string]any
	if json.Unmarshal([]byte(args), &v) != nil {
		return truncateLine(args, 80)
	}
	for _, k := range []string{"command", "path", "pattern"} {
		if s, ok := v[k].(string); ok {
			return truncateLine(strings.ReplaceAll(s, "\n", " "), 100)
		}
	}
	return truncateLine(args, 80)
}

// --- resume picker ---

func (m *TUI) openResumePicker(initialQuery string) tea.Cmd {
	m.resumer = &resumePicker{query: initialQuery, loading: true}
	return func() tea.Msg {
		return resumeListMsg{sessions: ListLocalSessions("", nil, 30)}
	}
}

func (m *TUI) refilterResume() {
	r := m.resumer
	if r == nil {
		return
	}
	r.filtered = r.filtered[:0]
	q := strings.TrimSpace(r.query)
	for _, s := range r.all {
		if q == "" ||
			fuzzyScore(q, s.Title) >= 0 ||
			fuzzyScore(q, s.Harness) >= 0 ||
			fuzzyScore(q, s.ShortDir()) >= 0 ||
			fuzzyScore(q, s.ID) >= 0 {
			r.filtered = append(r.filtered, s)
		}
	}
	if r.cursor >= len(r.filtered) {
		r.cursor = max(0, len(r.filtered)-1)
	}
}

func (m *TUI) updateResumePicker(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	r := m.resumer
	switch msg.Type {
	case tea.KeyEsc, tea.KeyCtrlC:
		m.resumer = nil
		return m, nil
	case tea.KeyEnter:
		if len(r.filtered) > 0 {
			sel := r.filtered[r.cursor]
			m.resumer = nil
			return m, func() tea.Msg {
				msgs, err := LoadSessionMessages(sel)
				return resumeLoadedMsg{session: sel, msgs: msgs, err: err}
			}
		}
		m.resumer = nil
		return m, nil
	case tea.KeyUp, tea.KeyCtrlP:
		r.cursor = max(0, r.cursor-1)
	case tea.KeyDown, tea.KeyCtrlN:
		r.cursor = min(max(0, len(r.filtered)-1), r.cursor+1)
	case tea.KeyBackspace:
		if r.query != "" {
			runes := []rune(r.query)
			r.query = string(runes[:len(runes)-1])
			r.cursor = 0
			m.refilterResume()
		}
	case tea.KeyRunes, tea.KeySpace:
		s := string(msg.Runes)
		if msg.Type == tea.KeySpace {
			s = " "
		}
		r.query += s
		r.cursor = 0
		m.refilterResume()
	}
	return m, nil
}

func (m *TUI) resumePickerView(width, height int) string {
	r := m.resumer
	var b strings.Builder
	status := fmt.Sprintf("  %d local sessions on this host", len(r.filtered))
	if r.loading {
		status = "  scanning local harness traces…"
	}
	b.WriteString(badge.Render("resume session") + dimStyle.Render(status) + "\n")
	caret := "▏"
	if m.opts.Color {
		caret = lipgloss.NewStyle().Foreground(accent).Render(caret)
	}
	b.WriteString("filter › " + r.query + caret + "\n")
	rows := max(3, height-4)
	start := 0
	if r.cursor >= rows {
		start = r.cursor - rows + 1
	}
	now := time.Now()
	titleMax := max(16, width-32)
	for i := start; i < len(r.filtered) && i < start+rows; i++ {
		s := r.filtered[i]
		cur := "  "
		hBadge := fmt.Sprintf("%-8s", "["+s.Harness+"]")
		dir := ansi.Truncate(s.ShortDir(), 10, "…")
		age := fmt.Sprintf("%3s", s.AgeLabel(now))
		title := ansi.Truncate(s.Title, titleMax, "…")
		line := fmt.Sprintf("%s %s %-10s %s", hBadge, age, dir, title)
		if i == r.cursor {
			cur = lipgloss.NewStyle().Foreground(accent).Render("› ")
			line = lipgloss.NewStyle().Bold(true).Render(line)
		}
		b.WriteString(cur + line + "\n")
	}
	if !r.loading && len(r.filtered) == 0 {
		b.WriteString(dimStyle.Render("  no matching local sessions") + "\n")
	}
	b.WriteString(dimStyle.Render("Enter resume · ↑/↓ move · type to filter by harness/dir/prompt · Esc close"))
	return b.String()
}

// fuzzyScore scores a subsequence match of q in s; -1 when q does not match.
func fuzzyScore(q, s string) int {
	q, s = strings.ToLower(q), strings.ToLower(s)
	if q == "" {
		return 0
	}
	score, si, prev := 0, 0, -2
	for _, r := range q {
		i := strings.IndexRune(s[si:], r)
		if i < 0 {
			return -1
		}
		pos := si + i
		score += 10
		if pos == prev+1 {
			score += 15 // contiguous
		}
		if pos == 0 || strings.ContainsRune("/-_.: ", rune(s[pos-1])) {
			score += 10 // word start
		}
		score -= min(i, 10)
		prev, si = pos, pos+len(string(r))
	}
	return score
}

// Hevmind dark palette (hevmind.com/brand):
// Eight tokens. Burnt orange #E25822 is the only color; everything else is
// paper, ink, and the gray between them.
var (
	brandPaper     = lipgloss.Color("#111111") // --paper (dark)
	brandPaperWarm = lipgloss.Color("#1A1A18") // --paper-warm (dark)
	brandInk       = lipgloss.Color("#FAFAF5") // --ink (dark primary text)
	brandInkSoft   = lipgloss.Color("#D8D5CC") // --ink-soft (dark secondary text)
	brandMuted     = lipgloss.Color("#6B6B66") // --muted (tertiary text)
	signal         = lipgloss.Color("#E25822") // --signal (burnt orange)
	accent         = lipgloss.Color("#FF6B33") // --signal-text (brightens on dark)
	brandRule      = lipgloss.Color("#2A2A28") // --rule (dark dividers)

	userStyle = lipgloss.NewStyle().Bold(true).Foreground(brandInk)
	sysStyle  = lipgloss.NewStyle().Foreground(brandInkSoft).Italic(true)
	errStyle  = lipgloss.NewStyle().Foreground(accent).Bold(true)
	dimStyle  = lipgloss.NewStyle().Foreground(brandMuted)
	badge     = lipgloss.NewStyle().Foreground(brandInk).Background(signal).Bold(true).Padding(0, 1)
)

func (m *TUI) splash() string {
	model := m.opts.Agent.Model()
	if m.splashCache != "" && m.splashWidth == m.width && m.splashColor == m.opts.Color && m.splashModel == model {
		return m.splashCache
	}
	mascot := RenderMascot(m.width, m.opts.Color)
	ws := m.opts.Workspace
	if ws == "" {
		ws = "default"
	}
	infoWidth := max(24, m.width-lipgloss.Width(mascot)-5)
	info := lipgloss.NewStyle().Width(infoWidth).Render(strings.Join([]string{
		badge.Render("hev kit") + " " + dimStyle.Render(m.opts.Version),
		"",
		"cwd        " + m.opts.Cwd,
		"workspace  " + ws,
		"model      " + userStyle.Render(model) + dimStyle.Render(" via "+m.opts.Agent.ProviderFor(model)),
		"",
		dimStyle.Render("/prompt · /help"),
		dimStyle.Render("hev kit runs without permissions. It's your responsibility to secure your compute."),
	}, "\n"))
	m.splashCache = lipgloss.JoinHorizontal(lipgloss.Top, mascot, "   ", info)
	m.splashWidth = m.width
	m.splashColor = m.opts.Color
	m.splashModel = model
	return m.splashCache
}

func (m *TUI) headerBar() string {
	state := "idle"
	if m.busy {
		state = "working"
	}
	model := m.opts.Agent.Model()
	return badge.Render("hev kit") + " " + userStyle.Render(model) + dimStyle.Render(" ["+m.opts.Agent.ProviderFor(model)+"]  "+state+" · "+m.opts.Cwd)
}

func (m *TUI) renderCard(c *Card, width int, running bool) string {
	icon := hevToolEmoji(c.Tool, m.opts.Color)
	if m.opts.Color && c.Tool == "hev_dispatch" && c.Action == "done" {
		if c.OK {
			icon = "✅"
		} else {
			icon = "❌"
		}
	}
	title := hevBadgeStyle.Render(icon + " " + strings.ReplaceAll(c.Tool, "_", " "))
	if c.Action != "" {
		title += " " + hevCmdStyle.Render(c.Action)
	}
	if running {
		return title + "  " + renderShimmer("running…", m.frame, m.opts.Color)
	}
	header := title
	if c.Summary != "" {
		if !c.OK {
			header += "  " + errStyle.Render(c.Summary)
		} else {
			header += dimStyle.Render(" · ") + c.Summary
		}
	}
	body := strings.TrimSpace(c.Body)
	if body == "" {
		return header
	}
	bl := strings.Split(body, "\n")
	// Collapsed by default on success: single sleek line with Ctrl+O hint.
	if !m.expandCards && c.OK {
		if len(bl) > 1 {
			return header + dimStyle.Render(fmt.Sprintf("  (%d lines · Ctrl+O)", len(bl)))
		}
		return header
	}
	// Expanded (Ctrl+O) or error: compact indented lines with a subtle left bar, no box outline.
	bar := "  "
	if m.opts.Color {
		bar = dimStyle.Render("  │ ")
	}
	lines := []string{header}
	limit := 6
	if m.expandCards {
		limit = 40
	}
	for i, l := range bl {
		if i == limit {
			lines = append(lines, dimStyle.Render(fmt.Sprintf("  … %d more line(s) · Ctrl+O", len(bl)-limit)))
			break
		}
		lines = append(lines, bar+dimStyle.Render(ansi.Truncate(l, max(10, width-6), "…")))
	}
	return strings.Join(lines, "\n")
}

const streamMarkdownInterval = 75 * time.Millisecond

func (m *TUI) renderEntry(e *entry, width int, streaming bool) string {
	switch e.kind {
	case entryUser:
		return userStyle.Render("you › ") + e.text
	case entryAssistant:
		if e.cacheRender != "" && e.cacheWidth == width && e.cacheColor == m.opts.Color {
			if e.cacheText == e.text {
				return e.cacheRender
			}
			if streaming && time.Since(e.cacheAt) < streamMarkdownInterval {
				return e.cacheRender
			}
		}
		rendered := renderMarkdown(e.text, width, m.opts.Color)
		e.cacheText = e.text
		e.cacheWidth = width
		e.cacheColor = m.opts.Color
		e.cacheRender = rendered
		e.cacheAt = time.Now()
		return rendered
	case entryTool:
		if e.running {
			return renderShimmer(e.text, m.frame, m.opts.Color)
		}
		line := e.text
		if m.opts.Color {
			line = styleHevCommands(line)
		}
		out := dimStyle.Render("· ") + line + "\n"
		if e.detail != "" {
			dl := strings.Split(strings.TrimRight(e.detail, "\n"), "\n")
			for i, l := range dl {
				if i == 4 {
					out += dimStyle.Render(fmt.Sprintf("    … %d more line(s)", len(dl)-4)) + "\n"
					break
				}
				out += dimStyle.Render("    "+ansi.Truncate(l, max(10, width-6), "…")) + "\n"
			}
		}
		return strings.TrimRight(out, "\n")
	case entryCard:
		return m.renderCard(e.card, width, e.running)
	case entrySystem:
		s := sysStyle.Render(e.text)
		if e.detail != "" {
			s += "\n" + dimStyle.Render(e.detail)
		}
		return s
	case entryError:
		return errStyle.Render("✗ " + e.text)
	}
	return ""
}

// renderPendingAttachments shows images waiting to be sent and whether the
// active model can read them.
func (m *TUI) renderPendingAttachments(width int) string {
	if len(m.pendingImages) == 0 && !m.clipReading {
		return ""
	}
	var line string
	if len(m.pendingImages) > 0 {
		names := make([]string, 0, len(m.pendingImages))
		for _, img := range m.pendingImages {
			names = append(names, fmt.Sprintf("%s (%s)", img.Label, formatByteSize(img.Bytes)))
		}
		line = fmt.Sprintf("🖼 %d/%d image(s): %s · Esc removes", len(m.pendingImages), maxPendingImages, strings.Join(names, ", "))
		if model := m.opts.Agent.Model(); !SupportsImages(model) {
			line += " · " + modelAlias(model) + " is text-only: /model " + ImageCapableAliases()[0]
		}
	}
	if m.clipReading {
		line = strings.TrimSpace(line + " · reading clipboard…")
	}
	line = ansi.Truncate(line, max(16, width), "…")
	if m.opts.Color {
		return " " + sysStyle.Render(line)
	}
	return " " + line
}

func (m *TUI) horizontalRule(width int) string {
	line := strings.Repeat("─", max(10, width))
	if !m.opts.Color {
		return line
	}
	return ruleStyle.Render(line)
}

// applyBackgroundGrid paints a subtle Hevmind architectural dot grid (--rule #2A2A28)
// into the empty canvas of the viewport (blank rows and open space to the right of
// short lines, leaving a quiet margin around text). Disabled when color is off.
func applyBackgroundGrid(lines []string, width int) []string {
	const (
		colStep = 8
		rowStep = 4
		colOff  = 4
		rowOff  = 2
		margin  = 3
	)
	if width < colStep+2 {
		return lines
	}
	dot := ruleStyle.Render("·")
	out := make([]string, len(lines))
	for y, line := range lines {
		if y%rowStep != rowOff {
			out[y] = line
			continue
		}
		plain := strings.TrimRight(ansi.Strip(line), " ")
		if plain == "" {
			var b strings.Builder
			pos := 0
			for x := colOff; x < width-1; x += colStep {
				b.WriteString(strings.Repeat(" ", x-pos))
				b.WriteString(dot)
				pos = x + 1
			}
			out[y] = b.String()
			continue
		}
		lw := lipgloss.Width(line)
		startCol := lw + margin
		// Advance to the next grid column >= startCol.
		first := colOff
		if startCol > first {
			rem := (startCol - first) % colStep
			if rem == 0 {
				first = startCol
			} else {
				first = startCol + (colStep - rem)
			}
		}
		if first >= width-1 {
			out[y] = line
			continue
		}
		var b strings.Builder
		b.WriteString(line)
		pos := lw
		for x := first; x < width-1; x += colStep {
			b.WriteString(strings.Repeat(" ", x-pos))
			b.WriteString(dot)
			pos = x + 1
		}
		out[y] = b.String()
	}
	return out
}

func (m *TUI) activeVerb() string {
	if m.thinkVerb != "" {
		return m.thinkVerb
	}
	return alpineVerbs[0]
}

func (m *TUI) statusChromeBar(width int) string {
	inner := max(20, width-2)
	model := m.opts.Agent.Model()
	prov := m.opts.Agent.ProviderFor(model)
	right := userStyle.Render(model) + dimStyle.Render(" · "+prov)
	if !m.opts.Color {
		right = model + " · " + prov
	}
	left := renderChrome(m.chrome, m.opts.Color)
	if len(m.watched) > 0 {
		wb := fmt.Sprintf("◉ watching %d", len(m.watched))
		if m.opts.Color {
			wb = userStyle.Render(wb)
		}
		if left != "" {
			left = wb + "  " + left
		} else {
			left = wb
		}
	}
	if left == "" {
		if m.busy {
			left = dimStyle.Render("Enter steers · Esc interrupts")
		} else {
			left = dimStyle.Render("/dispatch · Shift+Enter newline · /help")
		}
	}
	if m.usage.PromptTokens > 0 {
		hit := 100 * float64(m.usage.CachedTokens) / float64(m.usage.PromptTokens)
		right = fmt.Sprintf("%d in / %d out · %.0f%% cached · ", m.usage.PromptTokens, m.usage.CompletionTokens, hit) + right
	}
	lw := lipgloss.Width(left)
	rw := lipgloss.Width(right)
	gap := inner - lw - rw
	if gap < 2 {
		return " " + ansi.Truncate(left, max(0, inner-rw-2), "…") + "  " + ansi.Truncate(right, min(rw, inner-2), "…")
	}
	return " " + left + strings.Repeat(" ", gap) + right
}

// View renders the transcript (with splash art in the scroll pane) or picker,
// framed input area with horizontal rules, and bottom cluster chrome bar.
func (m *TUI) View() string {
	if m.quitting {
		return ""
	}
	width := max(20, m.width)
	innerWidth := max(16, width-2)
	rule := m.horizontalRule(width)
	inputBlock := lipgloss.NewStyle().Padding(0, 1).Render(m.input.View())
	chromeBar := m.statusChromeBar(width)
	if m.peerActivity != "" {
		txt := ansi.Truncate(m.peerActivity, innerWidth, "…")
		var pl string
		if m.peerBusy {
			pl = " " + renderShimmer(txt, m.frame, m.opts.Color)
		} else if m.opts.Color {
			pl = " " + sysStyle.Render(txt)
		} else {
			pl = " " + txt
		}
		chromeBar = chromeBar + "\n" + pl
	}
	suggestions := m.renderCommandSuggestions(innerWidth)
	footer := rule + "\n" + inputBlock + "\n" + rule + "\n" + chromeBar
	if attached := m.renderPendingAttachments(innerWidth); attached != "" {
		footer = attached + "\n" + footer
	}
	if suggestions != "" {
		footer = suggestions + "\n" + footer
	}
	if status := m.peerStatus(innerWidth); status != "" {
		footer = status + "\n" + footer
	}
	if m.resumer != nil {
		header := " " + m.headerBar()
		room := max(3, m.height-lipgloss.Height(header)-lipgloss.Height(footer)-2)
		body := lipgloss.NewStyle().Padding(0, 1).Render(m.resumePickerView(innerWidth, room))
		return header + "\n\n" + body + "\n" + footer
	}
	if m.peers != nil {
		header := " " + m.headerBar()
		room := max(3, m.height-lipgloss.Height(header)-lipgloss.Height(footer)-2)
		body := lipgloss.NewStyle().Padding(0, 1).Render(m.peersOverlayView(innerWidth, room))
		return header + "\n\n" + body + "\n" + footer
	}
	if m.steerer != nil {
		header := " " + m.headerBar()
		room := max(3, m.height-lipgloss.Height(header)-lipgloss.Height(footer)-2)
		body := lipgloss.NewStyle().Padding(0, 1).Render(m.steerOverlayView(innerWidth, room))
		return header + "\n\n" + body + "\n" + footer
	}
	var transcript strings.Builder
	transcript.WriteString(m.splash())
	hasRunningTool := false
	prevCompact := false
	for i := range m.entries {
		e := &m.entries[i]
		if e.running {
			hasRunningTool = true
		}
		streaming := m.busy && i == len(m.entries)-1
		rendered := m.renderEntry(e, innerWidth, streaming)
		if rendered == "" {
			continue
		}
		compact := e.kind == entryTool || e.kind == entryCard || e.kind == entrySystem
		if prevCompact && compact {
			transcript.WriteByte('\n')
		} else {
			transcript.WriteString("\n\n")
		}
		transcript.WriteString(rendered)
		prevCompact = compact
	}
	if m.busy && !hasRunningTool {
		if prevCompact {
			transcript.WriteByte('\n')
		} else {
			transcript.WriteString("\n\n")
		}
		transcript.WriteString(renderShimmer(m.activeVerb(), m.frame, m.opts.Color))
	}
	rawLines := strings.Split(transcript.String(), "\n")
	lines := make([]string, len(rawLines))
	for i, l := range rawLines {
		if l == "" {
			lines[i] = ""
		} else {
			lines[i] = " " + l
		}
	}
	room := max(3, m.height-lipgloss.Height(footer)-1)
	maxScroll := max(0, len(lines)-room)
	scroll := min(m.scroll, maxScroll)
	if len(lines) > room {
		end := len(lines) - scroll
		start := max(0, end-room)
		lines = lines[start:end]
	}
	// Pad short transcripts with blank lines so the input box stays anchored at the bottom.
	for len(lines) < room {
		lines = append(lines, "")
	}
	if m.opts.Color {
		lines = applyBackgroundGrid(lines, width)
	}
	if scroll > 0 {
		badgeText := fmt.Sprintf(" ↑ scrolled %d line(s) · PgDn/End for live ", scroll)
		if m.opts.Color {
			badgeText = dimStyle.Render(badgeText)
		}
		lines[len(lines)-1] = badgeText
	}
	body := strings.Join(lines, "\n")
	return body + "\n" + footer
}

// WorkspaceName reads the active hev workspace for the header.
func WorkspaceName() string {
	for _, k := range []string{"HEV_WORKSPACE"} {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}
