package compat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/hev/kit/internal/dispatchtag"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/hev/kit/internal/hevdnet"
)

// hevdEnqueue is the hevd /v1/peers/enqueue body.
type hevdEnqueue struct {
	Order   string `json:"order,omitempty"`
	Run     string `json:"run,omitempty"`
	Target  string `json:"target"`
	From    string `json:"from"`
	Message string `json:"message"`
	ID      string `json:"id,omitempty"`
}

type hevdDelivery struct {
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// sendHEVD delivers to a host with a [peers.hosts] endpoint through its hevd
// and reports whether it handled the send. A configured endpoint that fails
// ends the command; it never falls back to SSH. One attempt only: a message
// whose outcome is unknown must be inspected before it is sent again.
func (p *P) sendHEVD(host, target string, w who, message string, metadata *Obj, replyTo string) bool {
	ep, ok, err := hevdnet.Lookup(host)
	if err != nil {
		p.die(err.Error() + "; not choosing a transport for " + host)
	}
	if !ok {
		return false
	}
	from := w.Address
	if !strings.Contains(from, "/") {
		from = p.selfLabel() + "/" + from
	}
	q := hevdEnqueue{Target: target, From: from, Message: message, ID: metadata.Str("id"), Order: metadata.Str("order"), Run: metadata.Str("run")}
	var d hevdDelivery
	err = hevdnet.PostJSONWith(context.Background(), nil, host, ep, "/v1/peers/enqueue", dispatchtag.Headers(metadata.Str("dispatch_tag")), q, &d, hevdnet.MaxWire)
	var he *hevdnet.Error
	switch {
	case errors.As(err, &he) && he.Unreachable:
		p.die(err.Error() + "; message not delivered")
	case errors.As(err, &he) && he.Status != 0:
		p.die(fmt.Sprintf("hevd on %s refused the message: HTTP %d", host, he.Status))
	case err != nil:
		p.die(err.Error() + "; delivery outcome may be unknown")
	}
	switch d.Status {
	case "delivered to session inbox", "delivered to run inbox", "queued for next round", "held for ended run":
	case "failed":
		p.die("hevd on " + host + ": " + d.Detail)
	default:
		p.die("unknown hevd delivery status from " + host + "; inspect before retrying")
	}
	fmt.Fprintf(p.out, "via hevd: %s: %s\n", d.Status, d.Detail)
	to := target
	if !strings.Contains(to, "/") {
		to = host + "/" + to
	}
	p.observeSend(w, to, q.ID, replyTo, message)
	return true
}

// remoteInventory lists every peer host at once. A host with a [peers.hosts]
// endpoint is asked through hevd's read-only inventory (no SSH); any other
// host over SSH as before. Hosts are queried in parallel and each is bounded
// (hevd: hevdnet.RequestTimeout; SSH: PEERS_SSH_TIMEOUT), so a slow or wedged
// host costs at most its own bound and never hides the healthy ones. Each
// row says which transport answered and how long it took.
func (p *P) remoteInventory(hosts []string, showAll bool) []any {
	cfg, cfgErr := hevdnet.LoadNetworkConfig("")
	// Warm lazily cached labels before fanning out.
	_ = p.selfLabel()
	out := make([]any, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Add(1)
		go func(i int, h string) {
			defer wg.Done()
			start := time.Now()
			elapsed := func() int64 { return time.Since(start).Milliseconds() }
			if cfgErr != nil {
				out[i] = NewObj("host", h, "source", "config", "error", cfgErr.Error()+"; not choosing a transport", "elapsed_ms", elapsed())
				return
			}
			if ep, ok := cfg.Hosts[h]; ok {
				if err := ep.Validate(); err != nil {
					out[i] = NewObj("host", h, "source", "hevd", "error", "[peers.hosts."+h+"]: "+err.Error()+"; not falling back to ssh", "elapsed_ms", elapsed())
					return
				}
				var raw json.RawMessage
				err := hevdnet.PostJSON(context.Background(), nil, h, ep, "/v1/peers/inventory", map[string]any{"label": h, "all": showAll}, &raw, hevdnet.MaxWire)
				var remote *Obj
				if err == nil {
					remote, err = LoadObj(raw)
				}
				if err == nil && remote.Has("at") && remote.Has("panes") {
					out[i] = NewObj("host", h, "source", "hevd", "at", remote.Get("at"), "stale", false, "panes", remote.Get("panes"), "elapsed_ms", elapsed())
				} else {
					msg := "invalid inventory"
					if err != nil {
						msg = err.Error()
					}
					out[i] = NewObj("host", h, "source", "hevd", "error", msg, "elapsed_ms", elapsed())
				}
				return
			}
			args := []string{"ls", "--json"}
			if showAll {
				args = append(args, "-a")
			}
			r := p.remote(h, args, "", empty())
			remote, err := LoadObj([]byte(r.stdout))
			if err == nil && remote.Has("at") && remote.Has("panes") {
				out[i] = NewObj("host", h, "source", "ssh", "at", remote.Get("at"), "stale", false, "panes", remote.Get("panes"), "elapsed_ms", elapsed())
			} else {
				out[i] = NewObj("host", h, "source", "ssh", "error", lastLine(r.stderr, "ssh failed"), "elapsed_ms", elapsed())
			}
		}(i, h)
	}
	wg.Wait()
	return out
}

// OwnerRPCEnv bounds local subprocesses in the daemon’s pinned peers child.
const OwnerRPCEnv = "HEV_PEERS_OWNER_RPC"

// ownerEndpoint chooses the route before contacting the remote host. An
// endpoint carrying an owner key is authoritative even after an HTTP failure.
func (p *P) ownerEndpoint(host, operation string) (hevdnet.Endpoint, bool, error) {
	if !p.scope.Workspace.AllowsHost(host) {
		return hevdnet.Endpoint{}, false, fmt.Errorf("peers %s: host is outside the workspace", operation)
	}
	ep, ok, err := hevdnet.Lookup(host)
	if err != nil {
		return ep, false, fmt.Errorf("peers %s: invalid hevd configuration", operation)
	}
	if !ok {
		return ep, false, nil
	}
	if ep.Owner != "" {
		return ep, true, nil
	}
	required, err := requireOwnerPeerTransport(host, ep.Transport)
	if err != nil {
		return ep, false, fmt.Errorf("peers %s: invalid host transport configuration", operation)
	}
	if required {
		return ep, false, fmt.Errorf("peers %s on %s requires a hevd owner key", operation, host)
	}
	return ep, false, nil
}

// Existing dispatch host pins also apply when peers uses the same host
// name or SSH alias. An endpoint-local setting takes precedence.
func requireOwnerPeerTransport(host, transport string) (bool, error) {
	if transport != "" {
		return transport == "hevd", nil
	}
	path := os.Getenv("HEV_DISPATCH_CONFIG")
	home, _ := os.UserHomeDir()
	if path == "" {
		path = filepath.Join(home, ".config", "hev", "dispatch.toml")
	} else if rest, ok := strings.CutPrefix(path, "~/"); ok {
		path = filepath.Join(home, rest)
	}
	var cfg struct {
		Hosts map[string]struct {
			SSH       string `toml:"ssh"`
			Transport string `toml:"transport"`
		} `toml:"hosts"`
	}
	if _, err := toml.DecodeFile(path, &cfg); err != nil && !os.IsNotExist(err) {
		return false, err
	}
	for name, h := range cfg.Hosts {
		if (name == host || h.SSH == host) && h.Transport == "hevd" {
			return true, nil
		}
	}
	return false, nil
}

func ownerPeerCall(ctx context.Context, host string, ep hevdnet.Endpoint, path, operation string, request, response any) error {
	headers := map[string]string{hevdnet.OwnerHeader: ep.Owner}
	if tag := dispatchtag.WorkerTag(); operation == "chat" && tag != "" {
		headers[dispatchtag.Header] = tag
	}
	err := hevdnet.PostJSONWith(ctx, nil, host, ep, path, headers, request, response, hevdnet.MaxWire)
	var he *hevdnet.Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &he) && he.Status != 0:
		return fmt.Errorf("peers %s on %s: hevd returned HTTP %d", operation, host, he.Status)
	case ctx.Err() != nil:
		return fmt.Errorf("peers %s on %s: deadline exceeded", operation, host)
	default:
		return fmt.Errorf("peers %s on %s: hevd request failed", operation, host)
	}
}

