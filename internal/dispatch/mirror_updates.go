package dispatch

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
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
		out = append(out, kitapi.OrderUpdate{Source: source, At: at.UTC(), Actor: clean(actor, 120), Outcome: clean(outcome, 64), Text: clean(text, 4096), Head: mirrorField(head, journalHead, scrub)})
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
	// The worker's report summary, once the current attempt has ended. Each
	// attempt has its own source, so a rework adds a new summary.
	var current Result
	if readJSON(filepath.Join(dir, "result.json"), &current) == nil && !current.End.IsZero() && !m.Start.IsZero() {
		if line := firstLine(filepath.Join(dir, "report.md"), 512); line != "" {
			add(fmt.Sprintf("report:%d", m.Start.Unix()), current.End, current.Harness, "report", line, current.Head)
		}
	}
	// status.md progress lines enter the journal once; the journal then
	// carries them, with worker and orchestrator entries, to the ledger.
	entries := readJournal(dir)
	known := make(map[string]bool, len(entries))
	for _, e := range entries {
		known[e.ID] = true
	}
	ingestStatus(dir, m.Start, m.Harness, known)
	for _, u := range journalUpdates(readJournal(dir)) {
		add(u.Source, u.At, u.Actor, u.Outcome, u.Text, u.Head)
	}
	return out
}

// orchestratorUpdates projects an orchestrator's journal, completed round
// replies and steer receipts.
func orchestratorUpdates(name string) []kitapi.OrderUpdate {
	scrub, err := redact.New([]byte("hev dispatch mirrored order metadata"))
	if err != nil {
		return nil
	}
	dir := OrchestratorDir(name)
	var out []kitapi.OrderUpdate
	add := func(u kitapi.OrderUpdate) {
		if u.At.IsZero() || len(out) >= 4096 || cleanMirrorText(scrub, u.Source, "") != u.Source {
			return
		}
		clean := func(s string, n int) string {
			s, _ = clip(cleanMirrorText(scrub, s, ""), n)
			return s
		}
		u.At, u.Actor, u.Outcome, u.Text, u.Head = u.At.UTC(), clean(u.Actor, 120), clean(u.Outcome, 64), clean(u.Text, 4096), mirrorField(u.Head, journalHead, scrub)
		out = append(out, u)
	}
	store := steer.OrchestratorStore(Root(), name)
	messages, _ := store.List()
	for _, msg := range messages {
		if steer.ValidID(msg.ID) && msg.Target == store.Target {
			add(kitapi.OrderUpdate{Source: "steer:" + msg.ID, At: msg.QueuedAt, Actor: msg.From, Outcome: "queued", Text: msg.Text})
		}
	}
	for _, u := range roundUpdates(dir) {
		add(u)
	}
	for _, u := range journalUpdates(readJournal(dir)) {
		add(u)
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

// ReindexHost replays every order of workspace on h from this client, with
// bounded concurrency and an overall deadline. It is the fallback for a host
// without its own binding; such a host only ever returns snapshots.
func ReindexHost(ctx context.Context, h Host, workspace string) (int, int) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	listCtx, cancelList := context.WithTimeout(ctx, 30*time.Second)
	r, err := RPC(listCtx, h, Request{Action: "list", WorkspaceName: workspace, Filter: &ListFilter{States: []string{"-"}}})
	cancelList()
	if err != nil {
		return 0, 1
	}
	names := r.Names
	if len(names) > 10000 {
		names = names[:10000]
	}
	var mu sync.Mutex
	done, failed := 0, 0
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for _, name := range names {
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(name string) {
			defer func() { <-sem; wg.Done() }()
			err := ReindexOrder(ctx, h, workspace, name)
			mu.Lock()
			if err == nil {
				done++
			} else {
				failed++
			}
			mu.Unlock()
		}(name)
	}
	wg.Wait()
	return done, failed
}
