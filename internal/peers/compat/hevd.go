package compat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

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
	err = hevdnet.PostJSON(context.Background(), nil, host, ep, "/v1/peers/enqueue", q, &d, hevdnet.MaxWire)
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
