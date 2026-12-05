package foh

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// EventKind names an agent loop event.
type EventKind int

const (
	EventText          EventKind = iota // streamed assistant text
	EventToolStart                      // a tool call is about to run
	EventToolResult                     // a tool call finished
	EventSteer                          // a steer was injected
	EventUsage                          // token usage for one request
	EventDone                           // the user turn finished
	EventError                          // the turn failed
	EventNotice                         // status for the operator
	EventRoute                          // concrete alias chosen for an auto turn
	EventReasoning                      // streamed reasoning (thinking) text
	EventReasoningDone                  // the model stopped reasoning; Elapsed is set
)

// Event is one typed loop event for the TUI or --once output.
type Event struct {
	Kind   EventKind
	Text   string
	Call   ToolCall
	Result ToolResult
	Model  string
	Usage  Usage
	Err    error
	// Elapsed is how long the model reasoned (EventReasoningDone).
	Elapsed time.Duration
}

const (
	// DefaultMaxSteps bounds model requests in one user turn.
	DefaultMaxSteps = 50
	// MaxHistory bounds the messages kept in a thread.
	MaxHistory = 400
	steerQueue = 16
)

// SteerPrefix marks an injected steer in the thread.
const SteerPrefix = "[steer from the user, mid-turn] "

// Agent is the streaming multi-turn loop.
type Agent struct {
	Provider Provider
	Tools    *Toolset
	Session  *SessionLog
	MaxSteps int
	// LiveContext snapshots the workspace for each user turn. hev core
	// requests carry it as the gateway's structured workspace_context; other
	// aliases see its Text in the newest user message.
	LiveContext func() WorkspaceContext

	mu        sync.Mutex
	model     string
	effort    string
	system    string
	history   []Message
	turn      int
	steer     chan string
	completed completedTurn
}

// NewAgent returns a loop on model with the given system prompt.
func NewAgent(p Provider, tools *Toolset, model, system string) *Agent {
	a := &Agent{Provider: p, Tools: tools, model: model, system: system, steer: make(chan string, steerQueue)}
	if tools != nil {
		switch gateway := p.(type) {
		case *Client:
			tools.Register(tools.webSearchTool(gateway.WebSearch))
			tools.Register(tools.imageGenTool(gateway.generateImage))
		case *scopedInference:
			tools.Register(tools.webSearchTool(func(ctx context.Context, req WebSearchRequest) (WebSearchResponse, error) {
				return gateway.webSearch(ctx, a.Model(), req)
			}))
			tools.Register(tools.imageGenTool(func(ctx context.Context, req imageGenRequest) (imageGenResponse, error) {
				return gateway.generateImage(ctx, a.Model(), req)
			}))
		}
	}
	return a
}

// Model is the active model.
func (a *Agent) Model() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.model
}

// setModel changes the alias within the current gateway and credential scope.
func (a *Agent) setModel(alias string) error {
	if !validChatModel(alias) {
		return errChatModel
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.model = withModelAlias(a.model, alias)
	return nil
}

// Effort is the requested reasoning effort. Empty uses the gateway default.
func (a *Agent) Effort() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.effort
}

// SetEffort changes reasoning effort for subsequent requests.
func (a *Agent) SetEffort(effort string) error {
	if err := validateEffort(effort); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.effort = effort
	return nil
}

func withModelAlias(model, alias string) string {
	if i := strings.LastIndexByte(model, '/'); strings.HasPrefix(model, scopedModelPrefix) && i >= len(scopedModelPrefix) {
		return model[:i+1] + alias
	}
	return alias
}

// ProviderFor names the gateway serving the session.
func (a *Agent) ProviderFor(_ string) string {
	if a.Provider == nil {
		return ""
	}
	return a.Provider.ID()
}

// System is the active system prompt.
func (a *Agent) System() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.system
}

// SetSystem replaces the system prompt for later requests (/reload).
func (a *Agent) SetSystem(s string) {
	a.mu.Lock()
	a.system = s
	a.mu.Unlock()
}

// History returns a copy of the thread.
func (a *Agent) History() []Message {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Message(nil), a.history...)
}

