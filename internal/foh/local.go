package foh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

const LocalModelPrefix = "local/"
const defaultLocalBaseURL = "http://127.0.0.1:8000/v1"
const localDiscoveryTimeout = 5 * time.Second

// LocalConfig selects a keyless-by-default OpenAI-compatible server.
type LocalConfig struct {
	Enabled        *bool    `toml:"enabled"`
	BaseURL        string   `toml:"base_url"`
	APIKeyRef      string   `toml:"api_key_ref"`
	Models         []string `toml:"models"`
	TimeoutSeconds int      `toml:"timeout_seconds"`
}

func (c Config) localBaseURL() string {
	for _, v := range []string{os.Getenv("HEV_FOH_LOCAL_BASE_URL"), c.Local.BaseURL} {
		if v = strings.TrimSpace(v); v != "" {
			return strings.TrimRight(v, "/")
		}
	}
	return defaultLocalBaseURL
}

func (c Config) localEnabled() bool {
	if c.Local.Enabled != nil {
		return *c.Local.Enabled
	}
	return strings.TrimSpace(os.Getenv("HEV_FOH_LOCAL_BASE_URL")) != "" || strings.TrimSpace(c.Local.BaseURL) != ""
}

// HasProviderConfiguration also recognizes explicitly disabled or empty local
// settings, so an intentional configuration never triggers onboarding.
func (c Config) HasProviderConfiguration() bool {
	return c.hostedConfigured() || c.localConfigured || c.Local.Enabled != nil || c.Local.BaseURL != "" || c.Local.APIKeyRef != "" || len(c.Local.Models) > 0 || c.Local.TimeoutSeconds != 0 || c.localEnabled()
}

func (c Config) hostedConfigured() bool {
	return len(c.KeyScopes) > 0 || strings.TrimSpace(os.Getenv("HEV_API_KEY")) != "" || strings.TrimSpace(c.APIKeyRef) != "" || strings.TrimSpace(c.Kit.Key) != ""
}

func validateLocalBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return errors.New("local: invalid base URL")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	for _, domain := range []string{"openrouter.ai", "openai.com", "chatgpt.com", "anthropic.com", "googleapis.com"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return errors.New("local: refusing third-party cloud inference domain")
		}
	}
	if u.Scheme == "https" {
		return nil
	}
	ip := net.ParseIP(host)
	tailscale := false
	if v := ip.To4(); v != nil {
		tailscale = v[0] == 100 && v[1] >= 64 && v[1] <= 127
	}
	if u.Scheme == "http" && (isLoopbackHost(host) || ip != nil && (ip.IsPrivate() || ip.IsLinkLocalUnicast() || tailscale) || strings.HasSuffix(host, ".local")) {
		return nil
	}
	return errors.New("local: use https:// or http:// with a loopback, private/LAN, Tailscale, or .local host")
}

// Restrict selectors to ordinary model identifiers, including organization/name.
var localModelPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./:@+\-]*$`)

func validLocalModel(model string) bool {
	name, ok := strings.CutPrefix(model, LocalModelPrefix)
	return ok && len(name) > 0 && len(model) <= 512 && localModelPattern.MatchString(name) && Scrub(model) == model
}

// The synthetic selector prefix is not part of the server's model ID. A
// common dummy API key, "local", must not reject every local selector.
func validLocalModelWithKey(model, key string) bool {
	name := strings.TrimPrefix(model, LocalModelPrefix)
	return validLocalModel(model) && Scrub(name, key) == name
}

func (c Config) validateLocal() error {
	if c.Local.TimeoutSeconds < 0 {
		return errors.New("local: timeout_seconds cannot be negative")
	}
	for _, model := range c.Local.Models {
		if !validLocalModel(normalizeLocalModel(model)) {
			return errors.New("local: invalid configured model")
		}
	}
	if c.localEnabled() {
		return validateLocalBaseURL(c.localBaseURL())
	}
	return nil
}

func normalizeLocalModel(model string) string {
	if strings.HasPrefix(model, LocalModelPrefix) {
		return model
	}
	return LocalModelPrefix + model
}

func (c Config) localClient(ctx context.Context) (*LocalClient, error) {
	if err := c.validateLocal(); err != nil {
		return nil, err
	}
	key := strings.TrimSpace(os.Getenv("HEV_FOH_LOCAL_API_KEY"))
	if key == "" && strings.TrimSpace(c.Local.APIKeyRef) != "" {
		bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var err error
		key, err = ResolveSecretRef(bounded, c.Local.APIKeyRef)
		if err != nil || strings.TrimSpace(key) == "" {
			return nil, errors.New("local: could not resolve [foh.local].api_key_ref")
		}
	}
	client := NewLocalClient(c.localBaseURL(), key)
	client.FallbackModels = append([]string(nil), c.Local.Models...)
	if c.Local.TimeoutSeconds > 0 {
		// Bound before multiplication so large config values cannot overflow Duration.
		if int64(c.Local.TimeoutSeconds) > int64((1<<63-1)/time.Second) {
			return nil, errors.New("local: timeout_seconds is too large")
		}
		client.Timeout = time.Duration(c.Local.TimeoutSeconds) * time.Second
	}
	return client, nil
}

// LocalClient speaks the standard OpenAI chat and model catalog protocol.
// HTTP and Timeout permit callers to supply a transport and request deadline.
type LocalClient struct {
	BaseURL        string
	APIKey         string
	HTTP           *http.Client
	Timeout        time.Duration
	FallbackModels []string
}

func NewLocalClient(baseURL, key string) *LocalClient {
	return &LocalClient{BaseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"), APIKey: strings.TrimSpace(key)}
}
func (*LocalClient) ID() string { return "local" }
func (c *LocalClient) Secrets() []string {
	if c.APIKey == "" {
		return nil
	}
	return []string{c.APIKey}
}
func (c *LocalClient) transport() *Client {
	return &Client{BaseURL: c.BaseURL, APIKey: c.APIKey, HTTP: c.HTTP, Timeout: c.Timeout}
}
func (c *LocalClient) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	if err := validateLocalBaseURL(c.BaseURL); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return nil, c.scrub(err)
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	return req, nil
}

// Avoid reflecting server-side file paths from diagnostics into UI/session logs.
var localErrorPath = regexp.MustCompile(`(?:[A-Za-z]:\\|/)[^\s"'<>]+`)

func (c *LocalClient) scrub(err error) error {
	if err == nil {
		return nil
	}
	msg := strings.TrimPrefix(err.Error(), "club kit inference: ")
	msg = strings.TrimPrefix(msg, "local: ")
	msg = localErrorPath.ReplaceAllString(Scrub(msg, c.APIKey), "[path]")
	return &scrubbedError{msg: "local: " + msg, err: err}
}

func (c *LocalClient) catalog(models []GatewayModel) []GatewayModel {
	var result []GatewayModel
	seen := map[string]bool{}
	for _, m := range models {
		m.ID = normalizeLocalModel(m.ID)
		if !validLocalModelWithKey(m.ID, c.APIKey) || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		result = append(result, GatewayModel{ID: m.ID, Description: "Local OpenAI-compatible model"})
	}
	return result
}

// Models bounds discovery independently of the streaming request timeout.
func (c *LocalClient) Models(ctx context.Context) ([]GatewayModel, error) {
	if err := validateLocalBaseURL(c.BaseURL); err != nil {
		return nil, c.scrub(err)
	}
	models, err := c.discoverModels(ctx)
	if err == nil && len(models) > 0 {
		return models, nil
	}
	fallback := make([]GatewayModel, 0, len(c.FallbackModels))
	for _, id := range c.FallbackModels {
		fallback = append(fallback, GatewayModel{ID: id})
	}
	if models = c.catalog(fallback); len(models) > 0 {
		return models, nil
	}
	if err == nil {
		err = errors.New("no models discovered; configure [foh.local].models or --model local/<model>")
	}
	return nil, c.scrub(err)
}
func (c *LocalClient) discoverModels(ctx context.Context) ([]GatewayModel, error) {
	ctx, cancel := context.WithTimeout(ctx, localDiscoveryTimeout)
	defer cancel()
	req, err := c.newRequest(ctx, http.MethodGet, "/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.transport().httpClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("model discovery: HTTP %d", resp.StatusCode)
	}
	const maxCatalogBytes = 256 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCatalogBytes+1))
	if err != nil {
		return nil, err
	}
	var catalog struct {
		Data []GatewayModel `json:"data"`
	}
	if len(body) > maxCatalogBytes || json.Unmarshal(body, &catalog) != nil {
		return nil, errors.New("invalid model catalog")
	}
	return c.catalog(catalog.Data), nil
}

