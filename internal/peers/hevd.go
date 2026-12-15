package peers

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/hev/kit/internal/dispatchtag"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/hev/kit/internal/hevdnet"
)

const maxWire = hevdnet.MaxWire

// Endpoint and NetworkConfig are the [peers] table, shared with dispatch.
type Endpoint = hevdnet.Endpoint
type NetworkConfig = hevdnet.NetworkConfig

func LoadNetworkConfig(path string) (NetworkConfig, error) { return hevdnet.LoadNetworkConfig(path) }

type enqueue struct {
	Order     string `json:"order,omitempty"`
	Run       string `json:"run,omitempty"`
	Target    string `json:"target"`
	From      string `json:"from"`
	Message   string `json:"message"`
	ID        string `json:"id,omitempty"`
	InboxOnly bool   `json:"inbox_only,omitempty"`
}
type delivery struct {
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// Handler exposes enqueue, the read-only inventory and the dispatch RPC
// (reads for the token; grant actions for a grant credential). Remote clients
// need a revocable owner key to read screens or relay chat. Inbox
// inspection never consumes or acknowledges receipts.
func (e *Engine) Handler(token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/v1/peers/enqueue" && r.URL.Path != DispatchRPCPath && r.URL.Path != InventoryPath && !ownerPeerPath(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == DispatchRPCPath {
			serveDispatchRPC(w, r)
			return
		}
		if r.URL.Path == InventoryPath {
			serveInventory(w, r)
			return
		}
		if ownerPeerPath(r.URL.Path) {
			serveOwnerPeer(w, r)
			return
		}
		var q enqueue
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxWire))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&q); err != nil {
			http.Error(w, "invalid enqueue request", 400)
			return
		}
		if dec.Decode(&struct{}{}) != io.EOF || q.Target == "" || strings.Contains(q.Target, "/") || strings.HasPrefix(q.Target, "-") || !validSender(q.From) || strings.IndexFunc(q.ID, unicode.IsControl) >= 0 || strings.TrimSpace(q.Message) == "" {
			http.Error(w, "invalid enqueue request", 400)
			return
		}
		for _, value := range []string{q.Order, q.Run} {
			if value != "" && !regexp.MustCompile(`^[A-Za-z0-9._:-]{1,160}$`).MatchString(value) {
				http.Error(w, "invalid provenance", 400)
				return
			}
		}
		var out bytes.Buffer
		// Require a registered inbox; no HTTP request can trigger terminal input.
		local := *e
		local.inboxOnly = true
		local.remote = true
		local.remoteTag = r.Header.Get(dispatchtag.Header)
		var status DeliveryStatus
		local.deliveryStatus = &status
		args := []string{"send", q.Target, "-", "--from", q.From}
		if q.Order != "" {
			args = append(args, "--order", q.Order)
		}
		if q.Run != "" {
			args = append(args, "--run", q.Run)
		}
		if q.ID != "" {
			args = append(args, "--id", q.ID)
		}
		if q.InboxOnly {
			args = append(args, "--inbox-only")
		}
		err := local.Run(r.Context(), args, strings.NewReader(q.Message), &out, io.Discard)
		d := delivery{Status: string(status), Detail: strings.TrimSpace(out.String())}
		if err != nil {
			d.Status = "failed"
			d.Detail = err.Error()
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(d)
	})
}

// StartListener is disabled unless listen is explicitly configured. The caller owns shutdown.
// An address not assigned yet is retried in the background so capture can start.
func StartListener(ctx context.Context, cfg NetworkConfig) (func(), error) {
	listen := func(ctx context.Context, network, address string) (net.Listener, error) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return (&net.ListenConfig{}).Listen(ctx, network, address)
	}
	return startListener(ctx, cfg, listen, time.Second, slog.Default())
}

func bindAddressUnavailable(err error) bool {
	// Winsock reports WSAEADDRNOTAVAIL rather than the portable errno.
	return errors.Is(err, syscall.EADDRNOTAVAIL) || runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(10049))
}

func startListener(parent context.Context, cfg NetworkConfig, listen func(context.Context, string, string) (net.Listener, error), delay time.Duration, logger *slog.Logger) (func(), error) {
	if cfg.Listen == "" {
		return func() {}, nil
	}
	if len(cfg.Token) < 32 {
		return nil, fmt.Errorf("peers listener requires a token of at least 32 characters")
	}
	ctx, cancel := context.WithCancel(parent)
	// Keep malformed addresses, occupied ports and permission failures synchronous.
	ln, err := listen(ctx, "tcp", cfg.Listen)
	if err != nil && !bindAddressUnavailable(err) {
		cancel()
		return nil, err
	}
	srv := &http.Server{Handler: New().Handler(cfg.Token), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err != nil {
			logger.Warn("peers listener waiting for bind address; capture continues")
		}
		for err != nil {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			ln, err = listen(ctx, "tcp", cfg.Listen)
			if err != nil && !bindAddressUnavailable(err) {
				// Do not log raw bind errors: they can contain local configuration data.
				if ctx.Err() == nil {
					logger.Error("peers listener bind failed; endpoint disabled")
				}
				return
			}
			if delay < 30*time.Second {
				delay = min(delay*2, 30*time.Second)
			}
		}
		if ctx.Err() != nil {
			ln.Close()
			return
		}
		logger.Info("peers listener bound")
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("peers listener stopped unexpectedly")
		}
	}()
	go func() {
		select {
		case <-ctx.Done():
			drainServer(srv, listenerDrain)
		case <-done:
		}
	}()
	return func() { cancel(); drainServer(srv, listenerDrain); <-done }, nil
}

