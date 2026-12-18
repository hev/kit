package dispatch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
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

// hevdActions are served by hevd to any holder of the listener token. They
// are read-only, so the bearer token grants no launch, stop or admission
// authority and a timeout never leaves a mutation half-applied.
var hevdActions = map[string]bool{"list": true, "show": true, "orchestrator-notices": true, "orchestrator-owners": true, "logs": true, "review-fetch": true}

// hevdGrantActions are served by hevd only to a caller presenting a dispatch
// grant's hevd credential ([peers.hosts.NAME] grant). The target runs them
// through the same `hev dispatch rpc --node ID` forced-command path an SSH
// grant reaches, so sender, requested_by, ownership and admission are the
// grant's and nothing a request field says.
var hevdGrantActions = map[string]bool{
	"start": true, "say": true, "stop": true, "close": true, "steer": true,
	"admission-add": true, "admission-remove": true, "admission-ls": true,
}

// hevdMutations are the grant actions that change state. Each carries an
// idempotency key; the target records it before acting (see
// internal/peers/idempotency.go).
var hevdMutations = map[string]bool{
	"start": true, "say": true, "stop": true, "close": true, "steer": true,
	"admission-add": true, "admission-remove": true,
}

// HEVDActions reports whether hevd serves action to a token holder.
func HEVDActions(action string) bool { return hevdActions[action] }

// HEVDGrantAction reports whether hevd serves action to a grant holder.
func HEVDGrantAction(action string) bool { return hevdGrantActions[action] }

// HEVDMutation reports whether a grant action changes state on the target.
func HEVDMutation(action string) bool { return hevdMutations[action] }

// HEVDGrantHeader carries a grant's hevd credential; HEVDIdempotencyHeader
// carries a mutation's idempotency key.
const (
	HEVDGrantHeader       = "X-Hev-Grant"
	HEVDIdempotencyHeader = "Idempotency-Key"
)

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
	if q.Action == "review-fetch" && q.Bundle {
		// Bundles are bulk git transfer; they stay on SSH like git itself.
		return Request{}, fmt.Errorf("review bundles are not served by hevd")
	}
	if q.Action == "logs" && (q.APILogLimit < 0 || q.APILogLimit > 1<<20 || q.Offset < 0 || q.Round < 0) {
		return Request{}, fmt.Errorf("invalid logs request")
	}
	if q.Since != "" && !shaPattern.MatchString(q.Since) {
		return Request{}, fmt.Errorf("invalid review-fetch base")
	}
	out := Request{Action: q.Action, Name: q.Name, WorkspaceName: q.WorkspaceName, Orchestrator: q.Orchestrator}
	switch q.Action {
	case "list":
		if err := q.Filter.valid(); err != nil {
			return Request{}, err
		}
		out.Filter = q.Filter
	case "logs":
		out.Offset, out.Round, out.APILogLimit = q.Offset, q.Round, q.APILogLimit
	case "review-fetch":
		out.Since = q.Since
	}
	return out, nil
}

var shaPattern = regexp.MustCompile(`^[0-9a-f]{7,64}$`)

// hevdOwnerActions are served by hevd to a caller presenting an owner key
// ([peers.hosts.NAME] owner, `hev peers owner-key` on the target). The target
// runs them through the same unrestricted `hev dispatch rpc` the owner's SSH
// key reaches, so they carry owner authority: orchestrator identity, resolve,
// validation records, admission probes, forwarded starts and relaunches.
// Anything else (update, secrets, workspace maintenance, the hosted API
// bridges) stays on SSH.
var hevdOwnerActions = map[string]bool{
	"start": true, "say": true, "peer-send": true, "stop": true, "close": true, "steer": true,
	"rework": true, "retry": true, "amend": true, "amend-check": true, "adopt": true,
	"clean": true, "compact": true,
	"wake": true, "pause": true, "resume": true, "retire": true,
	"orchestrator-apply": true, "orchestrator-scope-remove": true, "orchestrator-notice-ack": true,
	"validation-reserve": true, "validation-result": true,
	"admission-add": true, "admission-remove": true, "admission-ls": true,
}

// hevdOwnerReads are owner actions that change nothing, so they carry no
// idempotency key. Every other owner action is a mutation.
var hevdOwnerReads = map[string]bool{"amend-check": true, "admission-ls": true}

