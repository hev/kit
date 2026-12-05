package foh

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Message is one OpenAI-compatible chat message.
type Message struct {
	turn       int        // local history provenance for retry boundaries
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
}

// ToolCall is an assistant request to run a tool.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall names the tool and carries its JSON arguments.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// ToolSpec advertises a tool to the model.
type ToolSpec struct {
	Type     string       `json:"type"`
	Function FunctionSpec `json:"function"`
}

// FunctionSpec is a tool's name, description and JSON Schema parameters.
type FunctionSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// Usage is the token accounting the provider reports for one request.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	CachedTokens     int `json:"cached_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens"`
	ReasoningTokens  int `json:"reasoning_tokens"`
}

func (u *Usage) UnmarshalJSON(data []byte) error {
	type totals Usage
	wire := struct {
		*totals
		Prompt struct {
			Cached  *int `json:"cached_tokens"`
			Written *int `json:"cache_write_tokens"`
		} `json:"prompt_tokens_details"`
		Completion struct {
			Reasoning *int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	}{totals: (*totals)(u)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Prompt.Cached != nil {
		u.CachedTokens = *wire.Prompt.Cached
	}
	if wire.Prompt.Written != nil {
		u.CacheWriteTokens = *wire.Prompt.Written
	}
	if wire.Completion.Reasoning != nil {
		u.ReasoningTokens = *wire.Completion.Reasoning
	}
	return nil
}

// ChatRequest is one streamed completion request.
type ChatRequest struct {
	Model           string     `json:"model"`
	Messages        []Message  `json:"messages"`
	Tools           []ToolSpec `json:"tools,omitempty"`
	ReasoningEffort string     `json:"reasoning_effort,omitempty"`
	// PromptProfile and WorkspaceContext are sent only for hev core aliases,
	// which the gateway serves with its own system profile.
	PromptProfile    string            `json:"prompt_profile,omitempty"`
	WorkspaceContext *WorkspaceContext `json:"workspace_context,omitempty"`
}

// ChatResult is an assembled streamed response.
type ChatResult struct {
	Model          string
	Content        string
	ToolCalls      []ToolCall
	FinishReason   string
	GatewayModel   string
	GatewayAdapter string
	Usage          Usage
}

// Delta is one streamed piece of a response: text, reasoning text or a tool
// call fragment.
type Delta struct {
	Text      string
	Reasoning string // streamed reasoning (thinking) text, when the model shares it
	ToolName  string // set when a tool call starts
}

const (
	// DefaultRequestTimeout bounds one streamed completion end to end.
	DefaultRequestTimeout = 5 * time.Minute
	maxSSELine            = 4 << 20
	maxErrorBody          = 4 << 10
	maxResponseBytes      = 32 << 20
)

// Client is a streaming client for the FOH inference gateway.
type Client struct {
	BaseURL string
	APIKey  string
	HTTP    *http.Client
	Timeout time.Duration
}

func NewClient(baseURL, key string) *Client {
	return &Client{BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"), APIKey: strings.TrimSpace(key)}
}

func (*Client) ID() string { return "gateway" }

func (c *Client) Secrets() []string { return []string{c.APIKey} }

func validGatewayModel(model string) bool {
	return model == summaryModel || (model != autoModel && validChatModel(model))
}

func (c *Client) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return DefaultRequestTimeout
}

func (c *Client) httpClient() *http.Client {
	client := http.Client{}
	if c.HTTP != nil {
		client = *c.HTTP
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	if err := validateClientTarget(c.BaseURL, c.APIKey); err != nil {
		return nil, c.scrub(err)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, body)
	if err != nil {
		return nil, c.scrub(err)
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	return req, nil
}

const (
	webSearchTimeout     = 20 * time.Second
	maxWebSearchResponse = 128 << 10
)

type WebSearchRequest struct {
	Query          string   `json:"query"`
	NumResults     int      `json:"num_results"`
	IncludeDomains []string `json:"include_domains,omitempty"`
	ExcludeDomains []string `json:"exclude_domains,omitempty"`
}

type WebSearchResponse struct {
	Query   string            `json:"query"`
	Results []WebSearchResult `json:"results"`
}

type WebSearchResult struct {
	Title         string `json:"title"`
	URL           string `json:"url"`
	PublishedDate string `json:"published_date"`
	Text          string `json:"text"`
}

// Gateway tools accept only the hosted gateway origin or a loopback gateway.
func validateToolGatewayOrigin(baseURL string) error {
	if err := validateHostedBaseURL(baseURL); err != nil {
		return err
	}
	u, _ := url.Parse(strings.TrimSpace(baseURL))
	hosted, _ := url.Parse(DefaultKitServiceURL)
	if isLoopbackHost(u.Hostname()) ||
		(strings.EqualFold(u.Hostname(), hosted.Hostname()) && u.Scheme == "https" && (u.Port() == "" || u.Port() == "443")) {
		return nil
	}
	return errors.New("refusing to send gateway credentials to an untrusted origin")
}

// WebSearch queries the configured gateway within a fixed deadline.
func (c *Client) WebSearch(ctx context.Context, search WebSearchRequest) (WebSearchResponse, error) {
	var result WebSearchResponse
	if err := validateClientTarget(c.BaseURL, c.APIKey); err != nil {
		return result, c.scrub(err)
	}
	if !strings.HasPrefix(c.APIKey, "hev_") {
		return result, c.scrub(errors.New("web search requires a Club Kit gateway key"))
	}
	if err := validateToolGatewayOrigin(c.BaseURL); err != nil {
		return result, c.scrub(err)
	}
	search.Query = strings.TrimSpace(search.Query)
	if search.NumResults == 0 {
		search.NumResults = 5
	}
	if search.Query == "" || search.NumResults < 1 || search.NumResults > 10 {
		return result, c.scrub(errors.New("web search requires a non-empty query and num_results from 1 to 10"))
	}
	search = scrubWebSearchRequest(search, c.APIKey)
	body, err := json.Marshal(search)
	if err != nil {
		return result, c.scrub(err)
	}

	ctx, cancel := context.WithTimeout(ctx, webSearchTimeout)
	defer cancel()
	req, err := c.newRequest(ctx, http.MethodPost, "/v1/web/search", bytes.NewReader(body))
	if err != nil {
		return result, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return result, c.scrub(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return result, c.scrub(webSearchStatusError(resp.StatusCode))
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxWebSearchResponse+1))
	if err != nil {
		return result, c.scrub(err)
	}
	if len(data) > maxWebSearchResponse {
		return result, c.scrub(errors.New("web search response exceeds size limit"))
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return WebSearchResponse{}, c.scrub(errors.New("invalid web search response"))
	}
	result.Query = Scrub(result.Query, c.APIKey)
	for i := range result.Results {
		item := &result.Results[i]
		item.Title = Scrub(item.Title, c.APIKey)
		item.URL = Scrub(item.URL, c.APIKey)
		item.PublishedDate = Scrub(item.PublishedDate, c.APIKey)
		item.Text = Scrub(item.Text, c.APIKey)
	}
	return result, nil
}

func webSearchStatusError(status int) error {
	switch status {
	case http.StatusUnauthorized:
		return errors.New("web search authorization failed (HTTP 401). Run hev login to sign in again")
	case http.StatusPaymentRequired:
		return errors.New("web search budget exceeded or billing required (HTTP 402)")
	case http.StatusNotFound, http.StatusBadGateway, http.StatusServiceUnavailable:
		return fmt.Errorf("web search unavailable (HTTP %d)", status)
	}
	if status >= 300 && status < 400 {
		return fmt.Errorf("web search redirect refused (HTTP %d)", status)
	}
	return fmt.Errorf("web search failed (HTTP %d)", status)
}

// GatewayModel is a selectable alias advertised by the inference gateway.
type GatewayModel struct {
	ID          string `json:"id"`
	Tier        string `json:"tier"`
	Description string `json:"description"`
	Default     bool   `json:"default,omitempty"`
	// ContextLength is optional OpenRouter-style metadata; when present it
	// overrides the built-in context window for the status bar's context meter.
	ContextLength int `json:"context_length,omitempty"`
}

func defaultGatewayModels() []GatewayModel {
	return []GatewayModel{
		{ID: "hev-core-mantle", Tier: "mantle", Description: "Fast responses for everyday tasks"},
		{ID: "hev-core-outer", Tier: "outer", Description: "Balanced speed and capability"},
		{ID: "hev-core-inner", Tier: "inner", Description: "For more demanding tasks"},
	}
}

// Models lists chat aliases, using the built-in tiers when the catalog is unavailable.
func (c *Client) Models(ctx context.Context) ([]GatewayModel, error) {
	models, err := c.loadModels(ctx)
	if err == nil && len(models) == 0 {
		return defaultGatewayModels(), nil
	}
	return models, err
}

// loadModels returns nil when unavailable and a non-nil slice for a loaded catalog.
func (c *Client) loadModels(ctx context.Context) ([]GatewayModel, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := c.newRequest(ctx, http.MethodGet, "/v1/inference/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, nil
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound, resp.StatusCode == http.StatusTooManyRequests, resp.StatusCode >= 500:
		return nil, nil
	case resp.StatusCode != http.StatusOK:
		// Gateway diagnostics can contain credentials or sensitive request details.
		return nil, fmt.Errorf("gateway model catalog: HTTP %d", resp.StatusCode)
	}
	const maxCatalogBytes = 256 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
	if err != nil {
		return nil, nil
	}
	var catalog struct {
		Data []GatewayModel `json:"data"`
	}
	if len(body) > maxCatalogBytes || json.Unmarshal(body, &catalog) != nil || catalog.Data == nil {
		return nil, errors.New("invalid gateway model catalog")
	}
	models := catalog.Data[:0]
	seen := make(map[string]bool)
	for _, model := range catalog.Data {
		if model.ID == autoModel || !validChatModel(model.ID) || Scrub(model.ID, c.APIKey) != model.ID || seen[model.ID] {
			continue
		}
		seen[model.ID] = true
		model.Tier = catalogLabel(model.Tier, c.APIKey)
		model.Description = catalogLabel(model.Description, c.APIKey)
		models = append(models, model)
	}
	return models, nil
}

const (
	autoModel         = "auto"
	autoFallbackModel = "hev-core-mantle-0-0"
	chooseTimeout     = 5 * time.Second
)

func (c *Client) routeModel(ctx context.Context, prompt string) string {
	candidates := []string{"hev-core-inner-0-0", "hev-core-outer-0-0", autoFallbackModel}
	fallback := autoFallbackModel
	if c == nil {
		return fallback
	}
	models, _ := c.loadModels(ctx)
	if models != nil {
		candidates = slices.DeleteFunc(candidates, func(id string) bool {
			return !slices.ContainsFunc(models, func(model GatewayModel) bool { return model.ID == id })
		})
		if !slices.Contains(candidates, fallback) {
			for _, model := range models {
				if model.Default || model.Tier == "default" {
					fallback = model.ID
					break
				}
			}
		}
	}
	if len(candidates) == 0 {
		return fallback
	}

	// Keep routing diagnostics private. Only an exact candidate can leave this method as a choice.
	body, _ := json.Marshal(struct {
		Mode       string   `json:"mode"`
		Prompt     string   `json:"prompt"`
		Candidates []string `json:"candidates"`
	}{"route", prompt, candidates})
	req, err := c.newRequest(ctx, http.MethodPost, "/v1/choose", bytes.NewReader(body))
	if err != nil {
		return fallback
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	client := c.httpClient()
	if client.Timeout == 0 || client.Timeout > chooseTimeout {
		client.Timeout = chooseTimeout
	}
	resp, err := client.Do(req)
	if err != nil {
		return fallback
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fallback
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody+1))
	var result struct {
		Choice string `json:"choice"`
	}
	if err == nil && len(data) <= maxErrorBody && json.Unmarshal(data, &result) == nil && slices.Contains(candidates, result.Choice) {
		return result.Choice
	}
	return fallback
}

func catalogLabel(text, key string) string {
	text = strings.Join(strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r)
	}), " ")
	return Scrub(text, key)
}

// postLabel reports whether the gateway accepted the label. A failed request
// falls back to disk, so response bodies and transport errors stay out of the UI.
func (c *Client) postLabel(ctx context.Context, label turnLabel) bool {
	if !strings.HasPrefix(c.APIKey, "hev_") {
		return false
	}
	body, err := json.Marshal(label)
	if err != nil {
		return false
	}
	req, err := c.newRequest(ctx, http.MethodPost, "/v1/labels", bytes.NewReader(body))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode/100 == 2
}

func (c *Client) scrub(err error) error { return scrubErr(err, c.APIKey) }

// extractErrorCode returns the gateway's flat string error code, as in
// {"error":"invalid_prompt_profile","message":"..."}.
func extractErrorCode(b []byte) string {
	var flat struct {
		Error any `json:"error"`
	}
	if json.Unmarshal(b, &flat) == nil {
		if code, ok := flat.Error.(string); ok {
			return strings.TrimSpace(code)
		}
		if nested, ok := flat.Error.(map[string]any); ok {
			if code, ok := nested["code"].(string); ok {
				return strings.TrimSpace(code)
			}
		}
	}
	return ""
}

// Gateway codes for a refused hev core profile request.
var profileErrorCodes = []string{"invalid_prompt_profile", "invalid_workspace_context", "system_message_not_allowed"}

var errProfileNotApplied = errors.New("club kit inference: the gateway did not confirm the " + GatewayPromptProfile +
	" prompt profile for hev core; it may be older than this hev kit. Update the gateway; hev kit does not fall back to a client system prompt")

func extractErrorMessage(b []byte) string {
	var nested struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &nested) == nil && strings.TrimSpace(nested.Error.Message) != "" {
		return strings.TrimSpace(nested.Error.Message)
	}
	var flat struct {
		Message string `json:"message"`
		Error   string `json:"error"`
		Detail  string `json:"detail"`
	}
	if json.Unmarshal(b, &flat) == nil {
		for _, s := range []string{flat.Message, flat.Error, flat.Detail} {
			if s = strings.TrimSpace(s); s != "" {
				return s
			}
		}
	}
	return strings.TrimSpace(string(b))
}

