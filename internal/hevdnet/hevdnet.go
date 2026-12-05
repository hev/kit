// Package hevdnet is the transport policy for hevd-to-hevd HTTP calls.
//
// A host with an endpoint in [peers.hosts.NAME] (url and token) is reached
// through hevd for every operation hevd serves. When that endpoint is
// configured, a failed, timed-out or ambiguous request is returned as an
// error: callers never fall back to SSH. SSH stays the path only for hosts
// without an endpoint, for operations hevd does not serve, and for hosts
// whose dispatch entry selects transport = "ssh" (see docs/transport.md).
package hevdnet

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// MaxWire bounds a request body either way and a peers response.
const MaxWire = 1 << 20

// MaxResponse bounds a dispatch response read from hevd.
const MaxResponse = 8 << 20

// Bounds for one hevd request. Each phase has its own limit and the whole
// request has RequestTimeout, so a blackholed or wedged host fails within
// RequestTimeout even when the caller's context has no deadline.
var (
	DialTimeout           = 3 * time.Second
	ResponseHeaderTimeout = 12 * time.Second
	RequestTimeout        = 15 * time.Second
)

type Endpoint struct {
	URL   string `toml:"url"`
	Token string `toml:"token"`
}

type NetworkConfig struct {
	Listen string              `toml:"listen"`
	Token  string              `toml:"token"`
	Hosts  map[string]Endpoint `toml:"hosts"`
}

// ConfigPath is $HEV_CONFIG, else ~/.hev/config.toml.
func ConfigPath() string {
	if p := os.Getenv("HEV_CONFIG"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".hev", "config.toml")
}

// LoadNetworkConfig reads the [peers] table. Errors never quote the file:
// it holds tokens.
func LoadNetworkConfig(path string) (NetworkConfig, error) {
	var cfg struct {
		Peers NetworkConfig `toml:"peers"`
	}
	if path == "" {
		path = ConfigPath()
	}
	_, err := toml.DecodeFile(path, &cfg)
	if os.IsNotExist(err) {
		err = nil
	}
	if err != nil {
		var parse toml.ParseError
		if errors.As(err, &parse) {
			return cfg.Peers, fmt.Errorf("invalid peers configuration at line %d", parse.Position.Line)
		}
		// Type errors are plain errors, but carry a numeric line prefix.
		// Extract only that number: the remaining diagnostic may contain secrets.
		var line int
		if n, _ := fmt.Sscanf(err.Error(), "toml: line %d", &line); n == 1 {
			return cfg.Peers, fmt.Errorf("invalid peers configuration at line %d", line)
		}
		return cfg.Peers, fmt.Errorf("invalid peers configuration")
	}
	return cfg.Peers, nil
}

// Lookup returns the configured endpoint for host, if any.
func Lookup(host string) (Endpoint, bool, error) {
	cfg, err := LoadNetworkConfig("")
	if err != nil {
		return Endpoint{}, false, err
	}
	ep, ok := cfg.Hosts[host]
	return ep, ok, nil
}

// URL joins path onto a validated endpoint base URL.
func (ep Endpoint) url(path string) (string, error) {
	u, err := url.Parse(ep.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || ep.Token == "" {
		return "", fmt.Errorf("invalid hevd endpoint configuration")
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	return u.String(), nil
}

// Client is a bounded client that never follows redirects, so a token never
// leaves the configured origin.
func Client() *http.Client {
	return &http.Client{
		Timeout: RequestTimeout,
		Transport: &http.Transport{
			Proxy:                  nil,
			DialContext:            (&net.Dialer{Timeout: DialTimeout, KeepAlive: -1}).DialContext,
			TLSHandshakeTimeout:    DialTimeout,
			ResponseHeaderTimeout:  ResponseHeaderTimeout,
			DisableKeepAlives:      true,
			MaxResponseHeaderBytes: 64 << 10,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Error is a failed hevd request. Unreachable means no connection was made,
// so the remote did nothing; any other failure leaves a mutation's outcome
// unknown. Neither is a reason to try SSH.
type Error struct {
	Host        string
	Unreachable bool
	Status      int
	err         error
}

func (e *Error) Error() string {
	switch {
	case e.Unreachable:
		return fmt.Sprintf("hevd on %s unreachable (%v); not falling back to ssh", e.Host, e.err)
	case e.Status != 0:
		return fmt.Sprintf("hevd on %s answered HTTP %d", e.Host, e.Status)
	default:
		return fmt.Sprintf("hevd on %s: %v; outcome unknown, inspect before retrying; not falling back to ssh", e.Host, e.err)
	}
}
func (e *Error) Unwrap() error { return e.err }

// PostJSON sends body to path on ep and decodes a JSON reply of at most
// limit bytes into out. It makes exactly one attempt.
func PostJSON(ctx context.Context, client *http.Client, host string, ep Endpoint, path string, body, out any, limit int64) error {
	target, err := ep.url(path)
	if err != nil {
		return err
	}
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	if len(b) > MaxWire {
		return fmt.Errorf("hevd request exceeds wire limit")
	}
	if client == nil {
		client = Client()
	} else {
		copied := *client
		copied.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &copied
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, RequestTimeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(b))
	if err != nil {
		return fmt.Errorf("invalid hevd endpoint configuration")
	}
	req.Header.Set("Authorization", "Bearer "+ep.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return &Error{Host: host, Unreachable: dialFailed(err), err: redactURL(err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &Error{Host: host, Status: resp.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return &Error{Host: host, err: redactURL(err)}
	}
	if int64(len(data)) > limit {
		return &Error{Host: host, err: errors.New("response exceeds limit")}
	}
	if err := json.Unmarshal(data, out); err != nil {
		return &Error{Host: host, err: errors.New("invalid response")}
	}
	return nil
}

// dialFailed reports a request that never connected.
func dialFailed(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

// redactURL drops the request URL from a client error; only the cause stays.
func redactURL(err error) error {
	var u *url.Error
	if errors.As(err, &u) {
		if u.Timeout() {
			return errors.New("timed out")
		}
		return u.Err
	}
	return err
}
