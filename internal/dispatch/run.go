package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/hev/kit/internal/dispatchtag"
	"github.com/hev/kit/internal/harness"
	"github.com/hev/kit/internal/hostlabel"
	"github.com/hev/kit/internal/layerenv"
	"github.com/hev/kit/internal/preval"
	"github.com/hev/kit/internal/secrets"
	"github.com/hev/kit/internal/workspace"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type Meta struct {
	SandboxRequested bool `json:"sandbox_requested,omitempty"`
	Sandbox          bool `json:"sandbox,omitempty"`
	*ChoiceProvenance
	WorkspaceName   string          `json:"workspace,omitempty"`
	Compacted       bool            `json:"compacted,omitempty"`
	HeadSHA         string          `json:"head_sha,omitempty"`
	WorkspaceBase   string          `json:"workspace_base,omitempty"`
	WorkspaceCap    int             `json:"workspace_cap,omitempty"`
	Implementer     *FallbackTarget `json:"implementer,omitempty"`
	AllowSameModel  bool            `json:"allow_same_model,omitempty"`
	RequestedBy     string          `json:"requested_by,omitempty"`
	Sender          string          `json:"sender,omitempty"`
	Forward         *Host           `json:"forward,omitempty"`
	Imported        bool            `json:"imported,omitempty"`
	ResolvedRepo    string          `json:"resolved_repo,omitempty"`
	BranchCreated   bool            `json:"branch_created,omitempty"`
	WorktreeCreated bool            `json:"worktree_created,omitempty"`
	LaunchEnv       []string        `json:"launch_env,omitempty"`
	LaunchResolved  bool            `json:"launch_resolved,omitempty"`
	HarnessWrapper  []string        `json:"harness_wrapper"`
	SameHost        bool            `json:"same_host,omitempty"`
	ReviewOnly      bool            `json:"review_only,omitempty"`
	ParentHostName  string          `json:"parent_host_name,omitempty"`
	Parent          string          `json:"parent,omitempty"`
	ParentHost      Host            `json:"parent_host,omitempty"`
	Revision        string          `json:"revision,omitempty"`
	Order
	Branch string    `json:"branch"`
	Start  time.Time `json:"start"`
	// Lineage is the first attempt's start (RFC 3339, UTC). Reworks and
	// amends reset Start; attention subjects use the lineage so an unchanged
	// open decision stays one notice across them. Empty while Start is still
	// the first attempt's.
	Lineage string `json:"lineage,omitempty"`

	ConfigPath string `json:"config_path,omitempty"`
	Namespace  string `json:"namespace,omitempty"`

	// ContextDigest and ContextBundle record the bundle this attempt was
	// built from the order's context recipe (see context.go). Optional:
	// runs without a recipe and older records have neither.
	ContextDigest string         `json:"context_digest,omitempty"`
	ContextBundle *ContextRecord `json:"context_bundle,omitempty"`
	// ContextRecipeSHA256 hashes the recipe carried in the order
	// (context_recipe), pinned in the run record as context-recipe.json.
	// Set by the target only.
	ContextRecipeSHA256 string `json:"context_recipe_sha256,omitempty"`
	// ContextSkills are the shelf skills the context recipe enables, and
	// ShelfSkills every shelf skill this attempt enables, resolved on the
	// target against its pinned shelf (see skills.go). Set by the target.
	ContextSkills []string   `json:"context_skills,omitempty"`
	ShelfSkills   []RunSkill `json:"shelf_skills,omitempty"`
	// Trace context (see tracectx.go). TraceID is the ask-rooted trace this
	// run belongs to; SpanID is the current attempt's run span and
	// ParentSpanID the ask (or source run) that launched it. Asks lists the
	// root and follow-up asks recorded against this run. Untraced says why a
	// run carries no trace. All are optional: older records have none.
	TraceID      string    `json:"trace_id,omitempty"`
	SpanID       string    `json:"span_id,omitempty"`
	ParentSpanID string    `json:"parent_span_id,omitempty"`
	Asks         []AskSpan `json:"asks,omitempty"`
	Untraced     string    `json:"untraced,omitempty"`
	// Recovered counts automatic host-local recoveries for this run.
	Recovered int `json:"recovered,omitempty"`
}
type Result struct {
	Harness  string           `json:"harness,omitempty"`
	Model    string           `json:"model,omitempty"`
	Attempts []HarnessAttempt `json:"fallbacks_tried,omitempty"`
	// Halted is a run whose turn a halt or redirect steer ended (RFC 0013);
	// HaltEscalated means the supervisor had to hard-stop it.
	Halted        bool   `json:"halted,omitempty"`
	HaltID        string `json:"halt_id,omitempty"`
	HaltEscalated bool   `json:"halt_escalated,omitempty"`
	// Redirect records a redirect's checkpoint before its rework.
	Redirect          string    `json:"redirect,omitempty"`
	LaunchUnconfirmed bool      `json:"launch_unconfirmed,omitempty"`
	AdmissionFailed   bool      `json:"admission_failed,omitempty"`
	SameHost          bool      `json:"same_host,omitempty"`
	Verdict           *Verdict  `json:"verdict,omitempty"`
	Validation        string    `json:"validation,omitempty"`
	NeedsReview       bool      `json:"needs_review,omitempty"`
	ExitCode          int       `json:"exit_code"`
	Start             time.Time `json:"start"`
	End               time.Time `json:"end"`
	Branch            string    `json:"branch"`
	Head              string    `json:"head_sha"`
	PR                string    `json:"pr_url,omitempty"`
	Session           string    `json:"session_id,omitempty"`
	Timeout           bool      `json:"timeout"`
	Signal            string    `json:"signal,omitempty"`
	Stopped           bool      `json:"stopped,omitempty"`
	Interrupted       bool      `json:"interrupted,omitempty"`
	Error             string    `json:"error,omitempty"`
	RepeatReason      string    `json:"repeat_reason,omitempty"`
	NotifyError       string    `json:"notify_error,omitempty"`
	DiedNoticeStart   time.Time `json:"died_notice_start,omitzero"`
	// Outcome is the worker's final marker: done, blocked or needs-decision.
	Outcome   string     `json:"outcome,omitempty"`
	Key       string     `json:"key,omitempty"`
	Question  string     `json:"question,omitempty"`
	Reason    string     `json:"reason,omitempty"`
	Decisions []Decision `json:"decisions,omitempty"`
	// ContextDigest copies the attempt's bundle digest, so an archived
	// result still joins its worker session to the context it was given.
	ContextDigest string `json:"context_digest,omitempty"`
	// InstructionWarnings reports replaced instruction files the attempt
	// changed or left in an unexpected state; each was restored.
	InstructionWarnings []string `json:"instruction_warnings,omitempty"`
	// TraceID and SpanID copy the attempt's trace context, so an archived
	// result still joins its worker session to the right attempt span.
	TraceID string `json:"trace_id,omitempty"`
	SpanID  string `json:"span_id,omitempty"`
	// ClosedAt, ClosedBy and ClosedReason record a person's terminal
	// disposition (hev dispatch close): the work was finished elsewhere or
	// superseded by SupersededBy ([HOST/]NAME). Reason and Outcome keep the
	// worker's own marker. A rework, retry or amend writes a new result and
	// so reopens the run. Older results have none of these.
	ClosedAt     time.Time `json:"closed_at,omitzero"`
	ClosedBy     string    `json:"closed_by,omitempty"`
	ClosedReason string    `json:"closed_reason,omitempty"`
	SupersededBy string    `json:"superseded_by,omitempty"`

	Evaluation *preval.Evaluation `json:"evaluation,omitempty"`
}

