package dispatch

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/hev/kit/internal/redact"
	"github.com/hev/kit/internal/steer"
	"github.com/hev/kit/pkg/kitapi"
)

// Project durable records, not differences between polls. In particular a
// queued receipt can already have a failed delivery when first observed.
func mirrorUpdates(root string, m Meta) []kitapi.OrderUpdate {
	scrub, err := redact.New([]byte("hev dispatch mirrored order metadata"))
	if err != nil {
		return nil
	}
	dir := filepath.Join(root, m.Name)
	var out []kitapi.OrderUpdate
	add := func(source string, at time.Time, actor, outcome, text, head string) {
		if at.IsZero() || len(out) >= 4096 || cleanMirrorText(scrub, source, "") != source {
			return
		}
		clean := func(s string, n int) string {
			s = cleanMirrorText(scrub, s, "")
			if len(s) > n {
				s = strings.ToValidUTF8(s[:n], "")
			}
			return s
		}
		out = append(out, kitapi.OrderUpdate{Source: source, At: at.UTC(), Actor: clean(actor, 120), Outcome: clean(outcome, 64), Text: clean(text, 4096), Head: mirrorField(head, mirrorID, scrub)})
	}
	store := steer.RunStore(root, m.Name)
	messages, _ := store.List()
	for _, msg := range messages {
		if !steer.ValidID(msg.ID) || msg.Target != store.Target {
			continue
		}
		ref := "steer:" + msg.ID
		add(ref, msg.QueuedAt, msg.From, "queued", msg.Text, "")
		mark := func(v *steer.Mark, outcome string) {
			if v != nil {
				add(ref, v.At, v.By, outcome, msg.Text, "")
			}
		}
		mark(msg.Injected, "injected")
		mark(msg.Acked, "acked")
		mark(msg.Escalated, "escalated")
		for _, v := range msg.Failures {
			mark(&v, "delivery-failed")
		}
	}
	for _, d := range loadDecisions(dir) {
		if !ValidDecisionKey(d.Key) {
			continue
		}
		ref := "decision:" + d.Key
		add(ref, d.Asked, m.Harness, "asked", d.Question, "")
		outcome := "resolved"
		if d.Closed {
			outcome = "closed"
		}
		add(ref, d.Resolved, d.ResolvedBy, outcome, d.Answer, "")
	}
	for _, a := range m.Asks {
		if ValidSpanID(a.SpanID) && a.Action != "start" && a.Action != "say" {
			add("ask:"+a.SpanID, a.Time, a.Caller.Sender, a.Action, a.Text, "")
		}
	}
	paths, _ := filepath.Glob(filepath.Join(dir, "result.json.*"))
	for _, path := range append(paths, filepath.Join(dir, "result.json")) {
		var result Result
		if readJSON(path, &result) != nil {
			continue
		}
		closed := result.ClosedAt
		result.ClosedAt = time.Time{}
		add("result", result.End, result.Harness, State(&result, false), result.Reason, result.Head)
		add("close", closed, result.ClosedBy, "closed", result.ClosedReason, result.Head)
	}
	return out
}

// ReindexOrder replays the same workspace-checked snapshot as a live watcher.
func ReindexOrder(ctx context.Context, h Host, workspace, name string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	binding, ok := orderMirrorSignIn(workspace)
	if !ok || !ValidName(name) {
		return fmt.Errorf("order mirror unavailable")
	}
	r, err := rpcTransport(ctx, h, Request{Action: "mirror-snapshot", Name: name, WorkspaceName: workspace})
	if err != nil || r.MirroredOrder == nil || r.MirroredOrder.Name != name {
		return fmt.Errorf("order snapshot unavailable")
	}
	w := mirrorWatch{Order: *r.MirroredOrder, Workspace: workspace, Binding: binding.fingerprint()}
	if !w.run(ctx, time.Second, nil) {
		return fmt.Errorf("order indexing failed")
	}
	return nil
}
