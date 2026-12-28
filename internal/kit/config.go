package kit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/hev/kit/internal/secrets"
	"github.com/hev/kit/pkg/kitapi"
)

// KitConfig is the optional [kit] sign-in table in ~/.hev/config.toml.
type KitConfig struct {
	Service string `toml:"service"`
	API     string `toml:"api"`
	Key     string `toml:"key"`
}

const (
	DefaultKitServiceURL = "https://kit.hevmind.com"
	DefaultModel         = "hev-core"
	summaryModel         = "hev-core-summarize"
)

// DefaultDocsURL is where the harness fetches its own documentation.
// Overridable at build time via -ldflags or at runtime via HEV_DOCS_URL / [kit].docs_url.
var DefaultDocsURL = "https://hevkit.com/docs"

// Config is the optional [kit] table in ~/.hev/config.toml.
type Config struct {
	Model           string      `toml:"model"`
	Effort          string      `toml:"effort"`
	BaseURL         string      `toml:"base_url"`
	APIKeyRef       string      `toml:"api_key_ref"`
	SystemPrompt    string      `toml:"system_prompt"`
	DocsURL         string      `toml:"docs_url"`
	KeyScopes       []KeyScope  `toml:"key_scopes"`
	Local           LocalConfig `toml:"local"`
	localConfigured bool
	// Kit holds the sign-in fields (service, api, key) from the [kit] table.
	Kit KitConfig `toml:"-"`
}

// ConfigPath is HEV_CONFIG or ~/.hev/config.toml.
func ConfigPath() string {
	if p := os.Getenv("HEV_CONFIG"); p != "" {
		return p
	}
	return filepath.Join(homeDir(), ".hev", "config.toml")
}

func homeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return h
}

