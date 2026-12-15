// Package client exposes Kit operations through hev and the v1 peers API.
package client

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/hev/kit/internal/hevdnet"
	"github.com/hev/kit/pkg/kitapi"
	"github.com/hev/kit/pkg/redact"
)

var (
	ErrInvalid   = errors.New("kit: invalid input")
	ErrTransport = errors.New("kit: request failed")
)

type Options struct {
	Binary, Workspace, Host string
	BaseURL, Token, From    string
	Timeout                 time.Duration
}

type Client struct {
	Peers    Peers
	Dispatch Dispatch
	Board    Board
	Traces   Traces
}

type transport struct {
	binary, workspace, host, from string
	timeout                       time.Duration
	api                           *kitapi.Client
}

func New(o Options) (*Client, error) {
	if o.Binary == "" {
		o.Binary = "hev"
	}
	if o.Timeout == 0 {
		o.Timeout = 30 * time.Second
	}
	if o.Timeout < 0 || !present(o.Binary) || o.Host != "" && !hevdnet.ValidHostName(o.Host) || o.Workspace != "" && !identifier(o.Workspace) {
		return nil, ErrInvalid
	}
	t := &transport{binary: o.Binary, workspace: o.Workspace, host: o.Host, from: o.From, timeout: o.Timeout}
	if o.BaseURL != "" || o.Token != "" {
		if !kitapi.ValidBaseURL(o.BaseURL) || !present(o.Token) || strings.ContainsAny(o.Token, " \t\r\n") {
			return nil, ErrInvalid
		}
		t.api = kitapi.New(o.BaseURL, o.Token)
		t.api.Retries = 0 // A message without an id must not be replayed.
		t.api.HTTP.Timeout = o.Timeout
	}
	return &Client{Peers{t}, Dispatch{t}, Board{t}, Traces{t}}, nil
}

func present(s string) bool { return strings.TrimSpace(s) != "" && !strings.ContainsRune(s, 0) }

var idPattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.:@-]*$`)

func identifier(s string) bool { return idPattern.MatchString(s) && !strings.Contains(s, "..") }

// Never wrap subprocess, decoder or HTTP errors. Even their paths can contain secrets.
func result(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return ErrTransport
	}
	return nil
}

func (t *transport) cli(ctx context.Context, out any, stdin string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, t.binary, args...)
	cmd.WaitDelay = 100 * time.Millisecond
	cmd.Stdin = strings.NewReader(stdin)
	raw, err := cmd.Output()
	if err == nil && out != nil {
		err = json.Unmarshal(raw, out)
	}
	return result(ctx, err)
}

func (t *transport) http(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	return result(ctx, t.api.Do(ctx, method, path, nil, body, out))
}

// Inventory can contain per-host failures even on a successful request.
// Keep only a safe category, never arbitrary host diagnostics.
var scrubber = sync.OnceValue(func() *redact.Scrubber {
	salt := make([]byte, 32)
	rand.Read(salt)
	s, _ := redact.New(salt)
	return s
})

func diagnostic(s string) string {
	if s == "" {
		return ""
	}
	if scrub := scrubber(); scrub != nil {
		clean, _ := redact.Text(scrub, s)
		switch clean {
		case "offline", "unreachable", "timeout":
			return clean
		}
	}
	return "unavailable"
}