// statusError reads a bounded, scrubbed error body. Upstream model and
// provider identity is removed from gateway messages.
func (c *Client) statusError(resp *http.Response, profiled bool) error {
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody+1))
	msg, code := "", ""
	if err == nil && len(b) <= maxErrorBody {
		msg = scrubUpstream(extractErrorMessage(b))
		code = extractErrorCode(b)
	}
	if profiled && resp.StatusCode == http.StatusBadRequest && slices.Contains(profileErrorCodes, code) {
		return c.scrub(fmt.Errorf("club kit inference: %s: the gateway refused the %s prompt profile request (%s); update hev kit or the gateway. hev kit does not fall back to a client system prompt for hev core",
			resp.Status, GatewayPromptProfile, code))
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return c.scrub(fmt.Errorf("club kit inference: %s: redirect refused to protect credentials", resp.Status))
	}
	detail := ""
	if msg != "" {
		detail = " (" + msg + ")"
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return c.scrub(fmt.Errorf("club kit inference: %s: invalid, revoked, or expired hev_ key; run `hev login` to sign in again%s", resp.Status, detail))
	case http.StatusPaymentRequired:
		return c.scrub(fmt.Errorf("club kit inference: %s: organization inference budget exhausted or billing required%s", resp.Status, detail))
	case http.StatusForbidden:
		return c.scrub(fmt.Errorf("club kit inference: %s: organization inference disabled, suspended, or missing inference entitlement%s", resp.Status, detail))
	default:
		return c.scrub(fmt.Errorf("club kit inference: %s: %s", resp.Status, msg))
	}
}