// LoadHistory replaces the thread history with resumed messages (capped at MaxHistory).
func (a *Agent) LoadHistory(msgs []Message) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(msgs) > MaxHistory {
		msgs = msgs[len(msgs)-MaxHistory:]
	}
	a.history = append([]Message(nil), msgs...)
	turns := 0
	for _, m := range a.history {
		if m.Role == "user" {
			turns++
		}
	}
	a.turn = turns
	a.completed = completedTurn{}
}

// Reset clears the thread (/clear).
func (a *Agent) Reset() {
	a.mu.Lock()
	a.history = nil
	a.completed = completedTurn{}
	a.mu.Unlock()
}

// Steer queues a message that lands at the next tool boundary of a running
// turn. It reports false when the queue is full.
func (a *Agent) Steer(msg string) bool {
	if strings.TrimSpace(msg) == "" {
		return false
	}
	select {
	case a.steer <- msg:
		return true
	default:
		return false
	}
}

func (a *Agent) takeSteers() []string {
	var out []string
	for {
		select {
		case s := <-a.steer:
			out = append(out, s)
		default:
			return out
		}
	}
}

func (a *Agent) append(msgs ...Message) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.history = append(a.history, msgs...)
	if len(a.history) > MaxHistory {
		// Drop whole exchanges from the front so tool results stay paired.
		cut := len(a.history) - MaxHistory
		for cut < len(a.history) && a.history[cut].Role != "user" {
			cut++
		}
		a.history = append([]Message(nil), a.history[cut:]...)
	}
}

func (a *Agent) request(live WorkspaceContext) ChatRequest {
	return a.requestFor(a.Model(), live)
}

// requestFor builds the request for model. hev core aliases are served with
// the gateway-owned GatewayPromptProfile: the request names the profile,
// carries the sanitized WorkspaceContext and has no client system message.
// Every other alias keeps the locally composed system prompt and the live
// context in the newest user message. Stored history is never rewritten.
func (a *Agent) requestFor(model string, live WorkspaceContext) ChatRequest {
	secrets := ProviderSecrets(a.Provider)
	a.mu.Lock()
	defer a.mu.Unlock()
	gateway := usesGatewayProfile(model)
	msgs := make([]Message, 0, len(a.history)+1)
	if a.system != "" && !gateway {
		msgs = append(msgs, Message{Role: "system", Content: a.system})
	}
	msgs = append(msgs, a.history...)
	req := ChatRequest{Model: model, Messages: msgs, ReasoningEffort: a.effort}
	if gateway {
		live.Model = modelAlias(model)
		ctx := live.Sanitized(secrets...)
		req.PromptProfile = GatewayPromptProfile
		req.WorkspaceContext = &ctx
	} else if text := live.Text(); text != "" {
		// Keep the first system message and all stored history independent of
		// the current workspace snapshot. Only the newest user message carries it.
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == "user" {
				msgs[i].Content = "[Current workspace context]\n" + text + "\n\n[User message]\n" + msgs[i].Content
				break
			}
		}
	}
	if a.Tools != nil {
		req.Tools = a.Tools.Specs()
	}
	return req
}

// GatewayContext is the sanitized workspace_context the next hev core
// request would carry, for /prompt.
func (a *Agent) GatewayContext() WorkspaceContext {
	var live WorkspaceContext
	if a.LiveContext != nil {
		live = a.LiveContext()
	}
	model := a.Model()
	live.Model = modelAlias(model)
	return live.Sanitized(ProviderSecrets(a.Provider)...)
}

// UsesGatewayProfile reports whether the active model is served with the
// gateway-managed profile instead of the local system prompt.
func (a *Agent) UsesGatewayProfile() bool { return usesGatewayProfile(a.Model()) }

// syncSecrets hands every provider credential loaded so far (including
// refreshed tokens) to the session log and the tool scrubber.
func (a *Agent) syncSecrets() {
	for _, v := range ProviderSecrets(a.Provider) {
		a.Session.AddSecret(v)
		a.Tools.AddSecret(v)
	}
}