// Closed reports whether a person closed the run (see hev dispatch close).
func (r *Result) Closed() bool { return r != nil && !r.ClosedAt.IsZero() }

func State(r *Result, live bool) string {
	if live {
		return "running"
	}
	if r.Closed() {
		return "closed"
	}
	if r != nil && r.LaunchUnconfirmed {
		return "launch-unconfirmed"
	}
	if r == nil || r.End.IsZero() {
		return "died"
	}
	if r.Halted {
		return "halted"
	}
	if r.NeedsReview {
		return "needs-review"
	}
	if r.Timeout {
		return "timeout"
	}
	if r.ExitCode == 0 {
		// A marker refines only a clean exit: needs-decision waits on a
		// person like needs-review, and blocked names why the worker stopped.
		switch r.Outcome {
		case OutcomeNeedsDecision:
			return "needs-review"
		case OutcomeBlocked:
			return "blocked"
		}
		return "done"
	}
	return "failed"
}
func WriteJSON(p string, v any) error {
	b, e := json.MarshalIndent(v, "", "  ")
	if e != nil {
		return e
	}
	if e = os.WriteFile(p+".tmp", append(b, '\n'), 0600); e != nil {
		return e
	}
	return os.Rename(p+".tmp", p)
}
func readJSON(p string, v any) error {
	b, e := os.ReadFile(p)
	if e != nil {
		return e
	}
	return json.Unmarshal(b, v)
}
func command(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := helperCommand(ctx, args[0], args[1:]...)
	c.Dir = dir
	b, e := c.CombinedOutput()
	if e != nil {
		return "", fmt.Errorf("%s: %w: %s", args[0], e, b)
	}
	return strings.TrimSpace(string(b)), nil
}

const Prompt = "Read ../order.md (the full order). Work in this git worktree. Check ../inbox.md between steps and treat its entries as instructions from the dispatcher. Keep ../status.md current with short progress notes and blockers. Commit, push the branch, open a draft PR, and write ../report.md. Meet every Acceptance item. A test that fails and then passes on rerun is a flaky test, not a pass. Report it by name in ../report.md and fix it if it is in scope; never rerun until green. Explicit instructions in the order override these defaults, including instructions not to push or open a PR."

