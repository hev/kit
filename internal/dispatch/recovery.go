package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/hev/kit/internal/hostlabel"
	"github.com/hev/kit/internal/platformops"
	"github.com/hev/kit/internal/redact"
	"github.com/hev/kit/internal/steer"
	"github.com/hev/kit/internal/workspace"
)

const (
	recoveryFile           = "recovery.json"
	recoveryHoldFile       = ".recovery-hold.json"
	recoveryStatusFile     = ".recovery-status.json"
	maxRecoveryEvents      = 32
	maxRecoveryReportItems = 256
	orphanHarnessReapWait  = 2 * time.Second
	sameBootShutdownWindow = 10 * time.Minute
)

var (
	hostBootID                   = readHostBootID
	recoveryNow                  = func() time.Time { return time.Now().UTC() }
	recoveryOrchestratorLauncher = LaunchOrchestrator
)

// RecoveryLease records the live or interrupted supervisor ownership of one
// worker attempt or orchestrator supervisor generation.
type RecoveryLease struct {
	BootID         string    `json:"boot_id,omitempty"`
	PID            int       `json:"pid,omitempty"`
	Created        string    `json:"created,omitempty"`
	AttemptStart   time.Time `json:"attempt_start,omitzero"`
	SpanID         string    `json:"span_id,omitempty"`
	Phase          string    `json:"phase,omitempty"`
	Round          int       `json:"round,omitempty"`
	UpdatedAt      time.Time `json:"updated_at,omitzero"`
	EnrolledLegacy bool      `json:"enrolled_legacy,omitempty"`
	Interrupted    bool      `json:"interrupted,omitempty"`
	ChildSignaled  bool      `json:"child_signaled,omitempty"`
	Signal         string    `json:"signal,omitempty"`
	AcceptedBootID string    `json:"accepted_boot_id,omitempty"`
	AcceptedAt     time.Time `json:"accepted_at,omitzero"`
}

// RecoveryEvent is one bounded audit entry in dir/recovery.json.
type RecoveryEvent struct {
	Time            time.Time `json:"time"`
	Action          string    `json:"action"`
	InterruptionKey string    `json:"interruption_key,omitempty"`
	Attempt         int       `json:"attempt,omitempty"`
	BootID          string    `json:"boot_id,omitempty"`
	Reason          string    `json:"reason,omitempty"`
}

// RecoveryRecord is the durable per-run or per-orchestrator recovery ledger.
type RecoveryRecord struct {
	Version             int             `json:"version"`
	Kind                string          `json:"kind"`
	Name                string          `json:"name"`
	Disabled            bool            `json:"disabled,omitempty"`
	DisabledReason      string          `json:"disabled_reason,omitempty"`
	Status              string          `json:"status,omitempty"`
	Reason              string          `json:"reason,omitempty"`
	Attempts            int             `json:"attempts,omitempty"`
	MaxAttempts         int             `json:"max_attempts,omitempty"`
	LastInterruptionKey string          `json:"last_interruption_key,omitempty"`
	PendingKey          string          `json:"pending_key,omitempty"`
	FirstSeenAt         time.Time       `json:"first_seen_at,omitzero"`
	LastRecoveredAt     time.Time       `json:"last_recovered_at,omitzero"`
	NextAttemptAt       time.Time       `json:"next_attempt_at,omitzero"`
	UpdatedAt           time.Time       `json:"updated_at,omitzero"`
	Active              *RecoveryLease  `json:"active,omitempty"`
	LastEnded           *RecoveryLease  `json:"last_ended,omitempty"`
	Events              []RecoveryEvent `json:"events,omitempty"`
}