func (c *LocalClient) Stream(ctx context.Context, req ChatRequest, onDelta func(Delta)) (ChatResult, error) {
	if !validLocalModelWithKey(req.Model, c.APIKey) {
		return ChatResult{}, errors.New("local: unsupported model")
	}
	if err := validateEffort(req.ReasoningEffort); err != nil {
		return ChatResult{}, c.scrub(err)
	}
	if err := validateChatInput(req.Messages); err != nil {
		return ChatResult{}, c.scrub(err)
	}
	model := req.Model
	req.Model = strings.TrimPrefix(req.Model, LocalModelPrefix)
	ctx, cancel := context.WithTimeout(ctx, c.transport().timeout())
	defer cancel()
	body, err := json.Marshal(struct {
		ChatRequest
		Stream        bool `json:"stream"`
		StreamOptions any  `json:"stream_options"`
	}{req, true, map[string]bool{"include_usage": true}})
	if err != nil {
		return ChatResult{}, c.scrub(err)
	}
	hreq, err := c.newRequest(ctx, http.MethodPost, "/chat/completions", bytes.NewReader(body))
	if err != nil {
		return ChatResult{}, c.scrub(err)
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", "text/event-stream")
	resp, err := c.transport().httpClient().Do(hreq)
	if err != nil {
		return ChatResult{}, c.scrub(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return ChatResult{}, c.scrub(fmt.Errorf("HTTP %d: %s", resp.StatusCode, extractErrorMessage(b)))
	}
	result, err := c.transport().readStream(ctx, resp, model, onDelta)
	result.Model = model
	return result, c.scrub(err)
}

// providerRouter keeps hosted aliases and local selectors on their own transports.
type providerRouter struct {
	local       *LocalClient
	hosted      Provider
	modelMu     sync.Mutex
	hostedModel string
}

// Remember the selected hosted scope while the picker visits a local model.
func (p *providerRouter) rememberHosted(model string) {
	if strings.HasPrefix(model, LocalModelPrefix) {
		return
	}
	p.modelMu.Lock()
	p.hostedModel = model
	p.modelMu.Unlock()
}
func (p *providerRouter) hostedSelection() string {
	p.modelMu.Lock()
	defer p.modelMu.Unlock()
	return p.hostedModel
}

func (*providerRouter) ID() string { return "gateway+local" }
func (p *providerRouter) forModel(model string) Provider {
	if strings.HasPrefix(model, LocalModelPrefix) {
		return p.local
	}
	return p.hosted
}
func (p *providerRouter) Stream(ctx context.Context, req ChatRequest, onDelta func(Delta)) (ChatResult, error) {
	return p.forModel(req.Model).Stream(ctx, req, onDelta)
}
func (p *providerRouter) Secrets() []string {
	return append(p.local.Secrets(), ProviderSecrets(p.hosted)...)
}
