package peers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/hev/kit/internal/layerwire"
)

// LayerStore uses the journal basename as a stream, independent of the
// caller's home directory. Each host owns its own session names.
type LayerStore struct {
	*layerwire.Journal
	Host string
}

func (s *LayerStore) Lock(string) (func(), error) { return func() {}, nil }

func (s *LayerStore) Rows(path string) ([]Message, error) {
	docs, err := s.Documents("peer", s.Host, filepath.Base(path))
	if err != nil {
		return nil, err
	}
	rows := make([]Message, 0, len(docs))
	for _, d := range docs {
		var m Message
		if err := json.Unmarshal([]byte(d.Payload), &m); err != nil {
			return nil, err
		}
		if m == nil {
			return nil, fmt.Errorf("invalid peer journal row")
		}
		rows = append(rows, m)
	}
	slices.SortStableFunc(rows, func(a, b Message) int {
		x, _ := a["ts"].(float64)
		y, _ := b["ts"].(float64)
		if x < y {
			return -1
		}
		if x > y {
			return 1
		}
		return 0
	})
	return rows, nil
}

func (s *LayerStore) Append(path string, record any) error {
	m, ok := record.(Message)
	if !ok {
		return fmt.Errorf("invalid peer record")
	}
	stream := filepath.Base(path)
	id, _ := m["id"].(string)
	key := id
	if strings.HasSuffix(stream, ".receipts.jsonl") {
		key = fmt.Sprintf("%s\x00%s\x00%s", id, m["recipient_incarnation"], m["kind"])
	} else if chat, ok := m["chat"].(string); ok {
		key = chat
		if m["message"] != nil {
			key += "\x00" + newID()
			m["ts"] = now()
		}
	} else if id == "" {
		return fmt.Errorf("missing peer message ID")
	}
	d, err := layerwire.NewDocument("peer", s.Host, stream, key, m)
	if err != nil {
		return err
	}
	inserted, err := s.Insert(d)
	if err != nil || inserted || id == "" || key != id {
		return err
	}
	// A concurrent writer may have won after hold's initial read.
	rows, err := s.Rows(path)
	if err != nil {
		return err
	}
	for _, old := range rows {
		if old["id"] == id {
			return checkRetry(old, m)
		}
	}
	return fmt.Errorf("missing peer message after conditional insert")
}

type presence struct {
	Host  string  `json:"host"`
	At    float64 `json:"at"`
	Panes []Peer  `json:"panes"`
}

func (s *LayerStore) publish(ps []Peer) error {
	snapshot := presence{s.Host, now(), ps}
	d, err := layerwire.NewDocument("presence", s.Host, "inventory", "latest", snapshot)
	if err != nil {
		return err
	}
	_, err = s.UpsertLatest(d)
	return err
}

func (s *LayerStore) inventory(host string) (map[string]presence, error) {
	docs, err := s.Recent("presence", host, "inventory", time.Now().Add(-90*time.Second))
	if err != nil {
		return nil, err
	}
	latest := map[string]presence{}
	for _, d := range docs {
		var p presence
		if err := json.Unmarshal([]byte(d.Payload), &p); err != nil {
			return nil, err
		}
		if p.Host == d.Host && p.At > now()-90 && p.At > latest[p.Host].At {
			latest[p.Host] = p
		}
	}
	return latest, nil
}

func (e *Engine) LayerEnabled() bool {
	_, ok := e.store().(*LayerStore)
	return ok
}

func (e *Engine) allowed(host string, ps []Peer) []Peer {
	var result []Peer
	for _, p := range ps {
		if e.Scope.AllowsPane(host, p.scopeRow()) {
			result = append(result, p)
		}
	}
	return result
}

func (e *Engine) remoteEngine(host string) *Engine {
	remote := *e
	remote.Host = host
	remote.Storage = &LayerStore{e.store().(*LayerStore).Journal, host}
	return &remote
}

type layerDelivery struct {
	Target, Identity, From, ID, Body, Order, Run string
	Force, InboxOnly                             bool
}

