package choose

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/hev/kit/internal/redact"
)

const maxBody = 64 << 10

type Client struct {
	Config      Config
	signedInKey string
}

type RouteRequest struct {
	Prompt     string   `json:"prompt"`
	Candidates []string `json:"candidates"`
	Context    string   `json:"context"`
}

type RouteResult struct {
	Choice         string  `json:"choice"`
	Confidence     float64 `json:"confidence"`
	Model          string  `json:"model"`
	LatencyMS      int64   `json:"latency_ms"`
	Fallback       bool    `json:"fallback"`
	FallbackReason string  `json:"fallback_reason"`
}

type ToolGuardRequest struct {
	Prompt  string `json:"prompt,omitempty"`
	Tool    string `json:"tool"`
	Args    string `json:"args"`
	Context string `json:"context"`
}

type ToolGuardResult struct {
	Decision   string  `json:"decision"`
	Reason     string  `json:"reason"`
	Confidence float64 `json:"confidence"`
	Model      string  `json:"model"`
	LatencyMS  int64   `json:"latency_ms"`
}

func (c *Client) Route(ctx context.Context, req RouteRequest) (RouteResult, error) {
	started := time.Now()
	fallback := func(reason string) (RouteResult, error) {
		result := RouteResult{Choice: c.Config.Fallback, LatencyMS: time.Since(started).Milliseconds(), Fallback: true, FallbackReason: reason}
		if _, _, _, ok := Candidate(result.Choice); !ok {
			return result, errors.New(reason)
		}
		return result, nil
	}
	if !c.Config.Enabled {
		return fallback("choose is disabled")
	}
	cfg := c.Config
	if req.Candidates != nil {
		cfg.Candidates = req.Candidates
	}
	if err := cfg.Validate(); err != nil {
		return fallback(err.Error())
	}
	req.Candidates = cfg.Candidates
	req.Context = joinContext(cfg.Rules, req.Context)
	token, err := c.token()
	if err != nil {
		return fallback(err.Error())
	}
	req.Prompt = redact.HideKitKeys(req.Prompt, token)
	req.Context = redact.HideKitKeys(req.Context, token)
	var result RouteResult
	err = c.post(ctx, token, struct {
		Mode string `json:"mode"`
		RouteRequest
	}{"route", req}, &result)
	if err != nil {
		return fallback(err.Error())
	}
	if !slices.Contains(req.Candidates, result.Choice) {
		return fallback("choose returned an unlisted candidate")
	}
	result.Fallback, result.FallbackReason = false, ""
	result.Model = Scrub(result.Model, token)
	result.LatencyMS = time.Since(started).Milliseconds()
	return result, nil
}

func (c *Client) ToolGuard(ctx context.Context, req ToolGuardRequest) (ToolGuardResult, error) {
	var result ToolGuardResult
	if !c.Config.Enabled {
		return result, errors.New("choose is disabled")
	}
	if err := c.Config.Validate(); err != nil {
		return result, err
	}
	if strings.TrimSpace(req.Tool) == "" {
		return result, errors.New("tool_guard requires a tool")
	}
	started := time.Now()
	req.Context = joinContext(c.Config.Rules, req.Context)
	token, err := c.token()
	if err != nil {
		return result, err
	}
	err = c.post(ctx, token, struct {
		Mode string `json:"mode"`
		ToolGuardRequest
	}{"tool_guard", req}, &result)
	if err != nil {
		return ToolGuardResult{}, err
	}
	switch result.Decision {
	case "allow", "confirm", "block":
		result.Reason = Scrub(result.Reason, token)
		result.Model = Scrub(result.Model, token)
		result.LatencyMS = time.Since(started).Milliseconds()
		return result, nil
	default:
		return ToolGuardResult{}, errors.New("choose returned an invalid tool_guard decision")
	}
}

func joinContext(rules, extra string) string {
	if rules == "" || extra == "" {
		return rules + extra
	}
	return rules + "\n\n" + extra
}

func (c *Client) token() (string, error) {
	if c.Config.TokenEnv != "" || c.Config.TokenFile != "" {
		if c.Config.TokenEnv != "" {
			if token := strings.TrimSpace(os.Getenv(c.Config.TokenEnv)); token != "" {
				return token, nil
			}
		}
		if c.Config.TokenFile != "" {
			path := c.Config.TokenFile
			if relative, ok := strings.CutPrefix(path, "~/"); ok {
				home, _ := os.UserHomeDir()
				path = filepath.Join(home, relative)
			}
			info, err := os.Stat(path)
			if err == nil && info.Mode().IsRegular() && info.Size() <= maxBody {
				file, err := os.Open(path)
				if err == nil {
					defer file.Close()
					b, err := io.ReadAll(io.LimitReader(file, maxBody+1))
					if token := strings.TrimSpace(string(b)); err == nil && len(b) <= maxBody && token != "" {
						return token, nil
					}
				}
			}
		}
		return "", errors.New("configured choose bearer token is unavailable")
	}
	return c.signedInKey, nil
}

func (c *Client) post(ctx context.Context, token string, payload, result any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return errors.New("cannot encode choose request")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Config.Endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("cannot create choose request")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	timeout, _ := c.Config.duration()
	httpClient := http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := httpClient.Do(req)
	if err != nil {
		var timedOut interface{ Timeout() bool }
		if errors.As(err, &timedOut) && timedOut.Timeout() {
			return errors.New("choose request timed out")
		}
		return errors.New("choose gateway unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("choose gateway returned an unsuccessful status")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil || len(data) > maxBody || json.Unmarshal(data, result) != nil {
		return errors.New("choose gateway returned an unreadable response")
	}
	return nil
}

var localPath = regexp.MustCompile(`(?i)(?:[a-z]:[\\/]|\\\\|/)(?:[^\s"'<>|]+[\\/])+[^\s"'<>|]*`)

// Match labeled values even when their format is unknown or their entropy is low.
var credentialAssignment = regexp.MustCompile(`(?i)(\b(?:[a-z0-9]+[_-])*(?:password|passwd|secret|credential|api[_ -]?key|(?:access|auth|bearer|refresh)[_ -]?token)["']?\s*[:=]\s*)[^\r\n]+`)

func Scrub(text string, token string) string {
	var salt [32]byte
	rand.Read(salt[:])
	scrubber, err := redact.New(salt[:])
	if err != nil {
		return "[REDACTED]"
	}
	text = redact.HideKitKeys(text, token)
	text = redact.SlackCredentials(text)
	text = credentialAssignment.ReplaceAllString(text, "${1}[REDACTED]")
	text, _ = scrubber.Text(text)
	return localPath.ReplaceAllString(text, "[REDACTED]")
}