// workerPrompt is the harness prompt before the requester line. A one-shot
// implementation run also gets the final-marker contract and any answers.
func workerPrompt(dir string, m Meta) string {
	rec := recoveryPrompt(m)
	if m.Parent != "" {
		if m.ReviewOnly {
			return ReviewValidatorPrompt + reviewNotesPrompt(m) + rec
		}
		return ValidatorPrompt + rec
	}
	if m.Every != "" {
		return Prompt + reviewNotesPrompt(m) + rec
	}
	return Prompt + reviewNotesPrompt(m) + OutcomePrompt + decisionPrompt(dir) + rec
}

func recoveryPrompt(m Meta) string {
	if m.Recovered <= 0 {
		return ""
	}
	return fmt.Sprintf(" This attempt was automatically recovered after a host or supervisor interruption (recovery #%d); your worktree, branch, ../inbox.md, ../status.md, and ../report.md were preserved in place. Inspect ../status.md, ../inbox.md, ../report.md, git status/log, and any existing PR or remote branch state before repeating external actions such as pushing, opening a PR, posting messages, or re-running side-effecting commands.", m.Recovered)
}

// reviewNotesPrompt asks a worker for ../review-notes.json: anchored notes in
// the dispatch sidecar format (see internal/reviewnotes).
func reviewNotesPrompt(m Meta) string {
	author := strings.TrimSpace(m.Name + " " + m.Model)
	if author == "" {
		author = "<run name> <model>"
	}
	source := m.Name
	if source == "" {
		source = "<run name>"
	}
	return fmt.Sprintf(" Also write ../review-notes.json beside ../report.md: anchored dispatch notes JSON, "+
		`{"version":1,"head":"<SHA the notes describe>","summary":"<short changeset summary>","files":[{"path":"<changed file>","summary":"<one line>","annotations":[{"summary":"<headline>","newRange":[start,end],"rationale":"<why>","author":%q,"source":%q}]}]}`+
		". Give one summary per changed file and annotations only where rationale helps a reviewer; ranges are 1-based inclusive lines on the new side (oldRange for deleted lines). "+
		`When you review another run's change, write each finding as an annotation with "tags":["finding","fail"] or ["finding","note"] and "confidence":"low"|"medium"|"high", set head to the SHA you reviewed, and keep the first line of ../report.md as it would otherwise be. `+
		"Missing or invalid notes never fail the run.", author, source)
}

func Notify(ctx context.Context, args []string, m Meta, r Result) error {
	return notify(ctx, args, m, r, false)
}

func notify(ctx context.Context, args []string, m Meta, r Result, native bool) error {
	if memberRun(m) {
		push, err := queueMemberNotice(args, m, r)
		if err != nil {
			// Owner-side templates still run; the teammate can check show.
			if State(&r, false) == "died" {
				fmt.Fprintf(os.Stderr, "hev: could not queue died notice for %s\n", m.Name)
			} else {
				fmt.Fprintf(os.Stderr, "hev: queue member notice for %s: %v\n", m.Name, err)
			}
		}
		if !push {
			return err
		}
	}
	if len(args) == 0 {
		return nil
	}
	repl := strings.NewReplacer("{requested_by}", requester(m), "{sender}", m.Sender, "{name}", m.Name, "{state}", State(&r, false), "{summary}", noticeSummary(m, r), "{reply}", hostlabel.Address(m.Reply))
	a := make([]string, len(args))
	for i, s := range args {
		if m.Reply == "" && strings.Contains(s, "{reply}") {
			return nil
		}
		a[i] = repl.Replace(s)
	}
	return executeNotification(ctx, a, native)
}

func noticeSummary(m Meta, r Result) string {
	if State(&r, false) == "died" {
		host := m.Host
		if host == "" {
			host = notificationHost()
		}
		branch := r.Branch
		if branch == "" {
			branch = m.Branch
		}
		return fmt.Sprintf("supervisor died on %s for %s (branch %s). Last status: hev dispatch show %s --host %s. Log: hev dispatch logs %s --host %s", host, m.Name, branch, m.Name, host, m.Name, host)
	}
	summary := fmt.Sprintf("exit=%d", r.ExitCode)
	if outcome := outcomeSummary(r); outcome != "" {
		summary = outcome + "; " + summary
	}
	if m.Sender != "" {
		summary += "; sender=" + m.Sender
	}
	if r.RepeatReason != "" {
		summary += "; repeat ended: " + r.RepeatReason
	}
	if r.PR != "" {
		summary += " " + r.PR
	}
	if r.Validation != "" {
		summary += "; validation=" + r.Validation
	}
	if r.Verdict != nil {
		summary += "; verdict=" + r.Verdict.Verdict
	}
	return summary
}

