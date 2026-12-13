package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"
)

// encoding/json accepts duplicate and case-folded fields. Never merge
// conflicting recipient, content or receipt claims, even inside a data row.
func historyJSON(raw []byte, dst any, strict bool) bool {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	var value func(int) bool
	value = func(depth int) bool {
		if depth > 12 {
			return false
		}
		tok, err := d.Token()
		if err != nil {
			return false
		}
		if tok != json.Delim('{') && tok != json.Delim('[') {
			return true
		}
		seen := map[string]bool{}
		for d.More() {
			if tok == json.Delim('{') {
				k, err := d.Token()
				key, ok := k.(string)
				if err != nil || !ok || key != strings.ToLower(key) || seen[key] {
					return false
				}
				seen[key] = true
			}
			if !value(depth + 1) {
				return false
			}
		}
		_, err = d.Token()
		return err == nil
	}
	if !value(0) {
		return false
	}
	d = json.NewDecoder(bytes.NewReader(raw))
	if strict {
		d.DisallowUnknownFields()
	}
	return d.Decode(dst) == nil
}

type historyRow struct {
	Epoch     string  `json:"recipient_incarnation"`
	Session   string  `json:"recipient_session"`
	State     string  `json:"transport_state"`
	ID        string  `json:"id"`
	Message   string  `json:"message"`
	Kind      string  `json:"kind"`
	TS        float64 `json:"ts"`
	Workspace string  `json:"workspace"`
}

type historyPage struct {
	batch         []historyMessage
	next, skipped int
}

func (h *peerHistory) finalized(messages, events []byte, before int) (historyPage, error) {
	byID := map[string]historyMessage{}
	ids := []string{}
	for i, raw := range [][]byte{messages, events} {
		if bytes.Count(raw, []byte{'\n'}) > 16384 {
			return historyPage{}, errHistory
		}
		for line := range bytes.Lines(raw) {
			var r historyRow
			if !historyJSON(line, &r, false) {
				return historyPage{}, errHistory
			}
			if r.Epoch != h.owner.Epoch {
				continue
			}
			if r.ID == "" || r.TS <= 0 || r.TS > 1e11 || (r.Workspace != "" && r.Workspace != "hev") {
				return historyPage{}, errHistory
			}
			ms := int64(r.TS * 1000)
			m, found := byID[r.ID]
			if i == 0 {
				if found || r.Session != h.owner.Session || r.State != "queued" || r.Message == "" {
					return historyPage{}, errHistory
				}
				ids = append(ids, r.ID)
				byID[r.ID] = historyMessage{ID: r.ID, Message: r.Message, Sent: ms}
				continue
			}
			if !found {
				continue
			}
			switch r.Kind {
			case "consumed":
				if m.Consumed != 0 || ms < m.Sent {
					return historyPage{}, errHistory
				}
				m.Consumed = ms
			case "acknowledged":
				if m.Consumed == 0 || m.Ack != 0 || ms < m.Consumed {
					return historyPage{}, errHistory
				}
				m.Ack = ms
			default:
				return historyPage{}, errHistory
			}
			byID[r.ID] = m
		}
	}
	// Position in the append-only incarnation, independent of receipt changes.
	end := len(ids)
	if before > 0 {
		if before > end {
			return historyPage{}, errHistory
		}
		end = before - 1
	}
	var page historyPage
	for i := end - 1; i >= 0; i-- {
		m := byID[ids[i]]
		if m.Ack == 0 || m.Sent < h.since || m.Ack < h.cutoff || len(m.Message) > 4096 {
			page.skipped++
			continue
		}
		m.Message = h.clean(m.Message)
		if !h.valid(m) {
			return historyPage{}, errHistory
		}
		page.batch = append(page.batch, m)
		if len(page.batch) == 32 {
			if i > 0 {
				page.next = i + 1
			}
			break
		}
	}
	return page, nil
}

func (h *peerHistory) sync(ctx context.Context, out io.Writer, upload bool, before int) error {
	messages, receipts, ok := h.owner.HistorySnapshot()
	if !ok {
		return errHistory
	}
	page, err := h.finalized(messages, receipts, before)
	if err != nil {
		return err
	}
	if upload && len(page.batch) > 0 && !h.stillBound(ctx) {
		return errHistory
	}
	return h.writePage(ctx, out, page, upload)
}

func (h *peerHistory) writePage(ctx context.Context, out io.Writer, page historyPage, upload bool) error {
	batch := page.batch
	var reply struct {
		Accepted int `json:"accepted"`
	}
	if upload && len(batch) > 0 {
		body := map[string]any{"recipient_incarnation": h.owner.Epoch, "data": batch}
		if err := h.post(ctx, "/ingest", body, &reply); err != nil {
			return err
		}
		if reply.Accepted != len(batch) {
			return errHistory
		}
	}
	return json.NewEncoder(out).Encode(map[string]any{"eligible": len(batch), "accepted": reply.Accepted, "dry_run": !upload, "skipped": page.skipped, "next_before": page.next})
}
