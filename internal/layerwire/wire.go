// Package layerwire adapts the published SDK's HTTP transport to Layer v0.
package layerwire

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	sdk "github.com/hev/layer/clients/go"
)

const Prefix = "/layer/v0/namespaces/"

// v0.9.1 has no native namespace methods. Keep SDK authentication, context,
// and HTTP error handling, overriding the generated route and payload before
// dispatch. Capture the complete envelope for Kit's projections and counts.
type native struct {
	transport  http.RoundTripper
	path       string
	rawPath    string
	body       []byte
	limit      int64
	status     int
	response   []byte
	retryAfter time.Duration
}

func (n *native) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		req.Body.Close()
	}
	req = req.Clone(req.Context())
	req.URL.Path = n.path
	req.URL.RawPath = n.rawPath
	req.URL.RawQuery = ""
	req.Body = http.NoBody
	req.ContentLength = int64(len(n.body))
	req.GetBody = nil
	if len(n.body) > 0 {
		req.Body = io.NopCloser(bytes.NewReader(n.body))
		req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(n.body)), nil }
	}
	resp, err := n.transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	n.status = resp.StatusCode
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		value := resp.Header.Get("Retry-After")
		if seconds, err := strconv.Atoi(value); err == nil && seconds >= 0 {
			n.retryAfter = time.Duration(seconds) * time.Second
		} else if date, err := http.ParseTime(value); err == nil {
			n.retryAfter = time.Until(date)
		}
	}
	var reader io.Reader = resp.Body
	if n.limit > 0 {
		reader = io.LimitReader(reader, n.limit+1)
	}
	n.response, err = io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if n.limit > 0 && int64(len(n.response)) > n.limit {
		return nil, fmt.Errorf("projected source response exceeds wire limit of %d bytes", n.limit)
	}
	// The SDK's generated response types omit native fields. Decode the
	// complete response below, and let the SDK handle HTTP errors.
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		resp.Body = http.NoBody
	} else {
		resp.Body = io.NopCloser(bytes.NewReader(n.response))
	}
	return resp, nil
}

type RateLimitError struct {
	*sdk.HevlayerError
	RetryAfter time.Duration
}

func Request(ctx context.Context, client *http.Client, endpoint, key, method, path string, body, out any, limit int64) error {
	if client == nil {
		client = http.DefaultClient
	}
	httpClient := *client
	base := httpClient.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	ns, op, hasSlash := strings.Cut(strings.TrimPrefix(path, Prefix), "/")
	bareDelete := method == http.MethodDelete && !hasSlash
	if !strings.HasPrefix(path, Prefix) || ns == "" || (op == "" && !bareDelete) {
		return fmt.Errorf("invalid Layer path %q", path)
	}
	ns, err := url.PathUnescape(ns)
	if err != nil {
		return err
	}
	n := &native{transport: base, path: strings.TrimRight(endpoint, "/") + path, limit: limit}
	u, err := url.Parse(n.path)
	if err != nil {
		return err
	}
	n.path = u.Path
	n.rawPath = u.RawPath
	if body != nil {
		n.body, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	httpClient.Transport = n
	// A generated request must never be replayed on a redirected host.
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	api := sdk.NewClient(sdk.WithBaseURL(endpoint), sdk.WithAPIKey(key), sdk.WithHTTPClient(&httpClient))
	switch method + " " + op {
	case "DELETE ":
		_, err = api.DeleteNamespace(ctx, ns)
	case "POST query", "POST scans/rows":
		_, err = api.QueryNamespace(ctx, ns, &sdk.QueryRequest{})
	case "POST write":
		_, err = api.WriteNamespace(ctx, ns, sdk.TurbopufferWriteRequest{})
	case "GET metadata":
		_, err = api.GetNamespaceMetadata(ctx, ns, nil)
	case "GET schema":
		_, err = api.GetCollectionSchema(ctx, ns)
	default:
		return fmt.Errorf("unsupported Layer operation %s %s", method, path)
	}
	if e, ok := err.(*url.Error); ok {
		err = e.Err
	}
	if failure, ok := err.(*sdk.HevlayerError); ok && failure.StatusCode == http.StatusTooManyRequests {
		return &RateLimitError{HevlayerError: failure, RetryAfter: n.retryAfter}
	}
	if err == nil && (n.status < 200 || n.status >= 300) {
		return &sdk.HevlayerError{StatusCode: n.status, Body: n.response, Message: fmt.Sprintf("unexpected Layer HTTP status %d", n.status)}
	}
	if err != nil || out == nil || n.status == http.StatusNoContent {
		return err
	}
	if op == "schema" {
		var envelope struct {
			Fields json.RawMessage `json:"fields"`
		}
		if err := json.Unmarshal(n.response, &envelope); err != nil {
			return err
		}
		if envelope.Fields != nil {
			return json.Unmarshal(envelope.Fields, out)
		}
	}
	return json.Unmarshal(n.response, out)
}