// HEVDOwnerAction reports whether hevd serves action to an owner key holder.
func HEVDOwnerAction(action string) bool { return hevdOwnerActions[action] }

// HEVDOwnerMutation reports whether an owner action changes state.
func HEVDOwnerMutation(action string) bool {
	return hevdOwnerActions[action] && !hevdOwnerReads[action]
}

// HEVDOwnerHeader carries an owner key.
const HEVDOwnerHeader = hevdnet.OwnerHeader

// hevdOwnerBulk names what keeps an owner request on SSH by operation
// class: bulk git data, which hevd's 1 MiB wire limit is not for.
func hevdOwnerBulk(q Request) string {
	switch {
	case len(q.Transfer) > 0:
		return "a repository transfer"
	case q.Bundle:
		return "a review bundle"
	}
	return ""
}

// CheckHEVDOwnerRequest is the target's check of an owner request: an owner
// action, no bulk transfer, and well-formed names. Everything else in q is
// the owner's to say, as over SSH.
func CheckHEVDOwnerRequest(q Request) error {
	if !hevdOwnerActions[q.Action] {
		return fmt.Errorf("dispatch %s is not served to an owner key by hevd", q.Action)
	}
	if reason := hevdOwnerBulk(q); reason != "" {
		return fmt.Errorf("%s is not served by hevd", reason)
	}
	if q.WorkspaceName != "" && !workspace.ValidName(q.WorkspaceName) {
		return fmt.Errorf("invalid workspace name")
	}
	if q.Meta.WorkspaceName != "" && !workspace.ValidName(q.Meta.WorkspaceName) {
		return fmt.Errorf("invalid workspace name")
	}
	if q.Name != "" && !ValidAddress(q.Name) {
		return fmt.Errorf("invalid run name")
	}
	return nil
}

// Credential classes a hevd route presents.
const (
	hevdAuthToken = "token"
	hevdAuthGrant = "grant"
	hevdAuthOwner = "owner"
)

// hevdRoute is the endpoint and credential class one request uses.
type hevdRoute struct {
	ep   hevdnet.Endpoint
	auth string
}

// hostTransport decides how h is reached for q. It reads the endpoint table
// only for actions hevd serves; a table that cannot be read, or an endpoint
// that is malformed, is an error, not a reason to use SSH.
//
// Reads go to hevd with the listener token. A mutation goes to hevd with the
// endpoint's owner key when it has one and the action is an owner action,
// else with its grant credential when the action is a grant action that
// needs no owner authority. Everything else is SSH by operation class,
// decided before any network call: bulk transfers, actions hevd does not
// serve, and owner-authority requests to an endpoint with no owner key.
// transport = "hevd" refuses those instead. Once a route is chosen nothing
// falls back to SSH.
func hostTransport(h Host, q Request) (string, hevdRoute, error) {
	switch h.Transport {
	case TransportSSH:
		return TransportSSH, hevdRoute{}, nil
	case TransportAuto, TransportHEVD:
	default:
		return "", hevdRoute{}, fmt.Errorf("unknown dispatch transport %q (want hevd or ssh)", h.Transport)
	}
	name := endpointName(h)
	ssh := func(why string) (string, hevdRoute, error) {
		if h.Transport == TransportHEVD {
			return "", hevdRoute{}, fmt.Errorf("host %s selects transport hevd but %s; use transport = \"ssh\" for it", name, why)
		}
		return TransportSSH, hevdRoute{}, nil
	}
	read := hevdActions[q.Action] && !(q.Action == "review-fetch" && q.Bundle)
	bulk := hevdOwnerBulk(q)
	owner := !read && hevdOwnerActions[q.Action] && bulk == ""
	authority := ownerAuthority(q)
	grant := !read && hevdGrantActions[q.Action] && authority == ""
	if !read && !owner && !grant {
		switch {
		case bulk != "":
			return ssh(fmt.Sprintf("this %s carries %s, which hevd does not serve", q.Action, bulk))
		case hevdOwnerActions[q.Action] || hevdGrantActions[q.Action]:
			return ssh(fmt.Sprintf("hevd does not serve this %s", q.Action))
		}
		return ssh(fmt.Sprintf("hevd does not serve dispatch %s", q.Action))
	}
	ep, ok, err := hevdnet.Lookup(name)
	if err != nil {
		return "", hevdRoute{}, fmt.Errorf("%w; not choosing a transport for %s", err, name)
	}
	if !ok {
		return ssh(fmt.Sprintf("[peers.hosts.%s] has no endpoint", name))
	}
	switch {
	case read:
		return TransportHEVD, hevdRoute{ep, hevdAuthToken}, nil
	case owner && ep.Owner != "":
		return TransportHEVD, hevdRoute{ep, hevdAuthOwner}, nil
	case grant && ep.Grant != "":
		return TransportHEVD, hevdRoute{ep, hevdAuthGrant}, nil
	case grant:
		// A read-only endpoint: mutations stay on SSH by configuration.
		return ssh(fmt.Sprintf("its endpoint has no owner key or grant credential for %s; run `hev peers owner-key issue` (or `hev nodes hevd-token`) on %s and `hev peers hosts set %s --owner-file -` (or --grant-file) here", q.Action, name, name))
	case authority != "":
		return ssh(fmt.Sprintf("this %s needs owner authority (%s) and its endpoint has no owner key; run `hev peers owner-key issue` on %s and `hev peers hosts set %s --owner-file -` here", q.Action, authority, name, name))
	}
	return ssh(fmt.Sprintf("its endpoint has no owner key for %s; run `hev peers owner-key issue` on %s and `hev peers hosts set %s --owner-file -` here", q.Action, name, name))
}

