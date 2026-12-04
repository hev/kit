package foh

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
)

type HevSlashMode int

const (
	HevSlashBackground HevSlashMode = iota
	HevSlashTerminal
	HevSlashGuarded
)

// HevSlashCommand describes one visible top-level Cobra command.
type HevSlashCommand struct {
	Name        string
	Summary     string
	Group       string
	DefaultArgs []string
	Mode        HevSlashMode
	TakesArg    bool
}

type hevSlashDoneMsg struct {
	card       *Card
	background bool
	body       string
	err        error
}

type hevSlashTickMsg struct{}

func hevSlashTick() tea.Cmd {
	return tea.Tick(80*time.Millisecond, func(time.Time) tea.Msg { return hevSlashTickMsg{} })
}

const secretsSlashError = "/secrets accepts ping, status, doctor, --help or -h. Secret values are never printed into TUI scrollback or LLM context."

func (m *TUI) runHevSlash(command HevSlashCommand, arg string) tea.Cmd {
	guarded := command.Mode == HevSlashGuarded || command.Name == "secrets"
	args, err := splitSlashArgs(arg)
	switch {
	case guarded && (err != nil || !safeSecretsSlash(args)):
		m.entries = append(m.entries, entry{kind: entryError, text: secretsSlashError})
		return nil
	case err != nil:
		m.entries = append(m.entries, entry{kind: entryError, text: err.Error()})
		return nil
	}
	if len(args) == 0 {
		args = command.DefaultArgs
	}
	argv := append([]string{command.Name}, args...)
	tools := m.opts.Agent.Tools
	action := strings.Join(args, " ")
	if guarded {
		action = args[0]
	}
	secrets := tools.secrets()
	card := &Card{Tool: "hev " + command.Name, Action: truncateLine(ansi.Strip(Scrub(action, secrets...)), 80)}
	m.entries = append(m.entries, entry{kind: entryCard, card: card, running: true})
	if command.Mode == HevSlashTerminal {
		exe, err := os.Executable()
		if err != nil {
			exe = "hev"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
		cmd := exec.CommandContext(ctx, exe, argv...)
		cmd.Env = toolEnv()
		return tea.ExecProcess(cmd, func(err error) tea.Msg {
			cancel()
			return hevSlashDoneMsg{card: card, err: scrubErr(err, secrets...)}
		})
	}

	run := func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), defaultHevTimeout)
		defer cancel()
		out, err := tools.Hev(ctx, argv, "")
		if guarded && err != nil {
			// Cobra errors can echo arguments. Only display successful diagnostic output.
			return hevSlashDoneMsg{card: card, background: true, err: fmt.Errorf("secrets diagnostic failed")}
		}
		return hevSlashDoneMsg{card: card, background: true, body: ansi.Strip(Scrub(string(out), secrets...)), err: scrubErr(err, secrets...)}
	}
	m.hevRunning++
	if m.hevRunning == 1 {
		return tea.Batch(run, hevSlashTick())
	}
	return run
}

func safeSecretsSlash(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "status", "ping", "doctor":
		return true
	case "--help", "-h":
		// Cobra can route a subcommand after a flag. Standalone help
		// must never be used as a prefix for another command.
		return len(args) == 1
	default:
		return false
	}
}

func (m *TUI) finishHevSlash(msg hevSlashDoneMsg) {
	for i := len(m.entries) - 1; i >= 0; i-- {
		e := &m.entries[i]
		if e.card != msg.card {
			continue
		}
		e.running = false
		e.card.OK = msg.err == nil
		e.card.Body = msg.body
		e.card.Summary = "Completed"
		if msg.err != nil {
			e.card.Summary = "Failed: " + firstLine(msg.err.Error(), 120)
			e.card.Body = strings.TrimSpace(msg.err.Error() + "\n" + msg.body)
		} else if msg.body != "" {
			e.card.Summary = firstLine(msg.body, 120)
		}
		if e.card.Tool != "hev secrets" {
			record := Message{Role: "user", Content: hevSlashContext(e.card)}
			if m.busy {
				// Keep direct command results outside the active tool-call sequence.
				if len(m.hevContext) == MaxHistory {
					m.hevContext = m.hevContext[1:]
				}
				m.hevContext = append(m.hevContext, record)
			} else {
				m.opts.Agent.append(record)
			}
		}
		return
	}
}

func hevSlashContext(card *Card) string {
	const limit = 4096
	body := card.Body
	if body == "" {
		body = card.Summary
	}
	context := strings.TrimSpace(card.Tool+" "+card.Action) + " (terminal result):\n" + body
	if len(context) <= limit {
		return context
	}
	const suffix = "\n… (truncated)"
	end := limit - len(suffix)
	for !utf8.RuneStart(context[end]) {
		end--
	}
	return context[:end] + suffix
}

