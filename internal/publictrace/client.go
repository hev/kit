package publictrace

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/hev/kit/pkg/kitapi"
)

const MaxResponseBytes = 4 << 20

type Client struct {
	base, key string
	http      *http.Client
}
type Published struct {
	ID        string `json:"id"`
	URL       string `json:"url"`
	Bytes     int64  `json:"bytes"`
	CreatedAt string `json:"created_at"`
}
type Listing struct {
	ID           string `json:"id"`
	URL          string `json:"url"`
	Kind         string `json:"kind"`
	Title        string `json:"title"`
	AuthorHandle string `json:"author_handle"`
	SessionCount int    `json:"session_count"`
	TurnCount    int    `json:"turn_count"`
	Bytes        int64  `json:"bytes"`
	CreatedAt    string `json:"created_at"`
}

func NewClient(base, key string) (*Client, error) {
	u, e := url.Parse(base)
	if e != nil || !kitapi.ValidBaseURL(base) || (u.Path != "" && u.Path != "/") || !kitapi.ValidKey(key) {
		return nil, fmt.Errorf("invalid public trace API origin or credential")
	}
	return &Client{strings.TrimRight(base, "/"), key, &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}
func (c *Client) request(ctx context.Context, method, path string, body []byte, gz bool, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if gz {
		var b bytes.Buffer
		w := gzip.NewWriter(&b)
		if _, e := w.Write(body); e != nil {
			return e
		}
		if e := w.Close(); e != nil {
			return e
		}
		body = b.Bytes()
	}
	req, e := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if e != nil {
		return fmt.Errorf("prepare public trace request")
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if gz {
		req.Header.Set("Content-Encoding", "gzip")
	}
	res, e := c.http.Do(req)
	if e != nil {
		return fmt.Errorf("public trace request failed")
	}
	defer res.Body.Close()
	data, e := io.ReadAll(io.LimitReader(res.Body, MaxResponseBytes+1))
	if e != nil {
		return fmt.Errorf("read public trace response")
	}
	if len(data) > MaxResponseBytes {
		return fmt.Errorf("public trace response exceeds limit")
	}
	valid := res.StatusCode == 200 || method == "POST" && res.StatusCode == 201 || method == "DELETE" && res.StatusCode == 204
	if !valid {
		return fmt.Errorf("public trace API: HTTP %d", res.StatusCode)
	}
	if out != nil {
		if e = json.Unmarshal(data, out); e != nil {
			return fmt.Errorf("invalid public trace response")
		}
	}
	return nil
}
func (c *Client) Publish(ctx context.Context, s *Snapshot, gz bool) (Published, error) {
	var out Published
	b, e := json.Marshal(s)
	if e == nil {
		e = c.request(ctx, "POST", "/v1/public-traces", b, gz, &out)
	}
	return out, e
}
func (c *Client) List(ctx context.Context) ([]Listing, error) {
	var out struct {
		Traces []Listing `json:"traces"`
	}
	e := c.request(ctx, "GET", "/v1/public-traces", nil, false, &out)
	return out.Traces, e
}

var publicID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func (c *Client) Unpublish(ctx context.Context, id string) error {
	if !publicID.MatchString(id) {
		return fmt.Errorf("invalid public trace ID")
	}
	return c.request(ctx, "DELETE", "/v1/public-traces/"+id, nil, false, nil)
}
func (c *Client) Identity(ctx context.Context) (Author, error) {
	var out struct {
		Author struct {
			Name   string `json:"name"`
			Handle string `json:"handle"`
		} `json:"author"`
	}
	if e := c.request(ctx, "GET", "/v1/whoami", nil, false, &out); e != nil {
		return Author{}, e
	}
	handle := out.Author.Handle
	if handle == "" {
		handle = AuthorHandle(out.Author.Name)
	}
	if handle == "" {
		return Author{}, fmt.Errorf("signed-in identity has no author; specify --author")
	}
	return Author{handle, out.Author.Name}, nil
}
func AuthorHandle(name string) string {
	v := strings.ToLower(strings.TrimSpace(name))
	if strings.Contains(v, "hevbot") {
		return "hevbot"
	}
	if v == "hev" || v == "adam" || strings.HasPrefix(v, "adam ") {
		return "hev"
	}
	return strings.Trim(regexp.MustCompile(`[^a-z0-9]+`).ReplaceAllString(v, "-"), "-")
}