type streamDelta struct {
	Content string `json:"content"`
	// Reasoning text arrives as reasoning_content (DeepSeek-style) or
	// reasoning (OpenRouter-style, a string; other shapes are ignored).
	ReasoningContent string          `json:"reasoning_content"`
	Reasoning        json.RawMessage `json:"reasoning"`
	ToolCalls        []struct {
		Index    int    `json:"index"`
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
}

// reasoningText is the frame's reasoning text, or "" when it carries none.
func (d streamDelta) reasoningText() string {
	if d.ReasoningContent != "" {
		return d.ReasoningContent
	}
	var s string
	if len(d.Reasoning) > 0 && json.Unmarshal(d.Reasoning, &s) == nil {
		return s
	}
	return ""
}

// streamChunk deliberately has no model field: frames may carry an upstream id.
type streamChunk struct {
	Choices []struct {
		Delta        streamDelta `json:"delta"`
		FinishReason *string     `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Stream sends req with stream=true and assembles the SSE response, calling
// onDelta with safe text as frames arrive and tool names after assembly.
func (c *Client) Stream(ctx context.Context, req ChatRequest, onDelta func(Delta)) (ChatResult, error) {
	if req.Model == "" {
		req.Model = DefaultModel
	}
	if !validGatewayModel(req.Model) {
		return ChatResult{}, errors.New("unsupported FOH model")
	}
	if err := validateEffort(req.ReasoningEffort); err != nil {
		return ChatResult{}, err
	}
	if err := validateChatInput(req.Messages); err != nil {
		return ChatResult{}, err
	}
	// hev core is served with the gateway-owned profile. The client never
	// sends its own system prompt there, and never silently downgrades to one.
	profiled := usesGatewayProfile(req.Model)
	if profiled {
		for _, m := range req.Messages {
			if m.Role == "system" || m.Role == "developer" {
				return ChatResult{}, errors.New("refusing to send a client system message to hev core: the gateway manages the " + GatewayPromptProfile + " profile")
			}
		}
		var wc WorkspaceContext
		if req.WorkspaceContext != nil {
			wc = *req.WorkspaceContext
		}
		wc = wc.Sanitized(c.APIKey)
		req.PromptProfile = GatewayPromptProfile
		req.WorkspaceContext = nil
		if !wc.IsZero() {
			req.WorkspaceContext = &wc
		}
	} else {
		req.PromptProfile, req.WorkspaceContext = "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()
	body, err := json.Marshal(struct {
		ChatRequest
		Stream        bool `json:"stream"`
		StreamOptions any  `json:"stream_options"`
	}{req, true, map[string]bool{"include_usage": true}})
	if err != nil {
		return ChatResult{}, err
	}
	hreq, err := c.newRequest(ctx, http.MethodPost, "/v1/inference/chat/completions", bytes.NewReader(body))
	if err != nil {
		return ChatResult{}, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "text/event-stream")
	resp, err := c.httpClient().Do(hreq)
	if err != nil {
		return ChatResult{}, c.scrub(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return ChatResult{}, c.statusError(resp, profiled)
	}
	if profiled && resp.Header.Get(promptProfileHeader) != GatewayPromptProfile {
		return ChatResult{}, errProfileNotApplied
	}
	// Consume only public gateway aliases. The response model is always the
	// alias requested; upstream ids in headers or SSE frames are ignored.
	res := ChatResult{Model: req.Model}
	if alias := resp.Header.Get("X-Hev-Model"); validGatewayModel(alias) && scrubUpstream(alias) == alias {
		res.GatewayModel = Scrub(alias, c.APIKey)
	}
	if !profiled {
		// The adapter names the upstream provider, which hev core keeps private.
		res.GatewayAdapter = Scrub(scrubUpstream(resp.Header.Get("X-Hev-Adapter")), c.APIKey)
	}
	var text strings.Builder
	redactor := streamRedactor{key: c.APIKey}
	emitText := func(s string) {
		if s != "" {
			text.WriteString(s)
			if onDelta != nil {
				onDelta(Delta{Text: s})
			}
		}
	}
	// Reasoning has its own redactor so a key split across reasoning frames
	// is caught; it is flushed before answer text so the two never interleave.
	thinking := streamRedactor{key: c.APIKey}
	emitReasoning := func(s string) {
		if s != "" && onDelta != nil {
			onDelta(Delta{Reasoning: s})
		}
	}
	flushReasoning := func() {
		emitReasoning(thinking.write("", true))
		thinking = streamRedactor{key: c.APIKey}
	}
	calls := map[int]*ToolCall{}
	sc := bufio.NewScanner(io.LimitReader(resp.Body, maxResponseBytes))
	sc.Buffer(make([]byte, 64<<10), maxSSELine)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue // comments, event names, blanks
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var ch streamChunk
		if err := json.Unmarshal([]byte(data), &ch); err != nil {
			continue
		}
		if ch.Error != nil {
			return res, c.scrub(fmt.Errorf("club kit inference: %s", scrubUpstream(ch.Error.Message)))
		}
		if ch.Usage != nil {
			res.Usage = *ch.Usage
		}
		for _, choice := range ch.Choices {
			if s := choice.Delta.reasoningText(); s != "" {
				emitReasoning(thinking.write(s, false))
			}
			if s := choice.Delta.Content; s != "" {
				flushReasoning()
				emitText(redactor.write(s, false))
			}
			for _, tc := range choice.Delta.ToolCalls {
				call := calls[tc.Index]
				if call == nil {
					call = &ToolCall{Type: "function"}
					calls[tc.Index] = call
				}
				if tc.ID != "" {
					call.ID = tc.ID
				}
				if tc.Function.Name != "" {
					call.Function.Name += tc.Function.Name
				}
				call.Function.Arguments += tc.Function.Arguments
			}
			if choice.FinishReason != nil {
				res.FinishReason = Scrub(*choice.FinishReason, c.APIKey)
			}
		}
	}
	if err := sc.Err(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return res, c.scrub(fmt.Errorf("club kit inference: stream: %w", ctxErr))
		}
		return res, c.scrub(fmt.Errorf("club kit inference: stream: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return res, c.scrub(fmt.Errorf("club kit inference: stream: %w", err))
	}
	flushReasoning()
	emitText(redactor.write("", true))
	res.Content = text.String()
	idx := make([]int, 0, len(calls))
	for i := range calls {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for n, i := range idx {
		call := *calls[i]
		if call.ID == "" {
			call.ID = fmt.Sprintf("call_%d", n)
		}
		if call.Function.Arguments == "" {
			call.Function.Arguments = "{}"
		}
		call.ID = Scrub(call.ID, c.APIKey)
		call.Function.Name = Scrub(call.Function.Name, c.APIKey)
		call.Function.Arguments = Scrub(call.Function.Arguments, c.APIKey)
		if onDelta != nil && call.Function.Name != "" {
			onDelta(Delta{ToolName: call.Function.Name})
		}
		res.ToolCalls = append(res.ToolCalls, call)
	}
	return res, nil
}

// ErrTimeout reports whether err is a deadline expiry.
func ErrTimeout(err error) bool { return errors.Is(err, context.DeadlineExceeded) }