// endpointName is the [peers.hosts] key for h: its endpoint setting, else
// its SSH alias.
func endpointName(h Host) string {
	if h.Endpoint != "" {
		return h.Endpoint
	}
	return h.SSH
}

// ownerAuthority names the part of q that only the owner's unrestricted SSH
// path may carry, or "" when a grant may send q.
func ownerAuthority(q Request) string {
	switch {
	case len(q.Transfer) > 0:
		return "a repository transfer"
	case q.Orchestrator != "":
		return "an orchestrator identity"
	case strings.HasPrefix(q.Name, "o-"):
		return "an orchestrator"
	case q.Meta.Parent != "" || q.Meta.Forward != nil || q.Meta.Imported || q.Meta.ParentHostName != "" || q.Meta.ParentHost.SSH != "":
		return "a delegated or forwarded run"
	case q.Resolve != "":
		return "a decision resolve, which relaunches the run"
	case q.FromValidation || q.ValidationRecord != (ValidationRecord{}):
		return "a validation result"
	case q.AdmissionOnly || q.ReserveClass || q.ClassToken != "" || q.ScopeOwner != nil || q.ScopeOwnerLabel != "":
		return "an admission probe"
	case q.Dequeue:
		return "a queue release"
	}
	return ""
}

// errHEVDNotServed is an older hevd's definitive answer that it has no
// dispatch endpoint. Auto transport then uses SSH; explicit hevd refuses.
var errHEVDNotServed = errors.New("hevd on this host does not serve dispatch reads; update hev there")

