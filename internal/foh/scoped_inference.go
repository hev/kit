package foh

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/hev/kit/internal/secrets"
)

const (
	scopedModelPrefix   = "scope/"
	maxKeyScopes        = 8
	scopeResolveTimeout = 135 * time.Second
	scopeVerifyTimeout  = 10 * time.Second
)

var (
	ErrScopeSelection  = errors.New("select a configured account and workspace: set [foh].model or pass --model scope/<name>/hev-core (replace <name> with a [[foh.key_scopes]] name)")
	scopeNamePattern   = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	hostedTokenPattern = regexp.MustCompile(`^(hev|hvl)_[A-Za-z0-9]{32}$`)
)

// KeyScope binds a local selector to the hosted account and workspace IDs.
// APIKeyRef is resolved independently for each request.
type KeyScope struct {
	Name      string `toml:"name"`
	Account   string `toml:"account"`
	Workspace string `toml:"workspace"`
	APIKeyRef string `toml:"api_key_ref"`
}

type scopedInference struct {
	service string
	scopes  []KeyScope
	resolve func(context.Context, string) (string, error)
}

// ScopedInference routes scoped model selectors to Club Kit. It deliberately
// ignores process-level keys and generic inference endpoint overrides.
func (c Config) ScopedInference() (Provider, error) {
	if len(c.KeyScopes) == 0 || len(c.KeyScopes) > maxKeyScopes {
		return nil, errors.New("configure between one and eight hev kit key scopes")
	}
	names := make(map[string]bool)
	pairs := make(map[[2]string]bool)
	refs := make(map[string]bool)
	for _, scope := range c.KeyScopes {
		pair := [2]string{scope.Account, scope.Workspace}
		validRef := secrets.ValidRef(scope.APIKeyRef) || secrets.ValidNeutral(scope.APIKeyRef)
		if !scopeNamePattern.MatchString(scope.Name) || !validScopeID(scope.Account) || !validScopeID(scope.Workspace) || !validRef {
			return nil, errors.New("invalid hev kit key scope configuration")
		}
		if names[scope.Name] || pairs[pair] || refs[scope.APIKeyRef] {
			return nil, errors.New("ambiguous hev kit key scope configuration")
		}
		names[scope.Name], pairs[pair], refs[scope.APIKeyRef] = true, true, true
	}
	service := c.resolvedKitServiceURL(false)
	u, err := url.Parse(service)
	if err != nil || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || validateHostedBaseURL(service) != nil {
		return nil, errors.New("invalid Club Kit service URL for scoped inference")
	}
	return &scopedInference{
		service: service, scopes: append([]KeyScope(nil), c.KeyScopes...),
		resolve: func(ctx context.Context, ref string) (string, error) {
			return resolveSecretRef(ctx, ref, 0, scopeResolveTimeout)
		},
	}, nil
}

func validScopeID(id string) bool {
	return id != "" && len(id) <= 128 && strings.TrimSpace(id) == id && Scrub(id) == id
}

func (*scopedInference) ID() string { return "club-kit-scoped" }

func (p *scopedInference) scope(model string) (KeyScope, string, error) {
	return selectScope(p.scopes, model)
}

func selectScope(scopes []KeyScope, model string) (KeyScope, string, error) {
	selector, ok := strings.CutPrefix(strings.TrimSpace(model), scopedModelPrefix)
	name, upstream, hasModel := strings.Cut(selector, "/")
	if ok && hasModel && (upstream == autoModel || validGatewayModel(upstream)) {
		for _, scope := range scopes {
			if name == scope.Name {
				return scope, upstream, nil
			}
		}
	}
	return KeyScope{}, "", ErrScopeSelection
}

func (p *scopedInference) client(ctx context.Context, scope KeyScope) (*Client, error) {
	key, err := p.resolve(ctx, scope.APIKeyRef)
	switch {
	case errors.Is(err, context.Canceled):
		return nil, errors.New("Club Kit credential resolution canceled")
	case errors.Is(err, context.DeadlineExceeded):
		return nil, errors.New("timed out resolving a Club Kit credential for the selected scope")
	}
	if err != nil || !hostedTokenPattern.MatchString(key) {
		return nil, errors.New("could not resolve a Club Kit credential for the selected scope")
	}

	ctx, cancel := context.WithTimeout(ctx, scopeVerifyTimeout)
	defer cancel()
	client := NewClient(p.service, key)
	req, err := client.newRequest(ctx, http.MethodGet, "/v1/whoami", nil)
	if err != nil {
		return nil, errors.New("could not verify the selected Club Kit scope")
	}
	resp, err := client.httpClient().Do(req)
	if err != nil {
		return nil, errors.New("could not verify the selected Club Kit scope")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("Club Kit refused scope verification")
	}
	var identity struct {
		Author struct {
			ID string `json:"id"`
		} `json:"author"`
		Team struct {
			ID string `json:"id"`
		} `json:"team"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&identity); err != nil ||
		identity.Author.ID != scope.Account || identity.Team.ID != scope.Workspace {
		return nil, errors.New("Club Kit credential does not match the selected account and workspace")
	}
	return client, nil
}

func (p *scopedInference) Stream(ctx context.Context, req ChatRequest, onDelta func(Delta)) (ChatResult, error) {
	if err := validateChatInput(req.Messages); err != nil {
		return ChatResult{}, err
	}
	scope, model, err := p.scope(req.Model)
	if err != nil {
		return ChatResult{}, err
	}
	client, err := p.client(ctx, scope)
	if err != nil {
		return ChatResult{}, err
	}
	req.Model = model
	return client.Stream(ctx, req, onDelta)
}

// webSearch uses the same verified credential scope as the active model.
func (p *scopedInference) webSearch(ctx context.Context, model string, req WebSearchRequest) (WebSearchResponse, error) {
	if err := validateToolGatewayOrigin(p.service); err != nil {
		return WebSearchResponse{}, err
	}
	scope, _, err := p.scope(model)
	if err != nil {
		return WebSearchResponse{}, err
	}
	client, err := p.client(ctx, scope)
	if err != nil {
		return WebSearchResponse{}, err
	}
	return client.WebSearch(ctx, req)
}

// generateImage uses the active chat model's verified credential scope.
func (p *scopedInference) generateImage(ctx context.Context, model string, req imageGenRequest) (imageGenResponse, error) {
	if validateToolGatewayOrigin(p.service) != nil {
		return imageGenResponse{}, errors.New("image generation requires a trusted Club Kit gateway")
	}
	scope, _, err := p.scope(model)
	if err != nil {
		return imageGenResponse{}, err
	}
	client, err := p.client(ctx, scope)
	if err != nil {
		return imageGenResponse{}, err
	}
	return client.generateImage(ctx, req)
}