// listenerDrain bounds how long stopping the listener waits for requests in
// flight. A dispatch RPC runs `hev dispatch rpc` as a child for the request's
// life (it may be admitting a run); the daemon re-executes onto a new build
// right after this returns, and must not cut that child off mid-write. The
// server's write timeout already bounds a request.
var listenerDrain = 20 * time.Second

// drainServer stops accepting, waits up to d for requests in flight, then
// closes whatever is left.
func drainServer(srv *http.Server, d time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	if srv.Shutdown(ctx) != nil {
		srv.Close()
	}
}

type HEVDTransport struct {
	Hosts    map[string]Endpoint
	Fallback Transport
	Client   *http.Client
}

func (t HEVDTransport) Execute(ctx context.Context, host string, args []string, in io.Reader, out, errout io.Writer) error {
	ep, ok := t.Hosts[host]
	if !ok || len(args) == 0 || args[0] != "send" {
		return t.Fallback.Execute(ctx, host, args, in, out, errout)
	}
	// The remote argument layout is generated by Engine.Run, never a shell command.
	if len(args) < 3 {
		return fmt.Errorf("invalid remote send")
	}
	q := enqueue{Target: args[1], Message: args[2]}
	for i := 3; i < len(args); i++ {
		switch args[i] {
		case "--from", "--id", "--order", "--run":
			if i+1 >= len(args) {
				return fmt.Errorf("invalid remote send")
			}
			key := args[i]
			i++
			if key == "--from" {
				q.From = args[i]
			} else if key == "--order" {
				q.Order = args[i]
			} else if key == "--run" {
				q.Run = args[i]
			} else {
				q.ID = args[i]
			}
		case "--inbox-only":
			q.InboxOnly = true
		case "--force":
		default:
			return fmt.Errorf("invalid remote send")
		}
	}
	if q.Message == "-" {
		b, err := io.ReadAll(io.LimitReader(in, maxWire+1))
		if err != nil {
			return err
		}
		q.Message = string(b)
	}
	client := t.Client
	if client == nil {
		client = hevdnet.Client()
	}
	// One attempt: a configured endpoint that is down, slow or ambiguous is an
	// error, never a reason to deliver again over SSH.
	var d delivery
	if err := hevdnet.PostJSONWith(ctx, client, host, ep, "/v1/peers/enqueue", dispatchtag.Headers(dispatchtag.WorkerTag()), q, &d, maxWire); err != nil {
		var he *hevdnet.Error
		if errors.As(err, &he) && he.Unreachable {
			return fmt.Errorf("%w; message not delivered", err)
		}
		if errors.As(err, &he) && he.Status != 0 {
			return fmt.Errorf("hevd failed: HTTP %d", he.Status)
		}
		return fmt.Errorf("%w; delivery outcome may be unknown", err)
	}
	switch d.Status {
	case "delivered to session inbox", "delivered to run inbox", "queued for next round", "held for ended run":
		fmt.Fprintf(out, "via hevd: %s: %s\n", d.Status, d.Detail)
		return nil
	case "failed":
		return fmt.Errorf("hevd failed: %s", d.Detail)
	default:
		return fmt.Errorf("unknown hevd delivery status; inspect before retrying")
	}
}

func validSender(s string) bool {
	parts := strings.Split(s, "/")
	if len(parts) != 2 {
		return false
	}
	for _, part := range parts {
		if len(part) == 0 || len(part) > 255 || strings.HasPrefix(part, "-") {
			return false
		}
		for _, r := range part {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
				return false
			}
		}
	}
	return true
}

type configuredTransport struct{ fallback Transport }

// Execute routes a host with a [peers.hosts] endpoint through hevd and any
// other host over SSH. An unreadable configuration is an error: it cannot say
// whether the host has an endpoint, so SSH would be a silent fallback.
func (t configuredTransport) Execute(ctx context.Context, host string, args []string, in io.Reader, out, errout io.Writer) error {
	fallback := t.fallback
	if fallback == nil {
		fallback = SSHTransport{}
	}
	cfg, err := LoadNetworkConfig("")
	if err != nil {
		return fmt.Errorf("%v; not choosing a transport for %s", err, host)
	}
	return (HEVDTransport{Hosts: cfg.Hosts, Fallback: fallback}).Execute(ctx, host, args, in, out, errout)
}