// hevdRPC makes one bounded attempt. Every failure is a transportError, as
// over SSH, so callers treat the host as unreachable; none falls back. A
// grant action whose outcome is not known is an OutcomeUnknownError instead:
// the target may have acted, so the caller must inspect, never resend.
func hevdRPC(ctx context.Context, h Host, route hevdRoute, q Request) (Response, error) {
	var r Response
	name := endpointName(h)
	ep := route.ep
	switch route.auth {
	case hevdAuthOwner:
		return hevdMutationRPC(ctx, name, ep, q, HEVDOwnerHeader, ep.Owner, HEVDOwnerMutation(q.Action), q)
	case hevdAuthGrant:
		return hevdGrantRPC(ctx, name, ep, q)
	}
	safe, err := HEVDRequest(q)
	if err != nil {
		return r, err
	}
	if err := hevdnet.PostJSON(ctx, nil, name, ep, HEVDRPCPath, safe, &r, hevdnet.MaxResponse); err != nil {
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

// OutcomeUnknownError is a hevd mutation that may or may not have happened:
// the request left this host, and no definitive answer came back. It names
// the idempotency key the target recorded; nothing resends it.
type OutcomeUnknownError struct {
	Host, Action, Name, Key string
	err                     error
}

func (e *OutcomeUnknownError) Error() string {
	what := "dispatch " + e.Action
	if e.Name != "" {
		what += " " + e.Name
	}
	return fmt.Sprintf("%s on %s: outcome unknown (%v); not retried and not sent over ssh; inspect with `hev dispatch show %s` before sending it again (idempotency key %s)", what, e.Host, e.err, e.Name, e.Key)
}
func (e *OutcomeUnknownError) Unwrap() error { return e.err }

// IsOutcomeUnknown reports whether err is an ambiguous hevd mutation.
func IsOutcomeUnknown(err error) bool {
	var u *OutcomeUnknownError
	return errors.As(err, &u)
}

// hevdGrantRPC sends one grant action with the grant credential and, for a
// mutation, a fresh idempotency key. One attempt.
func hevdGrantRPC(ctx context.Context, host string, ep hevdnet.Endpoint, q Request) (Response, error) {
	body, err := NewHEVDGrantBody(q)
	if err != nil {
		return Response{}, err
	}
	return hevdMutationRPC(ctx, host, ep, q, HEVDGrantHeader, ep.Grant, hevdMutations[q.Action], body)
}

// hevdMutationRPC sends body with one credential header and, for a
// mutation, a fresh idempotency key. One attempt; a refusal is definitive
// and anything after the connection opened is outcome unknown.
func hevdMutationRPC(ctx context.Context, host string, ep hevdnet.Endpoint, q Request, header, credential string, mutation bool, body any) (Response, error) {
	var r Response
	headers := map[string]string{header: credential}
	key := ""
	if mutation {
		key = hevdnet.NewIdempotencyKey()
		headers[HEVDIdempotencyHeader] = key
	}
	err := hevdnet.PostJSONWith(ctx, nil, host, ep, HEVDRPCPath, headers, body, &r, hevdnet.MaxResponse)
	if err != nil {
		var he *hevdnet.Error
		switch {
		case errors.As(err, &he) && he.Unreachable:
			// No connection was made: nothing ran.
			return Response{}, transportError{err}
		case errors.As(err, &he) && he.Status >= 400 && he.Status < 500:
			// Including 404 from a hevd too old for this credential: a
			// mutation never falls back to SSH once a credential routed it.
			// A definitive refusal: the target ran nothing.
			return Response{}, transportError{err}
		case errors.As(err, &he) && he.Status == http.StatusServiceUnavailable:
			// Busy: refused before recording the key, so nothing ran.
			return Response{}, transportError{err}
		case key == "":
			return Response{}, transportError{err}
		}
		return Response{}, &OutcomeUnknownError{Host: host, Action: q.Action, Name: q.Name, Key: key, err: err}
	}
	if r.Error != "" {
		return r, remoteError(r)
	}
	return r, nil
}

// HEVDTrace is the provenance a grant request may carry. It is recorded on
// the run's trace and grants nothing.
type HEVDTrace struct {
	TraceID      string    `json:"trace_id,omitempty"`
	ParentSpanID string    `json:"parent_span_id,omitempty"`
	Asks         []AskSpan `json:"asks,omitempty"`
	Untraced     string    `json:"untraced,omitempty"`
}

// HEVDGrantBody is the whole wire form of a grant request. The target
// decodes it with unknown fields refused, so launch authority (transfer, cap,
// namespace, orchestrator, parent, scope, validation) cannot be smuggled in;
// Sender and RequestedBy exist only so a claim that differs from the
// authenticated grant is refused rather than ignored.
type HEVDGrantBody struct {
	Action         string     `json:"action"`
	Name           string     `json:"name,omitempty"`
	WorkspaceName  string     `json:"workspace_name,omitempty"`
	Order          string     `json:"order,omitempty"`
	Note           string     `json:"note,omitempty"`
	SupersededBy   string     `json:"superseded_by,omitempty"`
	URL            string     `json:"url,omitempty"`
	Level          string     `json:"level,omitempty"`
	HaltTimeout    string     `json:"halt_timeout,omitempty"`
	MirrorSnapshot bool       `json:"mirror_snapshot,omitempty"`
	Caller         *Caller    `json:"caller,omitempty"`
	Trace          *HEVDTrace `json:"trace,omitempty"`
	Sender         string     `json:"sender,omitempty"`
	RequestedBy    string     `json:"requested_by,omitempty"`
}

// Bounds on a grant request's free text, below hevdnet.MaxWire overall.
const (
	maxHEVDOrder = 256 << 10
	maxHEVDNote  = 256 << 10
	maxHEVDShort = 512
)

// NewHEVDGrantBody converts a client request. Fields the target re-derives
// from its own policy (cap, workspace, namespace, harness wrapper, config
// path, the default local sender) are not sent; a request that needs owner
// authority is refused (hostTransport routes it to SSH before this).
func NewHEVDGrantBody(q Request) (HEVDGrantBody, error) {
	if reason := ownerAuthority(q); reason != "" {
		return HEVDGrantBody{}, fmt.Errorf("dispatch %s needs owner authority (%s); hevd does not carry it", q.Action, reason)
	}
	b := HEVDGrantBody{Action: q.Action, Name: q.Name, WorkspaceName: q.WorkspaceName, Order: q.Order, Note: q.Note, SupersededBy: q.SupersededBy, URL: q.URL, Level: q.Level, HaltTimeout: q.HaltTimeout, MirrorSnapshot: q.MirrorSnapshot, Caller: q.Caller}
	if b.WorkspaceName == "" && q.Meta.WorkspaceName != "" {
		b.WorkspaceName = q.Meta.WorkspaceName
	}
	if q.Meta.TraceID != "" || q.Meta.ParentSpanID != "" || len(q.Meta.Asks) > 0 || q.Meta.Untraced != "" {
		b.Trace = &HEVDTrace{TraceID: q.Meta.TraceID, ParentSpanID: q.Meta.ParentSpanID, Asks: q.Meta.Asks, Untraced: q.Meta.Untraced}
	}
	return b, b.validate()
}

func (b HEVDGrantBody) validate() error {
	if !hevdGrantActions[b.Action] {
		return fmt.Errorf("dispatch action not served by hevd")
	}
	if b.WorkspaceName != "" && !workspace.ValidName(b.WorkspaceName) {
		return fmt.Errorf("invalid workspace name")
	}
	switch b.Action {
	case "admission-add", "admission-remove", "admission-ls":
		if b.Name != "" {
			return fmt.Errorf("invalid admission request")
		}
	default:
		if !ValidName(b.Name) {
			return fmt.Errorf("invalid run name")
		}
	}
	if len(b.Order) > maxHEVDOrder || len(b.Note) > maxHEVDNote {
		return fmt.Errorf("dispatch request exceeds hevd size limit")
	}
	for _, v := range []string{b.SupersededBy, b.URL, b.Level, b.HaltTimeout} {
		if len(v) > maxHEVDShort || strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("invalid dispatch request field")
		}
	}
	if b.SupersededBy != "" && !ValidAddress(b.SupersededBy) {
		return fmt.Errorf("invalid superseded_by")
	}
	if b.Trace != nil && len(b.Trace.Asks) > 64 {
		return fmt.Errorf("too many asks")
	}
	return nil
}

// HEVDGrantRequest is the target's side: it checks a decoded body against
// the authenticated grant name and returns the request the forced-command
// path receives. A claimed sender or requester other than the grant is
// refused, never rewritten.
func HEVDGrantRequest(b HEVDGrantBody, grant string) (Request, error) {
	if grant == "" {
		return Request{}, fmt.Errorf("authenticated grant required")
	}
	if err := b.validate(); err != nil {
		return Request{}, err
	}
	if b.Sender != "" && b.Sender != grant {
		return Request{}, fmt.Errorf("permission denied: sender is the authenticated grant, not %q", b.Sender)
	}
	if b.RequestedBy != "" && b.RequestedBy != grant {
		return Request{}, fmt.Errorf("permission denied: requested_by is the authenticated grant, not %q", b.RequestedBy)
	}
	q := Request{Action: b.Action, Name: b.Name, WorkspaceName: b.WorkspaceName, Order: b.Order, Note: b.Note, SupersededBy: b.SupersededBy, URL: b.URL, Level: b.Level, HaltTimeout: b.HaltTimeout, MirrorSnapshot: b.MirrorSnapshot, Caller: b.Caller}
	if b.Trace != nil {
		q.Meta = Meta{TraceID: b.Trace.TraceID, ParentSpanID: b.Trace.ParentSpanID, Asks: b.Trace.Asks, Untraced: b.Trace.Untraced}
	}
	return q, nil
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
