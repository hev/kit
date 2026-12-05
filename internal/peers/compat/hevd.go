package compat

import (
	"context"
	"errors"
	"fmt"
	"strings"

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
