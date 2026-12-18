package dispatch

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/hev/kit/internal/attention"
	"github.com/hev/kit/internal/harness"
	"github.com/hev/kit/internal/hostlabel"
	"github.com/hev/kit/internal/secrets"
	"github.com/hev/kit/internal/steer"
	"github.com/hev/kit/internal/workspace"
	"gopkg.in/yaml.v3"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type OrchestratorState struct {
	WorkspaceName       string              `json:"workspace,omitempty"`
	Attempts            []HarnessAttempt    `json:"attempts,omitempty"`
	Stalls              int                 `json:"stalls,omitempty"`
	StallReason         string              `json:"stall_reason,omitempty"`
	LastNotice          *OrchestratorNotice `json:"last_notice"`
	ConsecutiveFailures int                 `json:"consecutive_failures"`
	Name                string              `json:"name"`
	State               string              `json:"state"`
	Goal                string              `json:"goal"`
	Host                string              `json:"host,omitempty"`
	Reply               string              `json:"reply"`
	Mode                string              `json:"mode"`
	Start               time.Time           `json:"start"`
	Next                time.Time           `json:"next_wake,omitempty"`
	Rounds              int                 `json:"rounds"`
	Lineage             int                 `json:"lineage"`
	Digest              string              `json:"digest,omitempty"`
	Error               string              `json:"error,omitempty"`
	ManagedRuns         int                 `json:"managed_runs"`
	RunsToday           int                 `json:"runs_today"`
	SpendUSD            *float64            `json:"spend_usd"`
	// Deferred names work a source round left for later; state stays waiting.
	Deferred string         `json:"deferred,omitempty"`
	Signals  []IntakeSignal `json:"signals,omitempty"`
	// RequestedBy is who the orchestrator works for: its applier, or the
	// orchestrator or run that applied it. Its notices and the runs it
	// dispatches carry it.
	RequestedBy string `json:"requested_by,omitempty"`
	// FirstStart is the first lifetime's start. Reapplying starts a new
	// lifetime; attention subjects use FirstStart so an unchanged open
	// decision stays one notice across it. Empty until the first reapply.
	FirstStart string `json:"first_start,omitempty"`
	// Recovery summarizes host-local recovery status when non-empty.
	Recovery string `json:"recovery,omitempty"`
}
type OrchestratorPacket struct {
	Source     SourceBatch            `json:"source"`
	Spec       OrchestratorSpec       `json:"spec"`
	Checkpoint string                 `json:"checkpoint"`
	Inbox      string                 `json:"inbox"`
	Evidence   []OrchestratorEvidence `json:"evidence"`
	Rotate     bool                   `json:"rotate"`
	// Swarm is the unit table when this orchestrator owns a swarm.
	Swarm json.RawMessage `json:"swarm,omitempty"`
}
type OrchestratorEvidence struct {
	Host  string            `json:"host"`
	Row   Row               `json:"run"`
	Files map[string]string `json:"files"`
	PR    json.RawMessage   `json:"pr,omitempty"`
}

// GatherOrchestratorEvidence generalizes the inventory/inspect evidence path
// used by the follow-through orchestrator: select inventory, then inspect run and PR/CI state.
func GatherOrchestratorEvidence(ctx context.Context, s OrchestratorSpec) ([]OrchestratorEvidence, error) {
	cfg, e := Load(ConfigPath(""))
	if e != nil {
		return nil, e
	}
	cfg, required, e := orchestratorSnapshotHosts(s, cfg)
	if e != nil {
		return nil, e
	}
	ctx = WorkspaceContext(ctx, cfg.SelectedWorkspace)
	out := []OrchestratorEvidence{}
	rows, e := orchestratorSnapshotRows(s, Inventory(cfg, ""), required)
	if e != nil {
		return nil, e
	}
	for _, r := range rows {
		host, row := r.Host, r.Row
		detailCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		detail, e := RPC(detailCtx, cfg.Hosts[host], Request{Action: "show", Name: row.Name})
		cancel()
		if e != nil {
			return nil, e
		}
		files := map[string]string{}
		for _, f := range []string{"status.md", "report.md", "result.json", "validation.json", "verdict.json", "inbox.md"} {
			files[f] = detail.Files[f]
		}
		// Supervisor timestamps change on every inventory; they are not evidence.
		row.Schedule = Schedule{}
		ev := OrchestratorEvidence{Host: host, Row: row, Files: files}
		if row.PR != "" {
			b, e := helperCommand(ctx, "gh", "pr", "view", row.PR, "--json", "headRefOid,state,statusCheckRollup").Output()
			if e != nil {
				return nil, fmt.Errorf("PR evidence for %s: %w", row.Name, e)
			}
			ev.PR = b
		}
		out = append(out, ev)
	}
	return out, nil
}

// OrchestratorDriver makes both evidence and fresh sessions injectable. Tests
// never require network access or a model process.
type OrchestratorDriver struct {
	Gather  func(context.Context, OrchestratorSpec) ([]OrchestratorEvidence, error)
	Session func(context.Context, OrchestratorSpec, string, OrchestratorPacket) error
	Now     func() time.Time
	Wait    func(context.Context) error
	Notify  OrchestratorNotifier
	// Tick is a swarm's code-only reconcile step between rounds (RFC 0013).
	Tick func(context.Context, string) error
}