// LoadConfig reads [kit] from path (ConfigPath when empty).
// A missing file or table is an empty Config. Errors never carry the path or any value.
func LoadConfig(path string) (Config, error) {
	if path == "" {
		path = ConfigPath()
	}
	var file struct {
		Kit struct {
			Config
			Service string `toml:"service"`
			API     string `toml:"api"`
			Key     string `toml:"key"`
		} `toml:"kit"`
	}
	md, err := toml.DecodeFile(path, &file)
	if errors.Is(err, os.ErrNotExist) {
		return Config{}, nil
	}
	if err != nil {
		var p toml.ParseError
		if errors.As(err, &p) {
			return Config{}, fmt.Errorf("invalid hev kit configuration at line %d", p.Position.Line)
		}
		return Config{}, errors.New("could not read hev kit configuration")
	}
	for _, key := range md.Undecoded() {
		if len(key) > 2 && key[0] == "kit" && key[1] == "local" {
			return Config{}, fmt.Errorf("unknown field %q in [kit.local]", Scrub(key[2], file.Kit.Key, os.Getenv("HEV_KIT_LOCAL_API_KEY")))
		}
		if len(key) > 2 && key[0] == "kit" && key[1] == "key_scopes" {
			return Config{}, fmt.Errorf("unknown field %q in [[kit.key_scopes]]", Scrub(key[2], file.Kit.Key))
		}
		// Old configuration may still contain settings for the removed providers.
		if len(key) > 1 && key[0] == "kit" && key[1] != "codex" && key[1] != "summary_model" {
			return Config{}, fmt.Errorf("unknown field %q in [kit]", Scrub(key[1], file.Kit.Key))
		}
	}
	cfg := file.Kit.Config
	cfg.Kit = KitConfig{Service: file.Kit.Service, API: file.Kit.API, Key: file.Kit.Key}
	cfg.localConfigured = md.IsDefined("kit", "local")
	if err := cfg.validateLocal(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (c Config) resolvedKitServiceURL(allowEnvService bool) string {
	var candidates []string
	if allowEnvService {
		candidates = append(candidates, os.Getenv("HEV_KIT_SERVICE"))
	}
	candidates = append(candidates, c.Kit.API, c.Kit.Service)
	for _, v := range candidates {
		if v = strings.TrimSpace(v); v != "" {
			return strings.TrimRight(v, "/")
		}
	}
	return DefaultKitServiceURL
}

func isHostedInferenceKey(key string) bool {
	k := strings.TrimSpace(key)
	return strings.HasPrefix(k, "hev_") || strings.HasPrefix(k, "hvl_")
}

func isLegacyKitKey(key string) bool {
	return strings.HasPrefix(strings.TrimSpace(key), "hk_")
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func validateHostedBaseURL(rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme == "" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return errors.New("club kit inference: invalid base URL")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	for _, domain := range []string{"openrouter.ai", "openai.com", "chatgpt.com", "anthropic.com", "googleapis.com"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return errors.New("refusing to send gateway credentials to a third-party inference provider")
		}
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(host) {
			return nil
		}
		return errors.New("club kit inference: plain http:// is only allowed for loopback hosts (localhost, 127.0.0.1, [::1]); use https://")
	default:
		return errors.New("club kit inference: unsupported URL scheme (use https://)")
	}
}

func validateClientTarget(baseURL, key string) error {
	key = strings.TrimSpace(key)
	if isLegacyKitKey(key) {
		return ErrLegacyKitKey
	}
	if key == "" {
		return ErrNoAPIKey
	}
	if !isHostedInferenceKey(key) || !kitapi.ValidKey(key) {
		return errors.New("inference requires a Club Kit or Layer key")
	}
	return validateHostedBaseURL(baseURL)
}

var (
	gatewayAliasPattern = regexp.MustCompile(`^[a-z][a-z0-9]*(?:[.-][a-z0-9]+)*$`)
	errChatModel        = errors.New("unsupported hev kit model: use a gateway alias such as hev-core, or local/<model>")
)

// The gateway owns the alias catalog. Limit user selections to plain alias
// names so they cannot name another provider or expose a credential.
func validChatModel(model string) bool {
	return len(model) <= 64 && model != summaryModel && gatewayAliasPattern.MatchString(model) && Scrub(model) == model
}

var errReasoningEffort = errors.New("unsupported reasoning effort: use none, low, medium, high, or empty for the default")

func validateEffort(effort string) error {
	switch effort {
	case "", "none", "low", "medium", "high":
		return nil
	default:
		return errReasoningEffort
	}
}

// ResolveModel validates startup selection, including explicit credential scopes.
func (c Config) ResolveModel(flag string) (string, error) {
	model := DefaultModel
	explicit := false
	for _, candidate := range []string{flag, os.Getenv("HEV_KIT_MODEL"), c.Model} {
		if strings.HasPrefix(strings.TrimSpace(candidate), LocalModelPrefix) && candidate != strings.TrimSpace(candidate) {
			return "", errChatModel
		}
		if candidate = strings.TrimSpace(candidate); candidate != "" {
			model = candidate
			explicit = true
			break
		}
	}
	if strings.HasPrefix(model, LocalModelPrefix) {
		if !validLocalModelWithKey(model, os.Getenv("HEV_KIT_LOCAL_API_KEY")) {
			return "", errChatModel
		}
		return model, nil
	}
	if !explicit && c.localEnabled() && !c.hostedConfigured() {
		local, err := c.localClient(context.Background())
		if err != nil {
			return "", err
		}
		models, err := local.Models(context.Background())
		if err != nil {
			return "", err
		}
		return models[0].ID, nil
	}
	if len(c.KeyScopes) > 0 {
		if len(c.KeyScopes) == 1 && validChatModel(model) {
			return scopedModelPrefix + c.KeyScopes[0].Name + "/" + model, nil
		}
		// Continue accepting a bare scope selector as shorthand for hev-core.
		if selector, ok := strings.CutPrefix(model, scopedModelPrefix); ok && !strings.Contains(selector, "/") {
			model += "/" + DefaultModel
		}
		if _, alias, err := selectScope(c.KeyScopes, model); err == nil && validChatModel(alias) {
			return model, nil
		}
		return "", ErrScopeSelection
	}
	if !validChatModel(model) {
		return "", errChatModel
	}
	return model, nil
}

// ResolveSecretRef reads a secret reference through hev secrets. Tests replace it.
var ResolveSecretRef = func(ctx context.Context, ref string) (string, error) {
	return resolveSecretRef(ctx, ref, time.Hour, 0)
}

func resolveSecretRef(ctx context.Context, ref string, ttl, callerWait time.Duration) (string, error) {
	uri, err := secrets.ExpandRef(ref)
	if err != nil {
		return "", err
	}
	refs := []secrets.Ref{{Name: "KIT_API_KEY", URI: uri, TTL: ttl}}
	values, err := secrets.ResolveWith(ctx, refs, secrets.Options{Caller: secrets.DefaultCaller("hev kit"), Notice: io.Discard, CallerWait: callerWait})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(values["KIT_API_KEY"]), nil
}

var (
	ErrNoAPIKey     = errors.New("no inference API key: set HEV_API_KEY, configure [kit].api_key_ref, sign in with hev login, or configure [kit.local] / HEV_KIT_LOCAL_BASE_URL")
	ErrLegacyKitKey = errors.New("legacy Club Kit keys cannot authorize inference: run hev login to obtain a gateway key")
)

// Gateway resolves the credential and its gateway. Scoped mode verifies
// account and workspace independently for each selected credential.
func (c Config) Gateway(ctx context.Context) (Provider, error) {
	if err := c.validateLocal(); err != nil {
		return nil, err
	}
	var local *LocalClient
	if c.localEnabled() {
		var err error
		local, err = c.localClient(ctx)
		if err != nil {
			return nil, err
		}
		if !c.hostedConfigured() {
			return local, nil
		}
	}
	var hosted Provider
	var err error
	if len(c.KeyScopes) > 0 {
		hosted, err = c.ScopedInference()
	} else {
		hosted, err = c.AccountGateway(ctx)
	}
	if err != nil {
		return nil, err
	}
	if local != nil {
		return &providerRouter{local: local, hosted: hosted}, nil
	}
	return hosted, nil
}

// AccountGateway resolves the default gateway without selecting an inference model scope.
func (c Config) AccountGateway(ctx context.Context) (*Client, error) {
	client, err := c.accountGateway(ctx)
	if err != nil {
		return nil, err
	}
	if err := validateClientTarget(client.BaseURL, client.APIKey); err != nil {
		return nil, err
	}
	return client, nil
}

// accountGateway resolves credentials without imposing inference-only key rules.
func (c Config) accountGateway(ctx context.Context) (*Client, error) {
	key := strings.TrimSpace(os.Getenv("HEV_API_KEY"))
	fromEnv := key != ""
	if key == "" && strings.TrimSpace(c.APIKeyRef) != "" {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var err error
		key, err = ResolveSecretRef(ctx, strings.TrimSpace(c.APIKeyRef))
		if err != nil || strings.TrimSpace(key) == "" {
			return nil, errors.New("could not resolve [kit].api_key_ref")
		}
	}
	if key == "" {
		key = strings.TrimSpace(c.Kit.Key)
	}
	base := c.resolvedKitServiceURL(fromEnv)
	for _, override := range []string{os.Getenv("HEV_KIT_BASE_URL"), c.BaseURL} {
		if override = strings.TrimSpace(override); override != "" {
			base = override
			break
		}
	}
	base = strings.TrimSuffix(strings.TrimRight(base, "/"), "/v1/inference")
	return NewClient(base, key), nil
}

// ResolvedDocsURL returns the documentation base URL from HEV_DOCS_URL,
// [kit].docs_url, or DefaultDocsURL.
func (c Config) ResolvedDocsURL() string {
	if v := strings.TrimSpace(os.Getenv("HEV_DOCS_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	if v := strings.TrimSpace(c.DocsURL); v != "" {
		return strings.TrimRight(v, "/")
	}
	return strings.TrimRight(DefaultDocsURL, "/")
}

// DocsLLMsURL derives the /llms.txt index URL for the configured docs URL.
func (c Config) DocsLLMsURL() string {
	u := c.ResolvedDocsURL()
	if strings.HasSuffix(u, "/docs") {
		return strings.TrimSuffix(u, "/docs") + "/llms.txt"
	}
	return u + "/llms.txt"
}

// secretEnv lists variables kept out of tool subprocesses.
var secretEnv = []string{"OPENROUTER_API_KEY", "HEV_API_KEY", "HEVLAYER_API_KEY", "HEV_KIT_LOCAL_API_KEY"}
