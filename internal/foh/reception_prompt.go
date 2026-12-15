package foh

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/hev/kit/internal/layerenv"
	"github.com/hev/kit/internal/storagemode"
	"github.com/hev/kit/pkg/kitapi"
)

const receptionTimeout = 2 * time.Second

// ReceptionPrompt is an optional gateway override. Every error leaves the
// bundled prompt usable; neither credentials nor gateway diagnostics are logged.
func (c Config) ReceptionPrompt(ctx context.Context, fallback string) string {
	ctx, cancel := context.WithTimeout(ctx, receptionTimeout)
	defer cancel()
	client, err := c.accountGateway(ctx)
	if err != nil {
		return fallback
	}
	if client.APIKey == "" {
		client = layerReceptionGateway(ctx)
	}
	if client == nil || !kitapi.ValidKey(client.APIKey) || validateHostedBaseURL(client.BaseURL) != nil {
		return fallback
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fallback
	}
	return client.receptionPrompt(ctx, home, fallback)
}

// Use the existing Layer key precedence, resolving references within the
// reception deadline rather than Layer's longer background-secret deadline.
func layerReceptionGateway(ctx context.Context) *Client {
	opts := storagemode.Options{ConfigKey: true, Peek: true}
	mode, err := storagemode.Resolve(opts)
	if err != nil || mode.Mode != storagemode.Layer {
		return nil
	}
	var key string
	_, ref := layerenv.KeyRef()
	if ref != "" && mode.Source != "HEVLAYER_API_KEY" {
		key, err = resolveSecretRef(ctx, ref, layerenv.KeyTTL, 0)
	} else {
		opts.Peek = false
		mode, err = storagemode.Resolve(opts)
		key = mode.Key
	}
	if err != nil || strings.TrimSpace(key) == "" {
		return nil
	}
	var file struct {
		Layer struct {
			Endpoint string `toml:"endpoint"`
		} `toml:"layer"`
	}
	if _, err := toml.DecodeFile(ConfigPath(), &file); err != nil && !os.IsNotExist(err) {
		return nil
	}
	endpoint := strings.TrimSpace(layerenv.Get("HEVLAYER_ENDPOINT"))
	if endpoint == "" {
		endpoint = strings.TrimSpace(file.Layer.Endpoint)
	}
	if endpoint == "" {
		endpoint = layerenv.HostedEndpoint
	}
	return NewClient(endpoint, key)
}

type receptionDocument struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
	Prompt string `json:"prompt"`
}

type receptionCache struct {
	receptionDocument
	FetchedAt time.Time `json:"fetched_at"`
}

func (d receptionDocument) valid(key string) bool {
	if d.ID == "" || strings.TrimSpace(d.Prompt) == "" ||
		strings.Contains(d.ID, key) || strings.Contains(d.Prompt, key) {
		return false
	}
	hash := sha256.Sum256([]byte(d.Prompt))
	return d.SHA256 == hex.EncodeToString(hash[:])
}

func receptionCachePath(home, endpoint string) string {
	hash := sha256.Sum256([]byte(endpoint))
	return filepath.Join(home, ".hev", "cache", "reception-prompt-"+hex.EncodeToString(hash[:])+".json")
}

func (c *Client) receptionPrompt(ctx context.Context, home, fallback string) string {
	path := receptionCachePath(home, c.BaseURL)
	var cached receptionCache
	if f, err := os.Open(path); err == nil {
		var entry receptionCache
		if json.NewDecoder(io.LimitReader(f, maxPromptPart*2)).Decode(&entry) == nil {
			cached = entry
		}
		_ = f.Close()
	}
	age := time.Since(cached.FetchedAt)
	usable := age >= 0 && age < 24*time.Hour && cached.receptionDocument.valid(c.APIKey)
	if usable && age < time.Hour {
		return cached.Prompt
	}
	stale := func() string {
		if usable {
			return cached.Prompt
		}
		return fallback
	}
	// The legacy Kit keys accepted by this endpoint cannot authorize inference.
	// Validate separately instead of using the inference-only newRequest helper.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/v1/prompts/reception", nil)
	if err != nil {
		return stale()
	}
	req.Header.Set("Authorization", "Bearer "+c.APIKey)
	req.Header.Set("Accept", "application/json")
	httpClient := c.httpClient() // Refuse redirects, including credential forwarding.
	httpClient.Timeout = receptionTimeout
	resp, err := httpClient.Do(req)
	if err != nil {
		return stale()
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		_ = os.Remove(path)
		return fallback
	}
	if resp.StatusCode != http.StatusOK {
		return stale()
	}
	var doc receptionDocument
	if json.NewDecoder(io.LimitReader(resp.Body, maxPromptPart*2)).Decode(&doc) != nil || !doc.valid(c.APIKey) {
		return stale()
	}
	writeReceptionCache(path, receptionCache{receptionDocument: doc, FetchedAt: time.Now()})
	return doc.Prompt
}

func writeReceptionCache(path string, cached receptionCache) {
	if os.MkdirAll(filepath.Dir(path), 0700) != nil {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".reception-prompt-*") // 0600 even in an existing cache directory.
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(cached)
	closeErr := f.Close()
	if err == nil && closeErr == nil {
		_ = os.Rename(f.Name(), path)
	}
}
