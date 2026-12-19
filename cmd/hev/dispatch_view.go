package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/hev/kit/internal/dispatchtag"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/hev/kit/pkg/kitapi"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/redact"
)

// dispatchStates are the states a dispatch ls row can carry: a run's
// (dispatch.State, plus the queue and halt states the inventory adds) and an
// orchestrator's. --state accepts only these.
var dispatchStates = []string{
	"blocked", "broken", "closed", "complete", "died", "done", "failed",
	"halted", "halting", "handed-off", "idle", "launch-unconfirmed",
	"needs-review", "paused", "queued", "ready", "running", "stalled",
	"stopped", "timeout", "waiting",
}

// activeDispatchStates are the open, non-terminal states --active selects.
var activeDispatchStates = []string{"running", "queued", "waiting", "needs-review", "blocked", "ready"}

// parseDispatchStateFilter turns --state CSV or --active into the set of
// states ls keeps. Nil means no state filter. Unknown or empty tokens are
// refused, naming the valid states; --active and --state together are
// refused.
func parseDispatchStateFilter(csv string, stateSet, active bool) (map[string]bool, error) {
	if active && stateSet {
		return nil, fmt.Errorf("--active and --state are mutually exclusive; --active means --state %s", strings.Join(activeDispatchStates, ","))
	}
	if active {
		out := map[string]bool{}
		for _, s := range activeDispatchStates {
			out[s] = true
		}
		return out, nil
	}
	if !stateSet {
		return nil, nil
	}
	out := map[string]bool{}
	for _, tok := range strings.Split(csv, ",") {
		tok = strings.ToLower(strings.TrimSpace(tok))
		if tok == "" {
			return nil, fmt.Errorf("--state has an empty state; valid states: %s", strings.Join(dispatchStates, ", "))
		}
		if !slices.Contains(dispatchStates, tok) {
			return nil, fmt.Errorf("--state: unknown state %q; valid states: %s", tok, strings.Join(dispatchStates, ", "))
		}
		out[tok] = true
	}
	return out, nil
}

// filterDispatchRows keeps the rows whose name contains match (case
// insensitive) and whose state is in states. Either filter may be empty.
func filterDispatchRows(inv map[string]dispatch.Response, match string, states map[string]bool) {
	if match == "" && states == nil {
		return
	}
	match = strings.ToLower(match)
	for host, response := range inv {
		if response.Rows == nil {
			continue
		}
		rows := []dispatch.Row{}
		for _, row := range response.Rows {
			if match != "" && !strings.Contains(strings.ToLower(row.Name), match) {
				continue
			}
			if states != nil && !states[row.State] {
				continue
			}
			rows = append(rows, row)
		}
		response.Rows = rows
		inv[host] = response
	}
}

// compactErrorWidth caps the ERROR and DECISION columns of ls --compact,
// compactOrchWidth its ORCH column (a comma list of every orchestrator
// following the run).
const (
	compactErrorWidth = 60
	compactOrchWidth  = 32
)

// clip shortens s to at most n runes, marking the cut with an ellipsis.
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 1 {
		return string(r[:n])
	}
	return string(r[:n-1]) + "…"
}

// compactDispatchHeader and compactDispatchRow are ls --compact: the default
// table without TRACE, ROUNDS, LAST, NEXT and STEER, with ERROR, DECISION
// and ORCH capped.
const compactDispatchHeader = "NAME\tHOST\tSENDER\tPOSITION\tKIND\tORCH\tSTATE\tDECISION\tVALIDATION\tAGE\tPR\tTAG\tERROR"

func compactDispatchRow(w io.Writer, host string, row dispatch.Row, position string) {
	fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", row.Name, host, row.Sender, position, row.Kind, clip(row.Orchestrator, compactOrchWidth), row.State, clip(rowDecision(row), compactErrorWidth), row.Validation, time.Since(row.Start).Round(time.Second), row.PR, row.Tag, clip(rowError(row), compactErrorWidth))
}

// dispatchShowSections are the parts dispatch show --section prints.
var dispatchShowSections = []string{"order", "meta", "context", "status", "report", "logs"}