func (e *Engine) sendLayer(host string, q layerDelivery, out io.Writer) error {
	s := e.store().(*LayerStore)
	snapshots, err := s.inventory(host)
	if err != nil {
		return err
	}
	p, err := find(e.allowed(host, snapshots[host].Panes), q.Target)
	if err != nil {
		return err
	}

	q.Identity = p.Identity
	if q.InboxOnly && (!p.Inbox || p.Run) {
		return fmt.Errorf("recipient requires a registered inbox")
	}
	if p.Inbox && !p.Run {
		m := Message{"id": q.ID, "from": q.From, "header": messageHeader(q.From), "message": q.Body}
		if q.Order != "" {
			m["order"] = q.Order
		}
		if q.Run != "" {
			m["run"] = q.Run
		}
		if _, err = e.remoteEngine(host).hold(p.Session, p.Identity, m); err != nil {
			return err
		}
		fmt.Fprintf(out, "%s: queued in inbox [id %s]; not acknowledged\n", p.Address, q.ID)
	} else {
		if p.Headless || !p.Run && p.Agent == "" {
			return fmt.Errorf("recipient requires a registered inbox")
		}
		d, err := layerwire.NewDocument("delivery", host, p.Session, q.ID, q)
		if err != nil {
			return err
		}
		inserted, err := s.Insert(d)
		if err != nil {
			return err
		}
		if !inserted {
			rows, err := s.Documents("delivery", host, p.Session)
			if err != nil {
				return err
			}
			for _, old := range rows {
				if old.ID == d.ID && old.Payload != d.Payload {
					return fmt.Errorf("message ID reused with different content or recipient")
				}
			}
		}
		fmt.Fprintf(out, "%s: queued for local delivery [id %s]\n", p.Address, q.ID)
	}
	return nil
}

// PollLayer runs on the recipient. Claim before a non-idempotent terminal
// action so overlapping daemons cannot paste twice. Record failures explicitly.
func (e *Engine) PollLayer(ctx context.Context) error {
	s := e.store().(*LayerStore)
	ps, err := e.list(ctx, true)
	if err != nil {
		return err
	}
	if err = s.publish(ps); err != nil {
		return err
	}
	requests, err := s.Documents("delivery", e.Host, "")
	if err != nil {
		return err
	}
	claims, err := s.Documents("claim", e.Host, "")
	if err != nil {
		return err
	}
	done := map[string]bool{}
	for _, d := range claims {
		done[d.Stream] = true
	}
	for _, d := range requests {
		if done[d.ID] {
			continue
		}
		var q layerDelivery
		if err := json.Unmarshal([]byte(d.Payload), &q); err != nil {
			return err
		}
		p, err := find(ps, q.Target)
		if err != nil || p.Identity != q.Identity || p.Session != d.Stream {
			continue
		}
		claim, err := layerwire.NewDocument("claim", e.Host, d.ID, d.ID, time.Now())
		if err != nil {
			return err
		}
		won, err := s.Insert(claim)
		if err != nil {
			return err
		}
		if !won {
			continue
		}
		args := []string{"send", q.Target, "-", "--from", q.From, "--id", q.ID}
		if q.Force {
			args = append(args, "--force")
		}
		if q.Order != "" {
			args = append(args, "--order", q.Order)
		}
		if q.Run != "" {
			args = append(args, "--run", q.Run)
		}
		local := *e
		local.remote = true
		local.expectedIdentity = q.Identity
		result := "delivered"
		if err := local.Run(ctx, args, strings.NewReader(q.Body), io.Discard, io.Discard); err != nil {
			result = err.Error()
		}
		receipt, err := layerwire.NewDocument("delivery_result", e.Host, d.ID, d.ID, result)
		if err != nil {
			return err
		}
		if _, err = s.Insert(receipt); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) WatchLayer(ctx context.Context, logger *slog.Logger) {
	if !e.LayerEnabled() {
		return
	}
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := e.PollLayer(ctx); err != nil && ctx.Err() == nil {
			logger.Warn("Layer peers poll", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func checkRetry(old, m Message) error {
	for _, k := range []string{"recipient_incarnation", "from", "from_agent", "from_cwd", "message", "thread", "order", "run", "dispatch_tag"} {
		if !reflect.DeepEqual(old[k], m[k]) {
			return fmt.Errorf("message ID reused with different content or recipient")
		}
	}
	return nil
}