// RecoveryHold pauses automatic host-local recovery across the host until
// released or expired.
type RecoveryHold struct {
	HeldAt    time.Time `json:"held_at"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	Reason    string    `json:"reason,omitempty"`
	By        string    `json:"by,omitempty"`
}

// RecoveryItem describes one evaluated worker or orchestrator during a sweep.
type RecoveryItem struct {
	Kind        string    `json:"kind"`
	Name        string    `json:"name"`
	Action      string    `json:"action"`
	Reason      string    `json:"reason,omitempty"`
	Attempt     int       `json:"attempt,omitempty"`
	MaxAttempts int       `json:"max_attempts,omitempty"`
	NextAttempt time.Time `json:"next_attempt,omitzero"`
}

// RecoveryReport summarizes a recovery reconciliation sweep or preview.
type RecoveryReport struct {
	SweptAt     time.Time      `json:"swept_at"`
	BootID      string         `json:"boot_id,omitempty"`
	DryRun      bool           `json:"dry_run,omitempty"`
	Enabled     bool           `json:"enabled"`
	MaxAttempts int            `json:"max_attempts"`
	Backoff     string         `json:"backoff"`
	MaxBackoff  string         `json:"max_backoff"`
	Hold        *RecoveryHold  `json:"hold,omitempty"`
	Enrolled    int            `json:"enrolled,omitempty"`
	Recovered   int            `json:"recovered,omitempty"`
	Deferred    int            `json:"deferred,omitempty"`
	Exhausted   int            `json:"exhausted,omitempty"`
	Delegated   int            `json:"delegated,omitempty"`
	Skipped     int            `json:"skipped,omitempty"`
	Failed      int            `json:"failed,omitempty"`
	Items       []RecoveryItem `json:"items,omitempty"`
}

var (
	unixLocalPathPattern    = regexp.MustCompile(`(?:^|[\s"'=(])(/(?:home|Users|tmp|var|private|etc|opt|root|srv|mnt|run|proc)[^\s"')\]};,]*)`)
	windowsLocalPathPattern = regexp.MustCompile(`(?i)\b[a-z]:\\[^\s"')\]};,]+`)
)

func scrubRecoveryReason(text string, extraPaths ...string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if s := apiLogRedactor(); s != nil {
		text, _ = s.Text(text)
	}
	home, _ := os.UserHomeDir()
	candidates := append([]string{}, extraPaths...)
	candidates = append(candidates,
		Root(),
		OrchestratorConfigDir(),
		home,
		os.Getenv("HOME"),
		os.Getenv("USERPROFILE"),
		os.TempDir(),
	)
	for _, p := range candidates {
		p = strings.TrimSpace(p)
		if p != "" && p != "." && p != "/" && p != `\` && len(p) > 1 {
			text = strings.ReplaceAll(text, p, "[REDACTED]")
		}
	}
	text = redact.HideKitKeys(redact.PublicTokens(redact.SlackCredentials(text)), "")
	text = mirrorSecret.ReplaceAllString(text, "[REDACTED]")
	text = windowsLocalPathPattern.ReplaceAllString(text, "[REDACTED]")
	text = unixLocalPathPattern.ReplaceAllStringFunc(text, func(m string) string {
		idx := strings.IndexByte(m, '/')
		if idx <= 0 {
			return "[REDACTED]"
		}
		return m[:idx] + "[REDACTED]"
	})
	if len(text) > 280 {
		text = text[:280]
	}
	return text
}

type processRecordState int

const (
	processRecordAbsent processRecordState = iota
	processRecordDead
	processRecordLiveNow
	processRecordAmbiguous
	processRecordMalformed
)

func readJSONObjectStrict(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return fmt.Errorf("expected JSON object in %s", filepath.Base(path))
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(v); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("trailing JSON data in %s", filepath.Base(path))
	}
	return nil
}

func inspectProcessRecord(path string) (processRecordState, int, string) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return processRecordAbsent, 0, ""
		}
		return processRecordMalformed, 0, ""
	}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return processRecordMalformed, 0, ""
	}
	var fields struct {
		PID     *int            `json:"pid"`
		Created json.RawMessage `json:"created"`
	}
	if err := json.Unmarshal(trimmed, &fields); err != nil || fields.PID == nil {
		return processRecordMalformed, 0, ""
	}
	rawCreated := bytes.TrimSpace(fields.Created)
	if len(rawCreated) == 0 || bytes.Equal(rawCreated, []byte("null")) {
		return processRecordMalformed, 0, ""
	}
	var p pidRecord
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(&p); err != nil {
		return processRecordMalformed, 0, ""
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return processRecordMalformed, 0, ""
	}
	createdStr := strings.TrimSpace(fmt.Sprint(p.Created))
	if p.PID <= 0 || createdStr == "" || createdStr == "0" {
		return processRecordMalformed, 0, ""
	}
	if processRecordLive(path) {
		return processRecordLiveNow, p.PID, createdStr
	}
	if processRecordMayBeLive(path) {
		return processRecordAmbiguous, p.PID, createdStr
	}
	return processRecordDead, p.PID, createdStr
}

func processRecordBlocksLaunch(path string) bool {
	state, _, _ := inspectProcessRecord(path)
	return state == processRecordLiveNow || state == processRecordAmbiguous || state == processRecordMalformed
}

func validRecoveryLeaseStruct(l *RecoveryLease) bool {
	if l == nil || l.PID < 0 || l.Round < 0 {
		return false
	}
	return l.PID > 0 || strings.TrimSpace(l.Created) != "" || !l.AttemptStart.IsZero()
}

func recoveryRecordPath(dir string) string { return filepath.Join(dir, recoveryFile) }

func loadRecoveryRecordState(dir, expectedKind, expectedName string) (RecoveryRecord, bool, error) {
	var rec RecoveryRecord
	err := readJSONObjectStrict(recoveryRecordPath(dir), &rec)
	if err != nil {
		if os.IsNotExist(err) {
			return RecoveryRecord{}, false, nil
		}
		return RecoveryRecord{}, false, err
	}
	if rec.Version == 0 && rec.Kind == "" && rec.Name == "" && rec.Status == "" &&
		rec.Active == nil && rec.LastEnded == nil && rec.Attempts == 0 && !rec.Disabled && len(rec.Events) == 0 {
		return RecoveryRecord{}, false, fmt.Errorf("empty recovery record")
	}
	if rec.Attempts < 0 {
		return RecoveryRecord{}, false, fmt.Errorf("negative recovery attempts")
	}
	if rec.Kind != "" && expectedKind != "" && rec.Kind != expectedKind {
		return RecoveryRecord{}, false, fmt.Errorf("recovery record kind mismatch")
	}
	if rec.Name != "" && expectedName != "" && rec.Name != expectedName {
		return RecoveryRecord{}, false, fmt.Errorf("recovery record name mismatch")
	}
	if rec.Active != nil && !validRecoveryLeaseStruct(rec.Active) {
		return RecoveryRecord{}, false, fmt.Errorf("malformed active recovery lease")
	}
	if rec.LastEnded != nil && !validRecoveryLeaseStruct(rec.LastEnded) {
		return RecoveryRecord{}, false, fmt.Errorf("malformed ended recovery lease")
	}
	return rec, true, nil
}

// LoadRecoveryRecord reads dir/recovery.json when present and structurally valid.
func LoadRecoveryRecord(dir string) (RecoveryRecord, bool) {
	rec, ok, err := loadRecoveryRecordState(dir, "", "")
	if err != nil || !ok {
		return RecoveryRecord{}, false
	}
	return rec, true
}

func saveRecoveryRecord(dir string, rec *RecoveryRecord) error {
	rec.Version = 1
	if len(rec.Events) > maxRecoveryEvents {
		rec.Events = append([]RecoveryEvent(nil), rec.Events[len(rec.Events)-maxRecoveryEvents:]...)
	}
	rec.Reason = scrubRecoveryReason(rec.Reason, dir)
	rec.DisabledReason = scrubRecoveryReason(rec.DisabledReason, dir)
	for i := range rec.Events {
		rec.Events[i].Reason = scrubRecoveryReason(rec.Events[i].Reason, dir)
	}
	return WriteJSON(recoveryRecordPath(dir), rec)
}

func appendRecoveryEvent(rec *RecoveryRecord, now time.Time, action, key string, attempt int, bootID, reason string) {
	if len(rec.Events) > 0 {
		last := rec.Events[len(rec.Events)-1]
		if last.Action == action && last.InterruptionKey == key && last.Attempt == attempt && last.Reason == reason {
			return
		}
	}
	rec.Events = append(rec.Events, RecoveryEvent{
		Time:            now,
		Action:          action,
		InterruptionKey: key,
		Attempt:         attempt,
		BootID:          bootID,
		Reason:          reason,
	})
	if len(rec.Events) > maxRecoveryEvents {
		rec.Events = rec.Events[len(rec.Events)-maxRecoveryEvents:]
	}
}

func readSupervisorFileIdentity(dir string) (int, string) {
	state, pid, created := inspectProcessRecord(filepath.Join(dir, "supervisor.json"))
	if state == processRecordAbsent || state == processRecordMalformed || pid <= 0 {
		return 0, ""
	}
	return pid, created
}

func readCurrentSupervisorIdentity(dir string) (int, string) {
	if pid, created := readSupervisorFileIdentity(dir); pid > 0 {
		return pid, created
	}
	return os.Getpid(), ""
}

func cloneRecoveryLease(l *RecoveryLease) *RecoveryLease {
	if l == nil {
		return nil
	}
	cp := *l
	return &cp
}

func cloneRecoveryRecord(rec RecoveryRecord) RecoveryRecord {
	rec.Active = cloneRecoveryLease(rec.Active)
	rec.LastEnded = cloneRecoveryLease(rec.LastEnded)
	if len(rec.Events) > 0 {
		rec.Events = append([]RecoveryEvent(nil), rec.Events...)
	}
	return rec
}

func loadRecoveryRecordStateLocked(dir, expectedKind, expectedName string) (RecoveryRecord, bool, error) {
	if !exists(dir) {
		return RecoveryRecord{}, false, nil
	}
	unlock, err := lockDirectory(dir)
	if err != nil {
		return loadRecoveryRecordState(dir, expectedKind, expectedName)
	}
	defer unlock()
	return loadRecoveryRecordState(dir, expectedKind, expectedName)
}

func loadRecoveryRecordLocked(dir string) (RecoveryRecord, bool) {
	rec, ok, err := loadRecoveryRecordStateLocked(dir, "", "")
	if err != nil || !ok {
		return RecoveryRecord{}, false
	}
	return rec, true
}

func updateRecoveryRecord(dir string, fn func(rec *RecoveryRecord, existed bool) bool) (RecoveryRecord, error) {
	unlock, err := lockDirectory(dir)
	if err != nil {
		return RecoveryRecord{}, err
	}
	defer unlock()
	rec, ok := LoadRecoveryRecord(dir)
	if !fn(&rec, ok) {
		return rec, nil
	}
	if err := saveRecoveryRecord(dir, &rec); err != nil {
		return rec, err
	}
	return rec, nil
}

func enrollLiveSupervisorRecovery(dir, kind, name string, start time.Time, spanID, phase string, round int) bool {
	enrolled := false
	_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, ok bool) bool {
		if !supervisorLive(dir) {
			return false
		}
		if ok && rec.Active != nil {
			return false
		}
		pid, created := readSupervisorFileIdentity(dir)
		if pid <= 0 {
			return false
		}
		now := recoveryNow()
		rec.Kind, rec.Name = kind, name
		if rec.FirstSeenAt.IsZero() {
			rec.FirstSeenAt = now
		}
		rec.Active = &RecoveryLease{
			BootID:         hostBootID(),
			PID:            pid,
			Created:        created,
			AttemptStart:   start.UTC(),
			SpanID:         spanID,
			Phase:          phase,
			Round:          round,
			UpdatedAt:      now,
			EnrolledLegacy: true,
		}
		rec.LastEnded = nil
		rec.PendingKey = ""
		rec.NextAttemptAt = time.Time{}
		if !rec.Disabled && (rec.Status == "" || rec.Status == "deferred" || rec.Status == "held" || rec.Status == "enabled") {
			if rec.Attempts > 0 {
				rec.Status = "recovered"
			} else {
				rec.Status = "active"
			}
		}
		rec.UpdatedAt = now
		enrolled = true
		return true
	})
	return enrolled
}

func recordRecoveryActive(dir, kind, name string, start time.Time, spanID, phase string, round int) {
	_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, _ bool) bool {
		now := recoveryNow()
		rec.Kind, rec.Name = kind, name
		if rec.FirstSeenAt.IsZero() {
			rec.FirstSeenAt = now
		}
		pid, created := readCurrentSupervisorIdentity(dir)
		boot := hostBootID()
		if rec.Active != nil && rec.Active.Interrupted && rec.Active.PID > 0 && rec.Active.PID == pid &&
			rec.Active.BootID == boot && (rec.Active.Created == "" || created == "" || rec.Active.Created == created) {
			if phase != "" {
				rec.Active.Phase = phase
			}
			if round > 0 {
				rec.Active.Round = round
			}
			rec.Active.UpdatedAt = now
			rec.UpdatedAt = now
			return true
		}
		rec.Active = &RecoveryLease{
			BootID:       boot,
			PID:          pid,
			Created:      created,
			AttemptStart: start.UTC(),
			SpanID:       spanID,
			Phase:        phase,
			Round:        round,
			UpdatedAt:    now,
		}
		rec.LastEnded = nil
		rec.PendingKey = ""
		rec.NextAttemptAt = time.Time{}
		if !rec.Disabled && (rec.Status == "" || rec.Status == "deferred" || rec.Status == "held" || rec.Status == "enabled") {
			if rec.Attempts > 0 {
				rec.Status = "recovered"
			} else {
				rec.Status = "active"
			}
		}
		rec.UpdatedAt = now
		return true
	})
}

func markRecoveryInterrupted(dir, kind, name string, start time.Time, spanID, sig, phase string, round int) {
	_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, _ bool) bool {
		now := recoveryNow()
		rec.Kind, rec.Name = kind, name
		if rec.FirstSeenAt.IsZero() {
			rec.FirstSeenAt = now
		}
		boot := hostBootID()
		pid, created := readCurrentSupervisorIdentity(dir)
		if rec.Active == nil {
			rec.Active = &RecoveryLease{
				BootID:       boot,
				PID:          pid,
				Created:      created,
				AttemptStart: start.UTC(),
				SpanID:       spanID,
			}
		}
		if rec.Active.PID == 0 && pid > 0 {
			rec.Active.PID = pid
			rec.Active.Created = created
		}
		if rec.Active.Created == "" && created != "" && rec.Active.PID == pid {
			rec.Active.Created = created
		}
		if rec.Active.BootID == "" {
			rec.Active.BootID = boot
		}
		if !start.IsZero() && rec.Active.AttemptStart.IsZero() {
			rec.Active.AttemptStart = start.UTC()
		}
		if spanID != "" && rec.Active.SpanID == "" {
			rec.Active.SpanID = spanID
		}
		if phase != "" {
			rec.Active.Phase = phase
		}
		if round > 0 {
			rec.Active.Round = round
		}
		rec.Active.Interrupted = true
		rec.Active.Signal = sig
		rec.Active.UpdatedAt = now
		rec.UpdatedAt = now
		appendRecoveryEvent(rec, now, "interrupted", "", rec.Attempts, boot, "supervisor interrupted by signal "+sig)
		return true
	})
}

func markRecoveryChildSignaled(dir, kind, name string, start time.Time, spanID, sig, phase string, round int) {
	_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, ok bool) bool {
		now := recoveryNow()
		if !ok {
			rec.Kind, rec.Name = kind, name
			rec.FirstSeenAt = now
		} else {
			rec.Kind, rec.Name = kind, name
		}
		boot := hostBootID()
		pid, created := readCurrentSupervisorIdentity(dir)
		if rec.Active == nil {
			rec.Active = &RecoveryLease{
				BootID:       boot,
				PID:          pid,
				Created:      created,
				AttemptStart: start.UTC(),
				SpanID:       spanID,
			}
		}
		if rec.Active.PID == 0 && pid > 0 {
			rec.Active.PID = pid
			rec.Active.Created = created
		}
		if rec.Active.Created == "" && created != "" && rec.Active.PID == pid {
			rec.Active.Created = created
		}
		if rec.Active.BootID == "" {
			rec.Active.BootID = boot
		}
		if !start.IsZero() && rec.Active.AttemptStart.IsZero() {
			rec.Active.AttemptStart = start.UTC()
		}
		if spanID != "" && rec.Active.SpanID == "" {
			rec.Active.SpanID = spanID
		}
		if phase != "" {
			rec.Active.Phase = phase
		}
		if round > 0 {
			rec.Active.Round = round
		}
		rec.Active.ChildSignaled = true
		rec.Active.Signal = sig
		rec.Active.AcceptedBootID = ""
		rec.Active.AcceptedAt = time.Time{}
		rec.Active.UpdatedAt = now
		rec.UpdatedAt = now
		return true
	})
}

func clearRecoveryChildSignaled(dir string) {
	_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, ok bool) bool {
		if !ok || rec.Active == nil || !rec.Active.ChildSignaled {
			return false
		}
		now := recoveryNow()
		rec.Active.ChildSignaled = false
		if !rec.Active.Interrupted {
			rec.Active.Signal = ""
		}
		rec.Active.AcceptedBootID = ""
		rec.Active.AcceptedAt = time.Time{}
		rec.Active.UpdatedAt = now
		rec.UpdatedAt = now
		return true
	})
}

func clearRecoveryInterrupted(dir string) {
	_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, ok bool) bool {
		if !ok || rec.Active == nil || (!rec.Active.Interrupted && !rec.Active.ChildSignaled) {
			return false
		}
		now := recoveryNow()
		rec.Active.Interrupted = false
		rec.Active.ChildSignaled = false
		rec.Active.Signal = ""
		rec.Active.AcceptedBootID = ""
		rec.Active.AcceptedAt = time.Time{}
		rec.Active.UpdatedAt = now
		rec.UpdatedAt = now
		return true
	})
}

// isOperatorInterruptSignal identifies user/console interrupt intent (SIGINT /
// os.Interrupt), which must remain terminal rather than treated as OS shutdown.
func isOperatorInterruptSignal(sig os.Signal) bool {
	return sig != nil && (sig == os.Interrupt || sig.String() == "interrupt")
}

// isShutdownSignalName recognizes OS/session shutdown termination signals while
// excluding operator SIGINT ("interrupt") and SIGKILL ("killed").
func isShutdownSignalName(sig string) bool {
	switch sig {
	case "terminated", "hangup", "windows-shutdown":
		return true
	default:
		return false
	}
}

func leaseMatchesOrchestratorAttempt(lease *RecoveryLease, st OrchestratorState) bool {
	if !validRecoveryLeaseStruct(lease) || lease.AttemptStart.IsZero() || st.Start.IsZero() {
		return false
	}
	if !lease.AttemptStart.Equal(st.Start.UTC()) {
		return false
	}
	if lease.Round != st.Rounds {
		return false
	}
	return true
}

func activeLeaseMatchesOrchestrator(lease *RecoveryLease, st OrchestratorState) bool {
	if !validRecoveryLeaseStruct(lease) || lease.AttemptStart.IsZero() || st.Start.IsZero() {
		return false
	}
	if !lease.AttemptStart.Equal(st.Start.UTC()) {
		return false
	}
	if !lease.EnrolledLegacy && (st.Rounds > lease.Round || lease.Round > st.Rounds+1) {
		return false
	}
	if lease.EnrolledLegacy && st.Rounds < lease.Round {
		return false
	}
	if lease.Interrupted && st.Rounds > lease.Round {
		return false
	}
	return true
}

func workerFinalAttemptSucceeded(r Result, hasResult bool) bool {
	if !hasResult {
		return false
	}
	if !r.End.IsZero() && r.ExitCode == 0 {
		return true
	}
	if !r.End.IsZero() && len(r.Attempts) > 0 && r.Attempts[len(r.Attempts)-1].Status == "succeeded" {
		return true
	}
	return false
}

// workerResultMatchesMeta verifies that an on-disk result.json belongs to the
// current run metadata in meta.json (or a subsequent round of the same
// repeating run), rejecting stale results from an earlier attempt or
// conflicting attempt/trace/branch identity.
func workerResultMatchesMeta(m Meta, r Result) bool {
	if m.Start.IsZero() || r.Start.IsZero() {
		return false
	}
	if r.Start.UTC().Before(m.Start.UTC()) {
		return false
	}
	if !r.End.IsZero() && r.End.UTC().Before(r.Start.UTC()) {
		return false
	}
	if m.SpanID != "" && r.SpanID != "" && m.SpanID != r.SpanID {
		return false
	}
	if m.TraceID != "" && r.TraceID != "" && m.TraceID != r.TraceID {
		return false
	}
	if m.Branch != "" && r.Branch != "" && m.Branch != r.Branch {
		return false
	}
	return true
}

func workerAttemptIdentity(m Meta, r Result, hasResult bool) (time.Time, string) {
	start := m.Start
	if hasResult && !r.Start.IsZero() {
		start = r.Start
	}
	span := m.SpanID
	if hasResult && r.SpanID != "" {
		span = r.SpanID
	}
	return start, span
}

func preUpgradeSupervisorKey(kind string, start time.Time, span string, round int, supState processRecordState, pid int, created string) string {
	if supState != processRecordDead || pid <= 0 || start.IsZero() {
		return ""
	}
	if kind == "orch" {
		return fmt.Sprintf("orch-sup:%s:%d:%s:%d", start.UTC().Format(time.RFC3339Nano), pid, created, round)
	}
	return fmt.Sprintf("run-sup:%s:%s:%d:%s", start.UTC().Format(time.RFC3339Nano), span, pid, created)
}

// validPreUpgradeSupervisor accepts a structurally valid dead supervisor.json
// as pre-upgrade interruption evidence only when recovery.json has never
// recorded a post-upgrade active/ended lease, completed recovery, or settled
// disposition. Genuine pre-upgrade runs have no recovery.json yet, or only
// pre-upgrade hold/deferral/operator-enable state (plus failed-launch backoff
// pinned to the exact same attempt and supervisor identity).
func validPreUpgradeSupervisor(supState processRecordState, supKey string, rec RecoveryRecord, hasRec bool) bool {
	if supState != processRecordDead || supKey == "" {
		return false
	}
	if !hasRec {
		return true
	}
	if rec.Active != nil || rec.LastEnded != nil || rec.LastInterruptionKey != "" {
		return false
	}
	for _, ev := range rec.Events {
		switch ev.Action {
		case "interrupted", "recovered", "skipped", "exhausted", "delegated":
			return false
		}
	}
	if rec.Attempts == 0 {
		return rec.Status == "" || rec.Status == "held" || rec.Status == "deferred" || rec.Status == "enabled"
	}
	return rec.PendingKey != "" && rec.PendingKey == supKey && (rec.Status == "deferred" || rec.Status == "failed")
}

func activeLeaseMatchesWorker(dir string, lease *RecoveryLease, m Meta, r Result, hasResult bool) bool {
	if !validRecoveryLeaseStruct(lease) || lease.AttemptStart.IsZero() || m.Start.IsZero() {
		return false
	}
	if hasResult && !workerResultMatchesMeta(m, r) {
		return false
	}
	if m.Start.UTC().After(lease.AttemptStart) {
		return false
	}
	if m.Recovered > 0 && m.SpanID != "" && lease.SpanID == "" {
		return false
	}
	if m.Every == "" && hasResult && !r.End.IsZero() {
		if r.Start.IsZero() || !lease.AttemptStart.Equal(r.Start.UTC()) {
			return false
		}
		if lease.SpanID != "" {
			if m.SpanID != "" && lease.SpanID != m.SpanID {
				return false
			}
			if r.SpanID != "" && lease.SpanID != r.SpanID {
				return false
			}
		}
		return true
	}
	matchedStart := lease.AttemptStart.Equal(m.Start.UTC())
	if !matchedStart && hasResult && !r.Start.IsZero() && lease.AttemptStart.Equal(r.Start.UTC()) {
		matchedStart = true
	}
	if m.Every != "" {
		sched := loadSchedule(dir)
		if !matchedStart && !sched.Start.IsZero() && lease.AttemptStart.Equal(sched.Start.UTC()) {
			matchedStart = true
		}
		if !lease.EnrolledLegacy && lease.Round > 0 && sched.Rounds > lease.Round+1 {
			return false
		}
		if lease.Interrupted && lease.Round > 0 && sched.Rounds > lease.Round {
			return false
		}
	}
	if !matchedStart && !hasResult && !lease.AttemptStart.Before(m.Start.UTC()) && lease.SpanID != "" && lease.SpanID == m.SpanID {
		matchedStart = true
	}
	if !matchedStart {
		return false
	}
	if lease.SpanID != "" {
		if m.SpanID != "" && lease.SpanID != m.SpanID {
			return false
		}
		if hasResult && r.SpanID != "" && lease.SpanID != r.SpanID {
			return false
		}
	}
	return true
}

func endedLeaseMatchesFinishedWorker(lease *RecoveryLease, m Meta, r Result, hasResult bool) bool {
	if !hasResult || !validRecoveryLeaseStruct(lease) || lease.AttemptStart.IsZero() || m.Start.IsZero() {
		return false
	}
	if !workerResultMatchesMeta(m, r) {
		return false
	}
	if workerFinalAttemptSucceeded(r, true) {
		return false
	}
	if m.Start.UTC().After(lease.AttemptStart) {
		return false
	}
	if m.Recovered > 0 && m.SpanID != "" && lease.SpanID == "" {
		return false
	}
	if !r.Start.IsZero() {
		if !lease.AttemptStart.Equal(r.Start.UTC()) {
			return false
		}
	} else if !lease.AttemptStart.Equal(m.Start.UTC()) {
		return false
	}
	if lease.SpanID != "" {
		if m.SpanID != "" && lease.SpanID != m.SpanID {
			return false
		}
		if r.SpanID != "" && lease.SpanID != r.SpanID {
			return false
		}
	}
	return true
}

// validCrossBootChildSignal accepts a child shutdown-signal exit across a
// kernel boot boundary only when the signal is a true OS shutdown signal,
// matches the current attempt, and either falls within sameBootShutdownWindow
// on initial post-reboot evaluation or was already accepted and pinned to this
// exact post-reboot bootID and attempt. Stale child failures from earlier on a
// prior boot stay permanently terminal across later reboots.
func validCrossBootChildSignal(ended *RecoveryLease, resultEnd time.Time, bootID string, now time.Time, attemptMatches bool) bool {
	if ended == nil || !ended.ChildSignaled || !attemptMatches || ended.AttemptStart.IsZero() {
		return false
	}
	if !isShutdownSignalName(ended.Signal) {
		return false
	}
	if ended.BootID == "" || bootID == "" || ended.BootID == bootID {
		return false
	}
	if ended.AcceptedBootID != "" {
		return ended.AcceptedBootID == bootID
	}
	if ended.UpdatedAt.IsZero() {
		return false
	}
	age := now.Sub(ended.UpdatedAt)
	if age < 0 || age > sameBootShutdownWindow {
		return false
	}
	if !resultEnd.IsZero() {
		endAge := now.Sub(resultEnd)
		if endAge < -time.Minute || endAge > sameBootShutdownWindow {
			return false
		}
	}
	return true
}

// validEnrolledLegacyShutdown recognizes a pre-upgrade worker supervisor that
// was positively enrolled while live on the prior kernel boot and then wrote
// legacy run.go's SIGTERM/SIGHUP result (Stopped=true, Signal=terminated)
// during OS shutdown without an explicit dir/stop file, operator SIGINT, or halt.
func validEnrolledLegacyShutdown(dir string, m Meta, r Result, activeLease *RecoveryLease, hasResult bool, bootID string, now time.Time) bool {
	if activeLease == nil || !activeLease.EnrolledLegacy || !hasResult {
		return false
	}
	if !workerResultMatchesMeta(m, r) {
		return false
	}
	if workerFinalAttemptSucceeded(r, hasResult) {
		return false
	}
	if activeLease.BootID == "" || bootID == "" || activeLease.BootID == bootID {
		return false
	}
	if activeLease.AcceptedBootID != "" && activeLease.AcceptedBootID != bootID {
		return false
	}
	if exists(filepath.Join(dir, "stop")) {
		return false
	}
	if r.Closed() || r.SupersededBy != "" || r.Halted || r.HaltEscalated || workerHalted(dir, r.Start) {
		return false
	}
	if !r.Stopped || !isShutdownSignalName(r.Signal) || r.End.IsZero() || now.Before(r.End) {
		return false
	}
	if activeLease.AttemptStart.IsZero() || r.Start.IsZero() || !activeLease.AttemptStart.Equal(r.Start.UTC()) {
		return false
	}
	if !m.Start.IsZero() && m.Start.UTC().After(activeLease.AttemptStart) {
		return false
	}
	if activeLease.SpanID != "" {
		if m.SpanID != "" && activeLease.SpanID != m.SpanID {
			return false
		}
		if r.SpanID != "" && activeLease.SpanID != r.SpanID {
			return false
		}
	}
	if activeLease.AcceptedBootID == bootID {
		return true
	}
	// If hevd continued sweeping on the prior boot beyond sameBootShutdownWindow
	// after r.End, the legacy supervisor died on a running host rather than
	// during OS shutdown; fail closed.
	var lastRep RecoveryReport
	if readJSON(recoveryStatusPath(), &lastRep) == nil &&
		lastRep.BootID == activeLease.BootID &&
		!lastRep.SweptAt.IsZero() &&
		lastRep.SweptAt.Sub(r.End) > sameBootShutdownWindow {
		return false
	}
	return true
}

func pinAcceptedShutdownEvidence(dir, kind, name, bootID string, maxAttempts int, now time.Time, pinChild, pinLegacy bool) {
	if bootID == "" || (!pinChild && !pinLegacy) {
		return
	}
	_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, ok bool) bool {
		if !ok {
			return false
		}
		changed := false
		if pinChild && cur.LastEnded != nil && cur.LastEnded.ChildSignaled &&
			isShutdownSignalName(cur.LastEnded.Signal) &&
			cur.LastEnded.BootID != "" && cur.LastEnded.BootID != bootID &&
			(cur.LastEnded.AcceptedBootID == "" || cur.LastEnded.AcceptedBootID == bootID) {
			if cur.LastEnded.AcceptedBootID != bootID {
				cur.LastEnded.AcceptedBootID = bootID
				if cur.LastEnded.AcceptedAt.IsZero() {
					cur.LastEnded.AcceptedAt = now
				}
				changed = true
			}
		}
		if pinLegacy && cur.Active != nil && cur.Active.EnrolledLegacy &&
			cur.Active.BootID != "" && cur.Active.BootID != bootID &&
			(cur.Active.AcceptedBootID == "" || cur.Active.AcceptedBootID == bootID) {
			if cur.Active.AcceptedBootID != bootID {
				cur.Active.AcceptedBootID = bootID
				if cur.Active.AcceptedAt.IsZero() {
					cur.Active.AcceptedAt = now
				}
				changed = true
			}
		}
		if changed {
			cur.Kind, cur.Name, cur.MaxAttempts = kind, name, maxAttempts
			if cur.FirstSeenAt.IsZero() {
				cur.FirstSeenAt = now
			}
			cur.UpdatedAt = now
		}
		return changed
	})
}

// clearRecoveryEvidenceForTerminalAction immediately retires any active lease,
// pinned cross-boot shutdown evidence, or pending deferral when an explicit
// terminal action (stop, close, retire) settles an item.
func clearRecoveryEvidenceForTerminalAction(dir, reason string) {
	if !exists(recoveryRecordPath(dir)) {
		return
	}
	_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, ok bool) bool {
		if !ok {
			return false
		}
		if rec.Active == nil && rec.LastEnded == nil && rec.PendingKey == "" && rec.NextAttemptAt.IsZero() &&
			rec.Status != "held" && rec.Status != "deferred" && rec.Status != "active" && rec.Status != "enabled" {
			return false
		}
		rec.Active = nil
		rec.LastEnded = nil
		rec.PendingKey = ""
		rec.NextAttemptAt = time.Time{}
		if !rec.Disabled && rec.Status != "exhausted" {
			rec.Status = "skipped"
			rec.Reason = scrubRecoveryReason(reason, dir)
		}
		rec.UpdatedAt = recoveryNow()
		return true
	})
}

func finishRecoveryActive(dir string) {
	_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, ok bool) bool {
		if !ok || rec.Active == nil || rec.Active.Interrupted {
			return false
		}
		now := recoveryNow()
		if rec.Active.ChildSignaled && isShutdownSignalName(rec.Active.Signal) {
			ended := *rec.Active
			ended.UpdatedAt = now
			ended.AcceptedBootID = ""
			ended.AcceptedAt = time.Time{}
			rec.LastEnded = &ended
		} else {
			rec.LastEnded = nil
		}
		rec.Active = nil
		rec.PendingKey = ""
		rec.NextAttemptAt = time.Time{}
		rec.UpdatedAt = now
		return true
	})
}

// resetRecoveryForOperatorRestart clears transient deferral/exhaustion state on
// an explicit operator rework, retry, amend, or orchestrator apply.
func resetRecoveryForOperatorRestart(dir, kind, name string, resetAttempts bool) {
	if !exists(dir) {
		return
	}
	_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, ok bool) bool {
		if !ok {
			return false
		}
		rec.Kind, rec.Name = kind, name
		rec.PendingKey = ""
		rec.NextAttemptAt = time.Time{}
		rec.Active = nil
		rec.LastEnded = nil
		if resetAttempts {
			rec.Attempts = 0
			rec.LastInterruptionKey = ""
		}
		if !rec.Disabled {
			if rec.Attempts > 0 {
				rec.Status = "recovered"
			} else {
				rec.Status = "active"
			}
			rec.Reason = ""
		}
		rec.UpdatedAt = recoveryNow()
		return true
	})
}

type recoveryCommitSnapshot struct {
	existed          bool
	prev             RecoveryRecord
	disabled         bool
	disabledReason   string
	alreadyRecovered bool
	exhausted        bool
	attempt          int
}

func commitRecoveryAttemptBeforeLaunch(dir, kind, name, interruptionKey, bootID, phase, spanID, reason string, attemptStart time.Time, round, maxAttempts int, now time.Time) (recoveryCommitSnapshot, error) {
	var snap recoveryCommitSnapshot
	_, err := updateRecoveryRecord(dir, func(rec *RecoveryRecord, ok bool) bool {
		snap.existed = ok
		snap.prev = cloneRecoveryRecord(*rec)
		if rec.Disabled {
			snap.disabled = true
			snap.disabledReason = rec.DisabledReason
			return false
		}
		if interruptionKey != "" && interruptionKey == rec.LastInterruptionKey {
			snap.alreadyRecovered = true
			return false
		}
		if rec.Attempts >= maxAttempts {
			snap.exhausted = true
			snap.attempt = rec.Attempts
			return false
		}
		rec.Kind, rec.Name, rec.MaxAttempts = kind, name, maxAttempts
		if rec.FirstSeenAt.IsZero() {
			rec.FirstSeenAt = now
		}
		rec.Attempts++
		snap.attempt = rec.Attempts
		rec.LastInterruptionKey = interruptionKey
		rec.PendingKey = ""
		rec.NextAttemptAt = time.Time{}
		rec.LastRecoveredAt = now
		rec.LastEnded = nil
		// PID 0 marks a committed recovery transition whose launched supervisor
		// has not yet published its own active lease via recordRecoveryActive.
		rec.Active = &RecoveryLease{
			BootID:       bootID,
			PID:          0,
			Created:      "",
			AttemptStart: attemptStart.UTC(),
			SpanID:       spanID,
			Phase:        phase,
			Round:        round,
			UpdatedAt:    now,
		}
		rec.Status, rec.Reason, rec.UpdatedAt = "recovered", reason, now
		appendRecoveryEvent(rec, now, "recovered", interruptionKey, rec.Attempts, bootID, reason)
		return true
	})
	return snap, err
}

func finalizeRecoveryAttemptAfterLaunch(dir string) {
	_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, ok bool) bool {
		if !ok || rec.Active == nil {
			return false
		}
		if rec.Active.PID != 0 || rec.Active.Interrupted || rec.Active.ChildSignaled {
			return false
		}
		pid, created := readSupervisorFileIdentity(dir)
		if pid <= 0 {
			return false
		}
		rec.Active.PID = pid
		rec.Active.Created = created
		return true
	})
}

func rollbackRecoveryAttemptOnLaunchFailure(dir, kind, name, interruptionKey, bootID, failReason string, maxAttempts int, baseBackoff, maxBackoff time.Duration, now time.Time, snap recoveryCommitSnapshot, clearEvidence bool) {
	_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
		disabled, disabledReason := cur.Disabled, cur.DisabledReason
		cur.Kind, cur.Name, cur.MaxAttempts = kind, name, maxAttempts
		if cur.FirstSeenAt.IsZero() {
			if !snap.prev.FirstSeenAt.IsZero() {
				cur.FirstSeenAt = snap.prev.FirstSeenAt
			} else {
				cur.FirstSeenAt = now
			}
		}
		attempt := snap.attempt
		if attempt <= snap.prev.Attempts {
			attempt = snap.prev.Attempts + 1
		}
		cur.Attempts = attempt
		cur.LastInterruptionKey = snap.prev.LastInterruptionKey
		cur.LastRecoveredAt = snap.prev.LastRecoveredAt
		cur.Events = append([]RecoveryEvent(nil), snap.prev.Events...)
		if clearEvidence {
			cur.Active = nil
			cur.LastEnded = nil
			cur.PendingKey = ""
			cur.NextAttemptAt = time.Time{}
			if !disabled {
				cur.Status, cur.Reason = "failed", failReason
			}
		} else {
			cur.Active = cloneRecoveryLease(snap.prev.Active)
			cur.LastEnded = cloneRecoveryLease(snap.prev.LastEnded)
			if cur.Attempts >= maxAttempts {
				cur.PendingKey = interruptionKey
				cur.NextAttemptAt = time.Time{}
				if !disabled {
					cur.Status, cur.Reason = "failed", failReason
				}
			} else {
				delay := recoveryBackoffDuration(max(1, cur.Attempts), baseBackoff, maxBackoff)
				cur.PendingKey = interruptionKey
				cur.NextAttemptAt = now.Add(delay)
				if !disabled {
					cur.Status, cur.Reason = "deferred", failReason
				}
			}
		}
		cur.Disabled, cur.DisabledReason = disabled, disabledReason
		cur.UpdatedAt = now
		appendRecoveryEvent(cur, now, "failed", interruptionKey, cur.Attempts, bootID, failReason)
		return true
	})
}

// RecoverySummary formats a concise single-line operator summary, or "" when
// no notable recovery event, deferral, hold, or disablement exists.
func RecoverySummary(rec RecoveryRecord, ok bool) string {
	if !ok {
		return ""
	}
	if rec.Disabled {
		if rec.DisabledReason != "" {
			return "disabled (" + rec.DisabledReason + ")"
		}
		return "disabled"
	}
	switch rec.Status {
	case "", "active", "enabled":
		if rec.Attempts > 0 {
			maxText := ""
			if rec.MaxAttempts > 0 {
				maxText = fmt.Sprintf("/%d", rec.MaxAttempts)
			}
			return fmt.Sprintf("recovered %d%s", rec.Attempts, maxText)
		}
		return ""
	case "recovered":
		maxText := ""
		if rec.MaxAttempts > 0 {
			maxText = fmt.Sprintf("/%d", rec.MaxAttempts)
		}
		out := fmt.Sprintf("recovered %d%s", rec.Attempts, maxText)
		if !rec.LastRecoveredAt.IsZero() {
			out += " (last " + rec.LastRecoveredAt.UTC().Format(time.RFC3339) + ")"
		}
		return out
	case "deferred", "held":
		out := rec.Status
		if rec.Reason != "" {
			out += ": " + rec.Reason
		}
		if !rec.NextAttemptAt.IsZero() {
			out += " (next " + rec.NextAttemptAt.UTC().Format(time.RFC3339) + ")"
		}
		return out
	case "exhausted", "failed", "delegated":
		if rec.Reason != "" {
			return rec.Status + ": " + rec.Reason
		}
		return rec.Status
	case "skipped":
		if rec.Attempts > 0 {
			if rec.Reason != "" {
				return fmt.Sprintf("recovered %d; %s", rec.Attempts, rec.Reason)
			}
			return fmt.Sprintf("recovered %d", rec.Attempts)
		}
		return ""
	}
	return ""
}

func recoveryHoldPath() string   { return filepath.Join(Root(), recoveryHoldFile) }
func recoveryStatusPath() string { return filepath.Join(Root(), recoveryStatusFile) }

// CurrentRecoveryHold returns the active host recovery hold, or nil when none
// is set or an earlier timed hold has expired.
func CurrentRecoveryHold(now time.Time) (*RecoveryHold, error) {
	var h RecoveryHold
	err := readJSON(recoveryHoldPath(), &h)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !h.ExpiresAt.IsZero() && !now.Before(h.ExpiresAt) {
		return nil, nil
	}
	return &h, nil
}

// SetRecoveryHold sets or updates the host-wide recovery hold.
func SetRecoveryHold(duration time.Duration, reason, by string) (RecoveryHold, error) {
	if err := os.MkdirAll(Root(), 0700); err != nil {
		return RecoveryHold{}, err
	}
	unlock, err := lockRoot()
	if err != nil {
		return RecoveryHold{}, err
	}
	defer unlock()
	now := recoveryNow()
	h := RecoveryHold{
		HeldAt: now,
		Reason: scrubRecoveryReason(reason),
		By:     scrubRecoveryReason(by),
	}
	if duration > 0 {
		h.ExpiresAt = now.Add(duration)
	}
	if h.Reason == "" {
		h.Reason = "operator hold"
	}
	if err := WriteJSON(recoveryHoldPath(), h); err != nil {
		return RecoveryHold{}, err
	}
	return h, nil
}

// ReleaseRecoveryHold clears any host-wide recovery hold.
func ReleaseRecoveryHold() error {
	if !exists(Root()) {
		return nil
	}
	unlock, err := lockRoot()
	if err != nil {
		return err
	}
	defer unlock()
	err = os.Remove(recoveryHoldPath())
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// ControlItemRecovery disables or re-enables automatic recovery for a single
// worker (NAME) or orchestrator (o-NAME).
func ControlItemRecovery(target string, disable, reset bool, reason string) (RecoveryRecord, error) {
	unlock, err := lockRoot()
	if err != nil {
		return RecoveryRecord{}, err
	}
	defer unlock()
	kind := "run"
	name := strings.TrimSpace(target)
	var dir string
	if strings.HasPrefix(name, "o-") {
		kind = "orch"
		name = strings.TrimPrefix(name, "o-")
		if !ValidName(name) {
			return RecoveryRecord{}, fmt.Errorf("invalid orchestrator name")
		}
		if _, err := LoadOrchestrator(name); err != nil {
			return RecoveryRecord{}, fmt.Errorf("orchestrator not found: %s", name)
		}
		dir = OrchestratorDir(name)
	} else {
		if !ValidName(name) {
			return RecoveryRecord{}, fmt.Errorf("invalid run name")
		}
		dir = filepath.Join(Root(), name)
		var m Meta
		if err := readJSON(filepath.Join(dir, "meta.json"), &m); err != nil {
			if _, oerr := LoadOrchestrator(name); oerr == nil {
				kind = "orch"
				dir = OrchestratorDir(name)
			} else {
				return RecoveryRecord{}, fmt.Errorf("order not found: %s", name)
			}
		}
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return RecoveryRecord{}, err
	}
	now := recoveryNow()
	boot := hostBootID()
	return updateRecoveryRecord(dir, func(rec *RecoveryRecord, _ bool) bool {
		rec.Kind, rec.Name = kind, name
		if rec.FirstSeenAt.IsZero() {
			rec.FirstSeenAt = now
		}
		if disable {
			rec.Disabled = true
			rec.DisabledReason = scrubRecoveryReason(reason, dir)
			if rec.DisabledReason == "" {
				rec.DisabledReason = "disabled by operator"
			}
			rec.Status = "disabled"
			rec.Reason = rec.DisabledReason
			rec.NextAttemptAt = time.Time{}
			appendRecoveryEvent(rec, now, "disabled", "", rec.Attempts, boot, rec.DisabledReason)
		} else {
			rec.Disabled = false
			rec.DisabledReason = ""
			rec.NextAttemptAt = time.Time{}
			if reset {
				rec.Attempts = 0
				rec.LastInterruptionKey = ""
				rec.PendingKey = ""
			}
			if rec.Attempts > 0 {
				rec.Status = "recovered"
				rec.Reason = "recovery re-enabled by operator"
			} else if rec.Active != nil {
				rec.Status = "active"
				rec.Reason = ""
			} else {
				rec.Status = "enabled"
				rec.Reason = ""
			}
			appendRecoveryEvent(rec, now, "enabled", "", rec.Attempts, boot, "recovery enabled by operator")
		}
		rec.UpdatedAt = now
		return true
	})
}

// RecoveryStatus returns the most recent persisted sweep summary plus current
// policy and hold state.
func RecoveryStatus(now time.Time) (RecoveryReport, error) {
	var rep RecoveryReport
	_ = readJSON(recoveryStatusPath(), &rep)
	policy, err := recoveryPolicy()
	if err != nil {
		return rep, err
	}
	hold, err := CurrentRecoveryHold(now)
	if err != nil {
		return rep, err
	}
	rep.BootID = hostBootID()
	rep.Enabled = policy.Recovery.EnabledOrDefault()
	rep.MaxAttempts = policy.Recovery.MaxAttemptsOrDefault()
	rep.Backoff = policy.Recovery.BackoffOrDefault().String()
	rep.MaxBackoff = policy.Recovery.MaxBackoffOrDefault().String()
	rep.Hold = hold
	return rep, nil
}

func recoveryPolicy() (Config, error) {
	policy, err := targetPolicy()
	if err != nil {
		return Config{}, fmt.Errorf("target recovery config: %w", err)
	}
	return policy, nil
}

func recoveryBackoffDuration(attemptsSoFar int, base, maxDelay time.Duration) time.Duration {
	if attemptsSoFar <= 0 {
		return 0
	}
	d := base
	for i := 1; i < attemptsSoFar; i++ {
		if d >= maxDelay/2 {
			return maxDelay
		}
		d *= 2
	}
	if d > maxDelay {
		return maxDelay
	}
	return d
}

// recoveryPending reports whether SweepDiedRuns should hold off sending a
// terminal died notification because automatic recovery still owns the run.
func recoveryPending(dir string, r Result) bool {
	var m Meta
	if readJSONObjectStrict(filepath.Join(dir, "meta.json"), &m) != nil || m.Imported || m.Forward != nil || m.Start.IsZero() {
		return false
	}
	if !workerResultMatchesMeta(m, r) {
		return false
	}
	if m.Every == "" && (workerFinalAttemptSucceeded(r, true) || r.Outcome == OutcomeDone || r.Outcome == OutcomeBlocked || r.Outcome == OutcomeNeedsDecision) {
		return false
	}
	if r.Closed() || r.SupersededBy != "" || r.Halted || r.HaltEscalated || (m.Every == "" && r.Timeout) {
		return false
	}
	if m.Swarm != "" {
		// SwarmTick owns unit retries unless the swarm itself was brought down.
		if _, st, err := loadSwarm(m.Swarm); err == nil && !st.Down && !exists(filepath.Join(OrchestratorDir(m.Swarm), "stop")) {
			return true
		}
		return false
	}
	policy, err := recoveryPolicy()
	if err != nil || !policy.Recovery.EnabledOrDefault() || policy.Recovery.MaxAttemptsOrDefault() <= 0 {
		return false
	}
	rec, ok, recErr := loadRecoveryRecordState(dir, "run", filepath.Base(dir))
	if recErr != nil || !ok {
		return false
	}
	if rec.Disabled {
		return false
	}
	switch rec.Status {
	case "exhausted", "skipped", "failed", "disabled":
		return false
	case "deferred", "held":
		if activeLeaseMatchesWorker(dir, rec.Active, m, r, true) || endedLeaseMatchesFinishedWorker(rec.LastEnded, m, r, true) || r.Interrupted {
			return true
		}
		supState, supPID, supCreated := inspectProcessRecord(filepath.Join(dir, "supervisor.json"))
		attStart, attSpan := workerAttemptIdentity(m, r, true)
		supKey := preUpgradeSupervisorKey("run", attStart, attSpan, 0, supState, supPID, supCreated)
		return validPreUpgradeSupervisor(supState, supKey, rec, true) && (r.Start.IsZero() || !r.DiedNoticeStart.Equal(r.Start))
	}
	if activeLeaseMatchesWorker(dir, rec.Active, m, r, true) && rec.Attempts < policy.Recovery.MaxAttemptsOrDefault() {
		return true
	}
	return false
}

// SweepRecovery reconciles interrupted workers and orchestrators on this host.
func SweepRecovery(ctx context.Context) (RecoveryReport, error) {
	return reconcileRecovery(ctx, false)
}

// SweepRecoveryBackstop runs host-local recovery reconciliation either through
// an explicit HEV_DISPATCH_RECEIVER wrapper when configured or in-process.
func SweepRecoveryBackstop(ctx context.Context) (RecoveryReport, error) {
	if receiver := strings.TrimSpace(os.Getenv("HEV_DISPATCH_RECEIVER")); receiver != "" {
		rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		cmd := helperCommand(rctx, receiver, "dispatch", "recover", "--json")
		out, err := cmd.CombinedOutput()
		var rep RecoveryReport
		_ = json.Unmarshal(out, &rep)
		if err != nil {
			return rep, fmt.Errorf("receiver recovery sweep: %w: %s", err, scrubRecoveryReason(string(out)))
		}
		return rep, nil
	}
	return SweepRecovery(ctx)
}

// PreviewRecovery evaluates host-local recovery without mutating processes or
// launching work.
func PreviewRecovery(ctx context.Context) (RecoveryReport, error) {
	return reconcileRecovery(ctx, true)
}

func lockRecoverySweep(ctx context.Context) (func(), error) {
	lockFile := filepath.Join(Root(), ".recovery-sweep.lock")
	for ctx.Err() == nil {
		unlock, err := platformops.LockPath(lockFile, true)
		if err == nil {
			return unlock, nil
		}
		if !platformops.IsLockBusy(err) && !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("lock dispatch for recovery sweep: %w", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(25 * time.Millisecond):
		}
	}
	return nil, ctx.Err()
}

func reconcileRecovery(ctx context.Context, dryRun bool) (RecoveryReport, error) {
	now := recoveryNow()
	bootID := hostBootID()
	policy, err := recoveryPolicy()
	if err != nil {
		return RecoveryReport{}, err
	}
	maxAttempts := policy.Recovery.MaxAttemptsOrDefault()
	baseBackoff := policy.Recovery.BackoffOrDefault()
	maxBackoff := policy.Recovery.MaxBackoffOrDefault()
	enabled := policy.Recovery.EnabledOrDefault()

	rep := RecoveryReport{
		SweptAt:     now,
		BootID:      bootID,
		DryRun:      dryRun,
		Enabled:     enabled,
		MaxAttempts: maxAttempts,
		Backoff:     baseBackoff.String(),
		MaxBackoff:  maxBackoff.String(),
	}
	if _, err := os.Stat(Root()); os.IsNotExist(err) {
		if _, oerr := os.Stat(OrchestratorConfigDir()); os.IsNotExist(oerr) {
			return rep, nil
		}
	}
	if err := os.MkdirAll(Root(), 0700); err != nil {
		return rep, err
	}
	if !dryRun {
		unlockSweep, err := lockRecoverySweep(ctx)
		if err != nil {
			return rep, err
		}
		defer unlockSweep()
	}
	hold, err := CurrentRecoveryHold(now)
	if err != nil {
		return rep, err
	}
	rep.Hold = hold

	recordItem := func(item RecoveryItem) {
		switch item.Action {
		case "enrolled":
			rep.Enrolled++
		case "recovered":
			rep.Recovered++
		case "deferred", "held":
			rep.Deferred++
		case "exhausted":
			rep.Exhausted++
		case "delegated":
			rep.Delegated++
		case "skipped", "disabled":
			rep.Skipped++
		case "failed":
			rep.Failed++
		case "active", "":
			return
		}
		if item.Action == "skipped" && !dryRun {
			return
		}
		if len(rep.Items) < maxRecoveryReportItems {
			rep.Items = append(rep.Items, item)
		}
	}

	// 1. Reconcile orchestrators first (including swarm/climb/follow supervisors)
	// so managing orchestrators and swarm ticks are back up alongside workers.
	orchNames, err := discoverLocalOrchestrators()
	if err != nil {
		return rep, err
	}
	var sweepErr error
	for _, name := range orchNames {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		item, err := reconcileOrchestrator(ctx, name, policy, hold, bootID, now, dryRun)
		if err != nil && sweepErr == nil {
			sweepErr = err
		}
		recordItem(item)
	}

	// 2. Reconcile local workers in deterministic name order.
	runNames, err := discoverLocalRuns()
	if err != nil {
		return rep, errors.Join(sweepErr, err)
	}
	for _, name := range runNames {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		item, err := reconcileWorker(ctx, name, policy, hold, bootID, now, dryRun)
		if err != nil && sweepErr == nil {
			sweepErr = err
		}
		recordItem(item)
	}

	if !dryRun {
		_ = WriteJSON(recoveryStatusPath(), rep)
	}
	return rep, errors.Join(sweepErr, ctx.Err())
}

func discoverLocalOrchestrators() ([]string, error) {
	seen := map[string]bool{}
	if entries, err := os.ReadDir(OrchestratorConfigDir()); err == nil {
		for _, f := range entries {
			if strings.HasSuffix(f.Name(), ".md") {
				n := strings.TrimSuffix(f.Name(), ".md")
				if ValidName(n) {
					seen[n] = true
				}
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if dirs, err := os.ReadDir(Root()); err == nil {
		for _, d := range dirs {
			if d.IsDir() && orchestratorStateDir(d.Name()) {
				n := strings.TrimPrefix(d.Name(), "orch-")
				if ValidName(n) {
					seen[n] = true
				}
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	names := make([]string, 0, len(seen))
	for n := range seen {
		names = append(names, n)
	}
	sort.Strings(names)
	return names, nil
}

func discoverLocalRuns() ([]string, error) {
	dirs, err := os.ReadDir(Root())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, d := range dirs {
		if !d.IsDir() || !ValidName(d.Name()) || orchestratorStateDir(d.Name()) {
			continue
		}
		if exists(filepath.Join(Root(), d.Name(), "meta.json")) {
			names = append(names, d.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// reapOrphanedHarness terminates a harness whose supervisor is confirmed dead
// and waits for kernel exit confirmation before allowing any relaunch.
func reapOrphanedHarness(ctx context.Context, dir string) (bool, error) {
	if processRecordBlocksLaunch(filepath.Join(dir, "supervisor.json")) || processRecordBlocksLaunch(filepath.Join(dir, "admission.json")) {
		return false, nil
	}
	hPath := filepath.Join(dir, "harness.json")
	hState, _, _ := inspectProcessRecord(hPath)
	switch hState {
	case processRecordAbsent:
		return true, nil
	case processRecordMalformed:
		return false, fmt.Errorf("malformed harness process record; refusing duplicate launch")
	case processRecordAmbiguous:
		return false, fmt.Errorf("ambiguous harness liveness; refusing duplicate launch")
	case processRecordDead:
		_ = os.Remove(hPath)
		return true, nil
	}
	if err := stopHarness(dir); err != nil {
		return false, err
	}
	deadline := time.Now().Add(orphanHarnessReapWait)
	for {
		curState, _, _ := inspectProcessRecord(hPath)
		if curState == processRecordAbsent || curState == processRecordDead {
			_ = os.Remove(hPath)
			return true, nil
		}
		if curState == processRecordAmbiguous || curState == processRecordMalformed {
			return false, fmt.Errorf("ambiguous harness liveness; refusing duplicate launch")
		}
		if time.Now().After(deadline) {
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func orchestratorRepeatPolicy(dir string, s OrchestratorSpec) (repeat bool, maxLifetime string) {
	repeat = s.Mode == "loop"
	maxLifetime = s.MaxLifetime
	if raw, err := os.ReadFile(filepath.Join(dir, "order.md")); err == nil {
		if legacy, err := Parse(string(raw)); err == nil && legacy.Until == "all followed runs merged or abandoned" {
			repeat = true
			if legacy.MaxLifetime != "" {
				maxLifetime = legacy.MaxLifetime
			}
		}
	}
	return repeat, maxLifetime
}

func orchestratorHalted(dir string, start time.Time) bool {
	store := steer.Store{Dir: filepath.Join(dir, "steer")}
	if _, pending := store.ActiveHalt(); pending {
		return true
	}
	state := store.LoadState()
	return state.Halted && (state.HaltedAt == nil || start.IsZero() || !state.HaltedAt.Before(start))
}

func workerHalted(dir string, start time.Time) bool {
	store := steer.Store{Dir: filepath.Join(dir, "steer")}
	if _, pending := store.ActiveHalt(); pending {
		return true
	}
	state := store.LoadState()
	return state.Halted && (state.HaltedAt == nil || start.IsZero() || !state.HaltedAt.Before(start))
}

func reconcileOrchestrator(ctx context.Context, name string, policy Config, hold *RecoveryHold, bootID string, now time.Time, dryRun bool) (RecoveryItem, error) {
	dir := OrchestratorDir(name)
	maxAttempts := policy.Recovery.MaxAttemptsOrDefault()
	item := RecoveryItem{Kind: "orch", Name: "o-" + name, MaxAttempts: maxAttempts}

	spec, err := LoadOrchestrator(name)
	if err != nil {
		item.Action, item.Reason = "skipped", "unreadable orchestrator spec"
		return item, nil
	}
	var strictSt OrchestratorState
	if err := readJSONObjectStrict(filepath.Join(dir, "state.json"), &strictSt); err != nil {
		item.Action, item.Reason = "skipped", "unreadable orchestrator state"
		return item, nil
	}
	st, err := orchestratorState(name)
	if err != nil || st.State == "broken" || st.Start.IsZero() || (st.Name != "" && st.Name != name) {
		item.Action, item.Reason = "skipped", "unreadable orchestrator state"
		return item, nil
	}
	if exists(filepath.Join(dir, "scope-owner.json")) {
		item.Action, item.Reason = "skipped", "scope-only registration"
		return item, nil
	}

	rec, hasRec, recErr := loadRecoveryRecordStateLocked(dir, "orch", name)
	if recErr != nil {
		item.Action, item.Reason = "skipped", "malformed recovery record"
		return item, nil
	}
	rec.Kind, rec.Name, rec.MaxAttempts = "orch", name, maxAttempts

	supPath := filepath.Join(dir, "supervisor.json")
	supState, supPID, supCreated := inspectProcessRecord(supPath)
	if supState == processRecordLiveNow {
		if !hasRec || rec.Active == nil {
			phase := st.State
			if phase == "" {
				phase = "waiting"
			}
			if dryRun || enrollLiveSupervisorRecovery(dir, "orch", name, st.Start, "", phase, st.Rounds) {
				item.Action, item.Reason = "enrolled", "enrolled active orchestrator"
				return item, nil
			}
		}
		if supervisorLive(dir) {
			item.Action = "active"
			return item, nil
		}
		rec, hasRec, recErr = loadRecoveryRecordStateLocked(dir, "orch", name)
		if recErr != nil {
			item.Action, item.Reason = "skipped", "malformed recovery record"
			return item, nil
		}
		rec.Kind, rec.Name, rec.MaxAttempts = "orch", name, maxAttempts
		supState, supPID, supCreated = inspectProcessRecord(supPath)
	}
	if supState == processRecordMalformed {
		item.Action, item.Reason = "skipped", "malformed supervisor process record; refusing duplicate launch"
		return item, nil
	}
	if supState == processRecordAmbiguous || processRecordMayBeLive(supPath) {
		item.Action, item.Reason = "skipped", "ambiguous supervisor liveness; refusing duplicate launch"
		return item, nil
	}
	if exists(filepath.Join(dir, supervisorLaunchFile)) && !st.Start.IsZero() && now.Sub(st.Start) < launchGrace {
		item.Action, item.Reason = "deferred", "scheduled launch in progress"
		return item, nil
	}
	hPath := filepath.Join(dir, "harness.json")
	hState, _, _ := inspectProcessRecord(hPath)
	if hState == processRecordMalformed {
		item.Action, item.Reason = "skipped", "malformed round harness process record; refusing duplicate launch"
		return item, nil
	}
	if hState == processRecordAmbiguous || (!processRecordLive(hPath) && processRecordMayBeLive(hPath)) {
		item.Action, item.Reason = "skipped", "ambiguous round harness liveness; refusing duplicate launch"
		return item, nil
	}

	markSkipped := func(reason string) (RecoveryItem, error) {
		item.Action, item.Reason = "skipped", scrubRecoveryReason(reason, dir)
		if !dryRun && exists(recoveryRecordPath(dir)) {
			_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, ok bool) bool {
				if !ok || processRecordBlocksLaunch(supPath) || cur.Status == "exhausted" {
					return false
				}
				keepSameBootChildSignal := reason == "historical failure" &&
					cur.LastEnded != nil && cur.LastEnded.ChildSignaled &&
					isShutdownSignalName(cur.LastEnded.Signal) &&
					cur.LastEnded.BootID == bootID &&
					!cur.LastEnded.UpdatedAt.IsZero() &&
					now.Sub(cur.LastEnded.UpdatedAt) >= 0 &&
					now.Sub(cur.LastEnded.UpdatedAt) <= sameBootShutdownWindow
				if cur.Active == nil && (cur.LastEnded == nil || keepSameBootChildSignal) && cur.Status != "deferred" && cur.Status != "held" && cur.Status != "enabled" {
					return false
				}
				cur.Active = nil
				if !keepSameBootChildSignal {
					cur.LastEnded = nil
				}
				cur.PendingKey = ""
				cur.NextAttemptAt = time.Time{}
				if !cur.Disabled {
					cur.Status = "skipped"
					cur.Reason = item.Reason
				}
				if !keepSameBootChildSignal {
					appendRecoveryEvent(cur, now, "skipped", "", cur.Attempts, bootID, item.Reason)
				}
				cur.UpdatedAt = now
				return true
			})
		}
		return item, nil
	}

	if exists(filepath.Join(dir, "stop")) {
		return markSkipped("explicit stop file present")
	}
	if exists(filepath.Join(dir, "pause")) || st.State == "paused" {
		return markSkipped("paused")
	}
	if exists(filepath.Join(dir, "handoff.json")) || st.State == "handed-off" {
		return markSkipped("handed-off")
	}
	if st.State == "stopped" {
		return markSkipped("stopped")
	}
	if st.State == "complete" {
		return markSkipped("complete")
	}
	if IsSwarm(name) {
		_, swSt, swErr := loadSwarm(name)
		if swErr != nil {
			return markSkipped("unreadable swarm state")
		}
		if swSt.Down {
			return markSkipped("swarm down")
		}
	}
	if IsClimb(name) {
		_, clSt, clErr := loadClimb(name)
		if clErr != nil {
			return markSkipped("unreadable climb state")
		}
		if clSt.Down || clSt.Stopped {
			return markSkipped("climb ended")
		}
	}
	if orchestratorHalted(dir, st.Start) {
		return markSkipped("halted")
	}
	if (rec.Active != nil && rec.Active.Signal == "interrupt") || (rec.LastEnded != nil && rec.LastEnded.Signal == "interrupt") {
		return markSkipped("operator interrupt")
	}

	repeat, maxLifetime := orchestratorRepeatPolicy(dir, spec)
	if !repeat && st.Rounds > 0 && st.State == "waiting" && st.Deferred == "" {
		return markSkipped("complete")
	}
	if maxLifetime != "" {
		life, lerr := OrchestratorDuration(maxLifetime)
		if lerr != nil || life <= 0 {
			return markSkipped("invalid max_lifetime")
		}
		if !now.Before(st.Start.Add(life)) {
			return markSkipped("max_lifetime expired")
		}
	}
	if date, err := time.Parse("2006-01-02", spec.Until); err == nil && !now.Before(date) {
		return markSkipped("until deadline expired")
	}

	var activeLease *RecoveryLease
	if activeLeaseMatchesOrchestrator(rec.Active, st) {
		activeLease = rec.Active
	}
	activeInterrupted := activeLease != nil && activeLease.Interrupted && (activeLease.Signal == "" || isShutdownSignalName(activeLease.Signal))
	endedAttemptMatches := leaseMatchesOrchestratorAttempt(rec.LastEnded, st) &&
		!(len(st.Attempts) > 0 && st.Attempts[len(st.Attempts)-1].Status == "succeeded")
	crossBootChildSignal := validCrossBootChildSignal(rec.LastEnded, time.Time{}, bootID, now, endedAttemptMatches)
	if !repeat && st.State == "failed" && !crossBootChildSignal && !activeInterrupted {
		return markSkipped("historical failure")
	}

	// Require positive evidence of a previously running supervisor: a matching
	// active recovery lease, a cross-boot shutdown signal on a running round
	// child within the shutdown window, or a structurally valid dead
	// supervisor.json from an untouched pre-upgrade supervisor.
	supKey := preUpgradeSupervisorKey("orch", st.Start, "", st.Rounds, supState, supPID, supCreated)
	preUpgradeSupervisor := validPreUpgradeSupervisor(supState, supKey, rec, hasRec)
	if activeLease == nil && !crossBootChildSignal && !preUpgradeSupervisor {
		return markSkipped("not previously running")
	}

	if w, err := workspace.Named(workspaceOfRun(spec.WorkspaceName)); err != nil || w.RequireHost(hostlabel.Self(os.Hostname)) != nil {
		return markSkipped("workspace host boundary")
	}

	keyRec := rec
	keyRec.Active = activeLease
	if !crossBootChildSignal {
		keyRec.LastEnded = nil
	}
	keySupPath := ""
	if preUpgradeSupervisor {
		keySupPath = supPath
	}
	interruptionKey := orchestratorInterruptionKey(dir, st, keyRec, keySupPath)
	if interruptionKey != "" && interruptionKey == rec.LastInterruptionKey {
		item.Action, item.Reason = "skipped", "interruption already recovered"
		return item, nil
	}
	if !dryRun && crossBootChildSignal && rec.LastEnded != nil && rec.LastEnded.AcceptedBootID != bootID {
		pinAcceptedShutdownEvidence(dir, "orch", name, bootID, maxAttempts, now, true, false)
		rec.LastEnded.AcceptedBootID = bootID
		if rec.LastEnded.AcceptedAt.IsZero() {
			rec.LastEnded.AcceptedAt = now
		}
	}

	if rec.Disabled {
		item.Action, item.Reason = "disabled", rec.DisabledReason
		if item.Reason == "" {
			item.Reason = "disabled by operator"
		}
		return item, nil
	}
	if !policy.Recovery.EnabledOrDefault() {
		item.Action, item.Reason = "disabled", "recovery disabled in dispatch.toml"
		return item, nil
	}
	if hold != nil {
		reason := "host recovery hold: " + hold.Reason
		item.Action, item.Reason = "held", scrubRecoveryReason(reason, dir)
		if !dryRun {
			_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
				cur.Kind, cur.Name, cur.MaxAttempts = "orch", name, maxAttempts
				if cur.FirstSeenAt.IsZero() {
					cur.FirstSeenAt = now
				}
				if !cur.Disabled {
					cur.Status, cur.Reason = "held", item.Reason
				}
				cur.UpdatedAt = now
				return true
			})
		}
		return item, nil
	}

	if rec.Attempts >= maxAttempts {
		reason := fmt.Sprintf("recovery attempts exhausted (%d/%d)", rec.Attempts, maxAttempts)
		item.Action, item.Reason, item.Attempt = "exhausted", reason, rec.Attempts
		if !dryRun {
			_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
				if supervisorLive(dir) {
					return false
				}
				cur.Kind, cur.Name, cur.MaxAttempts = "orch", name, maxAttempts
				if cur.FirstSeenAt.IsZero() {
					cur.FirstSeenAt = now
				}
				if !cur.Disabled {
					cur.Status, cur.Reason = "exhausted", reason
				}
				cur.Active, cur.LastEnded = nil, nil
				cur.PendingKey, cur.NextAttemptAt = "", time.Time{}
				cur.UpdatedAt = now
				appendRecoveryEvent(cur, now, "exhausted", interruptionKey, cur.Attempts, bootID, reason)
				return true
			})
		}
		return item, nil
	}

	// Enforce exponential backoff across repeated interruptions and failed launches.
	if rec.Attempts > 0 || !rec.NextAttemptAt.IsZero() {
		nextAttempt := rec.NextAttemptAt
		if (rec.PendingKey != "" && rec.PendingKey != interruptionKey) || nextAttempt.IsZero() {
			delay := recoveryBackoffDuration(max(1, rec.Attempts), policy.Recovery.BackoffOrDefault(), policy.Recovery.MaxBackoffOrDefault())
			base := now
			if !rec.LastRecoveredAt.IsZero() && rec.LastRecoveredAt.After(base) {
				base = rec.LastRecoveredAt
			}
			nextAttempt = base.Add(delay)
		}
		if now.Before(nextAttempt) {
			reason := "backoff until " + nextAttempt.UTC().Format(time.RFC3339)
			item.Action, item.Reason, item.Attempt, item.NextAttempt = "deferred", reason, rec.Attempts+1, nextAttempt
			if !dryRun {
				_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
					cur.Kind, cur.Name, cur.MaxAttempts = "orch", name, maxAttempts
					if cur.FirstSeenAt.IsZero() {
						cur.FirstSeenAt = now
					}
					cur.PendingKey = interruptionKey
					cur.NextAttemptAt = nextAttempt
					if !cur.Disabled {
						cur.Status, cur.Reason = "deferred", reason
					}
					cur.UpdatedAt = now
					appendRecoveryEvent(cur, now, "deferred", interruptionKey, cur.Attempts+1, bootID, reason)
					return true
				})
			}
			return item, nil
		}
	}

	wasMidRound := st.State == "running" ||
		(activeLease != nil && activeLease.Phase == "running") ||
		(crossBootChildSignal && rec.LastEnded != nil && rec.LastEnded.Phase == "running")

	if dryRun {
		mode := "preserving schedule"
		if wasMidRound {
			mode = "waking interrupted round from checkpoint"
		}
		if processRecordLive(hPath) {
			mode += " after reaping orphaned round harness"
		}
		item.Action, item.Attempt, item.Reason = "recovered", rec.Attempts+1, "would recover orchestrator ("+mode+")"
		return item, nil
	}

	reaped, err := reapOrphanedHarness(ctx, dir)
	if err != nil {
		item.Action, item.Reason = "skipped", scrubRecoveryReason(err.Error(), dir)
		return item, nil
	}
	if !reaped {
		reason := "waiting for orphaned round harness termination"
		item.Action, item.Reason, item.Attempt = "deferred", reason, rec.Attempts+1
		_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
			cur.Kind, cur.Name, cur.MaxAttempts = "orch", name, maxAttempts
			if cur.FirstSeenAt.IsZero() {
				cur.FirstSeenAt = now
			}
			if !cur.Disabled {
				cur.Status, cur.Reason = "deferred", reason
			}
			cur.UpdatedAt = now
			appendRecoveryEvent(cur, now, "deferred", interruptionKey, cur.Attempts+1, bootID, reason)
			return true
		})
		return item, nil
	}

	// Re-check control markers and commit the recovery attempt transition under
	// root -> directory lock before launching the detached supervisor so a fast
	// supervisor calling recordRecoveryActive / finishRecoveryActive /
	// markRecoveryInterrupted never loses Attempts or LastInterruptionKey.
	unlock, err := lockRoot()
	if err != nil {
		return item, err
	}
	if processRecordBlocksLaunch(supPath) || processRecordBlocksLaunch(hPath) {
		unlock()
		item.Action, item.Reason = "skipped", "state changed before launch"
		return item, nil
	}
	if exists(filepath.Join(dir, "stop")) || exists(filepath.Join(dir, "pause")) || exists(filepath.Join(dir, "handoff.json")) {
		unlock()
		return markSkipped("state changed before launch")
	}
	if latestHold, herr := CurrentRecoveryHold(now); herr != nil || latestHold != nil {
		unlock()
		if herr != nil {
			item.Action, item.Reason = "skipped", "malformed recovery hold"
			return item, nil
		}
		item.Action, item.Reason = "held", scrubRecoveryReason("host recovery hold: "+latestHold.Reason, dir)
		return item, nil
	}
	var latestStrictSt OrchestratorState
	latestSt, err := orchestratorState(name)
	if readJSONObjectStrict(filepath.Join(dir, "state.json"), &latestStrictSt) != nil || err != nil || latestSt.Start.IsZero() ||
		latestSt.State == "stopped" || latestSt.State == "complete" || latestSt.State == "handed-off" || latestSt.State == "paused" ||
		(!repeat && latestSt.Rounds > 0 && latestSt.State == "waiting" && latestSt.Deferred == "") ||
		orchestratorHalted(dir, latestSt.Start) {
		unlock()
		return markSkipped("state became terminal before launch")
	}
	if !latestSt.Start.UTC().Equal(st.Start.UTC()) || latestSt.Rounds != st.Rounds {
		unlock()
		item.Action, item.Reason = "skipped", "state changed before launch"
		return item, nil
	}
	latestRec, hasLatestRec, latestRecErr := loadRecoveryRecordStateLocked(dir, "orch", name)
	if latestRecErr != nil {
		unlock()
		item.Action, item.Reason = "skipped", "malformed recovery record"
		return item, nil
	}
	if (latestRec.Active != nil && latestRec.Active.Signal == "interrupt") || (latestRec.LastEnded != nil && latestRec.LastEnded.Signal == "interrupt") {
		unlock()
		return markSkipped("operator interrupt")
	}
	latestSupState, latestSupPID, latestSupCreated := inspectProcessRecord(supPath)
	var launchActive *RecoveryLease
	if activeLeaseMatchesOrchestrator(latestRec.Active, latestSt) {
		launchActive = latestRec.Active
	}
	launchActiveInterrupted := launchActive != nil && launchActive.Interrupted && (launchActive.Signal == "" || isShutdownSignalName(launchActive.Signal))
	launchEndedMatches := leaseMatchesOrchestratorAttempt(latestRec.LastEnded, latestSt) &&
		!(len(latestSt.Attempts) > 0 && latestSt.Attempts[len(latestSt.Attempts)-1].Status == "succeeded")
	launchCrossBootChild := validCrossBootChildSignal(latestRec.LastEnded, time.Time{}, bootID, now, launchEndedMatches)
	if !repeat && latestSt.State == "failed" && !launchCrossBootChild && !launchActiveInterrupted {
		unlock()
		return markSkipped("historical failure")
	}
	launchSupKey := preUpgradeSupervisorKey("orch", latestSt.Start, "", latestSt.Rounds, latestSupState, latestSupPID, latestSupCreated)
	launchPreUpgradeSup := validPreUpgradeSupervisor(latestSupState, launchSupKey, latestRec, hasLatestRec)
	if launchActive == nil && !launchCrossBootChild && !launchPreUpgradeSup {
		unlock()
		return markSkipped("not previously running")
	}
	phase := latestSt.State
	if wasMidRound {
		phase = "running"
	} else if phase == "" {
		phase = "waiting"
	}
	reason := "resumed from checkpoint preserving schedule"
	if wasMidRound {
		reason = "resumed interrupted round from checkpoint"
	}
	snap, commitErr := commitRecoveryAttemptBeforeLaunch(dir, "orch", name, interruptionKey, bootID, phase, "", reason, latestSt.Start.UTC(), latestSt.Rounds, maxAttempts, now)
	if commitErr != nil {
		unlock()
		return item, commitErr
	}
	if snap.disabled {
		unlock()
		item.Action, item.Reason = "disabled", snap.disabledReason
		if item.Reason == "" {
			item.Reason = "disabled by operator"
		}
		return item, nil
	}
	if snap.alreadyRecovered {
		unlock()
		item.Action, item.Reason = "skipped", "interruption already recovered"
		return item, nil
	}
	if snap.exhausted {
		unlock()
		exReason := fmt.Sprintf("recovery attempts exhausted (%d/%d)", snap.attempt, maxAttempts)
		item.Action, item.Reason, item.Attempt = "exhausted", exReason, snap.attempt
		return item, nil
	}
	statePath := filepath.Join(dir, "state.json")
	prevStateBytes, prevStateErr := os.ReadFile(statePath)
	wakePath := filepath.Join(dir, "wake")
	hadWake := exists(wakePath)
	prevSupBytes, prevSupErr := os.ReadFile(supPath)
	_ = os.Remove(supPath)
	mutatedState := false
	if crossBootChildSignal && latestSt.State == "failed" {
		latestSt.State = "running"
		latestSt.Error = ""
		if latestSt.ConsecutiveFailures > 0 {
			latestSt.ConsecutiveFailures--
		}
		_ = WriteJSON(statePath, latestSt)
		mutatedState = true
	}
	if wasMidRound {
		_ = os.WriteFile(wakePath, []byte("recovery"), 0600)
	}
	unlock()

	if err := recoveryOrchestratorLauncher(name); err != nil {
		if mutatedState && prevStateErr == nil {
			_ = os.WriteFile(statePath, prevStateBytes, 0600)
		}
		if wasMidRound && !hadWake {
			_ = os.Remove(wakePath)
		}
		if prevSupErr == nil && !exists(supPath) {
			_ = os.WriteFile(supPath, prevSupBytes, 0600)
		}
		failReason := scrubRecoveryReason("launch orchestrator: "+err.Error(), dir)
		rollbackRecoveryAttemptOnLaunchFailure(dir, "orch", name, interruptionKey, bootID, failReason, maxAttempts, policy.Recovery.BackoffOrDefault(), policy.Recovery.MaxBackoffOrDefault(), now, snap, false)
		item.Action, item.Reason, item.Attempt = "failed", failReason, snap.attempt
		return item, err
	}

	finalizeRecoveryAttemptAfterLaunch(dir)
	item.Action, item.Attempt, item.Reason = "recovered", snap.attempt, reason
	return item, nil
}

func orchestratorInterruptionKey(dir string, st OrchestratorState, rec RecoveryRecord, supPath string) string {
	if rec.Active != nil && (rec.Active.PID > 0 || rec.Active.Created != "" || !rec.Active.AttemptStart.IsZero()) {
		return fmt.Sprintf("orch:%s:%d:%s:%d", st.Start.UTC().Format(time.RFC3339Nano), rec.Active.PID, rec.Active.Created, rec.Active.Round)
	}
	if rec.LastEnded != nil {
		return fmt.Sprintf("orch-child:%s:%s:%d:%s:%d", st.Start.UTC().Format(time.RFC3339Nano), rec.LastEnded.BootID, rec.LastEnded.PID, rec.LastEnded.Created, rec.LastEnded.Round)
	}
	if supPath != "" {
		if state, pid, created := inspectProcessRecord(supPath); state == processRecordDead && pid > 0 {
			return fmt.Sprintf("orch-sup:%s:%d:%s:%d", st.Start.UTC().Format(time.RFC3339Nano), pid, created, st.Rounds)
		}
	}
	return fmt.Sprintf("orch-state:%s:%d:%s", st.Start.UTC().Format(time.RFC3339Nano), st.Rounds, st.State)
}

func reconcileWorker(ctx context.Context, name string, policy Config, hold *RecoveryHold, bootID string, now time.Time, dryRun bool) (RecoveryItem, error) {
	dir := filepath.Join(Root(), name)
	maxAttempts := policy.Recovery.MaxAttemptsOrDefault()
	item := RecoveryItem{Kind: "run", Name: name, MaxAttempts: maxAttempts}

	var m Meta
	if err := readJSONObjectStrict(filepath.Join(dir, "meta.json"), &m); err != nil || m.Start.IsZero() || strings.TrimSpace(m.Harness) == "" || (m.Name != "" && m.Name != name) {
		item.Action, item.Reason = "skipped", "unreadable run metadata"
		return item, nil
	}
	if m.Imported || m.Forward != nil {
		item.Action, item.Reason = "skipped", "non-local run record"
		return item, nil
	}
	if exists(queuePath(name)) {
		item.Action, item.Reason = "skipped", "queued or partial queue admission"
		return item, nil
	}

	rec, hasRec, recErr := loadRecoveryRecordStateLocked(dir, "run", name)
	if recErr != nil {
		item.Action, item.Reason = "skipped", "malformed recovery record"
		return item, nil
	}
	rec.Kind, rec.Name, rec.MaxAttempts = "run", name, maxAttempts

	admPath := filepath.Join(dir, "admission.json")
	supPath := filepath.Join(dir, "supervisor.json")
	hPath := filepath.Join(dir, "harness.json")

	admState, _, _ := inspectProcessRecord(admPath)
	if admState == processRecordLiveNow {
		item.Action = "active"
		return item, nil
	}
	if admState == processRecordAmbiguous || admState == processRecordMalformed {
		item.Action, item.Reason = "skipped", "ambiguous or malformed admission record; refusing duplicate launch"
		return item, nil
	}
	supState, supPID, supCreated := inspectProcessRecord(supPath)
	if supState == processRecordLiveNow {
		if !hasRec || rec.Active == nil {
			var r Result
			start := m.Start
			if readJSONObjectStrict(filepath.Join(dir, "result.json"), &r) == nil && workerResultMatchesMeta(m, r) {
				start = r.Start
			}
			sched := loadSchedule(dir)
			phase := "running"
			if m.Every != "" && !sched.Next.IsZero() && now.Before(sched.Next) {
				phase = "asleep"
			}
			if dryRun || enrollLiveSupervisorRecovery(dir, "run", name, start, m.SpanID, phase, sched.Rounds) {
				item.Action, item.Reason = "enrolled", "enrolled active worker"
				return item, nil
			}
		}
		if supervisorLive(dir) {
			item.Action = "active"
			return item, nil
		}
		rec, hasRec, recErr = loadRecoveryRecordStateLocked(dir, "run", name)
		if recErr != nil {
			item.Action, item.Reason = "skipped", "malformed recovery record"
			return item, nil
		}
		rec.Kind, rec.Name, rec.MaxAttempts = "run", name, maxAttempts
		supState, supPID, supCreated = inspectProcessRecord(supPath)
	}
	if supState == processRecordMalformed {
		item.Action, item.Reason = "skipped", "malformed supervisor process record; refusing duplicate launch"
		return item, nil
	}
	if supState == processRecordAmbiguous || processRecordMayBeLive(supPath) {
		item.Action, item.Reason = "skipped", "ambiguous supervisor liveness; refusing duplicate launch"
		return item, nil
	}
	if exists(filepath.Join(dir, supervisorLaunchFile)) && !m.Start.IsZero() && now.Sub(m.Start) < launchGrace {
		item.Action, item.Reason = "deferred", "scheduled launch in progress"
		return item, nil
	}
	hState, _, _ := inspectProcessRecord(hPath)
	if hState == processRecordMalformed {
		item.Action, item.Reason = "skipped", "malformed harness process record; refusing duplicate launch"
		return item, nil
	}
	if hState == processRecordAmbiguous || (!processRecordLive(hPath) && processRecordMayBeLive(hPath)) {
		item.Action, item.Reason = "skipped", "ambiguous harness liveness; refusing duplicate launch"
		return item, nil
	}

	var r Result
	hasResult := false
	resErr := readJSONObjectStrict(filepath.Join(dir, "result.json"), &r)
	if resErr == nil {
		hasResult = true
	}

	markSkipped := func(reason string) (RecoveryItem, error) {
		item.Action, item.Reason = "skipped", scrubRecoveryReason(reason, dir)
		if !dryRun && exists(recoveryRecordPath(dir)) {
			_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, ok bool) bool {
				if !ok || processRecordBlocksLaunch(supPath) || processRecordBlocksLaunch(admPath) || cur.Status == "exhausted" {
					return false
				}
				keepSameBootChildSignal := reason == "historical failure" &&
					cur.LastEnded != nil && cur.LastEnded.ChildSignaled &&
					isShutdownSignalName(cur.LastEnded.Signal) &&
					cur.LastEnded.BootID == bootID &&
					!cur.LastEnded.UpdatedAt.IsZero() &&
					now.Sub(cur.LastEnded.UpdatedAt) >= 0 &&
					now.Sub(cur.LastEnded.UpdatedAt) <= sameBootShutdownWindow
				keepSameBootLegacyStop := reason == "stopped" &&
					cur.Active != nil && cur.Active.EnrolledLegacy &&
					cur.Active.BootID != "" && cur.Active.BootID == bootID &&
					!exists(filepath.Join(dir, "stop")) &&
					isShutdownSignalName(r.Signal) &&
					!r.End.IsZero() &&
					now.Sub(r.End) >= 0 &&
					now.Sub(r.End) <= sameBootShutdownWindow
				if (cur.Active == nil || keepSameBootLegacyStop) && (cur.LastEnded == nil || keepSameBootChildSignal) && cur.Status != "deferred" && cur.Status != "held" && cur.Status != "enabled" {
					return false
				}
				if !keepSameBootLegacyStop {
					cur.Active = nil
				}
				if !keepSameBootChildSignal {
					cur.LastEnded = nil
				}
				cur.PendingKey = ""
				cur.NextAttemptAt = time.Time{}
				if !cur.Disabled {
					cur.Status = "skipped"
					cur.Reason = item.Reason
				}
				if !keepSameBootLegacyStop && !keepSameBootChildSignal {
					appendRecoveryEvent(cur, now, "skipped", "", cur.Attempts, bootID, item.Reason)
				}
				cur.UpdatedAt = now
				return true
			})
		}
		return item, nil
	}

	if resErr != nil && !os.IsNotExist(resErr) {
		return markSkipped("malformed result record")
	}

	if stopData, err := os.ReadFile(filepath.Join(dir, "stop")); err == nil {
		if string(stopData) == "amend" && !m.Start.IsZero() && now.Sub(m.Start) < launchGrace {
			item.Action, item.Reason = "deferred", "amend restart in progress"
			return item, nil
		}
		return markSkipped("explicit stop file present")
	}

	if hasResult {
		if r.AdmissionFailed && r.Start.IsZero() {
			return markSkipped("admission failed")
		}
		if r.Start.IsZero() {
			return markSkipped("malformed result record")
		}
		if !workerResultMatchesMeta(m, r) {
			return markSkipped("inconsistent result record")
		}
	}

	if r.Closed() || r.SupersededBy != "" {
		return markSkipped("closed")
	}
	if r.Signal == "interrupt" || (rec.Active != nil && rec.Active.Signal == "interrupt") || (rec.LastEnded != nil && rec.LastEnded.Signal == "interrupt") {
		return markSkipped("operator interrupt")
	}
	if r.LaunchUnconfirmed || strings.HasPrefix(r.Error, "supervisor did not confirm launch") {
		return markSkipped("launch unconfirmed")
	}
	if r.AdmissionFailed {
		return markSkipped("admission failed")
	}
	if r.Halted || r.HaltEscalated || workerHalted(dir, r.Start) {
		return markSkipped("halted")
	}
	// A single round timeout ends a one-shot worker, whereas repeating workers
	// schedule s.Next and remain bounded by sched.End, until-met.json, and max_lifetime.
	if m.Every == "" && r.Timeout {
		return markSkipped("timed out")
	}
	if r.NeedsReview {
		return markSkipped("waiting for review")
	}
	if r.Outcome == OutcomeBlocked {
		return markSkipped("blocked")
	}
	if r.Outcome == OutcomeNeedsDecision {
		return markSkipped("waiting for decision")
	}
	if m.Every == "" && (r.Outcome == OutcomeDone || workerFinalAttemptSucceeded(r, hasResult) || (m.Parent != "" && hasResult && !r.End.IsZero() && r.Verdict != nil)) {
		return markSkipped("completed")
	}
	if m.Parent == "" && m.Every == "" {
		if statusBytes, err := os.ReadFile(filepath.Join(dir, "status.md")); err == nil {
			if outcome, _, _ := ParseOutcome(string(statusBytes)); outcome != "" {
				return markSkipped("status.md already reached " + outcome)
			}
		}
	}

	var activeLease *RecoveryLease
	if activeLeaseMatchesWorker(dir, rec.Active, m, r, hasResult) {
		activeLease = rec.Active
	}
	activeInterrupted := activeLease != nil && activeLease.Interrupted && (activeLease.Signal == "" || isShutdownSignalName(activeLease.Signal))
	crossBootChildSignal := validCrossBootChildSignal(rec.LastEnded, r.End, bootID, now, endedLeaseMatchesFinishedWorker(rec.LastEnded, m, r, hasResult))
	legacyShutdown := validEnrolledLegacyShutdown(dir, m, r, activeLease, hasResult, bootID, now)
	attStart, attSpan := workerAttemptIdentity(m, r, hasResult)
	supKey := preUpgradeSupervisorKey("run", attStart, attSpan, 0, supState, supPID, supCreated)
	preUpgradeSupervisor := validPreUpgradeSupervisor(supState, supKey, rec, hasRec) && (r.Start.IsZero() || !r.DiedNoticeStart.Equal(r.Start))

	if r.Stopped && !legacyShutdown {
		return markSkipped("stopped")
	}
	if hasResult && r.Start.IsZero() {
		return markSkipped("malformed result record")
	}
	if !hasResult {
		if !m.Start.IsZero() && now.Sub(m.Start) < diedLaunchGrace && !activeInterrupted && !crossBootChildSignal {
			item.Action, item.Reason = "deferred", "within initial launch grace"
			return item, nil
		}
		if activeLease == nil && !crossBootChildSignal && !preUpgradeSupervisor {
			return markSkipped("uncertain admission without result record")
		}
	}

	if m.Every != "" {
		var sched Schedule
		schedPath := filepath.Join(dir, "schedule.json")
		if exists(schedPath) {
			if err := readJSONObjectStrict(schedPath, &sched); err != nil {
				return markSkipped("malformed schedule record")
			}
		}
		if !sched.End.IsZero() && !(legacyShutdown && sched.Reason == "stopped") {
			reason := "repeat ended"
			if sched.Reason != "" {
				reason += ": " + sched.Reason
			}
			return markSkipped(reason)
		}
		if m.Until != "" {
			untilPath := filepath.Join(dir, "until-met.json")
			if exists(untilPath) {
				var met struct {
					Met    bool   `json:"met"`
					Reason string `json:"reason"`
				}
				if err := readJSONObjectStrict(untilPath, &met); err != nil {
					return markSkipped("malformed until-met record")
				}
				if met.Met && met.Reason != "" {
					return markSkipped("until condition already met")
				}
			}
		}
		start := sched.Start
		if start.IsZero() {
			start = m.Start
		}
		if m.MaxLifetime != "" {
			life, lerr := time.ParseDuration(m.MaxLifetime)
			if lerr != nil || life <= 0 || start.IsZero() {
				return markSkipped("invalid max_lifetime")
			}
			if !now.Before(start.Add(life)) {
				return markSkipped("max_lifetime expired")
			}
		}
	} else {
		if hasResult && !r.End.IsZero() && !r.Interrupted && !legacyShutdown && !activeInterrupted && !crossBootChildSignal {
			return markSkipped("historical failure")
		}
		refStart := r.Start
		if refStart.IsZero() {
			refStart = m.Start
		}
		if !refStart.IsZero() && now.Sub(refStart) < diedLaunchGrace && !r.Interrupted && !legacyShutdown && !activeInterrupted && !crossBootChildSignal {
			item.Action, item.Reason = "deferred", "within launch grace"
			return item, nil
		}
		if !m.Start.IsZero() && m.Timeout > 0 && !now.Before(m.Start.Add(time.Duration(m.Timeout)*time.Minute)) {
			return markSkipped("timeout budget expired")
		}
	}

	if m.Compacted || !exists(filepath.Join(dir, "wt")) {
		return markSkipped("worktree unavailable")
	}

	// Require positive interruption evidence so historical pre-upgrade dead
	// runs without a structurally valid uncleaned pre-upgrade supervisor record
	// are never blanket-revived.
	if activeLease == nil && !r.Interrupted && !legacyShutdown && !crossBootChildSignal && !preUpgradeSupervisor {
		return markSkipped("no positive interruption evidence")
	}

	// Coordinate with SwarmTick / ClimbTick retry ownership.
	if m.Swarm != "" {
		reason := "retry owned by swarm " + m.Swarm
		item.Action, item.Reason = "delegated", reason
		if !dryRun {
			_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
				if processRecordBlocksLaunch(supPath) || processRecordBlocksLaunch(admPath) {
					return false
				}
				cur.Kind, cur.Name, cur.MaxAttempts = "run", name, maxAttempts
				if cur.FirstSeenAt.IsZero() {
					cur.FirstSeenAt = now
				}
				if !cur.Disabled {
					cur.Status, cur.Reason = "delegated", reason
				}
				cur.Active, cur.LastEnded = nil, nil
				cur.UpdatedAt = now
				appendRecoveryEvent(cur, now, "delegated", "", cur.Attempts, bootID, reason)
				return true
			})
		}
		return item, nil
	}

	if w, err := workspace.Named(workspaceOfRun(m.WorkspaceName)); err != nil || w.RequireHost(hostlabel.Self(os.Hostname)) != nil {
		return markSkipped("workspace host boundary")
	}

	keyRec := rec
	keyRec.Active = activeLease
	if !crossBootChildSignal {
		keyRec.LastEnded = nil
	}
	keySupPath := ""
	if preUpgradeSupervisor {
		keySupPath = supPath
	}
	interruptionKey := workerInterruptionKey(m, r, keyRec, keySupPath)
	if interruptionKey != "" && interruptionKey == rec.LastInterruptionKey {
		item.Action, item.Reason = "skipped", "interruption already recovered"
		return item, nil
	}
	if !dryRun {
		pinChild := crossBootChildSignal && rec.LastEnded != nil && rec.LastEnded.AcceptedBootID != bootID
		pinLegacy := legacyShutdown && activeLease != nil && activeLease.AcceptedBootID != bootID
		if pinChild || pinLegacy {
			pinAcceptedShutdownEvidence(dir, "run", name, bootID, maxAttempts, now, pinChild, pinLegacy)
			if pinChild {
				rec.LastEnded.AcceptedBootID = bootID
				if rec.LastEnded.AcceptedAt.IsZero() {
					rec.LastEnded.AcceptedAt = now
				}
			}
			if pinLegacy {
				rec.Active.AcceptedBootID = bootID
				if rec.Active.AcceptedAt.IsZero() {
					rec.Active.AcceptedAt = now
				}
			}
		}
	}

	if rec.Disabled {
		item.Action, item.Reason = "disabled", rec.DisabledReason
		if item.Reason == "" {
			item.Reason = "disabled by operator"
		}
		return item, nil
	}
	if !policy.Recovery.EnabledOrDefault() {
		item.Action, item.Reason = "disabled", "recovery disabled in dispatch.toml"
		return item, nil
	}
	if hold != nil {
		reason := "host recovery hold: " + hold.Reason
		item.Action, item.Reason = "held", scrubRecoveryReason(reason, dir)
		if !dryRun {
			_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
				cur.Kind, cur.Name, cur.MaxAttempts = "run", name, maxAttempts
				if cur.FirstSeenAt.IsZero() {
					cur.FirstSeenAt = now
				}
				if !cur.Disabled {
					cur.Status, cur.Reason = "held", item.Reason
				}
				cur.UpdatedAt = now
				return true
			})
		}
		return item, nil
	}

	if rec.Attempts >= maxAttempts {
		reason := fmt.Sprintf("recovery attempts exhausted (%d/%d)", rec.Attempts, maxAttempts)
		item.Action, item.Reason, item.Attempt = "exhausted", reason, rec.Attempts
		if !dryRun {
			_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
				if supervisorLive(dir) || processRecordMayBeLive(admPath) {
					return false
				}
				cur.Kind, cur.Name, cur.MaxAttempts = "run", name, maxAttempts
				if cur.FirstSeenAt.IsZero() {
					cur.FirstSeenAt = now
				}
				if !cur.Disabled {
					cur.Status, cur.Reason = "exhausted", reason
				}
				cur.Active, cur.LastEnded = nil, nil
				cur.PendingKey, cur.NextAttemptAt = "", time.Time{}
				cur.UpdatedAt = now
				appendRecoveryEvent(cur, now, "exhausted", interruptionKey, cur.Attempts, bootID, reason)
				return true
			})
			if r.Interrupted || legacyShutdown {
				deliverExhaustedInterruptedNotice(ctx, dir, m, r)
			}
		}
		return item, nil
	}

	if rec.Attempts > 0 || !rec.NextAttemptAt.IsZero() {
		nextAttempt := rec.NextAttemptAt
		if (rec.PendingKey != "" && rec.PendingKey != interruptionKey) || nextAttempt.IsZero() {
			delay := recoveryBackoffDuration(max(1, rec.Attempts), policy.Recovery.BackoffOrDefault(), policy.Recovery.MaxBackoffOrDefault())
			base := now
			if !rec.LastRecoveredAt.IsZero() && rec.LastRecoveredAt.After(base) {
				base = rec.LastRecoveredAt
			}
			nextAttempt = base.Add(delay)
		}
		if now.Before(nextAttempt) {
			reason := "backoff until " + nextAttempt.UTC().Format(time.RFC3339)
			item.Action, item.Reason, item.Attempt, item.NextAttempt = "deferred", reason, rec.Attempts+1, nextAttempt
			if !dryRun {
				_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
					cur.Kind, cur.Name, cur.MaxAttempts = "run", name, maxAttempts
					if cur.FirstSeenAt.IsZero() {
						cur.FirstSeenAt = now
					}
					cur.PendingKey = interruptionKey
					cur.NextAttemptAt = nextAttempt
					if !cur.Disabled {
						cur.Status, cur.Reason = "deferred", reason
					}
					cur.UpdatedAt = now
					appendRecoveryEvent(cur, now, "deferred", interruptionKey, cur.Attempts+1, bootID, reason)
					return true
				})
			}
			return item, nil
		}
	}

	if dryRun {
		desc := "would recover worker preserving worktree, order, inbox, ownership, and remaining budget"
		if processRecordLive(hPath) {
			desc += " after reaping orphaned live harness"
		}
		item.Action, item.Attempt, item.Reason = "recovered", rec.Attempts+1, desc
		return item, nil
	}

	reaped, err := reapOrphanedHarness(ctx, dir)
	if err != nil {
		item.Action, item.Reason = "skipped", scrubRecoveryReason(err.Error(), dir)
		return item, nil
	}
	if !reaped {
		reason := "waiting for orphaned harness termination"
		item.Action, item.Reason, item.Attempt = "deferred", reason, rec.Attempts+1
		_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
			cur.Kind, cur.Name, cur.MaxAttempts = "run", name, maxAttempts
			if cur.FirstSeenAt.IsZero() {
				cur.FirstSeenAt = now
			}
			if !cur.Disabled {
				cur.Status, cur.Reason = "deferred", reason
			}
			cur.UpdatedAt = now
			appendRecoveryEvent(cur, now, "deferred", interruptionKey, cur.Attempts+1, bootID, reason)
			return true
		})
		return item, nil
	}

	outcome, err := recoverWorkerLocked(name, dir, interruptionKey, bootID, legacyShutdown, policy, now)
	if outcome.disabled {
		item.Action, item.Reason = "disabled", outcome.disabledReason
		if item.Reason == "" {
			item.Reason = "disabled by operator"
		}
		return item, nil
	}
	if outcome.exhausted {
		exReason := fmt.Sprintf("recovery attempts exhausted (%d/%d)", outcome.attempt, maxAttempts)
		item.Action, item.Reason, item.Attempt = "exhausted", exReason, outcome.attempt
		return item, nil
	}
	if outcome.skippedReason != "" {
		return markSkipped(outcome.skippedReason)
	}
	if outcome.deferredReason != "" {
		reason := scrubRecoveryReason(outcome.deferredReason, dir)
		item.Action, item.Reason, item.Attempt = "deferred", reason, rec.Attempts+1
		_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
			cur.Kind, cur.Name, cur.MaxAttempts = "run", name, maxAttempts
			if cur.FirstSeenAt.IsZero() {
				cur.FirstSeenAt = now
			}
			if !cur.Disabled {
				cur.Status, cur.Reason = "deferred", reason
			}
			cur.UpdatedAt = now
			appendRecoveryEvent(cur, now, "deferred", interruptionKey, cur.Attempts+1, bootID, reason)
			return true
		})
		return item, nil
	}
	if err != nil {
		reason := outcome.failReason
		if reason == "" {
			reason = scrubRecoveryReason("recover worker: "+err.Error(), dir)
		}
		attempt := outcome.attempt
		if attempt <= 0 {
			attempt = rec.Attempts + 1
		}
		item.Action, item.Reason, item.Attempt = "failed", reason, attempt
		if !outcome.rolledBack {
			_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
				cur.Kind, cur.Name, cur.MaxAttempts = "run", name, maxAttempts
				if cur.FirstSeenAt.IsZero() {
					cur.FirstSeenAt = now
				}
				cur.Attempts++
				if cur.Attempts >= maxAttempts {
					cur.PendingKey, cur.NextAttemptAt = "", time.Time{}
					if !cur.Disabled {
						cur.Status, cur.Reason = "failed", reason
					}
				} else {
					delay := recoveryBackoffDuration(max(1, cur.Attempts), policy.Recovery.BackoffOrDefault(), policy.Recovery.MaxBackoffOrDefault())
					cur.PendingKey = interruptionKey
					cur.NextAttemptAt = now.Add(delay)
					if !cur.Disabled {
						cur.Status, cur.Reason = "deferred", reason
					}
				}
				cur.UpdatedAt = now
				appendRecoveryEvent(cur, now, "failed", interruptionKey, cur.Attempts, bootID, reason)
				return true
			})
		}
		return item, err
	}

	item.Action, item.Attempt, item.Reason = "recovered", outcome.attempt, outcome.reason
	return item, nil
}

func workerInterruptionKey(m Meta, r Result, rec RecoveryRecord, supPath string) string {
	start := r.Start
	if start.IsZero() {
		start = m.Start
	}
	span := r.SpanID
	if span == "" {
		span = m.SpanID
	}
	if rec.Active != nil {
		return fmt.Sprintf("run:%s:%s:%d:%s:%d", start.UTC().Format(time.RFC3339Nano), span, rec.Active.PID, rec.Active.Created, rec.Active.Round)
	}
	if rec.LastEnded != nil {
		return fmt.Sprintf("run-child:%s:%s:%s:%d:%s", start.UTC().Format(time.RFC3339Nano), span, rec.LastEnded.BootID, rec.LastEnded.PID, rec.LastEnded.Created)
	}
	if supPath != "" {
		if state, pid, created := inspectProcessRecord(supPath); state == processRecordDead && pid > 0 {
			return fmt.Sprintf("run-sup:%s:%s:%d:%s", start.UTC().Format(time.RFC3339Nano), span, pid, created)
		}
	}
	return fmt.Sprintf("run-state:%s:%s:%d", start.UTC().Format(time.RFC3339Nano), span, m.Recovered)
}

func checkManagingOrchestratorConcurrency(m Meta, live map[string]bool) (deferredReason, skippedReason string) {
	orchNames, err := discoverLocalOrchestrators()
	if err != nil {
		return "", ""
	}
	order := m.Order
	if m.Parent != "" {
		order.Name = m.Parent
	}
	for _, orchName := range orchNames {
		s, err := LoadOrchestrator(orchName)
		if err != nil {
			continue
		}
		dir := OrchestratorDir(orchName)
		if exists(filepath.Join(dir, "scope-owner.json")) || !s.Includes(order) {
			continue
		}
		if exists(filepath.Join(dir, "stop")) {
			return "", "managing orchestrator o-" + orchName + " is stopped"
		}
		if exists(filepath.Join(dir, "pause")) {
			return "managing orchestrator o-" + orchName + " is paused", ""
		}
		if s.Budget.ConcurrentRuns > 0 {
			count := 0
			for n := range live {
				var lm Meta
				if readJSON(filepath.Join(Root(), n, "meta.json"), &lm) == nil {
					lo := lm.Order
					if lm.Parent != "" {
						lo.Name = lm.Parent
					}
					if s.Includes(lo) {
						count++
					}
				}
			}
			if count >= s.Budget.ConcurrentRuns {
				return fmt.Sprintf("managing orchestrator o-%s concurrent_runs cap (%d) full", orchName, s.Budget.ConcurrentRuns), ""
			}
		}
	}
	return "", ""
}

type workerRecoveryOutcome struct {
	attempt        int
	reason         string
	deferredReason string
	skippedReason  string
	failReason     string
	rolledBack     bool
	disabled       bool
	disabledReason string
	exhausted      bool
}

// recoverWorkerLocked performs the atomic in-place relaunch of an interrupted
// worker, preserving order.md, inbox.md, status.md, report.md, wt/, branch,
// ownership, history.json, authority, and original timeout/lifetime budget.
func recoverWorkerLocked(name, dir, interruptionKey, bootID string, legacyShutdown bool, policy Config, now time.Time) (out workerRecoveryOutcome, err error) {
	unlock, err := lockRoot()
	if err != nil {
		return out, err
	}
	locked := true
	releaseRoot := func() {
		if locked {
			unlock()
			locked = false
		}
	}
	defer releaseRoot()

	supPath := filepath.Join(dir, "supervisor.json")
	admPath := filepath.Join(dir, "admission.json")
	if processRecordBlocksLaunch(supPath) || processRecordBlocksLaunch(admPath) || processRecordBlocksLaunch(filepath.Join(dir, "harness.json")) {
		out.skippedReason = "run became active before recovery"
		return out, nil
	}
	if exists(filepath.Join(dir, "stop")) || exists(queuePath(name)) {
		out.skippedReason = "run state changed before recovery"
		return out, nil
	}
	if err := checkCheckoutIdle(dir); err != nil {
		out.deferredReason = "worktree checkout busy"
		return out, nil
	}

	var m Meta
	if err := readJSONObjectStrict(filepath.Join(dir, "meta.json"), &m); err != nil || m.Start.IsZero() || strings.TrimSpace(m.Harness) == "" || (m.Name != "" && m.Name != name) {
		out.skippedReason = "unreadable run metadata"
		return out, nil
	}
	if m.Compacted || !exists(filepath.Join(dir, "wt")) {
		out.skippedReason = "worktree unavailable"
		return out, nil
	}
	var latestRes Result
	latestResErr := readJSONObjectStrict(filepath.Join(dir, "result.json"), &latestRes)
	if latestResErr != nil && !os.IsNotExist(latestResErr) {
		out.skippedReason = "malformed result record"
		return out, nil
	}
	hasLatestRes := latestResErr == nil
	if hasLatestRes {
		if latestRes.AdmissionFailed && latestRes.Start.IsZero() {
			out.skippedReason = "admission failed"
			return out, nil
		}
		if latestRes.Start.IsZero() {
			out.skippedReason = "malformed result record"
			return out, nil
		}
		if !workerResultMatchesMeta(m, latestRes) {
			out.skippedReason = "inconsistent result record"
			return out, nil
		}
		if latestRes.LaunchUnconfirmed || strings.HasPrefix(latestRes.Error, "supervisor did not confirm launch") {
			out.skippedReason = "launch unconfirmed"
			return out, nil
		}
		if latestRes.AdmissionFailed {
			out.skippedReason = "admission failed"
			return out, nil
		}
	}
	if latestRes.Closed() || latestRes.SupersededBy != "" {
		out.skippedReason = "closed"
		return out, nil
	}
	if latestRes.Signal == "interrupt" || (latestRes.Stopped && !legacyShutdown) {
		out.skippedReason = "stopped"
		return out, nil
	}
	if latestRes.Halted || latestRes.HaltEscalated || workerHalted(dir, latestRes.Start) {
		out.skippedReason = "halted"
		return out, nil
	}
	if m.Every == "" && (latestRes.Timeout || latestRes.NeedsReview || latestRes.Outcome != "" || workerFinalAttemptSucceeded(latestRes, hasLatestRes) || (m.Parent != "" && hasLatestRes && !latestRes.End.IsZero() && latestRes.Verdict != nil)) {
		out.skippedReason = "run became terminal before recovery"
		return out, nil
	}
	if m.Parent == "" && m.Every == "" {
		if statusBytes, serr := os.ReadFile(filepath.Join(dir, "status.md")); serr == nil {
			if outcome, _, _ := ParseOutcome(string(statusBytes)); outcome != "" {
				out.skippedReason = "status.md already reached " + outcome
				return out, nil
			}
		}
	}
	if m.Every == "" && !m.Start.IsZero() && m.Timeout > 0 && !now.Before(m.Start.Add(time.Duration(m.Timeout)*time.Minute)) {
		out.skippedReason = "timeout budget expired"
		return out, nil
	}
	initRec, hasInitRec, initRecErr := loadRecoveryRecordStateLocked(dir, "run", name)
	if initRecErr != nil {
		out.skippedReason = "malformed recovery record"
		return out, nil
	}
	if (initRec.Active != nil && initRec.Active.Signal == "interrupt") || (initRec.LastEnded != nil && initRec.LastEnded.Signal == "interrupt") {
		out.skippedReason = "operator interrupt"
		return out, nil
	}
	initSupState, initSupPID, initSupCreated := inspectProcessRecord(supPath)
	var initActive *RecoveryLease
	if activeLeaseMatchesWorker(dir, initRec.Active, m, latestRes, hasLatestRes) {
		initActive = initRec.Active
	}
	initActiveInterrupted := initActive != nil && initActive.Interrupted && (initActive.Signal == "" || isShutdownSignalName(initActive.Signal))
	initCrossBootChild := validCrossBootChildSignal(initRec.LastEnded, latestRes.End, bootID, now, endedLeaseMatchesFinishedWorker(initRec.LastEnded, m, latestRes, hasLatestRes))
	initLegacyShutdown := legacyShutdown && validEnrolledLegacyShutdown(dir, m, latestRes, initActive, hasLatestRes, bootID, now)
	initAttStart, initAttSpan := workerAttemptIdentity(m, latestRes, hasLatestRes)
	initSupKey := preUpgradeSupervisorKey("run", initAttStart, initAttSpan, 0, initSupState, initSupPID, initSupCreated)
	initPreUpgradeSup := validPreUpgradeSupervisor(initSupState, initSupKey, initRec, hasInitRec) && (latestRes.Start.IsZero() || !latestRes.DiedNoticeStart.Equal(latestRes.Start))
	if hasLatestRes && latestRes.Stopped && !initLegacyShutdown {
		out.skippedReason = "stopped"
		return out, nil
	}
	if !hasLatestRes && initActive == nil && !initCrossBootChild && !initPreUpgradeSup {
		out.skippedReason = "uncertain admission without result record"
		return out, nil
	}
	if m.Every == "" && hasLatestRes && !latestRes.End.IsZero() && !latestRes.Interrupted && !initLegacyShutdown && !initActiveInterrupted && !initCrossBootChild {
		out.skippedReason = "historical failure"
		return out, nil
	}
	if initActive == nil && !(hasLatestRes && latestRes.Interrupted) && !initLegacyShutdown && !initCrossBootChild && !initPreUpgradeSup {
		out.skippedReason = "no positive interruption evidence"
		return out, nil
	}
	if m.Every != "" {
		var sched Schedule
		schedPath := filepath.Join(dir, "schedule.json")
		if exists(schedPath) {
			if err := readJSONObjectStrict(schedPath, &sched); err != nil {
				out.skippedReason = "malformed schedule record"
				return out, nil
			}
		}
		if !sched.End.IsZero() && !(legacyShutdown && sched.Reason == "stopped") {
			reason := "repeat ended"
			if sched.Reason != "" {
				reason += ": " + sched.Reason
			}
			out.skippedReason = reason
			return out, nil
		}
		if m.Until != "" {
			untilPath := filepath.Join(dir, "until-met.json")
			if exists(untilPath) {
				var met struct {
					Met    bool   `json:"met"`
					Reason string `json:"reason"`
				}
				if err := readJSONObjectStrict(untilPath, &met); err != nil {
					out.skippedReason = "malformed until-met record"
					return out, nil
				}
				if met.Met && met.Reason != "" {
					out.skippedReason = "until condition already met"
					return out, nil
				}
			}
		}
		start := sched.Start
		if start.IsZero() {
			start = m.Start
		}
		if m.MaxLifetime != "" {
			life, lerr := time.ParseDuration(m.MaxLifetime)
			if lerr != nil || life <= 0 || start.IsZero() {
				out.skippedReason = "invalid max_lifetime"
				return out, nil
			}
			if !now.Before(start.Add(life)) {
				out.skippedReason = "max_lifetime expired"
				return out, nil
			}
		}
	}
	if err := admitTargetRepo(filepath.Join(dir, "wt"), m.Repo, m.Host); err != nil {
		out.skippedReason = "repository admission refused"
		return out, nil
	}

	live, err := liveNames()
	if err != nil {
		return out, err
	}
	if err := addReservations(live); err != nil {
		return out, err
	}
	if live[name] {
		out.skippedReason = "run already live"
		return out, nil
	}
	if err := CheckCap(len(live), policy.Cap); err != nil {
		out.deferredReason = err.Error()
		return out, nil
	}
	if err := admitClass(policy.Classes, m.Class, name, live); err != nil {
		out.deferredReason = err.Error()
		return out, nil
	}
	if def, skip := checkManagingOrchestratorConcurrency(m, live); def != "" || skip != "" {
		out.deferredReason, out.skippedReason = def, skip
		return out, nil
	}

	cfg, err := loadTarget(m.ConfigPath, m.Host)
	if err != nil && (!os.IsNotExist(err) || m.ConfigPath != "") {
		return out, err
	}
	pro, err := workspacePro(policy.WorkspacePolicy)
	if err != nil {
		return out, err
	}
	m.WorkspaceCap = 0
	if pro {
		m.WorkspaceCap = policy.Cap
	}

	resolveLaunch(&m, cfg)
	if err := reserve(dir); err != nil {
		return out, err
	}
	defer os.Remove(admPath)

	releaseRoot()
	if err := awaitUpdateSwitch(); err != nil {
		out.deferredReason = err.Error()
		return out, nil
	}

	unlockLaunch, err := lockRoot()
	if err != nil {
		return out, err
	}
	defer unlockLaunch()
	if processRecordBlocksLaunch(supPath) || processRecordBlocksLaunch(filepath.Join(dir, "harness.json")) {
		out.skippedReason = "run became active before launch"
		return out, nil
	}
	if exists(filepath.Join(dir, "stop")) {
		out.skippedReason = "explicit stop file written before launch"
		return out, nil
	}
	if hold, herr := CurrentRecoveryHold(now); herr != nil || hold != nil {
		if herr != nil {
			out.skippedReason = "malformed recovery hold"
		} else {
			out.deferredReason = "host recovery hold: " + hold.Reason
		}
		return out, nil
	}
	maxAttempts := policy.Recovery.MaxAttemptsOrDefault()
	latestRec, hasLatestRec, latestRecErr := loadRecoveryRecordStateLocked(dir, "run", name)
	if latestRecErr != nil {
		out.skippedReason = "malformed recovery record"
		return out, nil
	}
	if hasLatestRec {
		if latestRec.Disabled {
			out.disabled = true
			out.disabledReason = latestRec.DisabledReason
			return out, nil
		}
		if interruptionKey != "" && interruptionKey == latestRec.LastInterruptionKey {
			out.skippedReason = "interruption already recovered"
			return out, nil
		}
		if latestRec.Attempts >= maxAttempts {
			out.exhausted = true
			out.attempt = latestRec.Attempts
			return out, nil
		}
	}

	var launchMeta Meta
	if err := readJSONObjectStrict(filepath.Join(dir, "meta.json"), &launchMeta); err != nil ||
		launchMeta.Start.IsZero() || strings.TrimSpace(launchMeta.Harness) == "" || (launchMeta.Name != "" && launchMeta.Name != name) {
		out.skippedReason = "unreadable run metadata"
		return out, nil
	}
	if !launchMeta.Start.UTC().Equal(m.Start.UTC()) || launchMeta.SpanID != m.SpanID {
		out.skippedReason = "run state changed before launch"
		return out, nil
	}
	if launchMeta.Compacted || !exists(filepath.Join(dir, "wt")) {
		out.skippedReason = "worktree unavailable"
		return out, nil
	}
	var launchRes Result
	launchResErr := readJSONObjectStrict(filepath.Join(dir, "result.json"), &launchRes)
	if launchResErr != nil && !os.IsNotExist(launchResErr) {
		out.skippedReason = "malformed result record"
		return out, nil
	}
	hasLaunchRes := launchResErr == nil
	if hasLaunchRes {
		if launchRes.AdmissionFailed && launchRes.Start.IsZero() {
			out.skippedReason = "admission failed"
			return out, nil
		}
		if launchRes.Start.IsZero() {
			out.skippedReason = "malformed result record"
			return out, nil
		}
		if !workerResultMatchesMeta(launchMeta, launchRes) {
			out.skippedReason = "inconsistent result record"
			return out, nil
		}
		if launchRes.LaunchUnconfirmed || strings.HasPrefix(launchRes.Error, "supervisor did not confirm launch") {
			out.skippedReason = "launch unconfirmed"
			return out, nil
		}
		if launchRes.AdmissionFailed {
			out.skippedReason = "admission failed"
			return out, nil
		}
		if launchRes.Closed() || launchRes.SupersededBy != "" {
			out.skippedReason = "closed"
			return out, nil
		}
		if launchRes.Signal == "interrupt" || (launchRes.Stopped && !legacyShutdown) {
			out.skippedReason = "stopped"
			return out, nil
		}
		if launchRes.Halted || launchRes.HaltEscalated || workerHalted(dir, launchRes.Start) {
			out.skippedReason = "halted"
			return out, nil
		}
		if launchMeta.Every == "" && (launchRes.Timeout || launchRes.NeedsReview || launchRes.Outcome != "" || workerFinalAttemptSucceeded(launchRes, true) || (launchMeta.Parent != "" && !launchRes.End.IsZero() && launchRes.Verdict != nil)) {
			out.skippedReason = "run became terminal before launch"
			return out, nil
		}
	}
	if (latestRec.Active != nil && latestRec.Active.Signal == "interrupt") || (latestRec.LastEnded != nil && latestRec.LastEnded.Signal == "interrupt") {
		out.skippedReason = "operator interrupt"
		return out, nil
	}
	supState, supPID, supCreated := inspectProcessRecord(supPath)
	var launchActive *RecoveryLease
	if activeLeaseMatchesWorker(dir, latestRec.Active, launchMeta, launchRes, hasLaunchRes) {
		launchActive = latestRec.Active
	}
	launchActiveInterrupted := launchActive != nil && launchActive.Interrupted && (launchActive.Signal == "" || isShutdownSignalName(launchActive.Signal))
	launchCrossBootChild := validCrossBootChildSignal(latestRec.LastEnded, launchRes.End, bootID, now, endedLeaseMatchesFinishedWorker(latestRec.LastEnded, launchMeta, launchRes, hasLaunchRes))
	launchLegacyShutdown := legacyShutdown && validEnrolledLegacyShutdown(dir, launchMeta, launchRes, launchActive, hasLaunchRes, bootID, now)
	launchAttStart, launchAttSpan := workerAttemptIdentity(launchMeta, launchRes, hasLaunchRes)
	launchSupKey := preUpgradeSupervisorKey("run", launchAttStart, launchAttSpan, 0, supState, supPID, supCreated)
	launchPreUpgradeSup := validPreUpgradeSupervisor(supState, launchSupKey, latestRec, hasLatestRec) && (launchRes.Start.IsZero() || !launchRes.DiedNoticeStart.Equal(launchRes.Start))
	if hasLaunchRes && launchRes.Stopped && !launchLegacyShutdown {
		out.skippedReason = "stopped"
		return out, nil
	}
	if !hasLaunchRes && launchActive == nil && !launchCrossBootChild && !launchPreUpgradeSup {
		out.skippedReason = "uncertain admission without result record"
		return out, nil
	}
	if launchMeta.Every == "" && hasLaunchRes && !launchRes.End.IsZero() && !launchRes.Interrupted && !launchLegacyShutdown && !launchActiveInterrupted && !launchCrossBootChild {
		out.skippedReason = "historical failure"
		return out, nil
	}
	if launchActive == nil && !(hasLaunchRes && launchRes.Interrupted) && !launchLegacyShutdown && !launchCrossBootChild && !launchPreUpgradeSup {
		out.skippedReason = "no positive interruption evidence"
		return out, nil
	}

	// Bind the interrupted attempt's result onto history.json before archiving
	// result.json and log. Do NOT rename order.md, inbox.md, status.md, or report.md.
	metaPath := filepath.Join(dir, "meta.json")
	prevMetaBytes, prevMetaErr := os.ReadFile(metaPath)
	historyPath := filepath.Join(dir, "history.json")
	prevHistoryBytes, prevHistoryErr := os.ReadFile(historyPath)
	schedPath := filepath.Join(dir, "schedule.json")
	prevSchedBytes, prevSchedErr := os.ReadFile(schedPath)
	type archivedFile struct {
		orig string
		dst  string
	}
	var archived []archivedFile
	restoreWorkerFiles := func() {
		for i := len(archived) - 1; i >= 0; i-- {
			if exists(archived[i].dst) && !exists(archived[i].orig) {
				_ = os.Rename(archived[i].dst, archived[i].orig)
			}
		}
		if prevMetaErr == nil {
			_ = os.WriteFile(metaPath, prevMetaBytes, 0600)
		}
		if prevHistoryErr == nil {
			_ = os.WriteFile(historyPath, prevHistoryBytes, 0600)
		} else if os.IsNotExist(prevHistoryErr) {
			_ = os.Remove(historyPath)
		}
		if prevSchedErr == nil {
			_ = os.WriteFile(schedPath, prevSchedBytes, 0600)
		}
	}

	priorHistory := history(dir, m)
	stamp := fmt.Sprint(now.UnixNano())
	archiveNames := []string{"result.json"}
	if m.Every == "" {
		archiveNames = append(archiveNames, "log")
	}
	for _, file := range archiveNames {
		p := filepath.Join(dir, file)
		if exists(p) {
			dst := p + "." + stamp
			if err := os.Rename(p, dst); err != nil {
				restoreWorkerFiles()
				return out, err
			}
			archived = append(archived, archivedFile{orig: p, dst: dst})
		}
	}
	if m.Parent != "" {
		_ = os.Remove(filepath.Join(dir, "verdict.json"))
	}

	m.Recovered++
	beginAttempt(&m, "")
	orderText, err := os.ReadFile(filepath.Join(dir, "order.md"))
	if err != nil {
		restoreWorkerFiles()
		return out, err
	}
	contextErr := prepareContext(dir, &m, string(orderText))
	if err := WriteJSON(metaPath, m); err != nil {
		restoreWorkerFiles()
		return out, err
	}
	priorHistory.Attempts = append(priorHistory.Attempts, Attempt{
		Number:   len(priorHistory.Attempts) + 1,
		Revision: len(priorHistory.Revisions),
		Meta:     m,
	})
	if err := WriteJSON(historyPath, priorHistory); err != nil {
		restoreWorkerFiles()
		return out, err
	}
	if contextErr != nil {
		failAttempt(dir, m, contextErr)
		return out, contextErr
	}
	if m.Sandbox {
		_ = os.Remove(filepath.Join(dir, "sandbox.json"))
	}

	sched := loadSchedule(dir)
	if m.Every != "" && legacyShutdown && !sched.End.IsZero() && sched.Reason == "stopped" {
		sched.End = time.Time{}
		sched.Reason = ""
		_ = WriteJSON(schedPath, sched)
	}
	workerPhase := "running"
	if m.Every != "" && !sched.Next.IsZero() && now.Before(sched.Next) {
		workerPhase = "asleep"
	}
	reason := "recovered in place preserving worktree, order, inbox, ownership, and remaining budget"
	snap, commitErr := commitRecoveryAttemptBeforeLaunch(dir, "run", name, interruptionKey, bootID, workerPhase, m.SpanID, reason, m.Start.UTC(), sched.Rounds, maxAttempts, now)
	if commitErr != nil {
		restoreWorkerFiles()
		return out, commitErr
	}
	if snap.disabled {
		restoreWorkerFiles()
		out.disabled = true
		out.disabledReason = snap.disabledReason
		return out, nil
	}
	if snap.alreadyRecovered {
		restoreWorkerFiles()
		out.skippedReason = "interruption already recovered"
		return out, nil
	}
	if snap.exhausted {
		restoreWorkerFiles()
		out.exhausted = true
		out.attempt = snap.attempt
		return out, nil
	}

	prevSupBytes, prevSupErr := os.ReadFile(supPath)
	_ = os.Remove(supPath)
	if err := runLauncher(dir, name); err != nil {
		unconfirmed := errors.Is(err, errLaunchUnconfirmed)
		if unconfirmed {
			recordUnconfirmed(dir, m, err)
		} else {
			restoreWorkerFiles()
			if prevSupErr == nil && !exists(supPath) {
				_ = os.WriteFile(supPath, prevSupBytes, 0600)
			}
		}
		out.failReason = scrubRecoveryReason("recover worker: "+err.Error(), dir)
		out.attempt = snap.attempt
		out.rolledBack = true
		rollbackRecoveryAttemptOnLaunchFailure(dir, "run", name, interruptionKey, bootID, out.failReason, maxAttempts, policy.Recovery.BackoffOrDefault(), policy.Recovery.MaxBackoffOrDefault(), now, snap, unconfirmed)
		return out, err
	}

	finalizeRecoveryAttemptAfterLaunch(dir)
	out.attempt = snap.attempt
	out.reason = reason
	return out, nil
}

func deliverExhaustedInterruptedNotice(ctx context.Context, dir string, m Meta, r Result) {
	if r.DiedNoticeStart.Equal(r.Start) {
		return
	}
	cfg, err := Load(m.ConfigPath)
	if err != nil || (m.Reply == "" && len(cfg.Notify) == 0) {
		return
	}
	r.DiedNoticeStart = r.Start
	_ = WriteJSON(filepath.Join(dir, "result.json"), r)
	notifyCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	_ = Notify(notifyCtx, cfg.Notify, m, r)
	noticeRunEnd(dir, m, r)
}