func executeNotification(ctx context.Context, a []string, native bool) error {
	child := exec.CommandContext(ctx, a[0], a[1:]...)
	// Do not let an inherited sender override this notification’s identity.
	child.Env = notificationEnvironment()
	if native {
		// The native engine accepts a qualified sender after its session exits.
		child.Env = append(child.Env, "HEV_PEERS_BACKEND=", "HEV_PEERS_ENGINE=native")
	}
	// A grandchild holding the output pipe must not outlive the deadline.
	child.WaitDelay = notificationWaitDelay
	var out bytes.Buffer
	child.Stdout, child.Stderr = &out, &out
	// Run the sender as a process tree so cancellation and completion both
	// terminate descendants, not only the direct child.
	cleanup, e := startSourceChild(child, "")
	if e != nil {
		return e
	}
	e = child.Wait()
	cleanup()
	if e != nil && !errors.Is(e, exec.ErrWaitDelay) {
		return fmt.Errorf("%w: %s", e, out.Bytes())
	}
	return nil
}

const notificationWaitDelay = 5 * time.Second

func superviseRound(name string) (superviseErr error) {
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, terminationSignals()...)
	defer signal.Stop(signals)
	if !ValidName(name) {
		return fmt.Errorf("invalid name")
	}
	dir := filepath.Join(Root(), name)
	var m Meta
	if e := readJSON(filepath.Join(dir, "meta.json"), &m); e != nil {
		return e
	}
	r := Result{SameHost: m.SameHost, ExitCode: 1, Start: time.Now().UTC(), Branch: m.Branch, ContextDigest: m.ContextDigest, TraceID: m.TraceID, SpanID: m.SpanID}
	if m.Parent != "" {
		defer func() {
			if r.Interrupted {
				return
			}
			update := ValidationRecord{SameHost: m.SameHost, Revision: m.Revision, Name: m.Name, Host: m.Host, State: "fail", Verdict: r.Verdict, Evidence: filepath.Join(dir, "evidence"), Error: r.Error}
			if superviseErr != nil {
				update.Error = superviseErr.Error()
				update.Verdict = nil
			}
			if update.Verdict != nil && update.Error == "" {
				update.State = update.Verdict.Verdict
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if _, err := RPC(ctx, m.ParentHost, Request{Action: "validation-result", Name: m.Parent, ValidationRecord: update}); err != nil {
				superviseErr = fmt.Errorf("parent update: %w", err)
			}
		}()
	}

	defer os.Remove(filepath.Join(dir, "harness.json"))
	resultPath := filepath.Join(dir, "result.json")
	// Record the attempt before harness setup, which can itself be interrupted.
	if e := WriteJSON(resultPath, r); e != nil {
		return e
	}
	recordRecoveryActive(dir, "run", m.Name, r.Start, m.SpanID, "running", loadSchedule(dir).Rounds)
	wt := filepath.Join(dir, "wt")
	log, e := os.OpenFile(filepath.Join(dir, "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	defer log.Close()
	if m.Every != "" {
		_ = json.NewEncoder(log).Encode(map[string]any{"type": "dispatch.round", "order": m.Name, "round": loadSchedule(dir).Rounds})
	}
	candidates := append(FallbackChain{{m.Harness, m.Model, m.Effort}}, m.Fallbacks...)
	if err := m.Fallbacks.validate(); err != nil {
		return err
	}
	for i, target := range candidates {
		if i > 0 {
			select {
			case sig := <-signals:
				r.Signal = sig.String()
				if exists(filepath.Join(dir, "stop")) || isOperatorInterruptSignal(sig) {
					r.Stopped = true
				} else {
					r.Interrupted = true
					markRecoveryInterrupted(dir, "run", m.Name, r.Start, m.SpanID, sig.String(), "running", loadSchedule(dir).Rounds)
				}
			default:
			}
			if r.Stopped || r.Interrupted || exists(filepath.Join(dir, "stop")) {
				r.ExitCode = 143
				if !r.Interrupted {
					r.Stopped = true
				}
				break
			}
			if m.Parent != "" && !m.AllowSameModel && (m.Implementer == nil || CheckValidator(Order{Harness: m.Implementer.Harness, Model: m.Implementer.Model}, ValidationConfig{Harness: target.Harness, Model: target.Model}, false) != nil) {
				continue
			}
			reloadAttemptOrder(dir, &m, r.Start, nil)
			if workerRemaining(m, r.Start) <= 0 {
				r.Timeout = true
				break
			}
			if err := json.NewEncoder(log).Encode(map[string]any{"type": "dispatch.fallback", "target": target, "previous": r.Attempts[len(r.Attempts)-1]}); err != nil {
				return err
			}
			if m.Parent != "" {
				if err := os.Remove(filepath.Join(dir, "verdict.json")); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
		}
		attempt := m
		attempt.Harness, attempt.Model, attempt.Effort = target.Harness, target.Model, target.Effort
		if i > 0 {
			r.Signal = ""
			clearRecoveryChildSignaled(dir)
		}
		r.Harness, r.Model, r.Error, r.Session, r.ExitCode = target.Harness, target.Model, "", "", 1
		setupErr := workerAttempt(dir, wt, resultPath, attempt, &r, log, signals)
		if setupErr != nil && !r.Interrupted {
			r.Error = setupErr.Error()
		}
		a := HarnessAttempt{FallbackTarget: target, Status: "succeeded"}
		if r.ExitCode != 0 {
			a.Status = "failed"
			a.Error = r.Error
			if a.Error == "" {
				a.Error = fmt.Sprintf("exit %d", r.ExitCode)
			}
		}
		r.Attempts = append(r.Attempts, a)
		if setupErr != nil || r.ExitCode == 0 || r.Stopped || r.Interrupted || r.Timeout || r.Halted || r.HaltEscalated {
			break
		}
	}
	reloadAttemptOrder(dir, &m, r.Start, nil)
	r.End = time.Now().UTC()
	if m.Parent == "" && m.Every == "" {
		recordOutcome(dir, &r)
	}
	if m.Parent == "" {
		r.NeedsReview = TwiceFailed(validationRecords(dir))
	}
	r.Head, _ = command(wt, "git", "rev-parse", "HEAD")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	pr := helperCommand(ctx, "gh", "pr", "view", m.Branch, "--json", "url", "--jq", ".url")
	pr.Dir = wt
	if b, err := pr.Output(); err == nil {
		r.PR = strings.TrimSpace(string(b))
	}
	cancel()
	if m.Parent != "" {
		b, err := os.ReadFile(filepath.Join(dir, "verdict.json"))
		if err == nil {
			r.Verdict, err = ParseVerdict(b)
		}
		if err == nil && (r.ExitCode != 0 || r.Timeout || r.Stopped) {
			err = fmt.Errorf("validator run did not complete successfully")
		}
		if err == nil {
			err = VerifyVerdict(dir, r.Verdict)
		}
		if err == nil {
			currentHead, headErr := command(wt, "git", "rev-parse", "HEAD")
			_, diffErr := command(wt, "git", "diff", "--exit-code", "HEAD", "--")
			if headErr != nil || diffErr != nil || currentHead != m.Revision {
				err = fmt.Errorf("validator changed implementation code or HEAD")
			}
		}
		if err == nil && r.Verdict == nil {
			err = fmt.Errorf("missing verdict")
		}
		if err != nil {
			r.ExitCode = 1
			r.Error = "invalid validator verdict: " + err.Error()
			r.Verdict = nil
		}
	}
	if !r.Interrupted && (r.ExitCode == 0 || r.Stopped || r.Timeout || r.Halted || r.HaltEscalated || (len(r.Attempts) > 0 && r.Attempts[len(r.Attempts)-1].Status == "succeeded")) {
		clearRecoveryInterrupted(dir)
	}
	if e = WriteJSON(resultPath, r); e != nil {
		return e
	}
	if r.Interrupted {
		return nil
	}
	if m.Every == "" {
		finishRecoveryActive(dir)
	}
	if r.Stopped {
		reason, _ := os.ReadFile(filepath.Join(dir, "stop"))
		if string(reason) == "amend" {
			return nil
		}
	}
	cfg, configErr := Load(m.ConfigPath)
	if configErr == nil {
		selected, err := workspace.Named(workspaceOfRun(m.WorkspaceName))
		if err != nil {
			configErr = err
		} else {
			cfg.ScopeWorkspace(selected)
		}
	}
	if configErr != nil && m.Parent == "" {
		r.NotifyError = "target notification config: " + configErr.Error()
		noticeRunEnd(dir, m, r)
		if memberRun(m) {
			// A teammate still hears that the run ended.
			_, _ = queueMemberNotice(nil, m, r)
		}
		return WriteJSON(resultPath, r)
	}
	if configErr != nil {
		r.Error = "validator config: " + configErr.Error()
		r.Verdict = nil
	}
	if m.Parent == "" && ShouldValidate(m, r, cfg) {
		validationCtx, validationCancel := context.WithTimeout(context.Background(), 5*time.Minute)
		_, err := validateFrom(validationCtx, cfg, m.Name, "", false, m.Host)
		validationCancel()
		unlock, lockErr := lockRoot()
		if lockErr != nil {
			return lockErr
		}
		var latest Result
		if readJSON(resultPath, &latest) == nil {
			r = latest
		}
		if err != nil {
			if r.Validation == "" {
				r.Validation = "pending"
			}
			r.Error = "validation: " + err.Error()
		}
		e = WriteJSON(resultPath, r)
		unlock()
		if e != nil {
			return e
		}
	}
	if m.Parent != "" || m.Every != "" {
		if e = WriteJSON(resultPath, r); e != nil {
			return e
		}
		// A repeating round that needs someone raises its notice now; the
		// round's peers report stays with the repeat's end.
		noticeRunEnd(dir, m, r)
		return nil
	}
	notifyCtx, notifyCancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer notifyCancel()
	notifyErr := Notify(notifyCtx, cfg.Notify, m, r)
	// The attention notice follows the configured peers notification and is
	// independent of its outcome.
	noticeRunEnd(dir, m, r)
	if notifyErr != nil {
		return setNotifyError(dir, notifyErr)
	}
	return nil
}

// workerEnvironment is the harness environment on every launch path: the
// supervisor's own, the target's resolved launch variables, the requester,
// and this attempt's trace context in place of any inherited one.
func workerEnvironment(m Meta, base, launch []string) []string {
	env := withoutPluginOnlyEnv(withoutTraceEnv(append(withoutTerminalEnv(base), launch...)))
	if dispatchtag.ValidTag(m.Tag) {
		env = append(env, "HEV_DISPATCH_TAG="+m.Tag)
	}
	env = append(env, "HEV_REQUESTED_BY="+requester(m))
	return append(env, traceEnvironment(m)...)
}

// runArgs is one attempt's harness argv, prompt last. A follow-through
// orchestrator without an explicit effort runs at high effort.
func runArgs(m Meta, prompt string) []string {
	effort := m.Effort
	if effort == "" && m.Until == "all followed runs merged or abandoned" {
		effort = "high"
	}
	return harnessArgs(m.Harness, m.Model, effort, prompt)
}

func sessionFromLog(path string) string {
	return sessionFromLogAt(path, 0)
}

func sessionFromLogAt(path string, offset int64) string {
	return harnessSessionFromLogAt("", path, offset)
}

func harnessSessionFromLogAt(name, path string, offset int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if _, err = f.Seek(offset, io.SeekStart); err != nil {
		return ""
	}
	b, _ := io.ReadAll(f)
	for _, line := range strings.Split(string(b), "\n") {
		var v map[string]any
		if json.Unmarshal([]byte(line), &v) != nil {
			continue
		}
		if name == harness.Grok {
			if v["type"] == "end" {
				if id, _ := v["sessionId"].(string); id != "" {
					return id
				}
			}
			continue
		}
		if s, ok := v["thread_id"].(string); ok {
			return s
		}
		if s, ok := v["session_id"].(string); ok {
			return s
		}
		// agy's stream-json result event: {"event":"result","result":{"conversation_id":...}}
		if res, ok := v["result"].(map[string]any); ok {
			if s, ok := res["conversation_id"].(string); ok && s != "" {
				return s
			}
		}
	}
	return ""
}

func setNotifyError(dir string, notifyErr error) error {
	unlock, err := lockRoot()
	if err != nil {
		return err
	}
	defer unlock()
	var r Result
	if err = readJSON(filepath.Join(dir, "result.json"), &r); err != nil {
		return err
	}
	r.NotifyError = notifyErr.Error()
	return WriteJSON(filepath.Join(dir, "result.json"), r)
}
func notifyValidation(dir string, m Meta) {
	cfg, err := Load(m.ConfigPath)
	if err == nil {
		var r Result
		err = readJSON(filepath.Join(dir, "result.json"), &r)
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			err = notifyValidationResult(ctx, cfg.Notify, m, r)
			noticeRunReady(dir, m, r)
		}
	}
	if err != nil {
		_ = setNotifyError(dir, err)
	}
}

// NotifyValidation is a separate process so an RPC can reply and exit promptly.
func NotifyValidation(name string) error {
	if !ValidName(name) {
		return fmt.Errorf("invalid name")
	}
	dir := filepath.Join(Root(), name)
	var m Meta
	if err := readJSON(filepath.Join(dir, "meta.json"), &m); err != nil {
		return err
	}
	notifyValidation(dir, m)
	return nil
}
func launchValidationNotification(dir string, m Meta) {
	exe, err := os.Executable()
	if err == nil {
		c := helperCommand(context.Background(), exe, "dispatch", "notify-validation", m.Name)
		setupChild(c)
		err = c.Start()
		if err == nil {
			go c.Wait()
		}
	}
	if err != nil {
		_ = setNotifyError(dir, err)
	}
}

// harnessCommand preserves argument boundaries for the platform exec implementation.
func harnessCommand(wrapper []string, harness string, args []string) *exec.Cmd {
	argv := append([]string{}, wrapper...)
	if len(wrapper) > 0 {
		argv = append(argv, "--")
	}
	argv = append(argv, harness)
	argv = append(argv, args...)
	c := exec.Command(argv[0], argv[1:]...)
	configureHarnessCommandLine(c)
	return c
}

func harnessWrapper(m Meta) []string { return m.HarnessWrapper }

// Reload only this attempt's settings, never a newer attempt's order.
func reloadAttemptOrder(dir string, m *Meta, start time.Time, deadline *time.Timer) {
	var current Meta
	if readJSON(filepath.Join(dir, "meta.json"), &current) != nil || !current.Start.Equal(m.Start) {
		return
	}
	if deadline != nil && (current.Timeout != m.Timeout || current.MaxLifetime != m.MaxLifetime) {
		remaining := time.Until(start.Add(time.Duration(current.Timeout) * time.Minute))
		if current.Every == "" && current.Recovered > 0 && !current.Start.IsZero() {
			if left := time.Until(current.Start.Add(time.Duration(current.Timeout) * time.Minute)); left < remaining {
				remaining = left
			}
		}
		if remaining < 0 {
			remaining = 0
		}
		if current.Every != "" {
			lifetime, _ := time.ParseDuration(current.MaxLifetime)
			if left := time.Until(current.Start.Add(lifetime)); left < remaining {
				remaining = left
			}
		}
		deadline.Reset(remaining)
	}
	m.Order = current.Order
}

// An order's namespace overrides inherited names together, avoiding an alias
// conflict in its child process when the host still exports the old name.
func namespaceEnvironment(env []string, namespace string) []string {
	names := append([]string{"HEVLAYER_NAMESPACE"}, layerenv.Aliases["HEVLAYER_NAMESPACE"]...)
	out := make([]string, 0, len(env)+1)
	for _, item := range env {
		key, _, _ := strings.Cut(item, "=")
		keep := true
		for _, name := range names {
			if key == name {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, item)
		}
	}
	return append(out, "HEVLAYER_NAMESPACE="+namespace)
}

func workerRemaining(m Meta, start time.Time) time.Duration {
	roundLimit := time.Until(start.Add(time.Duration(m.Timeout) * time.Minute))
	if m.Every == "" && m.Recovered > 0 && !m.Start.IsZero() {
		if remaining := time.Until(m.Start.Add(time.Duration(m.Timeout) * time.Minute)); remaining < roundLimit {
			roundLimit = remaining
		}
	}
	if m.Every != "" {
		lifetime, _ := time.ParseDuration(m.MaxLifetime)
		remaining := time.Until(m.Start.Add(lifetime))
		if remaining < roundLimit {
			roundLimit = remaining
		}
	}
	return roundLimit
}
func workerAttempt(dir, wt, resultPath string, m Meta, r *Result, log *os.File, signals <-chan os.Signal) error {
	logStart, err := log.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if m.Sandbox {
		return sandboxWorker(dir, wt, resultPath, m, r, log, signals)
	}
	descriptor, ok := harness.DispatchFor(m.Harness)
	if !ok {
		return fmt.Errorf("unsupported dispatch harness %q", m.Harness)
	}
	prompt := workerPrompt(dir, m)
	if m.Every != "" {
		prompt = fmt.Sprintf("Order %s: start by reading ../inbox.md and ../round-notes.md. %s End this round by updating ../round-notes.md. Evaluate until: %s. Only when it is met, write ../until-met.json containing {\"met\":true,\"reason\":\"your evidence\"}. Round %d.", m.Name, prompt, m.Until, loadSchedule(dir).Rounds)
	}
	args := runArgs(m, requestedPrompt(prompt, m)+skillsNote(m))
	var hookEnv []string
	if m.Parent == "" {
		args, hookEnv = wireHooks(m.Harness, filepath.Join(dir, "steer"), "dispatch:"+m.Name, args, nil)
	}
	env, err := launchEnvironment(dir)
	if err != nil {
		return err
	}
	childEnv := append(workerEnvironment(m, os.Environ(), env), descriptor.Dispatch.Env...)
	childEnv = append(childEnv, hookEnv...)
	if m.Namespace != "" {
		childEnv = namespaceEnvironment(childEnv, m.Namespace)
	}
	// [harnesses.NAME] adds resolved secret env and agy's model provider.
	// Values live only in this process and the child's environment.
	harnessCtx, harnessCancel := context.WithTimeout(context.Background(), time.Minute)
	childEnv, args, secretValues, harnessErr := workspaceHarnessLaunch(m.WorkspaceName, harnessCtx, m.ConfigPath, m.Harness, secrets.DefaultCaller("hev dispatch "+m.Name), childEnv, args)
	harnessCancel()
	var slotLock *os.File
	var workspaceCap int
	if m.WorkspaceCap > 0 && harnessErr == nil {
		workspaceCap, err = dispatchWorkspaceCap()
		if err != nil {
			return err
		}
	}
	if workspaceCap > 0 {
		pool, err := workspacePool(wt)
		if err != nil {
			return err
		}
		slot, lock, release, err := leaseWorkspaceSlot(pool, workspaceCap)
		if err != nil {
			return err
		}
		defer release()
		slotLock = lock
		childEnv = cargoWorkspaceEnvironment(childEnv, wt, slot)
	}
	child := harnessCommand(harnessWrapper(m), descriptor.Binary, args)
	child.Dir = wt
	// On Unix the harness keeps the flock if the supervisor is killed first.
	// Windows launches the harness in a kill-on-close job.
	if slotLock != nil && runtime.GOOS != "windows" {
		child.ExtraFiles = append(child.ExtraFiles, slotLock)
	}
	// Output reaches the log with resolved env_refs values redacted.
	waitChild := harnessOutput(child, log, secretValues)
	child.Env = childEnv
	// The assembled context reaches the harness on standard input; a recipe
	// without its verified bundle fails here instead of launching without it.
	input, startErr := contextInput(dir, m)
	if startErr == nil && harnessErr != nil {
		r.Error = harnessErr.Error()
		_ = WriteJSON(resultPath, r)
		return nil
	}
	if input != nil {
		defer input.Close()
		child.Stdin = input
	}
	// Recipe-driven runs see their instruction files in the recipe's form
	// for exactly as long as the harness runs (see instructions.go).
	restoreFiles := func() []string { return nil }
	if startErr == nil {
		restoreFiles, startErr = applyInstructions(dir, m)
	}
	// Shelf skills the run enables are linked for exactly as long as the
	// harness runs (see skills.go).
	restoreSkillLinks := func() []string { return nil }
	if startErr == nil {
		restoreSkillLinks, startErr = applySkills(dir, m)
	}
	defer func() {
		r.InstructionWarnings = append(r.InstructionWarnings, restoreFiles()...)
		r.InstructionWarnings = append(r.InstructionWarnings, restoreSkillLinks()...)
	}()
	if startErr != nil {
		return startErr
	}
	setupChild(child)
	_ = WriteJSON(resultPath, r)
	kill, startErr := startChild(child)
	if startErr == nil {
		if err := recordHarness(dir, child); err != nil {
			kill()
			_ = waitChild()
			startErr = err
		}
	}
	var e error
	if e = startErr; e != nil {
		r.Error = e.Error()
	} else {
		done := make(chan error, 1)
		go func() { done <- waitChild() }()
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		deadline := time.NewTimer(workerRemaining(m, r.Start))
		defer deadline.Stop()
		finished := false
		ticks := 0
		for !finished {
			select {
			case e = <-done:
				select {
				case sig := <-signals:
					r.Signal = sig.String()
					if exists(filepath.Join(dir, "stop")) || isOperatorInterruptSignal(sig) {
						r.Stopped = true
						clearRecoveryInterrupted(dir)
					} else {
						r.Interrupted = true
						markRecoveryInterrupted(dir, "run", m.Name, r.Start, m.SpanID, sig.String(), "running", loadSchedule(dir).Rounds)
					}
				default:
					if !exists(filepath.Join(dir, "stop")) {
						if childSig, ok := childTerminatedByShutdownSignal(e); ok {
							markRecoveryChildSignaled(dir, "run", m.Name, r.Start, m.SpanID, childSig, "running", loadSchedule(dir).Rounds)
						} else {
							clearRecoveryChildSignaled(dir)
						}
					} else {
						clearRecoveryInterrupted(dir)
					}
				}
				finished = true
			case <-ticker.C:
				reloadAttemptOrder(dir, &m, r.Start, deadline)
				if r.Session == "" {
					if id := harnessSessionFromLogAt(m.Harness, filepath.Join(dir, "log"), logStart); id != "" {
						r.Session = id
						_ = WriteJSON(resultPath, r)
					}
				}
				if _, err := os.Stat(filepath.Join(dir, "stop")); err == nil {
					r.Stopped = true
					clearRecoveryInterrupted(dir)
					kill()
					e = <-done
					finished = true
				} else if ticks++; ticks%5 == 0 && escalateHalt(dir) {
					// A halt that has not ended its turn in time becomes a
					// hard stop, and the result says so.
					r.HaltEscalated = true
					clearRecoveryInterrupted(dir)
					kill()
					e = <-done
					finished = true
				}
			case sig := <-signals:
				r.Signal = sig.String()
				if exists(filepath.Join(dir, "stop")) || isOperatorInterruptSignal(sig) {
					r.Stopped = true
					clearRecoveryInterrupted(dir)
				} else {
					r.Interrupted = true
					markRecoveryInterrupted(dir, "run", m.Name, r.Start, m.SpanID, sig.String(), "running", loadSchedule(dir).Rounds)
				}
				kill()
				e = <-done
				finished = true
			case <-deadline.C:
				r.Timeout = true
				clearRecoveryChildSignaled(dir)
				kill()
				e = <-done
				finished = true
			}
		}
		// Also remove descendants left behind by an exited harness.
		kill()
		r.ExitCode = 0
		if e != nil {
			r.ExitCode = 1
			if ee, ok := e.(*exec.ExitError); ok {
				r.ExitCode = ee.ExitCode()
				if r.ExitCode < 0 {
					r.ExitCode = 137
				}
			}
		}
		if r.Stopped || r.Interrupted {
			r.ExitCode = 143
		}
	}

	if m.Parent == "" {
		afterHalt(dir, m.Name, r)
		if r.Halted || r.HaltEscalated {
			r.Interrupted = false
			clearRecoveryInterrupted(dir)
		}
	}
	if r.Session == "" {
		r.Session = harnessSessionFromLogAt(m.Harness, filepath.Join(dir, "log"), logStart)
	}
	return nil
}