func (p *P) readOwnerPeer(address string, lines int) bool {
	host, target := splitHost(address)
	if host == "" || host == p.selfLabel() || host == p.hostLabel {
		return false
	}
	ep, via, err := p.ownerEndpoint(host, "read")
	if err != nil {
		p.die(err.Error())
	}
	if !via {
		return false
	}
	var reply hevdnet.PeerText
	q := hevdnet.PeerReadRequest{PeerTarget: hevdnet.PeerTarget{Target: target}, Lines: lines}
	if err := ownerPeerCall(context.Background(), host, ep, hevdnet.PeerReadPath, "read", q, &reply); err != nil {
		p.die(err.Error())
	}
	fmt.Fprint(p.out, reply.Text)
	return true
}

func (p *P) waitOwnerPeer(address string, seconds int) bool {
	host, target := splitHost(address)
	if host == "" || host == p.selfLabel() || host == p.hostLabel {
		return false
	}
	ep, via, err := p.ownerEndpoint(host, "wait")
	if err != nil {
		p.die(err.Error())
	}
	if !via {
		return false
	}
	if seconds <= 0 || uint64(seconds) > uint64(time.Duration(1<<63-1)/time.Second) {
		p.die("wait --timeout must be a positive number of seconds")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(seconds)*time.Second)
	defer cancel()
	var delay time.Duration
	if seconds > 3 {
		delay = 3 * time.Second // give a just-sent prompt time to start
	}
	poll := time.NewTimer(delay)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			fmt.Fprintf(p.out, "%s: still working after %ds\n", address, seconds)
			p.exit(2)
			return true
		case <-poll.C:
		}
		var reply hevdnet.PeerState
		err := ownerPeerCall(ctx, host, ep, hevdnet.PeerStatePath, "wait", hevdnet.PeerTarget{Target: target}, &reply)
		if err != nil {
			p.die(err.Error())
		}
		switch {
		case !reply.Found && strings.HasPrefix(target, "pid:"):
			fmt.Fprintf(p.out, "%s: finished\n", address)
			return true
		case !reply.Found:
			p.die("peers wait: target unavailable")
		case reply.State != "working":
			fmt.Fprintf(p.out, "%s: %s\n", address, reply.State)
			return true
		}
		poll.Reset(3 * time.Second)
	}
}

