package foh

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	tea "github.com/charmbracelet/bubbletea"
)

const defaultEscalationModel = "claude-opus-5.5"

// Turn IDs are scoped to the session, as in turnLabel.Turn and Record.Turn.
type EscalationMetadata struct {
	FromTurn  int    `json:"escalated_from_turn_id"`
	FromModel string `json:"escalated_from_model"`
	ToModel   string `json:"escalated_to_model"`
	Reason    string `json:"reason"`
}

type completedTurn struct {
	id    int
	model string
}

func safeEscalationModel(model string, secrets []string) string {
	if strings.HasPrefix(model, scopedModelPrefix) {
		model = model[strings.LastIndexByte(model, '/')+1:]
	}
	if !validChatModel(model) || Scrub(model, secrets...) != model {
		return redacted
	}
	return model
}

// Paths in free-form reasons are private, including quoted paths with spaces.
var escalationPath = regexp.MustCompile(`(?i)(^|[\s=([:"'])("([a-z]:[\\/]|~?/|\\\\)[^"]*"|'([a-z]:[\\/]|~?/|\\\\)[^']*'|([a-z]:[\\/]|~?/|\\\\)[^\s"']+)`)

func splitEscalationArg(arg string) (string, string) {
	if i := strings.IndexFunc(arg, unicode.IsSpace); i >= 0 {
		return arg[:i], strings.TrimSpace(arg[i:])
	}
	return arg, ""
}

func (m *TUI) escalate(arg string) tea.Cmd {
	if m.busy {
		m.system("wait for the current turn to finish before /escalate")
		return nil
	}
	target := defaultEscalationModel
	reason := arg
	flag, rest := splitEscalationArg(arg)
	if flag == "--model" {
		target, reason = splitEscalationArg(rest)
	}
	reason = normalizeLabelNote(reason)
	if reason == "" {
		reason = "escalated"
	}

	agent := m.opts.Agent
	if target == autoModel || safeEscalationModel(target, agent.labelSecrets()) != target || !validChatModel(target) {
		m.system("usage: /escalate [--model <gateway alias>] [why]")
		return nil
	}
	agent.mu.Lock()
	prior := agent.completed
	history := slices.Clone(agent.history)
	active := agent.model
	agent.mu.Unlock()
	if prior.id == 0 {
		m.system("complete a user turn in this session before /escalate")
		return nil
	}
	start := slices.IndexFunc(history, func(msg Message) bool {
		return msg.turn == prior.id && msg.Role == "user"
	})
	end := -1
	for i, msg := range slices.Backward(history) {
		if msg.turn == prior.id && msg.Role == "assistant" {
			end = i
			break
		}
	}
	if start < 0 || end <= start || strings.TrimSpace(history[start].Content) == "" {
		m.system("/escalate requires a completed answer and its original user prompt in history")
		return nil
	}
	session := m.labelSessionID()
	m.system("Checking the escalation model")
	return m.launchAgentTurn(func(ctx context.Context, live string, emit func(Event)) {
		agent.retryEscalated(ctx, session, active, target, reason, prior, history, start, end, live, emit)
	})
}

func (a *Agent) retryEscalated(ctx context.Context, session, active, target, reason string, prior completedTurn, history []Message, start, end int, live string, emit func(Event)) {
	defer a.takeSteers()
	preflight, cancel := context.WithTimeout(ctx, 10*time.Second)
	client, err := labelClient(preflight, a.Provider, active)
	var models []GatewayModel
	if err == nil && client != nil {
		models, err = client.loadModels(preflight)
	}
	cancel()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		emit(Event{Kind: EventNotice, Text: "could not check the escalation catalog; check the gateway connection and try again"})
		return
	}

	secrets := a.labelSecrets()
	if client != nil {
		secrets = append(secrets, client.APIKey)
	}
	if safeEscalationModel(target, secrets) != target || (models != nil && !slices.ContainsFunc(models, func(model GatewayModel) bool { return model.ID == target })) {
		emit(Event{Kind: EventNotice, Text: "escalation target unavailable; run /model to find an advertised alias and retry with /escalate --model <alias>"})
		return
	}

	reason = capText(escalationPath.ReplaceAllString(scrubLabelNote(reason, secrets, nil), "${1}"+redacted), maxRecordContent)
	meta := &EscalationMetadata{FromTurn: prior.id, FromModel: safeEscalationModel(prior.model, secrets), ToModel: target, Reason: reason}
	label := turnLabel{SessionID: session, Turn: prior.id, Verdict: "bad", IdealNote: reason, PinnedEval: true, EvalRule: reason, EscalationMetadata: meta}
	saveCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	local, saved := saveTurnLabel(saveCtx, client, label)
	cancel()
	switch {
	case !saved:
		emit(Event{Kind: EventNotice, Text: "warning: could not save the bad label and pinned eval"})
	case local && client != nil && strings.HasPrefix(client.APIKey, "hev_"):
		emit(Event{Kind: EventNotice, Text: "warning: gateway label write failed; saved the bad label and pinned eval locally"})
	}
	if ctx.Err() != nil {
		return
	}

	emit(Event{Kind: EventNotice, Text: "Retrying on " + target})
	// Preserve the audit trace and replace the exchange only in model history.
	retryHistory := append(slices.Clone(history[:start]), history[end+1:]...)
	a.mu.Lock()
	a.history = retryHistory
	a.model = withModelAlias(active, target)
	a.mu.Unlock()

	turn := a.nextTurn()
	err = a.runAttempt(ctx, turn, history[start].Content, live, meta, emit)
	a.mu.Lock()
	a.model = active
	if err != nil {
		a.history = history
		a.completed = prior
	}
	a.mu.Unlock()
	if err == nil {
		a.Session.Write(Record{Type: "escalation_done", Turn: turn})
	}
}
