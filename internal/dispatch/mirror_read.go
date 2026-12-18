package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/hev/kit/pkg/kitapi"
)

const hostedOrdersPath = "/v1/orders"

var errHostedOrders = errors.New("hosted orders unavailable")

// HostedError is a hosted Orders read failure with a fixed, non-secret
// reason code. It never carries the API origin, the key, a server body or a
// decode message: only one of the reason words below.
type HostedError struct{ Reason string }

func (e *HostedError) Error() string        { return errHostedOrders.Error() + " (" + e.Reason + ")" }
func (e *HostedError) Is(target error) bool { return target == errHostedOrders }

// HostedReason returns err's reason code, or "" when err is not a hosted
// Orders read failure.
func HostedReason(err error) string {
	var h *HostedError
	if errors.As(err, &h) {
		return h.Reason
	}
	return ""
}

func hostedFailure(reason string) error { return &HostedError{Reason: reason} }

// hostedReason classifies a client error into a fixed vocabulary.
func hostedReason(err error) string {
	var apiErr *kitapi.Error
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, kitapi.ErrUnauthorized):
		return "http 401"
	case errors.As(err, &apiErr) && apiErr.Location != "":
		return "redirect"
	case errors.As(err, &apiErr):
		return fmt.Sprintf("http %d", apiErr.Status)
	case strings.Contains(err.Error(), ": decode: "):
		return "decode"
	case strings.Contains(err.Error(), "not signed in"):
		return "not signed in"
	case strings.Contains(err.Error(), "Client.Timeout"), strings.Contains(err.Error(), "deadline exceeded"):
		return "timeout"
	}
	return "network"
}

// HostedOrders uses the same workspace binding as the mirror publisher.
type HostedOrders struct {
	client *kitapi.Client
	key    string
}

func OpenHostedOrders(cfg Config) (*HostedOrders, bool) {
	signIn, ok := orderMirrorSignIn(cfg.SelectedWorkspace.Name)
	if !ok {
		return nil, false
	}
	client := kitapi.New(signIn.API, signIn.Key)
	client.Retries = 0
	return &HostedOrders{client: client, key: signIn.Key}, true
}

type hostedOrder struct {
	Row
	PRURL     string    `json:"pr_url"`
	SessionID string    `json:"session_id"`
	End       time.Time `json:"end"`
	Title     string    `json:"title"`
	Decision  string    `json:"decision"`
	Attention string    `json:"attention_status"`
	Outcome   struct {
		Kind     string `json:"kind"`
		Key      string `json:"key"`
		Question string `json:"question"`
		Reason   string `json:"reason"`
	} `json:"outcome"`
	// The hosted wire has numeric halt counters. Native Rows use booleans.
	Steer json.RawMessage `json:"steer"`
}

func (o hostedOrder) row() Row {
	r := o.Row
	if r.Kind == "" {
		r.Kind = "run"
	}
	if strings.HasPrefix(r.Name, "o-") {
		// Host-side hevd mirrors orchestrators as o-NAME; the service
		// labels every mirror row a run.
		r.Kind = "orch"
	}
	r.PR, r.Trace, r.Attention = o.PRURL, o.SessionID, o.Attention
	if r.Trace == "" {
		r.Trace = r.TraceID
	}
	r.Outcome, r.Key, r.Question, r.Reason = o.Outcome.Kind, o.Outcome.Key, o.Outcome.Question, o.Outcome.Reason
	switch r.State {
	case StateClosed:
		r.ClosedAt, r.ClosedReason = o.End, o.Decision
	case "blocked":
		if r.Outcome == "" {
			r.Outcome, r.Reason = OutcomeBlocked, o.Decision
		}
	}
	if len(o.Steer) != 0 {
		var counts map[string]json.RawMessage
		if json.Unmarshal(o.Steer, &counts) == nil && counts != nil {
			for _, key := range []string{"halting", "halted"} {
				var count int
				if json.Unmarshal(counts[key], &count) == nil {
					counts[key], _ = json.Marshal(count > 0)
				}
			}
			raw, _ := json.Marshal(counts)
			_ = json.Unmarshal(raw, &r.Steer)
		}
	}
	return r
}