// dispatchShowView is how dispatch show prints when --brief, --section or
// --tail is set. The zero value is the full default view.
type dispatchShowView struct {
	// journal prints the order's timeline (show --journal).
	journal  bool
	brief    bool
	sections []string
	tail     int
}

func (v dispatchShowView) isDefault() bool {
	return !v.brief && !v.journal && len(v.sections) == 0 && v.tail == 0
}

func (v dispatchShowView) wants(section string) bool { return slices.Contains(v.sections, section) }

// parseDispatchShowView validates --brief, --section and --tail.
func parseDispatchShowView(brief bool, sections string, sectionSet bool, tail int, tailSet bool) (dispatchShowView, error) {
	v := dispatchShowView{brief: brief, tail: tail}
	if tailSet && tail <= 0 {
		return v, fmt.Errorf("--tail must be a positive number of lines, got %d", tail)
	}
	if sectionSet {
		if brief {
			return v, fmt.Errorf("--brief and --section are mutually exclusive")
		}
		for _, tok := range strings.Split(sections, ",") {
			tok = strings.ToLower(strings.TrimSpace(tok))
			if !slices.Contains(dispatchShowSections, tok) {
				return v, fmt.Errorf("--section: unknown section %q; valid sections: %s", tok, strings.Join(dispatchShowSections, ", "))
			}
			if !slices.Contains(v.sections, tok) {
				v.sections = append(v.sections, tok)
			}
		}
	}
	return v, nil
}

// tailLines keeps the last n lines of s; n <= 0 keeps everything.
func tailLines(s string, n int) string {
	if n <= 0 {
		return s
	}
	trimmed := strings.TrimRight(s, "\n")
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n") + "\n"
}

// scrubShown hides kit, layer and provider keys and license tokens from
// text the new show views print.
func scrubShown(s string) string { return redact.HideKitKeys(redact.PublicTokens(s), "") }

// dispatchBriefTail is how many lines of status.md and report.md --brief shows.
const dispatchBriefTail = 10

