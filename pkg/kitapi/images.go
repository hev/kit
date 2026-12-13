package kitapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/hev/kit/internal/blob"
)

var errImage = errors.New("trace image unavailable")

// GetTraceImage reads a digest from this client's authenticated archive.
// Neither the transcript nor the service may supply a download location.
func (c *Client) GetTraceImage(ctx context.Context, hash string) ([]byte, error) {
	return c.traceImage(ctx, http.MethodGet, hash, "", "", nil)
}

// PutTraceImage binds the upload to an already accepted block.
func (c *Client) PutTraceImage(ctx context.Context, session, block, hash string, data []byte) error {
	_, err := c.traceImage(ctx, http.MethodPut, hash, session, block, data)
	return err
}

func (c *Client) traceImage(ctx context.Context, method, hash, session, block string, data []byte) ([]byte, error) {
	if !ValidBaseURL(c.API) || !ValidKey(c.key) || !blob.ValidHash(hash) {
		return nil, errImage
	}
	var want blob.Meta
	if method == http.MethodPut {
		m, err := blob.New("", 0).Check(data)
		if err != nil || m.SHA256 != hash || !validReference(session) || !validReference(block) {
			return nil, errImage
		}
		want = m
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	hc := http.Client{}
	if c.HTTP != nil {
		hc = *c.HTTP
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for attempt := 0; attempt <= min(2, max(0, c.Retries)); attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, errImage
			case <-time.After(defaultBackoff(attempt)):
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, c.API+"/v1/traces/images/"+hash, bytes.NewReader(data))
		if err != nil {
			return nil, errImage
		}
		req.Header.Set("Authorization", "Bearer "+c.key)
		limit := blob.DefaultMaxBytes
		if method == http.MethodPut {
			req.Header.Set("Content-Type", "application/octet-stream")
			req.Header.Set("X-Kit-Session-ID", session)
			req.Header.Set("X-Kit-Block-ID", block)
			limit = 4096
		}
		resp, err := hc.Do(req)
		if err != nil {
			continue
		}
		code := resp.StatusCode
		if code != 200 && !(method == http.MethodPut && code == 201) {
			resp.Body.Close()
			if code == 429 || code >= 500 {
				continue
			}
			return nil, errImage
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		resp.Body.Close()
		if err != nil || int64(len(raw)) > limit {
			return nil, errImage
		}
		if method == http.MethodPut {
			var got blob.Meta
			if json.Unmarshal(raw, &got) != nil || got.SHA256 != hash || got.Type != want.Type || got.Size != want.Size {
				return nil, errImage
			}
			return nil, nil
		}
		m, err := blob.Inspect(raw)
		if err != nil || m.SHA256 != hash || resp.Header.Get("Content-Type") != m.Type {
			return nil, errImage
		}
		return raw, nil
	}
	return nil, errImage
}

func validReference(s string) bool {
	return len(s) > 0 && len(s) <= 512 && strings.IndexFunc(s, func(r rune) bool { return r < 33 || r > 126 || r == '/' || r == '\\' }) < 0
}