func DefaultOrchestratorDriver() OrchestratorDriver {
	return OrchestratorDriver{Gather: GatherOrchestratorEvidence, Session: orchestratorSession, Now: time.Now, Tick: climbSupervisorTick}
}
func orchestratorSession(ctx context.Context, s OrchestratorSpec, dir string, p OrchestratorPacket) error {
	mergeRule := "Do not write code or merge."
	if slices.Contains(s.Authority, "merge") {
		mergeRule = "Do not write code. When merge authority is granted, you may merge an open PR with gh pr merge --merge --match-head-commit <reviewed sha> only after your review of that exact head is clean and all checks are green."
	}
	prompt := "Read packet.json. Read-only inspection of exact PR heads with gh pr view/diff/checks and reading run reports/worktrees is always allowed. Use authorized hev dispatch verbs for interventions. Independent verification uses hev dispatch validate SOURCE/NAME (configured validator) or, if listed in hev dispatch validate --help, hev dispatch validate SOURCE/NAME --validator-host TARGET (separate admitted host only); inspect validation.json/verdict.json next round and require the current head. If unavailable, report [needs you] with the reason once. Only for an open decision the owner must make, start reply.md with [needs you] needs-decision KEY: QUESTION (KEY a short word); only that raises a needs-you notice, and repeating the same question is not raised again. " + mergeRule + " Record named waits under ## Named waits and release conditions, with one stable wait name and release condition per line. Write checkpoint.md here before exiting: goal status, open threads by run name, named waits and release conditions, next action, and reply notes. When the owner should know about a decision needed, blocker, ready-to-merge result (include head SHA and evidence), goal met, or rework sent, also write a short reply.md here. Nothing to say means no reply.md. Keep reply notes in checkpoint.md as the record; code delivers reply.md after acceptance when notify authority is granted. Do not send it yourself. If the goal is complete, write goal-met.json containing {\"met\":true}."
	// A login shell may reset PATH to an older installed release. Round verbs
	// must use the supervisor's executable, preserving its admission protocol.
	if exe, err := os.Executable(); err == nil {
		prompt += " For every hev command use the absolute executable " + Quote(exe) + " in place of hev; login shells may otherwise select an older release. The bundled instructions in packet.spec.brief take precedence over older installed skill copies."
	}
	if p.Rotate {
		prompt += " This is a rotation round: write a short summary checkpoint that replaces the previous lineage."
	}
	if rec, ok := LoadRecoveryRecord(OrchestratorDir(s.Name)); ok && rec.Attempts > 0 {
		prompt += fmt.Sprintf(" This orchestrator supervisor was automatically recovered after a host or process interruption (recovery #%d) from its last durable checkpoint. Inspect packet.checkpoint, packet.evidence, and open PR/run states before repeating external actions.", rec.Attempts)
	}
	descriptor, ok := harness.DispatchFor(s.Harness)
	if !ok {
		return fmt.Errorf("unsupported orchestrator harness %q", s.Harness)
	}
	args := orchestratorArgs(s, prompt)
	args, hookEnv := wireHooks(s.Harness, filepath.Join(OrchestratorDir(s.Name), "steer"), "orch:"+s.Name, args, nil)
	baseEnv := append(childEnvironment(s.Name), descriptor.Dispatch.Env...)
	baseEnv = append(baseEnv, hookEnv...)
	env, args, secretValues, err := roundHarnessLaunch(ctx, s, args, baseEnv)
	if err != nil {
		return err
	}
	c := exec.CommandContext(ctx, descriptor.Binary, args...)
	setupChild(c)
	c.Cancel = func() error { killTree(c); return nil }
	c.Dir = dir
	c.Env = env
	f, e := os.OpenFile(filepath.Join(dir, "trace"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if e != nil {
		return e
	}
	defer f.Close()
	// Output reaches the trace with resolved env_refs values redacted.
	wait := harnessOutput(c, f, secretValues)
	cleanup, e := startChild(c)
	if e != nil {
		return e
	}
	defer cleanup()
	if e = recordHarness(OrchestratorDir(s.Name), c); e != nil {
		killTree(c)
		_ = wait()
		return e
	}
	defer os.Remove(filepath.Join(OrchestratorDir(s.Name), "harness.json"))
	if exists(filepath.Join(OrchestratorDir(s.Name), "stop")) {
		killTree(c)
	}
	return superviseOrchestratorRound(OrchestratorDir(s.Name), wait, func() { killTree(c) })
}

// roundHarnessLaunch applies the host's [harnesses.HARNESS] settings to one
// round: resolved env_refs join env and agy gets its model provider.
func roundHarnessLaunch(ctx context.Context, s OrchestratorSpec, args, env []string) ([]string, []string, []string, error) {
	rctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return workspaceHarnessLaunch(s.WorkspaceName, rctx, "", s.Harness, secrets.DefaultCaller("hev orchestrate "+s.Name), env, args)
}

// orchestratorArgs is one fresh round's harness argv, prompt last.
func orchestratorArgs(s OrchestratorSpec, prompt string) []string {
	descriptor, ok := harness.DispatchFor(s.Harness)
	if !ok {
		return nil
	}
	return descriptor.Dispatch.Argv(s.Model, s.Effort, prompt, true)
}

func orchestratorState(name string) (OrchestratorState, error) {
	var s OrchestratorState
	e := readJSON(filepath.Join(OrchestratorDir(name), "state.json"), &s)
	_ = readJSON(filepath.Join(OrchestratorDir(name), "last-notice.json"), &s.LastNotice)
	return s, e
}

// danglingOrchestrator is the inventory row of a spec whose state cannot be
// read.
func danglingOrchestrator(name string, e error) OrchestratorState {
	return OrchestratorState{Name: name, State: "broken", Error: fmt.Sprintf("orchestrator state unreadable (%v); apply %s again or remove it", e, filepath.Join(OrchestratorConfigDir(), name+".md"))}
}

func ListOrchestrators() ([]OrchestratorState, error) {
	entries, e := os.ReadDir(OrchestratorConfigDir())
	if os.IsNotExist(e) {
		return []OrchestratorState{}, nil
	}
	if e != nil {
		return nil, e
	}
	out := []OrchestratorState{}
	for _, f := range entries {
		if !strings.HasSuffix(f.Name(), ".md") {
			continue
		}
		n := strings.TrimSuffix(f.Name(), ".md")
		s, e := orchestratorState(n)
		if e != nil {
			// A spec left without its state (a removed directory, a torn
			// write) is reported on its own row; it must not hide every
			// other orchestrator on this host.
			out = append(out, danglingOrchestrator(n, e))
			continue
		}
		if spec, err := LoadOrchestrator(n); err == nil {
			s.WorkspaceName = spec.WorkspaceName
		}
		if s.Signals, e = OrchestratorSignals(n); e != nil {
			out = append(out, danglingOrchestrator(n, e))
			continue
		}
		if exists(filepath.Join(OrchestratorDir(n), "stop")) {
			s.State = "stopped"
		} else if exists(filepath.Join(OrchestratorDir(n), "pause")) {
			s.State = "paused"
		}
		var b struct {
			Day  string `json:"day"`
			Runs int    `json:"runs"`
		}
		for _, f := range []string{"budget.json", "budget-owner.json", "source-budget.json"} {
			b.Day = ""
			b.Runs = 0
			if readJSON(filepath.Join(OrchestratorDir(n), f), &b) == nil && b.Day == time.Now().UTC().Format("2006-01-02") && b.Runs > s.RunsToday {
				s.RunsToday = b.Runs
			}
		}
		rec, hasRec := LoadRecoveryRecord(OrchestratorDir(n))
		s.Recovery = RecoverySummary(rec, hasRec)
		out = append(out, s)
	}
	return out, nil
}
func exists(p string) bool { _, e := os.Stat(p); return e == nil }
func ApplyOrchestrator(text string, dry bool) (OrchestratorSpec, error) {
	return applyOrchestrator(text, dry, nil)
}
func applyOrchestrator(text string, dry bool, owner *Host) (OrchestratorSpec, error) {
	s, e := ParseOrchestrator(text)
	if e != nil {
		return s, e
	}
	w, err := workspace.Named(workspaceOfRun(s.WorkspaceName))
	if err != nil {
		return s, err
	}
	if err = w.RequireHost(hostlabel.Self(os.Hostname)); err != nil {
		return s, err
	}
	if s.Host != "" {
		if err = w.RequireHost(s.Host); err != nil {
			return s, err
		}
	}
	if s.Fallbacks == nil {
		cfg, err := loadTarget("", "")
		if err != nil && !os.IsNotExist(err) {
			return s, err
		}
		if s.Fallbacks = cfg.OrchestratorFallbacks(); s.Fallbacks != nil {
			front, err := yaml.Marshal(struct {
				Fallbacks FallbackChain `yaml:"fallbacks"`
			}{s.Fallbacks})
			if err != nil {
				return s, err
			}
			text = strings.Replace(strings.ReplaceAll(text, "\r\n", "\n"), "---\n", "---\n"+string(front), 1)
		}
	}
	if parent := currentOrchestratorIdentity(); parent != "" {
		if e := admitOrchestratorChild(parent, s.Name, s); e != nil {
			return s, e
		}
	}
	if owner == nil && s.Reply != "" {
		if _, e = noticeSenderAddress(s); e != nil {
			return s, e
		}
	}
	var unlock func()
	if !dry {
		if e = os.MkdirAll(Root(), 0700); e != nil {
			return s, e
		}
		unlock, e = lockRoot()
		if e != nil {
			return s, e
		}
		defer unlock()
	}
	if previous, err := LoadOrchestrator(s.Name); err == nil && workspaceOfRun(previous.WorkspaceName) != workspaceOfRun(s.WorkspaceName) {
		return s, fmt.Errorf("workspace boundary: orchestrator belongs to workspace %q", workspaceOfRun(previous.WorkspaceName))
	}
	specs := map[string]OrchestratorSpec{}
	entries, e := os.ReadDir(OrchestratorConfigDir())
	if e != nil && !os.IsNotExist(e) {
		return s, e
	}
	for _, f := range entries {
		if strings.HasSuffix(f.Name(), ".md") {
			n := strings.TrimSuffix(f.Name(), ".md")
			if n == s.Name {
				continue
			}
			other, e := LoadOrchestrator(n)
			if e != nil {
				return s, e
			}
			specs[n] = other
		}
	}
	specs[s.Name] = s
	for _, parent := range specs {
		for _, n := range parent.Manages.Runs.Names {
			if child, ok := specs[strings.TrimPrefix(n, "orch-")]; ok {
				if e := orchestratorSubset(parent, child); e != nil {
					return s, e
				}
			}
		}
	}
	if e = ValidateOrchestratorNesting(specs); e != nil {
		return s, e
	}
	if dry {
		return s, nil
	}
	if e = os.MkdirAll(OrchestratorConfigDir(), 0700); e != nil {
		return s, e
	}
	dir := OrchestratorDir(s.Name)
	if e = os.MkdirAll(dir, 0700); e != nil {
		return s, e
	}
	if e = orchestratorBusy(s.Name); e != nil {
		return s, e
	}
	// Install the owner guard before exposing the scope. Keep it in place
	// throughout updates so a concurrent reader never treats it as runnable.
	if owner != nil {
		if e = WriteJSON(filepath.Join(dir, "scope-owner.json"), owner); e != nil {
			return s, e
		}
	}
	if e = os.WriteFile(filepath.Join(OrchestratorConfigDir(), s.Name+".md"), []byte(text), 0600); e != nil {
		return s, e
	}
	if e = os.WriteFile(filepath.Join(dir, "spec.md"), []byte(text), 0600); e != nil {
		return s, e
	}
	// Reapplying preserves checkpoints and round numbers, but starts a new lifetime.
	st, _ := orchestratorState(s.Name)
	st.Name = s.Name
	st.Goal = s.Goal
	st.Host = s.Host
	st.Reply = s.Reply
	st.Mode = s.Mode
	st.RequestedBy = inheritedRequester()
	st.State = "ready"
	if !st.Start.IsZero() {
		st.FirstStart = orchestratorLineage(st)
	}
	st.Start = time.Now().UTC()
	st.Next = time.Time{}
	st.Error = ""
	st.Deferred = ""
	st.ConsecutiveFailures = 0
	st.Attempts = nil
	st.Digest = "" // A changed spec/brief must get a new model round.
	for _, f := range []string{"stop", "pause", "wake", "handoff.json"} {
		_ = os.Remove(filepath.Join(dir, f))
	}
	if e = WriteJSON(filepath.Join(dir, "state.json"), st); e != nil {
		return s, e
	}
	if owner == nil {
		if e = os.Remove(filepath.Join(dir, "scope-owner.json")); e != nil && !os.IsNotExist(e) {
			return s, e
		}
		// Notices queued before this apply belong to the old lineage.
		if e = staleOrchestratorNotices(s.Name); e != nil {
			return s, e
		}
		// Apply only queues; the launched supervisor delivers.
		_ = orchestratorLifecycle(s, st, "started/applied", "applied")
		resetRecoveryForOperatorRestart(dir, "orch", s.Name, true)
	}
	return s, nil
}

// orchestratorBusy refuses a reapply while the supervisor or a round's
// harness may be live. Apply rewrites state.json (state ready, a new
// lifetime), so it must never run beside a round in progress. A record whose
// process cannot be proven gone, such as one Windows denies even a limited
// query of, counts as live. Every platform takes this path.
func orchestratorBusy(name string) error {
	dir := OrchestratorDir(name)
	for _, record := range []string{"supervisor.json", "harness.json"} {
		if processRecordMayBeLive(filepath.Join(dir, record)) {
			return fmt.Errorf("stop orchestrator before applying changes: %s names a process that may still be running; run hev orchestrate stop %s first", record, name)
		}
	}
	if activeRecoveryLeaseOccupies(dir) {
		return fmt.Errorf("stop orchestrator before applying changes: recovery.json names a leased supervisor process that may still be running; run hev orchestrate stop %s first", name)
	}
	return nil
}

func LaunchOrchestrator(name string) error {
	if parent := currentOrchestratorIdentity(); parent != "" {
		if e := admitOrchestratorChild(parent, name); e != nil {
			return e
		}
	}
	if _, e := LoadOrchestrator(name); e != nil {
		return e
	}
	dir := OrchestratorDir(name)
	if exists(filepath.Join(dir, "scope-owner.json")) {
		return fmt.Errorf("scope-only registration cannot launch rounds")
	}
	st, e := orchestratorState(name)
	if e != nil {
		return e
	}
	if st.State == "handed-off" || st.State == "complete" {
		return fmt.Errorf("orchestrator is terminal; apply again before launching")
	}
	// One supervisor per orchestrator, even one this session cannot query;
	// but say so rather than report a launch that did not happen.
	record := filepath.Join(dir, "supervisor.json")
	if processRecordLive(record) {
		return nil
	}
	if processRecordMayBeLive(record) {
		var p pidRecord
		_ = readJSON(record, &p)
		return fmt.Errorf("not starting a second supervisor: %s names process %d, which may still be running but cannot be queried from this session; run hev orchestrate stop %s, or delete %s if that process is not a hev supervisor", record, p.PID, name, record)
	}
	if activeRecoveryLeaseOccupies(dir) {
		return fmt.Errorf("not starting a second supervisor: recovery.json names a leased supervisor process for %s that may still be running; run hev orchestrate stop %s first", name, name)
	}
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	if handled, err := launchOrchestratorDetached(exe, name); handled {
		return err
	}
	c := exec.Command(exe, "orchestrate", "supervise", name)
	c.Env = controlEnvironment() // Code gathering uses the child spec; sessions get its identity.
	setupChild(c)
	f, e := os.OpenFile(filepath.Join(dir, "supervisor.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if e != nil {
		return e
	}
	defer f.Close()
	c.Stdout = f
	c.Stderr = f
	if e = c.Start(); e != nil {
		return e
	}
	go c.Wait()
	return nil
}

// orchestratorLaunch is replaced by tests that must not start a supervisor.
var orchestratorLaunch = func(name string) error { return LaunchOrchestrator(name) }

// OrchestratorControl queues lifecycle notices under the root lock and
// delivers only after unlocking. A live supervisor delivers them itself.
func OrchestratorControl(name, action, to string) error {
	spec, e := LoadOrchestrator(name)
	if e != nil {
		return e
	}
	if e = orchestratorControl(spec, action, to); e != nil {
		return e
	}
	flushAttention()
	if action == "resume" {
		return orchestratorLaunch(name)
	}
	// A supervisor removes its own scheduled task (Windows) as it exits;
	// without one, stop and retire withdraw what its launch left: the task,
	// the launch file and its environment, and the exit record.
	if (action == "stop" || action == "handoff" || action == "retire") && !processRecordMayBeLive(filepath.Join(OrchestratorDir(name), "supervisor.json")) {
		clearOrchestratorLaunch(name)
	}
	if !processRecordLive(filepath.Join(OrchestratorDir(name), "supervisor.json")) && !processRecordMayBeLive(filepath.Join(OrchestratorDir(name), "supervisor.json")) {
		flushOrchestratorNotices(spec, orchestratorNoticeSender)
		if action == "stop" {
			dir := OrchestratorDir(name)
			raw, _ := os.ReadFile(filepath.Join(dir, "order.md"))
			if legacy, err := Parse(string(raw)); err == nil {
				if notes, err := os.ReadFile(filepath.Join(dir, "checkpoint.md")); err == nil {
					_ = os.WriteFile(filepath.Join(dir, "round-notes.md"), notes, 0600)
				}
				if err := followHandoff(dir, Meta{Order: legacy}, "stopped"); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
func orchestratorControl(spec OrchestratorSpec, action, to string) error {
	name := spec.Name
	dir := OrchestratorDir(name)
	if parent := currentOrchestratorIdentity(); parent != "" {
		if e := admitOrchestratorChild(parent, name); e != nil {
			return e
		}
	}
	unlock, e := lockRoot()
	if e != nil {
		return e
	}
	defer unlock()
	st, e := orchestratorState(name)
	if e != nil {
		return e
	}
	if action == "handoff" {
		action = "retire" // handoff is the deprecated name; both end the orchestrator.
	}
	if (action == "wake" || action == "retire" || action == "resume") && (st.State == "complete" || st.State == "handed-off") {
		return fmt.Errorf("orchestrator is terminal; apply again")
	}
	switch action {
	case "stop":
		if e := os.WriteFile(filepath.Join(dir, action), []byte("stop"), 0600); e != nil {
			return e
		}
		clearRecoveryEvidenceForTerminalAction(dir, "explicit stop file present")
		if e := stopHarness(dir); e != nil {
			return e
		}
		_ = orchestratorLifecycle(spec, st, "stopped", "stopped")
		noticeOrchestrator(spec, orchestratorAttention(spec, attention.KindDone, st.Start.Format(time.RFC3339Nano)+":stopped", "stopped", "stopped"))
		return nil
	case "pause", "wake":
		stamp := time.Now().UTC().Format(time.RFC3339Nano)
		if e := os.WriteFile(filepath.Join(dir, action), []byte(stamp), 0600); e != nil {
			return e
		}
		if action == "pause" {
			_ = orchestratorLifecycle(spec, st, "paused", "paused:"+stamp)
		}
		return nil
	case "resume":
		if exists(filepath.Join(dir, "stop")) {
			return fmt.Errorf("stopped orchestrator must be applied again")
		}
		_ = os.Remove(filepath.Join(dir, "pause"))
		if e := os.WriteFile(filepath.Join(dir, "wake"), []byte("resume"), 0600); e != nil {
			return e
		}
		if !processRecordMayBeLive(filepath.Join(dir, "supervisor.json")) {
			resetRecoveryForOperatorRestart(dir, "orch", name, false)
		}
		_ = orchestratorLifecycle(spec, st, "resumed", "resumed:"+time.Now().UTC().Format(time.RFC3339Nano))
		return nil
	case "retire":
		if strings.TrimSpace(to) == "" {
			return fmt.Errorf("retire requires --to SESSION")
		}
		// The on-disk name stays handoff.json and the state handed-off.
		if e := WriteJSON(filepath.Join(dir, "handoff.json"), map[string]string{"to": to}); e != nil {
			return e
		}
		clearRecoveryEvidenceForTerminalAction(dir, "handed-off")
		return nil
	}
	return fmt.Errorf("unknown control %s", action)
}

// RunOrchestratorRound runs one round, then delivers its notices after every
// lock the round took is released.
func RunOrchestratorRound(ctx context.Context, s OrchestratorSpec, st *OrchestratorState, d OrchestratorDriver) error {
	before := st.Rounds
	e := runOrchestratorRound(ctx, s, st, d)
	if s.Source.Plugin != "" && (e == nil || errors.Is(e, ErrSourceDeferred)) {
		noteSourceCap(s, *st, e == nil && st.Rounds > before)
	}
	// A round queues for the owner it started with; an adopt during the
	// round moves those notices to the new owner before delivery.
	refreshOrchestratorOwner(&s, st)
	flushOrchestratorNotices(s, noticeSender(d))
	flushAttention()
	return e
}
func runOrchestratorRound(ctx context.Context, s OrchestratorSpec, st *OrchestratorState, d OrchestratorDriver) error {
	dir := OrchestratorDir(s.Name)
	// Round completion is a durable transition: host-side hevd publishes it.
	defer MarkMirrorDirty("o-" + s.Name)
	st.Deferred = ""
	if s.Source.Plugin != "" {
		// Signals queued before a crash are delivered even when the round
		// is paused or skipped.
		if e := deliverSourceSignals(s, st); e != nil {
			return e
		}
		if sourcePaused(s) {
			return deferSourceRound(st, "pause_file present")
		}
	}
	ev, e := d.Gather(ctx, s)
	if e != nil {
		return e
	}
	var batch SourceBatch
	if s.Source.Plugin != "" {
		batch, e = fetchSource(ctx, s)
		if e != nil {
			return e
		}
		if e = advanceSourcePoll(s); e != nil {
			return e
		}
	}
	st.ManagedRuns = len(ev)
	checkpoint, _ := os.ReadFile(filepath.Join(dir, "checkpoint.md"))
	inbox, _ := os.ReadFile(filepath.Join(dir, "inbox.md"))
	pending := sourcePendingWork(s)
	b, _ := json.Marshal(struct {
		Evidence []OrchestratorEvidence
		Source   SourceBatch
		Inbox    string
		Pending  []string `json:",omitempty"`
	}{ev, batch, string(inbox), pending})
	digest := fmt.Sprintf("%x", sha256.Sum256(b))
	if s.Idle == "skip" && st.Digest == digest {
		if IsFollowName(s.Name) && strings.TrimSpace(string(checkpoint)) != "" {
			st.Stalls++
			if st.Stalls >= 3 {
				st.State = "stalled"
				st.StallReason = firstNeedsYou(string(checkpoint))
				if st.Stalls == 3 {
					key := fmt.Sprintf("stall:%d", st.Rounds)
					text := "stalled: " + strings.TrimSpace(strings.TrimPrefix(st.StallReason, "[needs you]"))
					// A stall is a record, not a decision: the opt-in done kind.
					att := noticeOrchestrator(s, orchestratorAttention(s, attention.KindDone, st.Start.Format(time.RFC3339Nano)+":"+key, "stalled", text))
					_ = orchestratorLifecycleWith(s, *st, "stalled: "+st.StallReason, key, att)
				}
			} else {
				st.State = "idle"
			}
		} else {
			st.State = "idle"
		}
		return nil
	}
	st.Stalls, st.StallReason = 0, ""
	number := st.Rounds + 1
	round := filepath.Join(dir, "rounds", fmt.Sprintf("%03d", number))
	p := OrchestratorPacket{Source: batch, Spec: s, Checkpoint: string(checkpoint), Inbox: string(inbox), Evidence: ev, Rotate: s.Handoff.RotateAfter > 0 && (st.Lineage+1) >= s.Handoff.RotateAfter, Swarm: swarmPacket(s.Name)}
	created := false
	// The round directory is created on first use, so a fully deferred source
	// round leaves no directory and no round number behind.
	create := func() (string, error) {
		if created {
			return round, nil
		}
		if e := os.MkdirAll(filepath.Dir(round), 0700); e != nil {
			return "", e
		}
		if e := os.Mkdir(round, 0700); e != nil {
			return "", e
		}
		created = true
		st.Rounds = number
		st.State = "running"
		if e := WriteJSON(filepath.Join(round, "packet.json"), p); e != nil {
			return "", e
		}
		if s.Agent == "off" {
			if e := os.WriteFile(filepath.Join(round, "trace"), []byte("agent=off source="+s.Source.Plugin+"\n"), 0600); e != nil {
				return "", e
			}
		}
		// Persist numbering before invoking the model, including crash/failed rounds.
		if e := WriteJSON(filepath.Join(dir, "state.json"), st); e != nil {
			return round, e
		}
		// A switch still under way after the wait fails the round before
		// its session starts; the next tick tries again.
		if e := awaitUpdateSwitch(); e != nil {
			return round, e
		}
		return round, nil
	}
	var out sourceOutcome
	if s.Agent == "off" {
		out, e = runSourceRules(ctx, s, st, create, batch, ev)
		if e == nil && !created && out.Deferred != "" {
			return deferSourceRound(st, out.Deferred)
		}
		if e == nil {
			if _, e = create(); e == nil {
				note := "Source events processed. Next: poll from accepted cursor.\n"
				if out.Deferred != "" {
					note += "Deferred: " + out.Deferred + ". Next: retry from the kept cursor.\n"
				}
				e = os.WriteFile(filepath.Join(round, "checkpoint.md"), []byte(note), 0600)
			}
		}
	} else if _, e = create(); e == nil {
		e = runOrchestratorCandidates(ctx, s, round, p, st, d)
	}
	if e != nil {
		return fmt.Errorf("round %d: %w", number, e)
	}
	next, e := os.ReadFile(filepath.Join(round, "checkpoint.md"))
	if e != nil || strings.TrimSpace(string(next)) == "" {
		return fmt.Errorf("round %d missing required checkpoint.md", st.Rounds)
	}
	if p.Rotate {
		archive := filepath.Join(dir, "lineages", fmt.Sprintf("%03d.md", st.Rounds))
		if e = os.MkdirAll(filepath.Dir(archive), 0700); e != nil {
			return e
		}
		if e = os.WriteFile(archive, checkpoint, 0600); e != nil {
			return e
		}
		st.Lineage = 0
	} else {
		st.Lineage++
	}
	// Atomic replacement keeps the previous accepted checkpoint on failure.
	tmp := filepath.Join(dir, "checkpoint.next")
	if e = os.WriteFile(tmp, next, 0600); e != nil {
		return e
	}
	if e = os.Rename(tmp, filepath.Join(dir, "checkpoint.md")); e != nil {
		return e
	}
	if len(inbox) > 0 {
		unlock, err := lockRoot()
		if err != nil {
			return err
		}
		defer unlock()
		current, err := os.ReadFile(filepath.Join(dir, "inbox.md"))
		if err != nil {
			return err
		}
		if !strings.HasPrefix(string(current), string(inbox)) {
			return fmt.Errorf("inbox changed during round; refusing to consume")
		}
		if err = os.WriteFile(filepath.Join(round, "inbox.md"), inbox, 0600); err != nil {
			return err
		}
		if err = os.WriteFile(filepath.Join(dir, "inbox.md"), current[len(inbox):], 0600); err != nil {
			return err
		}
	}
	// Compare future packets against evidence with the consumed inbox removed.
	b, _ = json.Marshal(struct {
		Evidence []OrchestratorEvidence
		Source   SourceBatch
		Inbox    string
		Pending  []string `json:",omitempty"`
	}{ev, batch, "", sourcePendingWork(s)})
	digest = fmt.Sprintf("%x", sha256.Sum256(b))
	if s.Source.Plugin != "" {
		// Acks follow the accepted checkpoint and precede the cursor. A failure
		// keeps the cursor, so the replay acks again: plugins must be idempotent.
		if e = ackSource(ctx, s, batch, out.Acks); e != nil {
			return e
		}
		if out.Deferred == "" {
			if e = WriteJSON(filepath.Join(dir, "source-cursor.json"), map[string]string{"cursor": batch.Cursor}); e != nil {
				return e
			}
		}
	}
	st.Digest = digest
	if out.Deferred != "" {
		st.Digest = "" // Deferred events must be retried even if the batch repeats.
	}
	st.Deferred = out.Deferred
	st.State = "waiting"
	st.Error = ""
	var met struct {
		Met bool `json:"met"`
	}
	if s.Until == "goal" && readJSON(filepath.Join(round, "goal-met.json"), &met) == nil && met.Met {
		st.State = "complete"
		noticeOrchestrator(s, orchestratorAttention(s, attention.KindReady, st.Start.Format(time.RFC3339Nano)+":goal-met", "complete", "goal met"))
	}
	applySwarmRoundChoice(s.Name, round)
	orchestratorReply(s, *st)
	return nil
}

func runOrchestratorCandidates(ctx context.Context, s OrchestratorSpec, round string, p OrchestratorPacket, st *OrchestratorState, d OrchestratorDriver) error {
	dir := OrchestratorDir(s.Name)
	store := steer.Store{Dir: filepath.Join(dir, "steer")}
	started := time.Now()
	st.Attempts = nil
	var failure error
	primary := FallbackTarget{s.Harness, s.Model, s.Effort}
	routed := automaticChoice(primary.Harness, primary.Model)
	if routed {
		var provenance *ChoiceProvenance
		primary, provenance = resolveChoice(ctx, primary, DefaultOrchestratorHarness, boundRoutingPrompt(s.Name+"\n"+s.Goal))
		if err := WriteJSON(filepath.Join(round, "routing.json"), provenance); err != nil {
			return err
		}
	}
	for i, target := range append(FallbackChain{primary}, s.Fallbacks...) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if exists(filepath.Join(dir, "stop")) {
			return fmt.Errorf("orchestrator stopped")
		}
		if i > 0 {
			clearRecoveryChildSignaled(dir)
			state := store.LoadState()
			_, pending := store.ActiveHalt()
			if pending || (state.Halted && state.HaltedAt != nil && !state.HaltedAt.Before(started)) {
				return failure
			}
			for _, file := range []string{"trace", "checkpoint.md", "goal-met.json", "reply.md", "choice.json"} {
				path := filepath.Join(round, file)
				if err := os.Rename(path, fmt.Sprintf("%s.attempt-%d", path, i)); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
		}
		s.Harness, s.Model, s.Effort = target.Harness, target.Model, target.Effort
		st.Attempts = append(st.Attempts, HarnessAttempt{FallbackTarget: target, Status: "running"})
		persist := func() error {
			if err := WriteJSON(filepath.Join(round, "attempts.json"), st.Attempts); err != nil {
				return err
			}
			return WriteJSON(filepath.Join(dir, "state.json"), st)
		}
		if err := persist(); err != nil {
			return err
		}
		if routed || i > 0 {
			p.Spec = s
			if err := WriteJSON(filepath.Join(round, "packet.json"), p); err != nil {
				return err
			}
		}
		failure = d.Session(ctx, s, round, p)
		if failure == nil {
			b, err := os.ReadFile(filepath.Join(round, "checkpoint.md"))
			if err != nil || strings.TrimSpace(string(b)) == "" {
				failure = fmt.Errorf("missing required checkpoint.md")
			}
		}
		a := &st.Attempts[i]
		a.Status = "succeeded"
		if failure != nil {
			a.Status = "failed"
			a.Error = failure.Error()
		}
		if err := persist(); err != nil {
			return err
		}
		if failure == nil {
			clearRecoveryChildSignaled(dir)
			return nil
		}
	}
	if failure != nil && ctx.Err() == nil && !exists(filepath.Join(dir, "stop")) && !orchestratorHalted(dir, st.Start) {
		if childSig, ok := childTerminatedByShutdownSignal(failure); ok {
			markRecoveryChildSignaled(dir, "orch", s.Name, st.Start, "", childSig, "running", st.Rounds)
			return failure
		}
	}
	clearRecoveryChildSignaled(dir)
	return failure
}

func deferSourceRound(st *OrchestratorState, reason string) error {
	st.State, st.Deferred, st.Error = "waiting", reason, ""
	return fmt.Errorf("%w: %s", ErrSourceDeferred, reason)
}

// withoutTerminalEnv drops the caller's tmux client identity. Headless
// supervisors, orchestrators and workers run outside tmux (RFC 0020): a
// worker that inherited TMUX would address the caller's tmux server, so its
// own `tmux kill-server` could end someone else's sessions.
func withoutTerminalEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, v := range env {
		k, _, _ := strings.Cut(v, "=")
		if k == "TMUX" || k == "TMUX_PANE" {
			continue
		}
		out = append(out, v)
	}
	return out
}

func orchestratorEnvironment(name string) []string {
	env := []string{}
	for _, v := range withoutTerminalEnv(os.Environ()) {
		k, _, _ := strings.Cut(v, "=")
		if !strings.EqualFold(k, "HEV_ORCHESTRATOR") && !strings.EqualFold(k, "HEV_DISPATCH_TAG") && !strings.EqualFold(k, "HEV_RUN") {
			env = append(env, v)
		}
	}
	if name != "" {
		env = append(env, "HEV_ORCHESTRATOR="+name)
	}
	return env
}

// RegisterOrchestratorScope applies an admission-only copy on a target. The
// owner remains the sole lifecycle authority; this target cannot run rounds.
func RegisterOrchestratorScope(text string, owner Host, dry bool) (OrchestratorSpec, error) {
	if owner.Local || hostlabel.Same(owner.SSH, hostlabel.Self(os.Hostname)) {
		return OrchestratorSpec{}, fmt.Errorf("scope owner and target must be different hosts")
	}
	// Only persist the fields needed to contact the owner. Host config can
	// also carry environment values and paths specific to the applying host.
	route := Host{SSH: owner.SSH, OS: owner.OS, PathPrefix: owner.PathPrefix}
	return applyOrchestrator(text, dry, &route)
}

// RegisterOrchestratorScopeForOwner resolves the owner from target-side config.
func RegisterOrchestratorScopeForOwner(text, owner string, dry bool) (OrchestratorSpec, error) {
	spec, err := ParseOrchestrator(text)
	if err != nil {
		return spec, err
	}
	self := hostlabel.Self(os.Hostname)
	if hostlabel.Same(owner, self) {
		return spec, fmt.Errorf("scope owner and target must be different hosts")
	}
	if !hostlabel.Same(spec.Host, self) {
		return spec, fmt.Errorf("scope target %q does not match this host %q", spec.Host, self)
	}
	selected, err := workspace.Named(workspaceOfRun(spec.WorkspaceName))
	if err != nil {
		return spec, err
	}
	for _, host := range append([]string{self, owner}, spec.ManagedRemoteHosts(owner)...) {
		if err := selected.RequireHost(host); err != nil {
			return spec, err
		}
	}
	cfg, err := loadTarget("", "")
	if err != nil {
		return spec, err
	}
	cfg.ScopeWorkspace(selected)
	route, err := cfg.OrchestratorHost(owner)
	if err != nil {
		return spec, err
	}
	return RegisterOrchestratorScope(text, route, dry)
}

// SayOrchestrator appends under the same lock used by checkpoint consumption.
// The wake marker is durable even when a round is currently running.
// SayOrchestrator queues a note for an orchestrator's next round.
func SayOrchestrator(name, message string) error {
	_, e := SayOrchestratorReceipt(name, message, steer.Note, "")
	return e
}

// SayOrchestratorReceipt appends message to the orchestrator's inbox.md and
// records it as a turn-boundary steer receipt (RFC 0013), injected at the
// next round's first prompt. It returns the receipt ID.
func SayOrchestratorReceipt(name, message, level, from string) (string, error) {
	return sayOrchestratorReceipt(name, message, level, from, "")
}

func sayOrchestratorReceipt(name, message, level, from, expectedReply string) (string, error) {
	if e := sayOrchestrator(name, message, expectedReply); e != nil {
		return "", e
	}
	if level == "" {
		level = steer.Note
	}
	m, e := steer.OrchestratorStore(Root(), name).Enqueue(level, message, from, steer.TurnBoundary, 0)
	if e != nil {
		return "", fmt.Errorf("message is in inbox.md, but its receipt was not recorded: %w", e)
	}
	return m.ID, nil
}

func sayOrchestrator(name, message, expectedReply string) error {
	if parent := currentOrchestratorIdentity(); parent != "" {
		if e := admitOrchestratorChild(parent, name); e != nil {
			return e
		}
	}
	if strings.TrimSpace(message) == "" {
		return fmt.Errorf("message required")
	}
	unlock, e := lockRoot()
	if e != nil {
		return e
	}
	defer unlock()
	spec, e := LoadOrchestrator(name)
	if e != nil {
		return e
	}
	if expectedReply != "" && spec.Reply != expectedReply {
		return fmt.Errorf("orchestrator reply changed during session close")
	}
	st, e := orchestratorState(name)
	if e != nil {
		return e
	}
	if st.State == "complete" || st.State == "handed-off" || exists(filepath.Join(OrchestratorDir(name), "stop")) {
		return fmt.Errorf("orchestrator is terminal; apply again")
	}
	f, e := os.OpenFile(filepath.Join(OrchestratorDir(name), "inbox.md"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if e != nil {
		return e
	}
	_, e = fmt.Fprintln(f, message)
	closeErr := f.Close()
	if e != nil {
		return e
	}
	if closeErr != nil {
		return closeErr
	}
	return os.WriteFile(filepath.Join(OrchestratorDir(name), "wake"), []byte("message"), 0600)
}

func addOrchestratorRows(r *Response) error {
	for i := range r.Rows {
		if r.Rows[i].Kind == "" {
			r.Rows[i].Kind = "run"
		}
	}
	states, e := ListOrchestrators()
	if e != nil {
		return e
	}
	for _, st := range states {
		spec, e := LoadOrchestrator(st.Name)
		if e != nil || st.State == "broken" {
			msg := st.Error
			if e != nil {
				msg = "orchestrator spec unreadable: " + e.Error()
			}
			r.Rows = append(r.Rows, Row{Kind: "orch", Meta: Meta{Order: Order{Name: "o-" + st.Name}}, State: "broken", Error: msg})
			continue
		}
		for i := range r.Rows {
			if r.Rows[i].Kind != "orch" && spec.Includes(r.Rows[i].Order) {
				if r.Rows[i].Orchestrator != "" {
					r.Rows[i].Orchestrator += ","
				}
				r.Rows[i].Orchestrator += st.Name
			}
		}
		if exists(filepath.Join(OrchestratorDir(st.Name), "scope-owner.json")) {
			continue
		}
		until := ""
		if exists(filepath.Join(OrchestratorDir(st.Name), "order.md")) {
			until = "all followed runs merged or abandoned"
		}
		r.Rows = append(r.Rows, Row{Kind: "orch", Meta: Meta{WorkspaceName: spec.WorkspaceName, Order: Order{Name: "o-" + st.Name, Host: st.Host, Reply: spec.Reply, Until: until}, Start: st.Start}, State: st.State, Schedule: Schedule{Rounds: st.Rounds, Next: st.Next, Reason: st.StallReason}, Error: st.Error, Steer: steerCounts(OrchestratorDir(st.Name)), Attention: attentionStatus(OrchestratorDir(st.Name)), Recovery: st.Recovery})
	}
	return nil
}

// firstNeedsYou preserves the actionable owner request without round prose.
func firstNeedsYou(checkpoint string) string {
	for _, line := range strings.Split(checkpoint, "\n") {
		line = strings.TrimSpace(line)
		for _, bullet := range []string{"- ", "* ", "+ "} {
			line = strings.TrimPrefix(line, bullet)
		}
		if strings.HasPrefix(line, "[needs you]") {
			return line
		}
	}
	return "[needs you] followed runs and named waits are unchanged"
}

// OrchestratorBusy reports, as an error naming it, a supervisor or round
// harness of NAME that may still be running; nil means apply may proceed.
func OrchestratorBusy(name string) error { return orchestratorBusy(name) }

// orchestratorOwners is the local, read-only inventory for session handoff.
// Dispatch list also inspects run state and can contact forwarded run hosts.
func orchestratorOwners(workspaceName string) ([]Row, error) {
	states, err := ListOrchestrators()
	if err != nil {
		return nil, err
	}
	var rows []Row
	for _, st := range states {
		switch st.State {
		case "broken", "stopped", "complete", "handed-off":
			continue
		}
		if exists(filepath.Join(OrchestratorDir(st.Name), "scope-owner.json")) {
			continue
		}
		spec, err := LoadOrchestrator(st.Name)
		if err != nil || spec.Reply == "" || checkRunWorkspace(workspaceName, Meta{WorkspaceName: spec.WorkspaceName}) != nil {
			continue
		}
		rows = append(rows, Row{Kind: "orch", State: st.State, Meta: Meta{
			Order: Order{Name: "o-" + st.Name, Reply: spec.Reply}, Start: st.Start,
		}})
	}
	return rows, nil
}