// Normalize JSON before stripping tokens, including tokens escaped by the
// server. Never expose server error bodies, URL strings or decode errors.
func (h *HostedOrders) get(ctx context.Context, path string, query url.Values, out any) error {
	var value any
	if err := h.client.Do(ctx, http.MethodGet, path, query, nil, &value); err != nil {
		return hostedFailure(hostedReason(err))
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return hostedFailure("decode")
	}
	safe := mirrorSecret.ReplaceAllString(strings.ReplaceAll(string(raw), h.key, "[redacted]"), "[redacted]")
	if json.Unmarshal([]byte(safe), out) != nil {
		return hostedFailure("decode")
	}
	return nil
}

// HostedQuery narrows a hosted list with the service's documented filters
// (host and state are part of the v1 contract; several state values are an
// OR). Empty fields send nothing, as older clients did.
type HostedQuery struct {
	Host   string
	States []string
}

// OpenStates are the hosted RunState values of an order that is still in
// flight or waiting on a person.
var OpenStates = []string{"queued", "running", "halting", "launch-unconfirmed", "died", "halted", "needs-review", "blocked", "timeout", "failed", "done"}

func (h *HostedOrders) list(ctx context.Context, host string) ([]hostedOrder, error) {
	return h.query(ctx, HostedQuery{Host: host})
}

func (h *HostedOrders) query(ctx context.Context, hq HostedQuery) ([]hostedOrder, error) {
	query := url.Values{"limit": {"200"}}
	if hq.Host != "" {
		query.Set("host", hq.Host)
	}
	for _, state := range hq.States {
		if ValidLabel(state) {
			query.Add("state", state)
		}
	}
	var orders []hostedOrder
	// The service retains up to 10,000 mirror rows. Leave headroom for
	// relay rows while bounding memory and rejecting non-advancing cursors.
	for range 100 {
		var page struct {
			Data *[]hostedOrder `json:"data"`
			Next string         `json:"next_cursor"`
		}
		if err := h.get(ctx, hostedOrdersPath, query, &page); err != nil {
			return nil, err
		}
		if page.Data == nil || len(*page.Data) > 200 {
			return nil, hostedFailure("shape")
		}
		orders = append(orders, *page.Data...)
		if page.Next == "" {
			return orders, nil
		}
		if page.Next == query.Get("cursor") {
			break
		}
		query.Set("cursor", page.Next)
	}
	return nil, hostedFailure("pagination")
}

func (o hostedOrder) valid(cfg Config, host string) bool {
	_, configured := cfg.Hosts[o.Host]
	return configured && (host == "" || host == o.Host) && ValidAddress(o.Name) &&
		ValidLabel(o.State) && !o.Start.IsZero()
}

// Inventory returns the remote rows supplied by the hosted service, grouped
// in the same shape as direct inventory. A row establishes coverage even
// when display filters will hide it. So does a successful answer for a host
// known to publish to the hosted service (its hevd mirrors orders itself, or
// it had hosted rows recently): zero rows there means zero orders, not a
// reason to scan the host directly. Use --live for the direct view.
func (h *HostedOrders) Inventory(ctx context.Context, cfg Config, host string) (map[string]Response, error) {
	return h.InventoryQuery(ctx, cfg, HostedQuery{Host: host})
}

// InventoryQuery is Inventory with server-side filters.
func (h *HostedOrders) InventoryQuery(ctx context.Context, cfg Config, hq HostedQuery) (map[string]Response, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	host := hq.Host
	orders, err := h.query(ctx, hq)
	if err != nil {
		return nil, err
	}
	out := map[string]Response{}
	seen := map[[2]string]bool{}
	for _, o := range orders {
		if !o.valid(cfg, host) || cfg.Hosts[o.Host].Local {
			continue
		}
		key := [2]string{o.Host, o.Name}
		if seen[key] {
			continue
		}
		seen[key] = true
		r := out[o.Host]
		r.Rows = append(r.Rows, o.row())
		r.Reachable = true
		out[o.Host] = r
	}
	covered := make([]string, 0, len(out))
	for name := range out {
		covered = append(covered, name)
	}
	RememberHostedCoverage(covered...)
	for _, name := range KnownHostedCoverage() {
		if target, ok := cfg.Hosts[name]; !ok || target.Local || (host != "" && host != name) {
			continue
		}
		if _, ok := out[name]; !ok {
			out[name] = Response{Reachable: true}
		}
	}
	return out, nil
}

// Hosted coverage remembers, per client, which hosts published to the hosted
// service within hostedCoverageTTL. It is bounded by the configured hosts and
// holds only host labels and times.
const hostedCoverageTTL = 14 * 24 * time.Hour
const hostedCoverageMax = 256