func (p *P) inboxOwnerPeer(host, target string, args []string) bool {
	ep, via, err := p.ownerEndpoint(host, "inbox")
	if err != nil {
		p.die(err.Error())
	}
	if !via {
		return false
	}
	q := hevdnet.PeerInboxRequest{PeerTarget: hevdnet.PeerTarget{Target: target}}
	if contains(args, "--limit") {
		q.Limit = p.takeInt(&args, "--limit", 0)
		if q.Limit < 1 || q.Limit > 64 {
			p.die("--limit must be 1..64")
		}
	}
	for _, arg := range args {
		switch arg {
		case "--peek":
			q.Peek = true
		case "--count":
			q.Count = true
		case "--all":
			q.All = true
		case "--current-all":
			q.CurrentAll = true
		case "--pending":
			q.Pending = true
		case "--json":
			q.JSON = true
		default:
			p.die("invalid remote inbox inspection flags")
		}
	}
	var reply hevdnet.PeerText
	if err := ownerPeerCall(context.Background(), host, ep, hevdnet.PeerInboxPath, "inbox", q, &reply); err != nil {
		p.die(err.Error())
	}
	fmt.Fprint(p.out, reply.Text)
	return true
}

func (p *P) cmdPeerState(args []string) {
	if len(args) != 1 {
		p.die("invalid peer state request")
	}
	reply := hevdnet.PeerState{}
	if pane, err := find(args[0], p.panes(false)); err == nil {
		reply = hevdnet.PeerState{
			Found: true, State: p.state(pane), Incarnation: p.paneIncarnation(pane),
		}
	}
	_ = json.NewEncoder(p.out).Encode(reply)
}
