package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hev/kit/pkg/kitapi"
)

const hostedOrdersPath = "/v1/orders"

var errHostedOrders = errors.New("hosted orders unavailable")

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
		return errHostedOrders
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return errHostedOrders
	}
	safe := mirrorSecret.ReplaceAllString(strings.ReplaceAll(string(raw), h.key, "[redacted]"), "[redacted]")
	if json.Unmarshal([]byte(safe), out) != nil {
		return errHostedOrders
	}
	return nil
}

func (h *HostedOrders) list(ctx context.Context, host string) ([]hostedOrder, error) {
	query := url.Values{"limit": {"200"}}
	if host != "" {
		query.Set("host", host)
	}
	var orders []hostedOrder
	// The service retains up to 10,000 mirror rows. Leave headroom for
	// relay rows while bounding memory and rejecting non-advancing cursors.
	for range 100 {
		var page struct {
			Data *[]hostedOrder `json:"data"`
			Next string         `json:"next_cursor"`
		}
		if err := h.get(ctx, hostedOrdersPath, query, &page); err != nil || page.Data == nil || len(*page.Data) > 200 {
			return nil, errHostedOrders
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
	return nil, errHostedOrders
}

func (o hostedOrder) valid(cfg Config, host string) bool {
	_, configured := cfg.Hosts[o.Host]
	return configured && (host == "" || host == o.Host) && ValidAddress(o.Name) &&
		ValidLabel(o.State) && !o.Start.IsZero()
}

// Inventory returns the remote rows supplied by the hosted service, grouped
// in the same shape as direct inventory. A row establishes coverage even
// when display filters will hide it.
func (h *HostedOrders) Inventory(ctx context.Context, cfg Config, host string) (map[string]Response, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	orders, err := h.list(ctx, host)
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
		out[o.Host] = r
	}
	return out, nil
}

type hostedDetail struct {
	hostedOrder
	Order       string          `json:"order"`
	Status      string          `json:"status"`
	Report      string          `json:"report"`
	Inbox       string          `json:"inbox"`
	Result      json.RawMessage `json:"result"`
	Decisions   json.RawMessage `json:"decisions"`
	ReviewNotes json.RawMessage `json:"review_notes"`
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
	return Response{Active: mirrorActive(row.State), Files: files, Message: message}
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
		return Response{}, errHostedOrders
	}
	return (hostedDetail{hostedOrder: match}).response(), nil
}
