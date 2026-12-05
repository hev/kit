package dispatch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/hev/kit/internal/hevdnet"
	"github.com/hev/kit/internal/workspace"
)

// HEVDRPCPath is the hevd endpoint that answers HEVDActions.
const HEVDRPCPath = "/v1/dispatch/rpc"

// Host transports. Empty is auto: hevd for HEVDActions when the host's SSH
// alias has a [peers.hosts] endpoint, SSH otherwise. "hevd" requires that
// endpoint for HEVDActions. "ssh" is the explicit legacy path.
const (
	TransportAuto = ""
	TransportHEVD = "hevd"
	TransportSSH  = "ssh"
)

// hevdActions are served by hevd. They are read-only, so the bearer token
// grants no launch, stop or admission authority and a timeout never leaves a
// mutation half-applied. Mutations stay on SSH until hevd carries the
// sender identity rules for them.
var hevdActions = map[string]bool{"list": true, "show": true, "orchestrator-notices": true}

// HEVDActions reports whether hevd serves action.
func HEVDActions(action string) bool { return hevdActions[action] }

// SSH bounds for one dispatch RPC whose caller set no deadline. Reads are
// short; a mutation may clone or bundle, so it gets longer, but never forever.
var (
	sshReadTimeout     = 60 * time.Second
	sshMutationTimeout = 10 * time.Minute
)

// HEVDRequest keeps only the fields a served action reads, so a token holder
// cannot smuggle launch authority (Transfer, Cap, Meta, ...) through a read.
func HEVDRequest(q Request) (Request, error) {
	if !hevdActions[q.Action] {
		return Request{}, fmt.Errorf("dispatch action not served by hevd")
	}
	if q.WorkspaceName != "" && !workspace.ValidName(q.WorkspaceName) {
		return Request{}, fmt.Errorf("invalid workspace name")
	}
	if q.Name != "" && !ValidAddress(q.Name) {
		return Request{}, fmt.Errorf("invalid run name")
	}
	if q.Orchestrator != "" && !ValidName(q.Orchestrator) {
		return Request{}, fmt.Errorf("invalid orchestrator name")
	}
	return Request{Action: q.Action, Name: q.Name, WorkspaceName: q.WorkspaceName, Orchestrator: q.Orchestrator}, nil
}

// hostTransport decides how h is reached for q. It reads the endpoint table
// only for actions hevd serves; a table that cannot be read is an error, not
// a reason to use SSH.
func hostTransport(h Host, q Request) (string, hevdnet.Endpoint, error) {
	switch h.Transport {
	case TransportSSH:
		return TransportSSH, hevdnet.Endpoint{}, nil
	case TransportAuto, TransportHEVD:
	default:
		return "", hevdnet.Endpoint{}, fmt.Errorf("unknown dispatch transport %q (want hevd or ssh)", h.Transport)
	}
	if !hevdActions[q.Action] {
		return TransportSSH, hevdnet.Endpoint{}, nil
	}
	ep, ok, err := hevdnet.Lookup(h.SSH)
	if err != nil {
		return "", hevdnet.Endpoint{}, fmt.Errorf("%w; not choosing a transport for %s", err, h.SSH)
	}
	if ok {
		return TransportHEVD, ep, nil
	}
	if h.Transport == TransportHEVD {
		return "", hevdnet.Endpoint{}, fmt.Errorf("host %s selects transport hevd but [peers.hosts.%s] has no endpoint", h.SSH, h.SSH)
	}
	return TransportSSH, hevdnet.Endpoint{}, nil
}

// errHEVDNotServed is an older hevd's definitive answer that it has no
// dispatch endpoint. Auto transport then uses SSH; explicit hevd refuses.
var errHEVDNotServed = errors.New("hevd on this host does not serve dispatch reads; update hev there")

// hevdRPC makes one bounded attempt. Every failure is a transportError, as
// over SSH, so callers treat the host as unreachable; none falls back.
func hevdRPC(ctx context.Context, h Host, ep hevdnet.Endpoint, q Request) (Response, error) {
	var r Response
	safe, err := HEVDRequest(q)
	if err != nil {
		return r, err
	}
	if err := hevdnet.PostJSON(ctx, nil, h.SSH, ep, HEVDRPCPath, safe, &r, hevdnet.MaxResponse); err != nil {
		var he *hevdnet.Error
		if errors.As(err, &he) && he.Status == http.StatusNotFound {
			// An authenticated 404 is definitive: this hevd predates the
			// endpoint and ran nothing.
			return Response{}, errHEVDNotServed
		}
		return Response{}, transportError{err}
	}
	if r.Error != "" {
		return r, remoteError(r)
	}
	return r, nil
}

// sshDeadline applies the default bound when the caller set none.
func sshDeadline(ctx context.Context, action string) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	limit := sshMutationTimeout
	if hevdActions[action] || action == "logs" {
		limit = sshReadTimeout
	}
	return context.WithTimeout(ctx, limit)
}