// splitSlashArgs tokenizes shell-style quoting without expansions or shell execution.
func splitSlashArgs(input string) ([]string, error) {
	var args []string
	var word strings.Builder
	var quote rune
	started, escape := false, false
	for _, r := range input {
		switch {
		case escape:
			if quote == '"' && !strings.ContainsRune("\"\\$`\n", r) {
				word.WriteRune('\\')
			}
			if r != '\n' {
				word.WriteRune(r)
				started = true
			}
			escape = false
		case r == '\\' && quote != '\'':
			escape = true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, started = r, true
		case unicode.IsSpace(r):
			if started {
				args = append(args, word.String())
				word.Reset()
				started = false
			}
		default:
			word.WriteRune(r)
			started = true
		}
	}
	if quote != 0 || escape {
		return nil, fmt.Errorf("unfinished quote or escape in command arguments")
	}
	if started {
		args = append(args, word.String())
	}
	return args, nil
}

type turnLabel struct {
	*EscalationMetadata
	SessionID  string `json:"session_id"`
	Turn       int    `json:"turn"`
	Verdict    string `json:"verdict,omitempty"`
	IdealNote  string `json:"ideal_note,omitempty"`
	PinnedEval bool   `json:"pinned_eval,omitempty"`
	EvalRule   string `json:"eval_rule,omitempty"`
}

type labelDoneMsg string

var labelCredential = regexp.MustCompile(`(?i)\b((?:authorization|token|password|passwd|client[_-]?secret|api[_-]?key|(?:access|refresh|id)[_-]?token|secret)["']?\s*[=:]\s*)(?:bearer\s+|basic\s+)?(?:"[^"]*"|'[^']*'|[^\s,;&]+)`)

func (m *TUI) labelTurn(name, arg string) tea.Cmd {
	note := normalizeLabelNote(arg)
	label := turnLabel{}
	kind := ""
	switch name {
	case "/bad", "/baddog":
		if note == "" {
			m.system("usage: " + name + " <reason>")
			return nil
		}
		kind, label.Verdict = "bad", "bad"
	case "/good", "/gooddog":
		kind, label.Verdict = "gold", "gold"
	case "/pin":
		if note == "" {
			m.system("usage: /pin <rule>")
			return nil
		}
		kind, label.PinnedEval = "pin", true
	}

	agent := m.opts.Agent
	agent.mu.Lock()
	model, turn := agent.model, agent.turn
	agent.mu.Unlock()
	label.Turn = turn
	label.SessionID = m.labelSessionID()
	provider := agent.Provider
	secrets := agent.labelSecrets()

	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		client, _ := labelClient(ctx, provider, model)
		safeNote := scrubLabelNote(note, secrets, client)
		if label.PinnedEval {
			label.EvalRule = safeNote
		} else {
			label.IdealNote = safeNote
		}

		local, saved := saveTurnLabel(ctx, client, label)
		if !saved {
			return labelDoneMsg("could not save label; retry the command")
		}
		destination := ""
		if local {
			destination = " (saved locally)"
		}
		confirmation := fmt.Sprintf("labeled %s · session %s turn %d%s", kind, label.SessionID, label.Turn, destination)
		if safeNote != "" {
			confirmation += ": " + truncateLine(safeNote, 100)
		}
		return labelDoneMsg(confirmation)
	}
}

func normalizeLabelNote(arg string) string {
	// Flatten pasted lines and remove terminal escapes before scrubbing.
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, ansi.Strip(arg)))
}

func (m *TUI) labelSessionID() string {
	if log := m.opts.Agent.Session; log != nil {
		return log.ID
	}
	if m.labelSession == "" {
		m.labelSession = NewSessionID()
	}
	return m.labelSession
}

func (a *Agent) labelSecrets() []string {
	secrets := ProviderSecrets(a.Provider)
	if a.Tools != nil {
		secrets = append(secrets, a.Tools.secrets()...)
	}
	return secrets
}

func labelClient(ctx context.Context, provider Provider, model string) (*Client, error) {
	switch p := provider.(type) {
	case *Client:
		return p, nil
	case *scopedInference:
		scope, _, err := p.scope(model)
		if err != nil {
			return nil, err
		}
		return p.client(ctx, scope)
	}
	return nil, nil
}

func scrubLabelNote(note string, secrets []string, client *Client) string {
	if client != nil {
		secrets = append(secrets, client.APIKey)
	}
	return Scrub(labelCredential.ReplaceAllString(note, "${1}"+redacted), secrets...)
}