var hostedCoverageMu sync.Mutex

func hostedCoveragePath() string { return filepath.Join(Root(), ".hosted-coverage.json") }

func loadHostedCoverage() map[string]time.Time {
	out := map[string]time.Time{}
	b, err := os.ReadFile(hostedCoveragePath())
	if err != nil || len(b) > 64<<10 {
		return out
	}
	_ = json.Unmarshal(b, &out)
	for name, at := range out {
		if !ValidName(name) || time.Since(at) > hostedCoverageTTL {
			delete(out, name)
		}
	}
	return out
}

// RememberHostedCoverage records that hosts publish their orders to the
// hosted service: they had hosted rows, or their hevd reported it mirrors.
func RememberHostedCoverage(hosts ...string) {
	if len(hosts) == 0 {
		return
	}
	hostedCoverageMu.Lock()
	defer hostedCoverageMu.Unlock()
	known := loadHostedCoverage()
	now := time.Now().UTC()
	changed := false
	for _, h := range hosts {
		if ValidName(h) && now.Sub(known[h]) > time.Hour {
			known[h], changed = now, true
		}
	}
	if !changed {
		return
	}
	for len(known) > hostedCoverageMax {
		oldest := ""
		for name, at := range known {
			if oldest == "" || at.Before(known[oldest]) {
				oldest = name
			}
		}
		delete(known, oldest)
	}
	if os.MkdirAll(Root(), 0700) == nil {
		_ = WriteJSON(hostedCoveragePath(), known)
	}
}

// KnownHostedCoverage lists hosts remembered as hosted-covered.
func KnownHostedCoverage() []string {
	hostedCoverageMu.Lock()
	defer hostedCoverageMu.Unlock()
	var out []string
	for name := range loadHostedCoverage() {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

type hostedDetail struct {
	hostedOrder
	Updates     []kitapi.OrderUpdate `json:"updates"`
	Order       string               `json:"order"`
	Status      string               `json:"status"`
	Report      string               `json:"report"`
	Inbox       string               `json:"inbox"`
	Result      json.RawMessage      `json:"result"`
	Decisions   json.RawMessage      `json:"decisions"`
	ReviewNotes json.RawMessage      `json:"review_notes"`
}

func (d hostedDetail) response() Response {
	row := d.row()
	meta, _ := json.MarshalIndent(row.Meta, "", "  ")
	files := map[string]string{"meta.json": string(meta)}
	message := "Hosted order state: " + row.State
	if d.Order == "" && d.Status == "" && d.Report == "" && len(d.Result) == 0 {
		message += " (metadata snapshot; use --live for run files)"
		if d.Title != "" {
			message += "\n" + d.Title
		}
		if d.Decision != "" {
			message += "\nDecision: " + d.Decision
		}
		if row.Error != "" {
			message += "\nError: " + row.Error
		}
	} else {
		files["order.md"], files["status.md"], files["report.md"], files["inbox.md"] = d.Order, d.Status, d.Report, d.Inbox
		files["result.json"], files["decisions.json"], files["review-notes.json"] = string(d.Result), string(d.Decisions), string(d.ReviewNotes)
	}
	return Response{Active: mirrorActive(row.State), Files: files, Message: message, Journal: timeline(d.Updates)}
}

// Show tries the detail endpoint, then the list snapshot. Older services
// expose mirrored orders only in the list, keyed by host and name.
func (h *HostedOrders) Show(ctx context.Context, cfg Config, host, name string) (Response, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	detailCtx, cancelDetail := context.WithTimeout(ctx, 3*time.Second)
	var detail hostedDetail
	err := h.get(detailCtx, hostedOrdersPath+"/"+url.PathEscape(name), nil, &detail)
	cancelDetail()
	if err == nil && detail.Name == name && detail.valid(cfg, host) {
		return detail.response(), nil
	}
	orders, err := h.list(ctx, host)
	if err != nil {
		return Response{}, err
	}
	var match hostedOrder
	for _, o := range orders {
		if o.Name != name || !o.valid(cfg, host) {
			continue
		}
		if match.Host != "" && match.Host != o.Host {
			return Response{}, errors.New("hosted order is ambiguous; select --host")
		}
		match = o
	}
	if match.Host == "" {
		return Response{}, hostedFailure("not found")
	}
	return (hostedDetail{hostedOrder: match}).response(), nil
}
