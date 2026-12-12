package usage

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"sort"
	"time"
)

const claudeEndpoint = "https://api.anthropic.com/api/oauth/usage"

func sampleClaude(ctx context.Context, o Options, now time.Time) Harness {
	home := o.ClaudeHome
	if home == "" {
		home = filepath.Join(o.Home, ".claude")
	}
	if !o.Refresh {
		raw, e := readBounded(filepath.Join(home, "usage.json"))
		if e == nil {
			h := parseClaude(raw, now)
			if st, e := fileTime(filepath.Join(home, "usage.json")); e == nil {
				h.SampledAt = st
			}
			return h
		}
		return failed("claude", "unavailable", "cached quota unavailable; use --refresh", now)
	}
	raw, e := readBounded(filepath.Join(home, ".credentials.json"))
	if e != nil {
		return failed("claude", "unavailable", "OAuth credentials unavailable", now)
	}
	var creds struct {
		OAuth struct {
			Token   string `json:"accessToken"`
			Expires int64  `json:"expiresAt"`
		} `json:"claudeAiOauth"`
	}
	if json.Unmarshal(raw, &creds) != nil || creds.OAuth.Token == "" || creds.OAuth.Expires <= now.UnixMilli() {
		return failed("claude", "unavailable", "OAuth credentials unavailable or expired", now)
	}
	return fetchClaude(ctx, &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, claudeEndpoint, creds.OAuth.Token, now)
}
func fetchClaude(ctx context.Context, client *http.Client, endpoint, token string, now time.Time) Harness {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if e != nil {
		return failed("claude", "error", "quota request failed", now)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	resp, e := client.Do(req)
	if e != nil {
		return failed("claude", "error", "quota request failed", now)
	}
	defer resp.Body.Close()
	if resp.StatusCode == 429 {
		return failed("claude", "rate_limited", "quota request rate limited", now)
	}
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return failed("claude", "unavailable", "OAuth credentials unavailable or expired", now)
	}
	if resp.StatusCode != 200 {
		return failed("claude", "error", "quota request failed", now)
	}
	raw, e := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if e != nil || len(raw) > maxBytes {
		return failed("claude", "error", "quota response exceeds limits", now)
	}
	return parseClaude(raw, now)
}
func parseClaude(raw []byte, now time.Time) Harness {
	var v map[string]json.RawMessage
	if json.Unmarshal(raw, &v) != nil {
		return failed("claude", "error", "invalid quota response", now)
	}
	keys := []string{}
	for key := range v {
		if key == "five_hour" || key == "seven_day" || len(key) > 10 && key[:10] == "seven_day_" {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	h := failed("claude", "ok", "", now)
	for _, id := range keys {
		if string(v[id]) == "null" {
			continue
		}
		var b struct {
			Used  *float64 `json:"utilization"`
			Reset string   `json:"resets_at"`
		}
		if json.Unmarshal(v[id], &b) != nil || b.Used == nil || *b.Used < 0 || *b.Used > 100 || len(h.Buckets) >= maxBuckets {
			return failed("claude", "error", "invalid quota response", now)
		}
		window := "weekly"
		if id == "five_hour" {
			window = "5h"
		}
		reset := ""
		active := true
		if b.Reset != "" {
			t, e := time.Parse(time.RFC3339, b.Reset)
			if e != nil {
				return failed("claude", "error", "invalid quota response", now)
			}
			if t.Unix() > 0 {
				reset = t.UTC().Format(time.RFC3339)
				active = t.After(now)
			} else {
				active = false
			}
		}
		h.Buckets = append(h.Buckets, Bucket{ID: id, Group: "subscription", Name: id, Window: window, Remaining: 100 - *b.Used, ResetAt: reset, Active: active})
	}
	if len(h.Buckets) == 0 {
		return failed("claude", "unavailable", "cached quota unavailable", now)
	}
	return h
}
