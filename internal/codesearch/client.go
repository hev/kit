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

var (
	ErrUnavailable       = errors.New("code service unavailable or access denied")
	errSearchUnavailable = errors.New("code search unavailable (check the snapshot and Layer embedding provider)")
	errWorkerWarming     = errors.New("Layer embedding worker warming up or temporarily unavailable (retry after 5 seconds)")
)

// Client uses the existing Layer bearer transport. It never follows redirects,
// logs requests, or returns untrusted response/error bodies on failure.
type Client struct {
	Endpoint, Key string
	HTTP          *http.Client
}

func (c Client) containsKey(values ...string) bool {
	for _, value := range values {
		if c.Key != "" && strings.Contains(value, c.Key) {
			return true
		}
	}
	return false
}

func (c Client) Post(ctx context.Context, route string, in, out any) error {
	u, e := url.Parse(c.Endpoint)
	if e != nil || u.User != nil || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" || u.Hostname() == "" {
		return ErrUnavailable
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")) {
		return ErrUnavailable
	}
	if strings.TrimSpace(c.Key) == "" || c.Key == "local" || strings.Contains(c.Key, "://") || len(c.Key) > 4096 {
		return ErrUnavailable
	}
	data, e := json.Marshal(in)
	if e != nil || len(data) > MaxSnapshotBytes {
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
	if resp.StatusCode == http.StatusServiceUnavailable {
		if q, ok := in.(searchRequest); ok && (q.Mode == "hybrid" || q.Mode == "vector") {
			// Git v1 also uses 503 for missing snapshots. Only the worker
			// response carries this hint. Never echo headers or retry here.
			if after := resp.Header.Values("Retry-After"); len(after) == 1 && after[0] == "5" {
				return errWorkerWarming
			}
			return errSearchUnavailable
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ErrUnavailable
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, MaxSnapshotBytes+1))
	if e != nil || len(b) > MaxSnapshotBytes || bytes.Contains(b, []byte(c.Key)) {
		return ErrUnavailable
	}
	if out == nil {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if dec.Decode(out) != nil || dec.Decode(new(any)) != io.EOF {
		return ErrUnavailable
	}
	return nil
}