func (a *Agent) injectSteers(steers []string, turn int, emit func(Event)) {
	for _, s := range steers {
		a.append(Message{Role: "user", Content: SteerPrefix + s})
		a.Session.Write(Record{Type: "steer", Turn: turn, Role: "user", Content: s})
		emit(Event{Kind: EventSteer, Text: s})
	}
}

// Run executes one user turn: stream, run tools, inject steers between tool
// calls, and repeat until the model answers without tool calls.
func (a *Agent) Run(ctx context.Context, user string, emit func(Event)) error {
	return a.run(ctx, user, "", emit)
}

func (a *Agent) nextTurn() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.turn++
	return a.turn
}

func (a *Agent) run(ctx context.Context, user, workspace string, emit func(Event)) error {
	return a.runTurn(ctx, a.nextTurn(), user, workspace, emit)
}

func (a *Agent) runTurn(ctx context.Context, turn int, user, workspace string, emit func(Event)) error {
	return a.runAttempt(ctx, turn, user, workspace, nil, emit)
}

func (a *Agent) runAttempt(ctx context.Context, turn int, user, workspace string, escalation *EscalationMetadata, emit func(Event)) error {
	a.mu.Lock()
	a.completed = completedTurn{}
	a.mu.Unlock()
	if emit == nil {
		emit = func(Event) {}
	}
	defer func() {
		if ctx.Err() != nil {
			a.takeSteers()
		}
	}()
	cur := a.Model()
	fail := func(err error) error {
		if escalation != nil {
			if errors.Is(err, context.Canceled) {
				err = context.Canceled
			} else {
				err = errors.New("escalation retry failed; check your connection and model availability")
			}
		}
		return a.fail(turn, cur, err, emit)
	}
	if err := validateTextInput(user); err != nil {
		return fail(err)
	}
	if escalation == nil && cur == withModelAlias(cur, autoModel) {
		preflight, cancel := context.WithTimeout(ctx, chooseTimeout)
		client, _ := labelClient(preflight, a.Provider, cur)
		cancel()
		alias := client.routeModel(ctx, user)
		cur = withModelAlias(cur, alias)
		emit(Event{Kind: EventRoute, Model: alias})
	}
	var live WorkspaceContext
	if a.LiveContext != nil {
		live = a.LiveContext()
	}
	for _, line := range strings.Split(workspace, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			live.Activity = append(live.Activity, line)
		}
	}
	a.syncSecrets()
	a.append(Message{Role: "user", Content: user, turn: turn})
	a.Session.Write(Record{Type: "user", Turn: turn, Role: "user", Content: user, Model: cur, Provider: a.ProviderFor(cur), EscalationMetadata: escalation})
	steps := a.MaxSteps
	if steps <= 0 {
		steps = DefaultMaxSteps
	}
	for step := 0; step < steps; step++ {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		req := a.requestFor(cur, live)
		thought := newReasoningClock(emit)
		res, err := a.Provider.Stream(ctx, req, func(d Delta) {
			if d.Reasoning != "" {
				thought.reason(d.Reasoning)
			}
			if d.Text != "" || d.ToolName != "" {
				thought.answer()
			}
			if d.Text != "" {
				emit(Event{Kind: EventText, Text: d.Text})
			}
		})
		thought.finish(res.Usage.ReasoningTokens > 0)
		a.syncSecrets()
		if ctx.Err() != nil {
			return fail(ctx.Err())
		}
		if err != nil {
			return fail(err)
		}
		// Stamp the turn with the model we asked for; the provider's echoed
		// slug can carry a dated variant.
		model := req.Model
		provider := a.ProviderFor(model)
		a.append(Message{Role: "assistant", Content: res.Content, ToolCalls: res.ToolCalls, turn: turn})
		usage := res.Usage
		a.Session.Write(Record{Type: "assistant", Turn: turn, Role: "assistant", Model: model, Provider: provider, Content: res.Content, ToolCalls: res.ToolCalls, Usage: &usage, GatewayModel: res.GatewayModel, GatewayAdapter: res.GatewayAdapter})
		emit(Event{Kind: EventUsage, Usage: usage, Model: model})
		if len(res.ToolCalls) == 0 {
			if steers := a.takeSteers(); len(steers) > 0 {
				a.injectSteers(steers, turn, emit)
				continue
			}
			a.mu.Lock()
			a.completed = completedTurn{turn, model}
			a.mu.Unlock()
			emit(Event{Kind: EventDone, Model: model})
			return nil
		}
		for i, call := range res.ToolCalls {
			result := ToolResult{Content: "skipped: turn interrupted", IsError: true}
			started := ctx.Err() == nil
			if started {
				emit(Event{Kind: EventToolStart, Call: call})
				result = a.Tools.Run(ctx, call)
			}
			a.append(Message{Role: "tool", ToolCallID: call.ID, Name: call.Function.Name, Content: result.Content})
			record := Record{Type: "tool", Turn: turn, Role: "tool", Model: model, Provider: provider, ToolCallID: call.ID, ToolName: call.Function.Name, Content: result.Content, IsError: result.IsError}
			if !result.IsError && call.Function.Name == "hev_dispatch" && argField(call.Function.Arguments, "action") == "send" {
				if run, ok := extractDispatchedRun(call.Function.Arguments, result.Content); ok {
					record.DispatchOrderID = run.Label()
				}
			}
			a.Session.Write(record)
			if started {
				emit(Event{Kind: EventToolResult, Call: call, Result: result})
			}
			if ctx.Err() != nil {
				continue
			}
			steers := a.takeSteers()
			if len(steers) == 0 {
				continue
			}
			// Answer the calls the steer pre-empted so the thread stays valid.
			for _, skipped := range res.ToolCalls[i+1:] {
				msg := "skipped: the user steered before this call ran"
				a.append(Message{Role: "tool", ToolCallID: skipped.ID, Name: skipped.Function.Name, Content: msg})
				a.Session.Write(Record{Type: "tool", Turn: turn, Role: "tool", Model: model, Provider: provider, ToolCallID: skipped.ID, ToolName: skipped.Function.Name, Content: msg, IsError: true})
			}
			a.injectSteers(steers, turn, emit)
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	return fail(fmt.Errorf("stopped after %d model requests in one turn", steps))
}

func (a *Agent) fail(turn int, cur string, err error, emit func(Event)) error {
	err = scrubErr(err, ProviderSecrets(a.Provider)...)
	if errors.Is(err, context.Canceled) {
		err = fmt.Errorf("turn cancelled: %w", err)
	}
	a.Session.Write(Record{Type: "error", Turn: turn, Model: cur, Provider: a.ProviderFor(cur), Content: err.Error(), IsError: true})
	emit(Event{Kind: EventError, Err: err})
	return err
}

// reasoningClock times one request's reasoning. Reasoning text streams as
// EventReasoning; EventReasoningDone fires once, when the answer starts or
// the request ends. A model that reports reasoning tokens without sharing
// any text is timed from the request to its first answer output.
type reasoningClock struct {
	emit     func(Event)
	start    time.Time
	answered time.Time
	reasoned bool
	done     bool
}

func newReasoningClock(emit func(Event)) *reasoningClock {
	return &reasoningClock{emit: emit, start: time.Now()}
}

func (r *reasoningClock) reason(text string) {
	if r.done {
		return
	}
	if !r.reasoned {
		r.reasoned = true
		r.start = time.Now()
	}
	r.emit(Event{Kind: EventReasoning, Text: text})
}

func (r *reasoningClock) answer() {
	if r.answered.IsZero() {
		r.answered = time.Now()
	}
	if r.reasoned && !r.done {
		r.done = true
		r.emit(Event{Kind: EventReasoningDone, Elapsed: r.answered.Sub(r.start)})
	}
}

// finish closes the clock after the stream; reasoningTokens reports whether
// the usage counted reasoning the stream did not show.
func (r *reasoningClock) finish(reasoningTokens bool) {
	if r.done || (!r.reasoned && !reasoningTokens) {
		return
	}
	end := r.answered
	if end.IsZero() {
		end = time.Now()
	}
	r.done = true
	r.emit(Event{Kind: EventReasoningDone, Elapsed: end.Sub(r.start)})
}