func saveTurnLabel(ctx context.Context, client *Client, label turnLabel) (local, saved bool) {
	if client != nil && client.postLabel(ctx, label) {
		return false, true
	}
	return true, appendLocalLabel(label)
}

// Keep the fallback private and write each JSONL record with one append.
func appendLocalLabel(label turnLabel) bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	dir := filepath.Join(home, ".hev", "labels")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return false
	}
	line, err := json.Marshal(label)
	if err != nil {
		return false
	}
	f, err := os.OpenFile(filepath.Join(dir, "labels.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return false
	}
	_, writeErr := f.Write(append(line, '\n'))
	syncErr := f.Sync()
	closeErr := f.Close()
	return writeErr == nil && syncErr == nil && closeErr == nil
}

type modelPicker struct {
	cancel  context.CancelFunc
	loading bool
	models  []GatewayModel
	cursor  int
	note    string
}

type modelCatalogMsg struct {
	picker *modelPicker
	models []GatewayModel
	err    error
}

func (m *TUI) openModelPicker() tea.Cmd {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	picker := &modelPicker{cancel: cancel, loading: true}
	m.modelPicker = picker
	provider, model := m.opts.Agent.Provider, m.opts.Agent.Model()
	return func() tea.Msg {
		defer cancel()
		msg := modelCatalogMsg{picker: picker}
		switch p := provider.(type) {
		case *Client:
			msg.models, msg.err = p.Models(ctx)
		case *scopedInference:
			var scope KeyScope
			scope, _, msg.err = p.scope(model)
			if msg.err == nil {
				var client *Client
				client, msg.err = p.client(ctx, scope)
				if msg.err == nil {
					msg.models, msg.err = client.Models(ctx)
				}
			}
		default:
			msg.models = defaultGatewayModels()
		}
		return msg
	}
}

func (m *TUI) loadModelCatalog(msg modelCatalogMsg) {
	picker := m.modelPicker
	if picker == nil || picker != msg.picker {
		return
	}
	picker.loading = false
	if msg.err != nil {
		picker.note = msg.err.Error()
	}
	picker.models = append(msg.models, GatewayModel{ID: autoModel, Description: "Route each turn automatically"})
	active := m.opts.Agent.Model()
	for i, model := range picker.models {
		if withModelAlias(active, model.ID) == active {
			picker.cursor = i
			break
		}
	}
}

func (m *TUI) closeModelPicker() {
	if m.modelPicker != nil {
		m.modelPicker.cancel()
		m.modelPicker = nil
	}
}

func (m *TUI) switchModel(alias string) {
	if err := m.opts.Agent.setModel(alias); err != nil {
		m.system(err.Error())
		return
	}
	m.scroll = 0
	model := m.opts.Agent.Model()
	m.routedModel = ""
	m.opts.Agent.Session.Write(Record{Type: "model", Model: model, Provider: m.opts.Agent.ProviderFor(model)})
	m.system("model set to " + model)
}

func (m *TUI) updateModelPicker(msg tea.KeyMsg) {
	picker := m.modelPicker
	if msg.Type == tea.KeyEsc || msg.Type == tea.KeyCtrlC {
		m.closeModelPicker()
		return
	}
	if len(picker.models) == 0 {
		return
	}
	switch msg.String() {
	case "up", "k":
		picker.cursor = max(0, picker.cursor-1)
	case "down", "j":
		picker.cursor = min(len(picker.models)-1, picker.cursor+1)
	case "enter":
		alias := picker.models[picker.cursor].ID
		m.closeModelPicker()
		m.switchModel(alias)
	}
}

func (m *TUI) modelPickerView(width, height int) string {
	picker := m.modelPicker
	lines := []string{"Gateway models"}
	if picker.loading {
		lines = append(lines, "Loading models…")
	} else {
		if picker.note != "" {
			lines = append(lines, picker.note)
		}
		active := m.opts.Agent.Model()
		rows := min(len(picker.models), max(1, height-len(lines)-1))
		start := min(max(0, picker.cursor-rows+1), len(picker.models)-rows)
		for i, model := range picker.models[start : start+rows] {
			cursor := "  "
			if start+i == picker.cursor {
				cursor = "› "
			}
			line := cursor + model.ID
			if withModelAlias(active, model.ID) == active {
				line += " (active)"
			}
			for _, label := range []string{model.Tier, model.Description} {
				if label != "" {
					line += " · " + label
				}
			}
			lines = append(lines, line)
		}
	}
	hint := "Esc close"
	if len(picker.models) > 0 {
		hint = "↑/↓ or j/k move · Enter select · Esc close"
	}
	lines = append(lines, hint)
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, width, "…")
	}
	return strings.Join(lines, "\n")
}
