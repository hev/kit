package codesearch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var ErrUnavailable = errors.New("code service unavailable or access denied")

// Client uses the existing Layer bearer transport. It never follows redirects,
// logs requests, or returns untrusted response/error bodies on failure.
type Client struct {
	Endpoint, Key string
	HTTP          *http.Client
}

func (c Client) Post(ctx context.Context, route string, in, out any) error {
	u, e := url.Parse(c.Endpoint)
	if e != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Host == "" {
		return ErrUnavailable
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")) {
		return ErrUnavailable
	}
	if c.Key == "" {
		return ErrUnavailable
	}
	data, e := json.Marshal(in)
	if e != nil || len(data) > 16<<20 {
		return ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.Endpoint, "/")+route, bytes.NewReader(data))
	if e != nil {
		return ErrUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Content-Type", "application/json")
	hc := http.Client{Timeout: 30 * time.Second}
	if c.HTTP != nil {
		hc = *c.HTTP
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, e := hc.Do(req)
	if e != nil {
		return ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ErrUnavailable
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, MaxSnapshotBytes+1))
	if e != nil || len(b) > MaxSnapshotBytes {
		return ErrUnavailable
	}
	if out != nil && json.Unmarshal(b, out) != nil {
		return ErrUnavailable
	}
	return nil
}