// printDispatchBrief is dispatch show --brief: one screen naming the run,
// where it is and what it is waiting on.
func printDispatchBrief(w io.Writer, r dispatch.Response, tail int) {
	var m dispatch.Meta
	_ = json.Unmarshal([]byte(r.Files["meta.json"]), &m)
	var res dispatch.Result
	hasResult := json.Unmarshal([]byte(r.Files["result.json"]), &res) == nil
	state := "unknown"
	if hasResult || r.Active {
		state = dispatch.State(&res, r.Active)
	}
	dash := func(s string) string {
		if strings.TrimSpace(s) == "" {
			return "-"
		}
		return s
	}
	decision := rowDecision(dispatch.Row{State: state, Outcome: res.Outcome, Key: res.Key, Question: res.Question, Reason: res.Reason, ClosedReason: res.ClosedReason})
	errLine := strings.SplitN(res.Error, "\n", 2)[0]
	if res.NotifyError != "" {
		if errLine != "" {
			errLine += "; "
		}
		errLine += "notify failed: " + strings.SplitN(res.NotifyError, "\n", 2)[0]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Run:      %s\n", dash(m.Name))
	fmt.Fprintf(&b, "Host:     %s\n", dash(m.Host))
	fmt.Fprintf(&b, "State:    %s\n", state)
	fmt.Fprintf(&b, "Branch:   %s\n", dash(m.Branch))
	fmt.Fprintf(&b, "Head:     %s\n", dash(res.Head))
	fmt.Fprintf(&b, "PR:       %s\n", dash(res.PR))
	fmt.Fprintf(&b, "Decision: %s\n", decision)
	fmt.Fprintf(&b, "Error:    %s\n", dash(errLine))
	if recSummary := recoverySummaryFromJSON(r.Files["recovery.json"]); recSummary != "" {
		fmt.Fprintf(&b, "Recovery: %s\n", recSummary)
	}
	if tail <= 0 {
		tail = dispatchBriefTail
	}
	for _, f := range []string{"status.md", "report.md"} {
		if body := tailLines(r.Files[f], tail); body != "" {
			fmt.Fprintf(&b, "--- %s (last %d lines) ---\n%s", f, tail, body)
		}
	}
	fmt.Fprint(w, scrubShown(b.String()))
}

// dispatchLogsFetch reads a run's worker log for show --section logs; tests
// replace it.
var dispatchLogsFetch = func(ctx context.Context, h dispatch.Host, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	r, err := dispatch.RPC(ctx, h, dispatch.Request{Action: "logs", Name: name, Cap: h.Cap})
	return r.Log, err
}

// printDispatchSections is dispatch show --section (and --tail alone, which
// tails every file of the default view).
func printDispatchSections(w io.Writer, r dispatch.Response, v dispatchShowView, logs func() (string, error)) error {
	if len(v.sections) == 0 {
		// --tail alone: the default view's files, each tailed.
		var b strings.Builder
		for _, f := range []string{"meta.json", "status.md", "report.md", "result.json", "inbox.md", "validation.json", "verdict.json", "schedule.json", "round-notes.md", "decisions.json"} {
			fmt.Fprintf(&b, "--- %s ---\n%s", f, tailLines(r.Files[f], v.tail))
		}
		fmt.Fprint(w, scrubShown(b.String()))
		return nil
	}
	for _, s := range v.sections {
		var body string
		switch s {
		case "order":
			body = r.Files["order.md"]
		case "meta":
			body = r.Files["meta.json"]
		case "context":
			var b strings.Builder
			showContext(&b, r.Files["meta.json"])
			body = b.String()
			if body == "" {
				body = "no context recipe for this run\n"
			}
		case "status":
			body = r.Files["status.md"]
		case "report":
			body = r.Files["report.md"]
		case "logs":
			if logs == nil {
				body = "logs unavailable from a hosted snapshot; use hev dispatch logs\n"
				break
			}
			text, err := logs()
			if err != nil {
				return fmt.Errorf("--section logs: %w", err)
			}
			body = text
		}
		if body != "" && !strings.HasSuffix(body, "\n") {
			body += "\n"
		}
		if len(v.sections) > 1 {
			fmt.Fprintf(w, "--- %s ---\n", s)
		}
		fmt.Fprint(w, scrubShown(tailLines(body, v.tail)))
	}
	return nil
}

// emitDispatchShowView prints a show response in the requested view. JSON
// output is always the full response, untouched.
func emitDispatchShowView(w io.Writer, r dispatch.Response, asJSON bool, v dispatchShowView, logs func() (string, error)) error {
	var meta dispatch.Meta
	if json.Unmarshal([]byte(r.Files["meta.json"]), &meta) == nil && dispatchtag.ValidTag(meta.Tag) {
		r.Tag = meta.Tag
		if !asJSON && (v.brief || v.isDefault()) {
			fmt.Fprintln(w, "Tag:", meta.Tag)
		}
	}
	if asJSON {
		return json.NewEncoder(w).Encode(r)
	}
	switch {
	case v.journal:
		printDispatchJournal(w, r.Journal, v.tail)
		return nil
	case v.brief:
		printDispatchBrief(w, r, v.tail)
		return nil
	case !v.isDefault():
		return printDispatchSections(w, r, v, logs)
	}
	printDispatchShow(w, r)
	return nil
}

// printDispatchJournal prints an order's timeline, oldest first: one line
// per update with its time, outcome, source and actor, then its text.
func printDispatchJournal(w io.Writer, updates []kitapi.OrderUpdate, tail int) {
	if len(updates) == 0 {
		fmt.Fprintln(w, "No journal entries (the host may predate order journals; use --live for run files).")
		return
	}
	if tail > 0 && len(updates) > tail {
		updates = updates[len(updates)-tail:]
	}
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "AT\tOUTCOME\tSOURCE\tACTOR\tHEAD\tTEXT")
	for _, u := range updates {
		head := u.Head
		if len(head) > 12 {
			head = head[:12]
		}
		text := strings.Join(strings.Fields(u.Text), " ")
		if len(text) > 240 {
			text = strings.ToValidUTF8(text[:240], "") + "…"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", u.At.UTC().Format(time.RFC3339), dash(u.Outcome), dash(u.Source), dash(u.Actor), dash(head), text)
	}
	_ = tw.Flush()
}
