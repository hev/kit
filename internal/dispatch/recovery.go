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
	"runtime"
	"sort"
	"strconv"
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
	sameBootShutdownWindow = 10 * time.Minute
)

var (
	orphanHarnessReapWait        = 2 * time.Second
	hostBootID                   = readHostBootID
	recoveryNow                  = func() time.Time { return time.Now().UTC() }
	recoveryOrchestratorLauncher = LaunchOrchestrator
	processIdentityGOOS          = runtime.GOOS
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

// RecoveryPendingLaunch tracks a committed pre-launch recovery transition before
// the newly started supervisor confirms its own kernel (PID, Created) lease.
// It is never an active supervisor lease and cannot authorize a launch.
type RecoveryPendingLaunch struct {
	BootID       string    `json:"boot_id,omitempty"`
	AttemptStart time.Time `json:"attempt_start,omitzero"`
	SpanID       string    `json:"span_id,omitempty"`
	Phase        string    `json:"phase,omitempty"`
	Round        int       `json:"round,omitempty"`
	CommittedAt  time.Time `json:"committed_at,omitzero"`
}

// RecoveryEvidence permanently binds observed interruption evidence to the
// exact original attempt, generation, round, and confirmed supervisor lease
// across holds, disable/enable toggles, capacity/policy/backoff deferrals,
// failed launches, rescans, reboots, exhaustion, and manual operator resets.
type RecoveryEvidence struct {
	Source            string    `json:"source,omitempty"`
	InterruptionKey   string    `json:"interruption_key,omitempty"`
	ObservedBootID    string    `json:"observed_boot_id,omitempty"`
	ObservedAt        time.Time `json:"observed_at,omitzero"`
	MetaStart         time.Time `json:"meta_start,omitzero"`
	AttemptStart      time.Time `json:"attempt_start,omitzero"`
	SpanID            string    `json:"span_id,omitempty"`
	Round             int       `json:"round,omitempty"`
	RecoveredGen      int       `json:"recovered_gen,omitempty"`
	LeaseBootID       string    `json:"lease_boot_id,omitempty"`
	LeasePID          int       `json:"lease_pid,omitempty"`
	LeaseCreated      string    `json:"lease_created,omitempty"`
	SupervisorPresent bool      `json:"supervisor_present,omitempty"`
	SupervisorPID     int       `json:"supervisor_pid,omitempty"`
	SupervisorCreated string    `json:"supervisor_created,omitempty"`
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
	Version             int                    `json:"version"`
	Kind                string                 `json:"kind"`
	Name                string                 `json:"name"`
	Disabled            bool                   `json:"disabled,omitempty"`
	DisabledReason      string                 `json:"disabled_reason,omitempty"`
	Status              string                 `json:"status,omitempty"`
	Reason              string                 `json:"reason,omitempty"`
	Attempts            int                    `json:"attempts,omitempty"`
	MaxAttempts         int                    `json:"max_attempts,omitempty"`
	LastInterruptionKey string                 `json:"last_interruption_key,omitempty"`
	PendingKey          string                 `json:"pending_key,omitempty"`
	FirstSeenAt         time.Time              `json:"first_seen_at,omitzero"`
	LastRecoveredAt     time.Time              `json:"last_recovered_at,omitzero"`
	NextAttemptAt       time.Time              `json:"next_attempt_at,omitzero"`
	UpdatedAt           time.Time              `json:"updated_at,omitzero"`
	Active              *RecoveryLease         `json:"active,omitempty"`
	LastEnded           *RecoveryLease         `json:"last_ended,omitempty"`
	PendingLaunch       *RecoveryPendingLaunch `json:"pending_launch,omitempty"`
	Bound               *RecoveryEvidence      `json:"bound,omitempty"`
	Events              []RecoveryEvent        `json:"events,omitempty"`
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

const (
	taggedUTCProcessPrefix = "utc:"
	taggedUTCLayoutMicro   = "2006-01-02T15:04:05.000000Z"
	taggedUTCLayoutSec     = "2006-01-02T15:04:05Z"
)

type darwinProcessTokenKind int

const (
	darwinTokenInvalid darwinProcessTokenKind = iota
	darwinTokenTaggedUTC
	darwinTokenLegacyUntagged
)

type parsedDarwinProcessToken struct {
	kind      darwinProcessTokenKind
	instant   time.Time
	sec       int64
	usec      int64
	hasSubsec bool
	canonical string
}

func formatTaggedUTCProcessIdentityMicro(sec, usec int64) (string, bool) {
	if sec <= 0 || usec < 0 || usec >= 1000000 {
		return "", false
	}
	t := time.Unix(sec, usec*1000).UTC()
	if t.Year() < 1970 || t.Year() > 9999 {
		return "", false
	}
	return taggedUTCProcessPrefix + t.Format(taggedUTCLayoutMicro), true
}

func formatTaggedUTCProcessIdentitySec(t time.Time) (string, bool) {
	u := t.UTC().Truncate(time.Second)
	if u.Unix() <= 0 || u.Year() < 1970 || u.Year() > 9999 {
		return "", false
	}
	return taggedUTCProcessPrefix + u.Format(taggedUTCLayoutSec), true
}

func parseDarwinProcessCreatedToken(created string) parsedDarwinProcessToken {
	if len(created) == 0 || created != strings.TrimSpace(created) {
		return parsedDarwinProcessToken{}
	}
	if strings.HasPrefix(strings.ToLower(created), taggedUTCProcessPrefix) {
		if !strings.HasPrefix(created, taggedUTCProcessPrefix) {
			return parsedDarwinProcessToken{}
		}
		body := created[len(taggedUTCProcessPrefix):]
		switch len(body) {
		case len(taggedUTCLayoutMicro):
			for i := 0; i < len(body); i++ {
				ch := body[i]
				if !((ch >= '0' && ch <= '9') || ch == '-' || ch == 'T' || ch == ':' || ch == '.' || ch == 'Z') {
					return parsedDarwinProcessToken{}
				}
			}
			t, err := time.ParseInLocation(taggedUTCLayoutMicro, body, time.UTC)
			if err != nil || t.Unix() <= 0 || t.Year() < 1970 || t.Year() > 9999 || t.UTC().Format(taggedUTCLayoutMicro) != body {
				return parsedDarwinProcessToken{}
			}
			return parsedDarwinProcessToken{
				kind:      darwinTokenTaggedUTC,
				instant:   t.UTC(),
				sec:       t.Unix(),
				usec:      int64(t.Nanosecond() / 1000),
				hasSubsec: true,
				canonical: created,
			}
		case len(taggedUTCLayoutSec):
			for i := 0; i < len(body); i++ {
				ch := body[i]
				if !((ch >= '0' && ch <= '9') || ch == '-' || ch == 'T' || ch == ':' || ch == 'Z') {
					return parsedDarwinProcessToken{}
				}
			}
			t, err := time.ParseInLocation(taggedUTCLayoutSec, body, time.UTC)
			if err != nil || t.Unix() <= 0 || t.Year() < 1970 || t.Year() > 9999 || t.UTC().Format(taggedUTCLayoutSec) != body {
				return parsedDarwinProcessToken{}
			}
			return parsedDarwinProcessToken{
				kind:      darwinTokenTaggedUTC,
				instant:   t.UTC(),
				sec:       t.Unix(),
				usec:      0,
				hasSubsec: false,
				canonical: created,
			}
		default:
			return parsedDarwinProcessToken{}
		}
	}
	t, canon, ok := parseCanonicalLstartProcessCreatedToken(created)
	if !ok {
		return parsedDarwinProcessToken{}
	}
	return parsedDarwinProcessToken{
		kind:      darwinTokenLegacyUntagged,
		instant:   t,
		sec:       t.Unix(),
		canonical: canon,
	}
}

// validProcessPID bounds process identifiers to positive 32-bit signed pid_t
// values (1 <= pid <= math.MaxInt32) so 64-bit integer truncation in OS signal
// or process-query syscalls can never wrap an out-of-range PID onto 0, 1, or
// another live process.
func validProcessPID(pid int) bool {
	return pid > 0 && uint64(pid) <= uint64(^uint32(0)>>1)
}

func validProcessCreatedToken(created string) bool {
	return validProcessCreatedTokenForGOOS(processIdentityGOOS, created)
}

func validProcessCreatedTokenForGOOS(goos, created string) bool {
	_, ok := canonicalProcessCreatedTokenForGOOS(goos, created)
	return ok
}

// isAuthoritativeProcessCreatedToken reports whether created carries provenance
// sufficient to confirm live ownership or grant signal authority (canonical
// uint64 kernel clock ticks / FILETIME on Linux and Windows; unambiguously
// tagged absolute UTC identity on Darwin/BSD, excluding unzoned legacy civil
// timestamps).
func isAuthoritativeProcessCreatedToken(created string) bool {
	return isAuthoritativeProcessCreatedTokenForGOOS(processIdentityGOOS, created)
}

func isAuthoritativeProcessCreatedTokenForGOOS(goos, created string) bool {
	switch goos {
	case "linux", "windows":
		return validDecimalProcessCreatedToken(created)
	default:
		return parseDarwinProcessCreatedToken(created).kind == darwinTokenTaggedUTC
	}
}

func canonicalProcessCreatedToken(created string) (string, bool) {
	return canonicalProcessCreatedTokenForGOOS(processIdentityGOOS, created)
}

func canonicalProcessCreatedTokenForGOOS(goos, created string) (string, bool) {
	switch goos {
	case "linux", "windows":
		v, ok := parseDecimalProcessCreatedToken(created)
		if !ok {
			return "", false
		}
		return strconv.FormatUint(v, 10), true
	default:
		p := parseDarwinProcessCreatedToken(created)
		if p.kind == darwinTokenInvalid {
			return "", false
		}
		return p.canonical, true
	}
}

func processCreatedTokensEqual(a, b string) bool {
	return processCreatedTokensEqualForGOOS(processIdentityGOOS, a, b)
}

func processCreatedTokensEqualForGOOS(goos, a, b string) bool {
	switch goos {
	case "linux", "windows":
		va, okA := parseDecimalProcessCreatedToken(a)
		vb, okB := parseDecimalProcessCreatedToken(b)
		return okA && okB && va == vb
	default:
		pa := parseDarwinProcessCreatedToken(a)
		pb := parseDarwinProcessCreatedToken(b)
		if pa.kind == darwinTokenInvalid || pb.kind == darwinTokenInvalid || pa.kind != pb.kind {
			return false
		}
		if pa.kind == darwinTokenTaggedUTC {
			return pa.hasSubsec == pb.hasSubsec && pa.sec == pb.sec && pa.usec == pb.usec
		}
		return pa.canonical == pb.canonical
	}
}

func classifyObservedProcessIdentity(actualKernelToken, storedToken string) processRecordState {
	return classifyObservedProcessIdentityForGOOS(processIdentityGOOS, actualKernelToken, storedToken)
}

// classifyObservedProcessIdentityForGOOS compares a currently present process's
// kernel creation identity against a stored record token by provenance:
//   - Linux/Windows compare canonical positive uint64 tokens.
//   - Darwin/BSD compare unambiguously tagged absolute UTC tokens (handling
//     mixed subsecond vs whole-second precision in the same UTC second
//     conservatively as ambiguous).
//   - Any unzoned legacy civil-time token on a present Darwin/BSD PID always
//     classifies as ambiguous regardless of apparent offset, weekday, or
//     timezone, never inferring death and never granting signal authority.
func classifyObservedProcessIdentityForGOOS(goos, actualKernelToken, storedToken string) processRecordState {
	switch goos {
	case "linux", "windows":
		want, okWant := parseDecimalProcessCreatedToken(storedToken)
		if !okWant {
			return processRecordMalformed
		}
		got, okGot := parseDecimalProcessCreatedToken(actualKernelToken)
		if !okGot {
			return processRecordAmbiguous
		}
		if got != want {
			return processRecordDead
		}
		return processRecordLiveNow
	default:
		stored := parseDarwinProcessCreatedToken(storedToken)
		if stored.kind == darwinTokenInvalid {
			return processRecordMalformed
		}
		actual := parseDarwinProcessCreatedToken(actualKernelToken)
		if actual.kind != darwinTokenTaggedUTC {
			return processRecordAmbiguous
		}
		if stored.kind == darwinTokenLegacyUntagged {
			return processRecordAmbiguous
		}
		if actual.hasSubsec != stored.hasSubsec {
			if actual.sec == stored.sec {
				return processRecordAmbiguous
			}
			return processRecordDead
		}
		if actual.sec != stored.sec || actual.usec != stored.usec {
			return processRecordDead
		}
		return processRecordLiveNow
	}
}

func validDecimalProcessCreatedToken(created string) bool {
	_, ok := parseDecimalProcessCreatedToken(created)
	return ok
}

func parseDecimalProcessCreatedToken(created string) (uint64, bool) {
	if len(created) == 0 || created != strings.TrimSpace(created) {
		return 0, false
	}
	if created[0] < '1' || created[0] > '9' {
		return 0, false
	}
	for i := 1; i < len(created); i++ {
		if created[i] < '0' || created[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(created, 10, 64)
	if err != nil || v == 0 || strconv.FormatUint(v, 10) != created {
		return 0, false
	}
	return v, true
}

func validLstartProcessCreatedToken(created string) bool {
	_, _, ok := parseCanonicalLstartProcessCreatedToken(created)
	return ok
}

func parseCanonicalLstartProcessCreatedToken(created string) (time.Time, string, bool) {
	if len(created) != len(time.ANSIC) || created != strings.TrimSpace(created) {
		return time.Time{}, "", false
	}
	for i := 0; i < len(created); i++ {
		ch := created[i]
		if !((ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == ' ' || ch == ':') {
			return time.Time{}, "", false
		}
	}
	t, err := time.ParseInLocation(time.ANSIC, created, time.UTC)
	if err != nil || t.Year() < 1970 || t.Year() > 9999 {
		return time.Time{}, "", false
	}
	canon := t.Format(time.ANSIC)
	if canon != created {
		return time.Time{}, "", false
	}
	return t, canon, true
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
	createdStr := fmt.Sprint(p.Created)
	if !validProcessPID(p.PID) || !validProcessCreatedToken(createdStr) {
		return processRecordMalformed, 0, ""
	}
	return inspectProcessIdentity(p.PID, createdStr), p.PID, createdStr
}

func processRecordBlocksLaunch(path string) bool {
	state, _, _ := inspectProcessRecord(path)
	return state == processRecordLiveNow || state == processRecordAmbiguous || state == processRecordMalformed
}

func processRecordUnknownOrMalformed(path string) bool {
	state, _, _ := inspectProcessRecord(path)
	return state == processRecordAmbiguous || state == processRecordMalformed
}

func validRecoveryLeaseStruct(l *RecoveryLease) bool {
	if l == nil || !validProcessPID(l.PID) || l.Round < 0 {
		return false
	}
	if !validProcessCreatedToken(l.Created) {
		return false
	}
	if strings.TrimSpace(l.BootID) == "" {
		return false
	}
	if l.AttemptStart.IsZero() {
		return false
	}
	if (l.Interrupted || l.ChildSignaled) && strings.TrimSpace(l.Signal) == "" {
		return false
	}
	return true
}

func validRecoveryPendingLaunchStruct(p *RecoveryPendingLaunch) bool {
	if p == nil || p.Round < 0 {
		return false
	}
	return strings.TrimSpace(p.BootID) != "" && !p.AttemptStart.IsZero() && !p.CommittedAt.IsZero()
}

func validRecoveryEvidenceStruct(b *RecoveryEvidence) bool {
	if b == nil || b.Source == "" || b.InterruptionKey == "" || b.MetaStart.IsZero() || b.AttemptStart.IsZero() {
		return false
	}
	if !validProcessPID(b.LeasePID) || !validProcessCreatedToken(b.LeaseCreated) || strings.TrimSpace(b.LeaseBootID) == "" {
		return false
	}
	if b.SupervisorPID < 0 || b.Round < 0 || b.RecoveredGen < 0 {
		return false
	}
	switch b.Source {
	case "active", "child_signal":
	default:
		return false
	}
	if b.SupervisorPresent {
		if !validProcessPID(b.SupervisorPID) || !validProcessCreatedToken(b.SupervisorCreated) {
			return false
		}
		if b.SupervisorPID != b.LeasePID || !processCreatedTokensEqual(b.SupervisorCreated, b.LeaseCreated) {
			return false
		}
	} else if b.SupervisorPID != 0 || b.SupervisorCreated != "" {
		return false
	}
	return true
}

func inspectLeaseProcess(l *RecoveryLease, currentBootID string) processRecordState {
	if l == nil {
		return processRecordAbsent
	}
	if !validRecoveryLeaseStruct(l) {
		return processRecordMalformed
	}
	if strings.TrimSpace(currentBootID) == "" {
		return processRecordAmbiguous
	}
	return inspectProcessIdentity(l.PID, l.Created)
}

func inspectBoundLeaseProcess(bound *RecoveryEvidence, currentBootID string) processRecordState {
	if bound == nil {
		return processRecordAbsent
	}
	if !validRecoveryEvidenceStruct(bound) {
		return processRecordMalformed
	}
	if strings.TrimSpace(currentBootID) == "" {
		return processRecordAmbiguous
	}
	return inspectProcessIdentity(bound.LeasePID, bound.LeaseCreated)
}

func inspectRecoveryRecordProcesses(rec RecoveryRecord, currentBootID string) (live bool, blocked bool, reason string) {
	curBoot := strings.TrimSpace(currentBootID)
	if rec.Active != nil {
		switch inspectLeaseProcess(rec.Active, currentBootID) {
		case processRecordLiveNow:
			if curBoot != "" && strings.TrimSpace(rec.Active.BootID) == curBoot {
				return true, true, "leased supervisor process still live; refusing duplicate launch"
			}
			return false, true, "contradictory boot identity on live leased supervisor; refusing duplicate launch"
		case processRecordAmbiguous, processRecordMalformed:
			return false, true, "ambiguous or malformed leased supervisor liveness; refusing duplicate launch"
		}
	}
	if rec.LastEnded != nil {
		switch inspectLeaseProcess(rec.LastEnded, currentBootID) {
		case processRecordLiveNow:
			return false, true, "ended lease supervisor process still live; refusing duplicate launch"
		case processRecordAmbiguous, processRecordMalformed:
			return false, true, "ambiguous or malformed ended lease supervisor liveness; refusing duplicate launch"
		}
	}
	if rec.Bound != nil {
		switch inspectBoundLeaseProcess(rec.Bound, currentBootID) {
		case processRecordLiveNow, processRecordAmbiguous, processRecordMalformed:
			return false, true, "bound lease supervisor process still live or ambiguous; refusing duplicate launch"
		}
	}
	return false, false, ""
}

func recoveryRecordBlocksLaunch(dir string) bool {
	rec, ok, err := loadRecoveryRecordState(dir, "", "")
	if err != nil {
		return true
	}
	if !ok {
		return false
	}
	_, blocked, _ := inspectRecoveryRecordProcesses(rec, hostBootID())
	return blocked
}

func inspectRecoveryLeaseLiveness(l *RecoveryLease) processRecordState {
	if l == nil {
		return processRecordAbsent
	}
	if !validRecoveryLeaseStruct(l) {
		return processRecordMalformed
	}
	return inspectProcessIdentity(l.PID, l.Created)
}

type occupancyEvidence int

const (
	occupancyNone occupancyEvidence = iota
	occupancyMalformedLivePID
	occupancyAmbiguousLive
	occupancyConfirmedLive
)

func rawJSONFieldPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func inspectProcessRecordOccupancy(path string) occupancyEvidence {
	state, _, _ := inspectProcessRecord(path)
	switch state {
	case processRecordLiveNow:
		return occupancyConfirmedLive
	case processRecordAmbiguous:
		return occupancyAmbiguousLive
	case processRecordAbsent, processRecordDead:
		return occupancyNone
	case processRecordMalformed:
		var raw struct {
			PID *int `json:"pid"`
		}
		if readJSONObjectStrict(path, &raw) != nil || raw.PID == nil || !validProcessPID(*raw.PID) {
			return occupancyNone
		}
		if processPIDMayBeLive(*raw.PID) {
			return occupancyMalformedLivePID
		}
		return occupancyNone
	default:
		return occupancyNone
	}
}

func inspectActiveLeaseOccupancy(dir string) occupancyEvidence {
	rec, hasRec, recErr := loadRecoveryRecordState(dir, "", "")
	if recErr == nil {
		if !hasRec || rec.Active == nil {
			return occupancyNone
		}
		switch inspectRecoveryLeaseLiveness(rec.Active) {
		case processRecordLiveNow:
			return occupancyConfirmedLive
		case processRecordAmbiguous:
			if rec.Bound == nil && rec.Status != "skipped" && rec.Status != "exhausted" {
				return occupancyAmbiguousLive
			}
			return occupancyNone
		default:
			return occupancyNone
		}
	}
	var raw struct {
		Status string          `json:"status"`
		Bound  json.RawMessage `json:"bound"`
		Active *struct {
			PID     *int            `json:"pid"`
			Created json.RawMessage `json:"created"`
		} `json:"active"`
	}
	if readJSONObjectStrict(recoveryRecordPath(dir), &raw) != nil || raw.Active == nil || raw.Active.PID == nil || !validProcessPID(*raw.Active.PID) {
		return occupancyNone
	}
	settledLease := rawJSONFieldPresent(raw.Bound) || raw.Status == "skipped" || raw.Status == "exhausted"
	var createdStr string
	if rawJSONFieldPresent(raw.Active.Created) {
		if json.Unmarshal(raw.Active.Created, &createdStr) != nil {
			var createdNum uint64
			if json.Unmarshal(raw.Active.Created, &createdNum) == nil && createdNum > 0 {
				createdStr = strconv.FormatUint(createdNum, 10)
			}
		}
	}
	if validProcessCreatedToken(createdStr) {
		switch inspectProcessIdentity(*raw.Active.PID, createdStr) {
		case processRecordLiveNow:
			return occupancyConfirmedLive
		case processRecordDead:
			return occupancyNone
		case processRecordAmbiguous:
			if !settledLease {
				return occupancyAmbiguousLive
			}
			return occupancyNone
		}
	}
	if !settledLease && processPIDMayBeLive(*raw.Active.PID) {
		return occupancyMalformedLivePID
	}
	return occupancyNone
}

// activeRecoveryLeaseOccupies reports whether dir's recovery.json carries an
// active supervisor lease whose process is confirmed live, ambiguously
// potentially live, or carries a valid live PID with malformed identity before
// any sweep has settled or bound the lease dead.
func activeRecoveryLeaseOccupies(dir string) bool {
	return inspectActiveLeaseOccupancy(dir) != occupancyNone
}

func workerForwardRecord(dir string) bool {
	var m Meta
	return readJSON(filepath.Join(dir, "meta.json"), &m) == nil && m.Forward != nil
}

func workerRecoveryStatus(dir string) string {
	var raw struct {
		Status string `json:"status"`
	}
	if readJSONObjectStrict(recoveryRecordPath(dir), &raw) != nil {
		return ""
	}
	return raw.Status
}

func workerSettledWithoutLiveHarness(dir string, hasPotentiallyLiveHarness bool) bool {
	if workerForwardRecord(dir) {
		return true
	}
	var r Result
	if readJSON(filepath.Join(dir, "result.json"), &r) != nil {
		return false
	}
	if r.Closed() || r.SupersededBy != "" || r.AdmissionFailed {
		return true
	}
	if !r.LaunchUnconfirmed && strings.HasPrefix(r.Error, "supervisor did not confirm launch") {
		return true
	}
	if !hasPotentiallyLiveHarness {
		if exists(filepath.Join(dir, "stop")) && r.Stopped && !r.End.IsZero() {
			return true
		}
		if !r.End.IsZero() && !r.Interrupted {
			if st := workerRecoveryStatus(dir); st == "skipped" || st == "exhausted" {
				return true
			}
		}
	}
	return false
}

// workerOccupiesSlot reports whether a local worker run directory holds a
// host, class, or orchestrator concurrency slot from independent live evidence
// in any of harness.json, supervisor.json, admission.json, or an active
// recovery.json lease — including orphaned, held, disabled, unexplained,
// ambiguous, and safe malformed-identity records carrying an actually live PID.
// Dead/exited PIDs, proven PID reuse, invalid/missing PIDs, and settled
// historical terminal records never hold a slot, and no signal authority is
// granted.
func workerOccupiesSlot(dir string) bool {
	if workerForwardRecord(dir) {
		return false
	}
	admOcc := inspectProcessRecordOccupancy(filepath.Join(dir, "admission.json"))
	supOcc := inspectProcessRecordOccupancy(filepath.Join(dir, "supervisor.json"))
	harOcc := inspectProcessRecordOccupancy(filepath.Join(dir, "harness.json"))
	leaseOcc := inspectActiveLeaseOccupancy(dir)

	if admOcc == occupancyConfirmedLive || supOcc == occupancyConfirmedLive || harOcc == occupancyConfirmedLive || leaseOcc == occupancyConfirmedLive {
		return true
	}
	if admOcc == occupancyNone && supOcc == occupancyNone && harOcc == occupancyNone && leaseOcc == occupancyNone {
		return false
	}
	return !workerSettledWithoutLiveHarness(dir, harOcc != occupancyNone)
}

func workerNonHarnessOccupiesSlot(dir string) bool {
	if workerForwardRecord(dir) {
		return false
	}
	admOcc := inspectProcessRecordOccupancy(filepath.Join(dir, "admission.json"))
	supOcc := inspectProcessRecordOccupancy(filepath.Join(dir, "supervisor.json"))
	leaseOcc := inspectActiveLeaseOccupancy(dir)

	if admOcc == occupancyConfirmedLive || supOcc == occupancyConfirmedLive || leaseOcc == occupancyConfirmedLive {
		return true
	}
	if admOcc == occupancyNone && supOcc == occupancyNone && leaseOcc == occupancyNone {
		return false
	}
	return !workerSettledWithoutLiveHarness(dir, false)
}

func workerHarnessOccupiesSlot(dir string) bool {
	if workerForwardRecord(dir) {
		return false
	}
	harOcc := inspectProcessRecordOccupancy(filepath.Join(dir, "harness.json"))
	if harOcc == occupancyConfirmedLive {
		return true
	}
	if harOcc == occupancyNone {
		return false
	}
	return !workerSettledWithoutLiveHarness(dir, true)
}

func workerSupervisorMayOccupy(dir string) bool {
	if workerForwardRecord(dir) {
		return false
	}
	supOcc := inspectProcessRecordOccupancy(filepath.Join(dir, "supervisor.json"))
	leaseOcc := inspectActiveLeaseOccupancy(dir)
	if supOcc == occupancyConfirmedLive || leaseOcc == occupancyConfirmedLive {
		return true
	}
	if supOcc == occupancyNone && leaseOcc == occupancyNone {
		return false
	}
	return !workerSettledWithoutLiveHarness(dir, false)
}

func orchestratorOccupiesSupervisor(dir string) bool {
	supPath := filepath.Join(dir, "supervisor.json")
	if supervisorLive(dir) {
		return true
	}
	rec, hasRec, recErr := loadRecoveryRecordState(dir, "", "")
	var leaseState processRecordState
	if recErr == nil && hasRec && rec.Active != nil {
		leaseState = inspectRecoveryLeaseLiveness(rec.Active)
		if leaseState == processRecordLiveNow {
			return true
		}
	}
	ambiguous := processRecordMayBeLive(supPath) ||
		(leaseState == processRecordAmbiguous && rec.Bound == nil && rec.Status != "skipped" && rec.Status != "exhausted")
	if !ambiguous {
		return false
	}
	if exists(filepath.Join(dir, "scope-owner.json")) {
		return false
	}
	var st OrchestratorState
	if readJSON(filepath.Join(dir, "state.json"), &st) == nil {
		if st.State == "complete" || st.State == "handed-off" || (st.State == "stopped" && exists(filepath.Join(dir, "stop"))) {
			return false
		}
	}
	return true
}

// occupiedRuns returns every local worker run that currently holds a host,
// class, or orchestrator concurrency slot. Each run name is recorded at most
// once regardless of how many process or lease records it carries.
func occupiedRuns() (map[string]bool, error) {
	occupied, err := liveNames()
	if err != nil {
		return nil, err
	}
	if err := addReservations(occupied); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	dirs, err := os.ReadDir(Root())
	if os.IsNotExist(err) {
		return occupied, nil
	}
	if err != nil {
		return nil, err
	}
	for _, d := range dirs {
		if !d.IsDir() || orchestratorStateDir(d.Name()) || occupied[d.Name()] {
			continue
		}
		if workerOccupiesSlot(filepath.Join(Root(), d.Name())) {
			occupied[d.Name()] = true
		}
	}
	return occupied, nil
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
		rec.Active == nil && rec.LastEnded == nil && rec.PendingLaunch == nil && rec.Bound == nil && rec.Attempts == 0 && !rec.Disabled && len(rec.Events) == 0 {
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
	if rec.PendingLaunch != nil && !validRecoveryPendingLaunchStruct(rec.PendingLaunch) {
		return RecoveryRecord{}, false, fmt.Errorf("malformed pending recovery launch")
	}
	if rec.Bound != nil && !validRecoveryEvidenceStruct(rec.Bound) {
		return RecoveryRecord{}, false, fmt.Errorf("malformed bound recovery evidence")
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
	if state == processRecordAbsent || state == processRecordMalformed || pid <= 0 || !validProcessCreatedToken(created) {
		return 0, ""
	}
	return pid, created
}

func readCurrentSupervisorIdentity(dir string) (int, string) {
	if pid, created := readSupervisorFileIdentity(dir); pid > 0 && validProcessCreatedToken(created) {
		return pid, created
	}
	pid, created, err := currentProcessIdentity()
	if err != nil || pid <= 0 || !validProcessCreatedToken(created) {
		return 0, ""
	}
	return pid, created
}

func cloneRecoveryLease(l *RecoveryLease) *RecoveryLease {
	if l == nil {
		return nil
	}
	cp := *l
	return &cp
}

func cloneRecoveryPendingLaunch(p *RecoveryPendingLaunch) *RecoveryPendingLaunch {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func cloneRecoveryEvidence(b *RecoveryEvidence) *RecoveryEvidence {
	if b == nil {
		return nil
	}
	cp := *b
	return &cp
}

func cloneRecoveryRecord(rec RecoveryRecord) RecoveryRecord {
	rec.Active = cloneRecoveryLease(rec.Active)
	rec.LastEnded = cloneRecoveryLease(rec.LastEnded)
	rec.PendingLaunch = cloneRecoveryPendingLaunch(rec.PendingLaunch)
	rec.Bound = cloneRecoveryEvidence(rec.Bound)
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
	rec, ok, recErr := loadRecoveryRecordState(dir, "", "")
	if recErr != nil {
		return RecoveryRecord{}, recErr
	}
	if !fn(&rec, ok) {
		return rec, nil
	}
	if err := saveRecoveryRecord(dir, &rec); err != nil {
		return rec, err
	}
	return rec, nil
}

func canEnrollPreUpgradeRecord(rec RecoveryRecord, hasRec bool) bool {
	if !hasRec {
		return true
	}
	return rec.Active == nil && rec.LastEnded == nil && rec.PendingLaunch == nil && rec.Bound == nil &&
		rec.Attempts == 0 && rec.LastInterruptionKey == "" && rec.Status == "disabled"
}

func enrollLiveSupervisorRecovery(dir, kind, name string, start time.Time, spanID, phase string, round int) bool {
	enrolled := false
	_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, ok bool) bool {
		if !supervisorLive(dir) || !canEnrollPreUpgradeRecord(*rec, ok) {
			return false
		}
		pid, created := readSupervisorFileIdentity(dir)
		boot := strings.TrimSpace(hostBootID())
		if pid <= 0 || !isAuthoritativeProcessCreatedToken(created) || boot == "" || start.IsZero() {
			return false
		}
		now := recoveryNow()
		rec.Kind, rec.Name = kind, name
		if rec.FirstSeenAt.IsZero() {
			rec.FirstSeenAt = now
		}
		rec.Active = &RecoveryLease{
			BootID:         boot,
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
		rec.PendingLaunch = nil
		rec.Bound = nil
		rec.PendingKey = ""
		rec.NextAttemptAt = time.Time{}
		if !rec.Disabled && (rec.Status == "" || rec.Status == "deferred" || rec.Status == "held" || rec.Status == "enabled") {
			rec.Status = "active"
		}
		rec.UpdatedAt = now
		enrolled = true
		return true
	})
	return enrolled
}

func recordRecoveryActive(dir, kind, name string, start time.Time, spanID, phase string, round int) {
	_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, _ bool) bool {
		pid, created := readCurrentSupervisorIdentity(dir)
		boot := strings.TrimSpace(hostBootID())
		if pid <= 0 || !validProcessCreatedToken(created) || boot == "" || start.IsZero() {
			return false
		}
		now := recoveryNow()
		rec.Kind, rec.Name = kind, name
		if rec.FirstSeenAt.IsZero() {
			rec.FirstSeenAt = now
		}
		rec.PendingLaunch = nil
		if rec.Active != nil && rec.Active.Interrupted && rec.Active.PID == pid &&
			rec.Active.BootID == boot && processCreatedTokensEqual(rec.Active.Created, created) {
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
		rec.Bound = nil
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
		sig = strings.TrimSpace(sig)
		if sig == "" {
			return false
		}
		boot := strings.TrimSpace(hostBootID())
		pid, created := readCurrentSupervisorIdentity(dir)
		now := recoveryNow()
		rec.Kind, rec.Name = kind, name
		if rec.FirstSeenAt.IsZero() {
			rec.FirstSeenAt = now
		}
		rec.PendingLaunch = nil
		if rec.Active == nil {
			if pid <= 0 || !validProcessCreatedToken(created) || boot == "" || start.IsZero() {
				return false
			}
			rec.Active = &RecoveryLease{
				BootID:       boot,
				PID:          pid,
				Created:      created,
				AttemptStart: start.UTC(),
				SpanID:       spanID,
			}
		}
		if phase != "" {
			rec.Active.Phase = phase
		}
		if round > 0 {
			rec.Active.Round = round
		}
		rec.Active.Interrupted = true
		rec.Active.Signal = sig
		if !validRecoveryLeaseStruct(rec.Active) {
			return false
		}
		rec.Active.UpdatedAt = now
		rec.UpdatedAt = now
		appendRecoveryEvent(rec, now, "interrupted", "", rec.Attempts, boot, "supervisor interrupted by signal "+sig)
		return true
	})
}

func markRecoveryChildSignaled(dir, kind, name string, start time.Time, spanID, sig, phase string, round int) {
	_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, ok bool) bool {
		sig = strings.TrimSpace(sig)
		if sig == "" {
			return false
		}
		boot := strings.TrimSpace(hostBootID())
		pid, created := readCurrentSupervisorIdentity(dir)
		now := recoveryNow()
		if !ok {
			rec.Kind, rec.Name = kind, name
			rec.FirstSeenAt = now
		} else {
			rec.Kind, rec.Name = kind, name
		}
		rec.PendingLaunch = nil
		if rec.Active == nil {
			if pid <= 0 || !validProcessCreatedToken(created) || boot == "" || start.IsZero() {
				return false
			}
			rec.Active = &RecoveryLease{
				BootID:       boot,
				PID:          pid,
				Created:      created,
				AttemptStart: start.UTC(),
				SpanID:       spanID,
			}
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
		if !validRecoveryLeaseStruct(rec.Active) {
			return false
		}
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
	if !validRecoveryLeaseStruct(lease) || st.Start.IsZero() || lease.SpanID != "" {
		return false
	}
	if !lease.AttemptStart.Equal(st.Start.UTC()) {
		return false
	}
	return lease.Round == st.Rounds
}

func activeLeaseMatchesOrchestrator(lease *RecoveryLease, st OrchestratorState) bool {
	if !validRecoveryLeaseStruct(lease) || st.Start.IsZero() || lease.SpanID != "" {
		return false
	}
	if !lease.AttemptStart.Equal(st.Start.UTC()) {
		return false
	}
	if !lease.EnrolledLegacy {
		if lease.Round != st.Rounds && !(lease.Phase == "running" && lease.Round == st.Rounds+1) {
			return false
		}
	} else if st.Rounds < lease.Round {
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

func leaseConsistentWithSupervisorFile(lease *RecoveryLease, currentBootID string, supState processRecordState, supPID int, supCreated string) bool {
	if !validRecoveryLeaseStruct(lease) {
		return false
	}
	if inspectLeaseProcess(lease, currentBootID) != processRecordDead {
		return false
	}
	if supState == processRecordAbsent {
		return true
	}
	if supState != processRecordDead || supPID <= 0 || !validProcessCreatedToken(supCreated) {
		return false
	}
	return lease.PID == supPID && processCreatedTokensEqual(lease.Created, supCreated)
}

func supervisorExitedRecordMalformed(dir string) bool {
	exitPath := filepath.Join(dir, supervisorExitFile)
	if !exists(exitPath) {
		return false
	}
	var x supervisorExit
	return readJSONObjectStrict(exitPath, &x) != nil
}

func checkScheduledLaunchFile(dir string, start time.Time, hasActiveLease bool, now time.Time) (deferReason, skipReason string) {
	launchPath := filepath.Join(dir, supervisorLaunchFile)
	if !exists(launchPath) {
		return "", ""
	}
	var l supervisorLaunch
	if err := readJSONObjectStrict(launchPath, &l); err != nil || strings.TrimSpace(l.Task) == "" {
		return "", "malformed supervisor launch record"
	}
	if !start.IsZero() && now.Sub(start) >= 0 && now.Sub(start) < launchGrace {
		return "scheduled launch in progress", ""
	}
	if !hasActiveLease {
		return "", "launch unconfirmed"
	}
	return "", ""
}

func boundMatchesOrchestrator(bound *RecoveryEvidence, st OrchestratorState, currentBootID string, supState processRecordState, supPID int, supCreated string) bool {
	if !validRecoveryEvidenceStruct(bound) || st.Start.IsZero() || bound.SpanID != "" {
		return false
	}
	if inspectBoundLeaseProcess(bound, currentBootID) != processRecordDead {
		return false
	}
	if !bound.MetaStart.Equal(st.Start.UTC()) || !bound.AttemptStart.Equal(st.Start.UTC()) {
		return false
	}
	if st.Rounds != bound.Round {
		return false
	}
	if bound.SupervisorPresent {
		return supState == processRecordDead && supPID == bound.SupervisorPID && processCreatedTokensEqual(supCreated, bound.SupervisorCreated)
	}
	return supState == processRecordAbsent
}

func boundMatchesWorker(bound *RecoveryEvidence, m Meta, r Result, hasResult bool, sched Schedule, currentBootID string, supState processRecordState, supPID int, supCreated string) bool {
	if !validRecoveryEvidenceStruct(bound) || m.Start.IsZero() {
		return false
	}
	if inspectBoundLeaseProcess(bound, currentBootID) != processRecordDead {
		return false
	}
	if !bound.MetaStart.Equal(m.Start.UTC()) {
		return false
	}
	if m.Recovered != bound.RecoveredGen {
		return false
	}
	attStart, attSpan := workerAttemptIdentity(m, r, hasResult)
	if attStart.IsZero() || !bound.AttemptStart.Equal(attStart.UTC()) {
		return false
	}
	if bound.SpanID != attSpan || bound.SpanID != m.SpanID {
		return false
	}
	if m.Every != "" && sched.Rounds != bound.Round {
		return false
	}
	if bound.SupervisorPresent {
		return supState == processRecordDead && supPID == bound.SupervisorPID && processCreatedTokensEqual(supCreated, bound.SupervisorCreated)
	}
	return supState == processRecordAbsent
}

func checkWorkerHistoryAndArchives(dir string, m Meta, r Result, hasResult bool) (hasPriorAttempts bool, skipReason string) {
	historyPath := filepath.Join(dir, "history.json")
	if exists(historyPath) {
		var h History
		if err := readJSONObjectStrict(historyPath, &h); err != nil {
			return false, "malformed history record"
		}
		if len(h.Attempts) > 1 || len(h.Revisions) > 1 {
			hasPriorAttempts = true
		}
		if len(h.Attempts) > 0 {
			last := h.Attempts[len(h.Attempts)-1]
			if !last.Meta.Start.IsZero() && !last.Meta.Start.UTC().Equal(m.Start.UTC()) {
				return hasPriorAttempts, "inconsistent history record"
			}
			if last.Meta.SpanID != "" && m.SpanID != "" && last.Meta.SpanID != m.SpanID {
				return hasPriorAttempts, "inconsistent history record"
			}
		}
	}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasPrefix(e.Name(), "result.json.") {
				continue
			}
			hasPriorAttempts = true
			var arch Result
			if err := readJSONObjectStrict(filepath.Join(dir, e.Name()), &arch); err != nil {
				return true, "malformed archived result record"
			}
			if m.Every == "" && m.Recovered == 0 {
				if !arch.Start.IsZero() && arch.Start.UTC().After(m.Start.UTC()) {
					return true, "inconsistent archived result record"
				}
				if m.SpanID != "" && arch.SpanID != "" && m.SpanID == arch.SpanID {
					return true, "inconsistent archived result record"
				}
			}
			if hasResult && !arch.Start.IsZero() && !r.Start.IsZero() && arch.Start.UTC().After(r.Start.UTC()) {
				return true, "inconsistent archived result record"
			}
		}
	}
	if linRaw := strings.TrimSpace(m.Lineage); linRaw != "" {
		lin, err := time.Parse(time.RFC3339Nano, linRaw)
		if err != nil || m.Start.UTC().Before(lin.UTC()) {
			return true, "inconsistent run lineage"
		}
		if m.Start.UTC().After(lin.UTC()) {
			hasPriorAttempts = true
		}
	}
	return hasPriorAttempts, ""
}

func activeLeaseMatchesWorker(dir string, lease *RecoveryLease, m Meta, r Result, hasResult bool) bool {
	if !validRecoveryLeaseStruct(lease) || m.Start.IsZero() {
		return false
	}
	if lease.SpanID != m.SpanID {
		return false
	}
	if hasResult {
		if !workerResultMatchesMeta(m, r) {
			return false
		}
		if !lease.EnrolledLegacy && m.SpanID != "" && r.SpanID != m.SpanID {
			return false
		}
	}
	if m.Start.UTC().After(lease.AttemptStart) {
		return false
	}
	if m.Every == "" && hasResult && !r.End.IsZero() {
		return !r.Start.IsZero() && lease.AttemptStart.Equal(r.Start.UTC())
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
		if !lease.EnrolledLegacy && (sched.Rounds < lease.Round || sched.Rounds > lease.Round+1) {
			return false
		}
		if lease.EnrolledLegacy && sched.Rounds < lease.Round {
			return false
		}
		if lease.Interrupted && sched.Rounds > lease.Round {
			return false
		}
	}
	return matchedStart
}

func endedLeaseMatchesFinishedWorker(lease *RecoveryLease, m Meta, r Result, hasResult bool) bool {
	if !hasResult || !validRecoveryLeaseStruct(lease) || m.Start.IsZero() {
		return false
	}
	if lease.SpanID != m.SpanID {
		return false
	}
	if !workerResultMatchesMeta(m, r) {
		return false
	}
	if m.SpanID != "" && r.SpanID != m.SpanID {
		return false
	}
	if workerFinalAttemptSucceeded(r, true) {
		return false
	}
	if m.Start.UTC().After(lease.AttemptStart) {
		return false
	}
	if !r.Start.IsZero() {
		return lease.AttemptStart.Equal(r.Start.UTC())
	}
	return lease.AttemptStart.Equal(m.Start.UTC())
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
	if activeLease.SpanID != m.SpanID || (r.SpanID != "" && r.SpanID != m.SpanID) {
		return false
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

func pinAcceptedShutdownEvidence(dir, kind, name, bootID string, maxAttempts int, now time.Time, pinChild, pinLegacy bool, bound *RecoveryEvidence) {
	if bootID == "" || (!pinChild && !pinLegacy && bound == nil) {
		return
	}
	_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, ok bool) bool {
		if !ok && bound == nil {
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
		if bound != nil && cur.Bound == nil {
			cur.Bound = cloneRecoveryEvidence(bound)
			changed = true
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

func persistBoundRecoveryDisposition(dir, kind, name string, maxAttempts int, status, reason string, bound *RecoveryEvidence, now time.Time) {
	_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
		cur.Kind, cur.Name, cur.MaxAttempts = kind, name, maxAttempts
		if cur.FirstSeenAt.IsZero() {
			cur.FirstSeenAt = now
		}
		if bound != nil {
			cur.Bound = cloneRecoveryEvidence(bound)
		}
		if status != "" && !cur.Disabled {
			cur.Status, cur.Reason = status, reason
		}
		cur.UpdatedAt = now
		return true
	})
}

// clearRecoveryEvidenceForTerminalAction immediately retires any active lease,
// pinned cross-boot shutdown evidence, bound interruption evidence, or pending
// deferral when an explicit terminal action (stop, close, retire) settles an item.
func clearRecoveryEvidenceForTerminalAction(dir, reason string) {
	if !exists(recoveryRecordPath(dir)) {
		return
	}
	_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, ok bool) bool {
		if !ok {
			return false
		}
		if rec.Active == nil && rec.LastEnded == nil && rec.PendingLaunch == nil && rec.Bound == nil && rec.PendingKey == "" && rec.NextAttemptAt.IsZero() &&
			rec.Status != "held" && rec.Status != "deferred" && rec.Status != "active" && rec.Status != "enabled" {
			return false
		}
		rec.Active = nil
		rec.LastEnded = nil
		rec.PendingLaunch = nil
		rec.Bound = nil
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
		if !ok {
			return false
		}
		if rec.Active == nil {
			if rec.PendingLaunch != nil {
				rec.PendingLaunch = nil
				rec.UpdatedAt = recoveryNow()
				return true
			}
			return false
		}
		if rec.Active.Interrupted {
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
		rec.PendingLaunch = nil
		rec.Bound = nil
		rec.PendingKey = ""
		rec.NextAttemptAt = time.Time{}
		rec.UpdatedAt = now
		return true
	})
}

// resetRecoveryForOperatorRestart clears transient deferral/exhaustion state on
// an explicit operator rework, retry, amend, or orchestrator apply/resume.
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
		rec.PendingLaunch = nil
		rec.Bound = nil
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
	boundMismatch    bool
	attempt          int
}

func commitRecoveryAttemptBeforeLaunch(dir, kind, name, interruptionKey string, expectedBound *RecoveryEvidence, bootID, phase, spanID, reason string, attemptStart time.Time, round, maxAttempts int, now time.Time) (recoveryCommitSnapshot, error) {
	var snap recoveryCommitSnapshot
	bootID = strings.TrimSpace(bootID)
	if bootID == "" || attemptStart.IsZero() {
		return snap, fmt.Errorf("incomplete recovery launch identity")
	}
	_, err := updateRecoveryRecord(dir, func(rec *RecoveryRecord, ok bool) bool {
		snap.existed = ok
		snap.prev = cloneRecoveryRecord(*rec)
		if rec.Disabled {
			snap.disabled = true
			snap.disabledReason = rec.DisabledReason
			return false
		}
		if rec.Bound != nil && expectedBound != nil && rec.Bound.InterruptionKey != expectedBound.InterruptionKey {
			snap.boundMismatch = true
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
		rec.Active = nil
		rec.LastEnded = nil
		rec.Bound = nil
		// Record the process-less pending launch transition separately from
		// Active so an unconfirmed launch can never pose as a supervisor lease.
		rec.PendingLaunch = &RecoveryPendingLaunch{
			BootID:       bootID,
			AttemptStart: attemptStart.UTC(),
			SpanID:       spanID,
			Phase:        phase,
			Round:        round,
			CommittedAt:  now,
		}
		rec.Status, rec.Reason, rec.UpdatedAt = "recovered", reason, now
		appendRecoveryEvent(rec, now, "recovered", interruptionKey, rec.Attempts, bootID, reason)
		return true
	})
	return snap, err
}

func finalizeRecoveryAttemptAfterLaunch(dir string) {
	_, _ = updateRecoveryRecord(dir, func(rec *RecoveryRecord, ok bool) bool {
		if !ok || rec.PendingLaunch == nil {
			return false
		}
		if rec.Active != nil {
			rec.PendingLaunch = nil
			return true
		}
		if exists(filepath.Join(dir, supervisorExitFile)) {
			return false
		}
		pid, created := readSupervisorFileIdentity(dir)
		pending := *rec.PendingLaunch
		if pid <= 0 || !validProcessCreatedToken(created) || strings.TrimSpace(pending.BootID) == "" || pending.AttemptStart.IsZero() {
			return false
		}
		rec.PendingLaunch = nil
		rec.Active = &RecoveryLease{
			BootID:       pending.BootID,
			PID:          pid,
			Created:      created,
			AttemptStart: pending.AttemptStart,
			SpanID:       pending.SpanID,
			Phase:        pending.Phase,
			Round:        pending.Round,
			UpdatedAt:    recoveryNow(),
		}
		return true
	})
}

func rollbackRecoveryAttemptOnLaunchFailure(dir, kind, name, interruptionKey string, bound *RecoveryEvidence, bootID, failReason string, maxAttempts int, baseBackoff, maxBackoff time.Duration, now time.Time, snap recoveryCommitSnapshot, clearEvidence bool) {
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
		cur.PendingLaunch = nil
		if clearEvidence {
			cur.Active = nil
			cur.LastEnded = nil
			cur.Bound = nil
			cur.PendingKey = ""
			cur.NextAttemptAt = time.Time{}
			if !disabled {
				cur.Status, cur.Reason = "failed", failReason
			}
		} else {
			cur.Active = cloneRecoveryLease(snap.prev.Active)
			cur.LastEnded = cloneRecoveryLease(snap.prev.LastEnded)
			if bound != nil {
				cur.Bound = cloneRecoveryEvidence(bound)
			} else {
				cur.Bound = cloneRecoveryEvidence(snap.prev.Bound)
			}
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
	err := readJSONObjectStrict(recoveryHoldPath(), &h)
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

type orchestratorEvidenceEval struct {
	ok                bool
	skipReason        string
	bound             *RecoveryEvidence
	interruptionKey   string
	activeLease       *RecoveryLease
	activeInterrupted bool
	crossBootChild    bool
	wasMidRound       bool
	keepSameBootChild bool
}

func evaluateOrchestratorEvidence(dir, _ string, st OrchestratorState, repeat bool, rec RecoveryRecord, hasRec bool, supState processRecordState, supPID int, supCreated, bootID string, now time.Time) orchestratorEvidenceEval {
	var ev orchestratorEvidenceEval
	bootID = strings.TrimSpace(bootID)
	if bootID == "" {
		ev.skipReason = "host boot identity unavailable"
		return ev
	}
	if supervisorExitedRecordMalformed(dir) {
		ev.skipReason = "malformed supervisor exit record"
		return ev
	}
	rejectedLease := false
	if rec.Active != nil {
		if (rec.Active.AcceptedBootID == "" || rec.Active.AcceptedBootID == bootID) &&
			activeLeaseMatchesOrchestrator(rec.Active, st) &&
			leaseConsistentWithSupervisorFile(rec.Active, bootID, supState, supPID, supCreated) {
			ev.activeLease = rec.Active
		} else {
			rejectedLease = true
		}
	}
	ev.activeInterrupted = ev.activeLease != nil && ev.activeLease.Interrupted && isShutdownSignalName(ev.activeLease.Signal)
	if rec.Active == nil && rec.LastEnded != nil {
		endedMatches := leaseMatchesOrchestratorAttempt(rec.LastEnded, st) &&
			leaseConsistentWithSupervisorFile(rec.LastEnded, bootID, supState, supPID, supCreated) &&
			!(len(st.Attempts) > 0 && st.Attempts[len(st.Attempts)-1].Status == "succeeded")
		ev.crossBootChild = validCrossBootChildSignal(rec.LastEnded, time.Time{}, bootID, now, endedMatches)
		if !ev.crossBootChild {
			rejectedLease = true
			ev.keepSameBootChild = endedMatches &&
				rec.LastEnded.ChildSignaled &&
				isShutdownSignalName(rec.LastEnded.Signal) &&
				rec.LastEnded.BootID != "" &&
				rec.LastEnded.BootID == bootID &&
				!rec.LastEnded.UpdatedAt.IsZero() &&
				now.Sub(rec.LastEnded.UpdatedAt) >= 0 &&
				now.Sub(rec.LastEnded.UpdatedAt) <= sameBootShutdownWindow
			ev.skipReason = "historical failure"
			return ev
		}
	}
	if ev.activeLease == nil && !ev.crossBootChild {
		if hasRec && rec.Bound != nil {
			ev.skipReason = "bound recovery evidence mismatch"
			return ev
		}
		if !rejectedLease && rec.PendingLaunch != nil {
			ev.skipReason = "unconfirmed pending recovery launch"
			return ev
		}
		if !rejectedLease && !hasRec && supState == processRecordDead {
			ev.skipReason = "unenrolled legacy supervisor without recovery lease"
			return ev
		}
		if !repeat && st.State == "failed" {
			ev.skipReason = "historical failure"
			return ev
		}
		ev.skipReason = "not previously running"
		return ev
	}
	if !repeat && st.State == "failed" && !ev.crossBootChild && !ev.activeInterrupted {
		ev.skipReason = "historical failure"
		return ev
	}
	if hasRec && rec.Bound != nil {
		if !boundMatchesOrchestrator(rec.Bound, st, bootID, supState, supPID, supCreated) {
			ev.skipReason = "bound recovery evidence mismatch"
			return ev
		}
		switch rec.Bound.Source {
		case "active":
			if ev.activeLease == nil || ev.activeLease.BootID != rec.Bound.LeaseBootID ||
				ev.activeLease.PID != rec.Bound.LeasePID || !processCreatedTokensEqual(ev.activeLease.Created, rec.Bound.LeaseCreated) {
				ev.skipReason = "bound recovery evidence mismatch"
				return ev
			}
		case "child_signal":
			if !ev.crossBootChild || rec.LastEnded == nil || rec.LastEnded.BootID != rec.Bound.LeaseBootID ||
				rec.LastEnded.PID != rec.Bound.LeasePID || !processCreatedTokensEqual(rec.LastEnded.Created, rec.Bound.LeaseCreated) {
				ev.skipReason = "bound recovery evidence mismatch"
				return ev
			}
		default:
			ev.skipReason = "bound recovery evidence mismatch"
			return ev
		}
	}
	ev.wasMidRound = st.State == "running" ||
		(ev.activeLease != nil && ev.activeLease.Phase == "running") ||
		(ev.crossBootChild && rec.LastEnded != nil && rec.LastEnded.Phase == "running")
	if hasRec && rec.Bound != nil {
		ev.bound = cloneRecoveryEvidence(rec.Bound)
		ev.interruptionKey = ev.bound.InterruptionKey
		ev.ok = true
		return ev
	}
	keyRec := rec
	keyRec.Active = ev.activeLease
	if !ev.crossBootChild {
		keyRec.LastEnded = nil
	}
	ev.interruptionKey = orchestratorInterruptionKey(dir, st, keyRec, "")
	source := "active"
	var lease *RecoveryLease
	if ev.activeLease != nil {
		lease = ev.activeLease
	} else {
		source = "child_signal"
		lease = rec.LastEnded
	}
	supPresent := supState == processRecordDead
	supBoundPID, supBoundCreated := 0, ""
	if supPresent {
		supBoundPID, supBoundCreated = supPID, supCreated
	}
	ev.bound = &RecoveryEvidence{
		Source:            source,
		InterruptionKey:   ev.interruptionKey,
		ObservedBootID:    bootID,
		ObservedAt:        now,
		MetaStart:         st.Start.UTC(),
		AttemptStart:      st.Start.UTC(),
		Round:             st.Rounds,
		LeaseBootID:       lease.BootID,
		LeasePID:          lease.PID,
		LeaseCreated:      lease.Created,
		SupervisorPresent: supPresent,
		SupervisorPID:     supBoundPID,
		SupervisorCreated: supBoundCreated,
	}
	ev.ok = true
	return ev
}

type workerEvidenceEval struct {
	ok                 bool
	skipReason         string
	deferReason        string
	bound              *RecoveryEvidence
	interruptionKey    string
	activeLease        *RecoveryLease
	activeInterrupted  bool
	crossBootChild     bool
	legacyShutdown     bool
	keepSameBootChild  bool
	keepSameBootLegacy bool
}

func evaluateWorkerEvidence(dir, _ string, m Meta, r Result, hasResult bool, sched Schedule, rec RecoveryRecord, hasRec bool, supState processRecordState, supPID int, supCreated, bootID string, now time.Time) workerEvidenceEval {
	var ev workerEvidenceEval
	bootID = strings.TrimSpace(bootID)
	if bootID == "" {
		ev.skipReason = "host boot identity unavailable"
		return ev
	}
	if supervisorExitedRecordMalformed(dir) {
		ev.skipReason = "malformed supervisor exit record"
		return ev
	}
	if _, histSkip := checkWorkerHistoryAndArchives(dir, m, r, hasResult); histSkip != "" {
		ev.skipReason = histSkip
		return ev
	}
	rejectedLease := false
	if rec.Active != nil {
		if (rec.Active.AcceptedBootID == "" || rec.Active.AcceptedBootID == bootID) &&
			activeLeaseMatchesWorker(dir, rec.Active, m, r, hasResult) &&
			leaseConsistentWithSupervisorFile(rec.Active, bootID, supState, supPID, supCreated) {
			ev.activeLease = rec.Active
		} else {
			rejectedLease = true
		}
	}
	ev.activeInterrupted = ev.activeLease != nil && ev.activeLease.Interrupted && isShutdownSignalName(ev.activeLease.Signal)
	if rec.Active == nil && rec.LastEnded != nil {
		endedMatches := endedLeaseMatchesFinishedWorker(rec.LastEnded, m, r, hasResult) &&
			leaseConsistentWithSupervisorFile(rec.LastEnded, bootID, supState, supPID, supCreated)
		ev.crossBootChild = validCrossBootChildSignal(rec.LastEnded, r.End, bootID, now, endedMatches)
		if !ev.crossBootChild {
			rejectedLease = true
			ev.keepSameBootChild = endedMatches &&
				rec.LastEnded.ChildSignaled &&
				isShutdownSignalName(rec.LastEnded.Signal) &&
				rec.LastEnded.BootID != "" &&
				rec.LastEnded.BootID == bootID &&
				!rec.LastEnded.UpdatedAt.IsZero() &&
				now.Sub(rec.LastEnded.UpdatedAt) >= 0 &&
				now.Sub(rec.LastEnded.UpdatedAt) <= sameBootShutdownWindow
		}
	}
	ev.legacyShutdown = validEnrolledLegacyShutdown(dir, m, r, ev.activeLease, hasResult, bootID, now)

	if hasRec && rec.Bound != nil {
		if !boundMatchesWorker(rec.Bound, m, r, hasResult, sched, bootID, supState, supPID, supCreated) {
			ev.skipReason = "bound recovery evidence mismatch"
			return ev
		}
		switch rec.Bound.Source {
		case "active":
			if ev.activeLease == nil || ev.activeLease.BootID != rec.Bound.LeaseBootID ||
				ev.activeLease.PID != rec.Bound.LeasePID || !processCreatedTokensEqual(ev.activeLease.Created, rec.Bound.LeaseCreated) {
				ev.skipReason = "bound recovery evidence mismatch"
				return ev
			}
		case "child_signal":
			if !ev.crossBootChild || rec.LastEnded == nil || rec.LastEnded.BootID != rec.Bound.LeaseBootID ||
				rec.LastEnded.PID != rec.Bound.LeasePID || !processCreatedTokensEqual(rec.LastEnded.Created, rec.Bound.LeaseCreated) {
				if !hasResult {
					ev.skipReason = "uncertain admission without result record"
				} else {
					ev.skipReason = "historical failure"
				}
				return ev
			}
		default:
			ev.skipReason = "bound recovery evidence mismatch"
			return ev
		}
	}

	if hasResult && r.Stopped && !ev.legacyShutdown {
		ev.keepSameBootLegacy = ev.activeLease != nil &&
			ev.activeLease.EnrolledLegacy &&
			ev.activeLease.BootID != "" &&
			ev.activeLease.BootID == bootID &&
			!exists(filepath.Join(dir, "stop")) &&
			isShutdownSignalName(r.Signal) &&
			!r.End.IsZero() &&
			now.Sub(r.End) >= 0 &&
			now.Sub(r.End) <= sameBootShutdownWindow
		ev.skipReason = "stopped"
		return ev
	}

	if ev.activeLease == nil && !ev.crossBootChild {
		if !hasRec && !hasResult && supState == processRecordAbsent && !m.Start.IsZero() && now.Sub(m.Start) >= 0 && now.Sub(m.Start) < diedLaunchGrace {
			ev.deferReason = "within initial launch grace"
			return ev
		}
		if !rejectedLease && rec.PendingLaunch != nil {
			ev.skipReason = "unconfirmed pending recovery launch"
			return ev
		}
		if !rejectedLease && !hasRec && supState == processRecordDead {
			ev.skipReason = "unenrolled legacy supervisor without recovery lease"
			return ev
		}
		if !hasResult {
			ev.skipReason = "uncertain admission without result record"
			return ev
		}
		if m.Every == "" && !r.End.IsZero() {
			ev.skipReason = "historical failure"
			return ev
		}
		ev.skipReason = "no confirmed recovery lease"
		return ev
	}

	if m.Every != "" {
		if !sched.End.IsZero() && !(ev.legacyShutdown && sched.Reason == "stopped") {
			reason := "repeat ended"
			if sched.Reason != "" {
				reason += ": " + sched.Reason
			}
			ev.skipReason = reason
			return ev
		}
		if m.Until != "" {
			untilPath := filepath.Join(dir, "until-met.json")
			if exists(untilPath) {
				var met struct {
					Met    bool   `json:"met"`
					Reason string `json:"reason"`
				}
				if err := readJSONObjectStrict(untilPath, &met); err != nil {
					ev.skipReason = "malformed until-met record"
					return ev
				}
				if met.Met && met.Reason != "" {
					ev.skipReason = "until condition already met"
					return ev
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
				ev.skipReason = "invalid max_lifetime"
				return ev
			}
			if !now.Before(start.Add(life)) {
				ev.skipReason = "max_lifetime expired"
				return ev
			}
		}
	} else {
		activeResultInterrupted := ev.activeLease != nil && hasResult && r.Interrupted && isShutdownSignalName(r.Signal)
		if hasResult && !r.End.IsZero() && !activeResultInterrupted && !ev.legacyShutdown && !ev.activeInterrupted && !ev.crossBootChild {
			ev.skipReason = "historical failure"
			return ev
		}
		if !m.Start.IsZero() && m.Timeout > 0 && !now.Before(m.Start.Add(time.Duration(m.Timeout)*time.Minute)) {
			ev.skipReason = "timeout budget expired"
			return ev
		}
	}

	if m.Compacted || !exists(filepath.Join(dir, "wt")) {
		ev.skipReason = "worktree unavailable"
		return ev
	}

	if hasRec && rec.Bound != nil {
		ev.bound = cloneRecoveryEvidence(rec.Bound)
		ev.interruptionKey = ev.bound.InterruptionKey
		ev.ok = true
		return ev
	}

	keyRec := rec
	keyRec.Active = ev.activeLease
	if !ev.crossBootChild {
		keyRec.LastEnded = nil
	}
	ev.interruptionKey = workerInterruptionKey(m, r, keyRec, "")
	attStart, attSpan := workerAttemptIdentity(m, r, hasResult)
	round := 0
	if m.Every != "" {
		round = sched.Rounds
	}
	source := "active"
	var lease *RecoveryLease
	if ev.activeLease != nil {
		lease = ev.activeLease
	} else {
		source = "child_signal"
		lease = rec.LastEnded
	}
	supPresent := supState == processRecordDead
	supBoundPID, supBoundCreated := 0, ""
	if supPresent {
		supBoundPID, supBoundCreated = supPID, supCreated
	}
	ev.bound = &RecoveryEvidence{
		Source:            source,
		InterruptionKey:   ev.interruptionKey,
		ObservedBootID:    bootID,
		ObservedAt:        now,
		MetaStart:         m.Start.UTC(),
		AttemptStart:      attStart.UTC(),
		SpanID:            attSpan,
		Round:             round,
		RecoveredGen:      m.Recovered,
		LeaseBootID:       lease.BootID,
		LeasePID:          lease.PID,
		LeaseCreated:      lease.Created,
		SupervisorPresent: supPresent,
		SupervisorPID:     supBoundPID,
		SupervisorCreated: supBoundCreated,
	}
	ev.ok = true
	return ev
}

func liveOrchestratorHarnessExplained(ev orchestratorEvidenceEval, supState processRecordState, supPID int, supCreated string) bool {
	return ev.activeLease != nil &&
		ev.wasMidRound &&
		supState == processRecordDead &&
		supPID == ev.activeLease.PID &&
		processCreatedTokensEqual(supCreated, ev.activeLease.Created)
}

func liveWorkerHarnessExplained(ev workerEvidenceEval, m Meta, sched Schedule, supState processRecordState, supPID int, supCreated string) bool {
	return ev.activeLease != nil &&
		!ev.legacyShutdown &&
		supState == processRecordDead &&
		supPID == ev.activeLease.PID &&
		processCreatedTokensEqual(supCreated, ev.activeLease.Created) &&
		(m.Every == "" || ev.activeLease.Phase == "running" || sched.Next.IsZero())
}

type controlItemInspection struct {
	isLive               bool
	blockedProcessRecord bool
	deferredGrace        bool
	ok                   bool
	skipReason           string
	terminalReason       string
	bound                *RecoveryEvidence
	keepSameBootChild    bool
	keepSameBootLegacy   bool
	supLive              bool
	supPID               int
	supCreated           string
	liveStart            time.Time
	liveSpan             string
	livePhase            string
	liveRound            int
}

func inspectItemForControl(dir, kind, name string, rec RecoveryRecord, hasRec bool, bootID string, now time.Time) controlItemInspection {
	var out controlItemInspection
	supPath := filepath.Join(dir, "supervisor.json")
	hPath := filepath.Join(dir, "harness.json")
	supState, supPID, supCreated := inspectProcessRecord(supPath)
	out.supPID, out.supCreated = supPID, supCreated

	if kind == "orch" {
		spec, serr := LoadOrchestrator(name)
		var strictSt OrchestratorState
		stErr1 := readJSONObjectStrict(filepath.Join(dir, "state.json"), &strictSt)
		st, stErr2 := orchestratorState(name)
		if serr != nil {
			out.terminalReason = "unreadable orchestrator spec"
		} else if stErr1 != nil || stErr2 != nil || st.State == "broken" || st.Start.IsZero() || (st.Name != "" && st.Name != name) {
			out.terminalReason = "unreadable orchestrator state"
		} else if exists(filepath.Join(dir, "scope-owner.json")) {
			out.terminalReason = "scope-only registration"
		} else if exists(filepath.Join(dir, "stop")) {
			out.terminalReason = "explicit stop file present"
		} else if exists(filepath.Join(dir, "pause")) || st.State == "paused" {
			out.terminalReason = "paused"
		} else if exists(filepath.Join(dir, "handoff.json")) || st.State == "handed-off" {
			out.terminalReason = "handed-off"
		} else if st.State == "stopped" {
			out.terminalReason = "stopped"
		} else if st.State == "complete" {
			out.terminalReason = "complete"
		} else if IsSwarm(name) {
			if _, swSt, swErr := loadSwarm(name); swErr != nil {
				out.terminalReason = "unreadable swarm state"
			} else if swSt.Down {
				out.terminalReason = "swarm down"
			}
		} else if IsClimb(name) {
			if _, clSt, clErr := loadClimb(name); clErr != nil {
				out.terminalReason = "unreadable climb state"
			} else if clSt.Down || clSt.Stopped {
				out.terminalReason = "climb ended"
			}
		}
		var repeat bool
		var maxLifetime string
		if out.terminalReason == "" {
			if orchestratorHalted(dir, st.Start) {
				out.terminalReason = "halted"
			} else if (rec.Active != nil && rec.Active.Signal == "interrupt") || (rec.LastEnded != nil && rec.LastEnded.Signal == "interrupt") {
				out.terminalReason = "operator interrupt"
			} else {
				repeat, maxLifetime = orchestratorRepeatPolicy(dir, spec)
				if !repeat && st.Rounds > 0 && st.State == "waiting" && st.Deferred == "" {
					out.terminalReason = "complete"
				} else if maxLifetime != "" {
					if life, lerr := OrchestratorDuration(maxLifetime); lerr != nil || life <= 0 {
						out.terminalReason = "invalid max_lifetime"
					} else if !now.Before(st.Start.Add(life)) {
						out.terminalReason = "max_lifetime expired"
					}
				}
				if out.terminalReason == "" {
					if date, derr := time.Parse("2006-01-02", spec.Until); derr == nil && !now.Before(date) {
						out.terminalReason = "until deadline expired"
					}
				}
			}
		}
		recLive, recBlocked, recBlockReason := inspectRecoveryRecordProcesses(rec, bootID)
		if (supState == processRecordLiveNow && supervisorLive(dir)) || recLive {
			out.isLive = true
			out.supLive = supState == processRecordLiveNow && supervisorLive(dir)
			out.liveStart = st.Start
			out.livePhase = st.State
			if out.livePhase == "" {
				out.livePhase = "waiting"
			}
			out.liveRound = st.Rounds
			return out
		}
		hState, _, _ := inspectProcessRecord(hPath)
		if recBlocked || supState == processRecordMalformed || supState == processRecordAmbiguous || processRecordMayBeLive(supPath) ||
			hState == processRecordMalformed || hState == processRecordAmbiguous || (!processRecordLive(hPath) && processRecordMayBeLive(hPath)) {
			out.blockedProcessRecord = true
			if recBlockReason != "" {
				out.skipReason = recBlockReason
			} else {
				out.skipReason = "ambiguous or malformed process record"
			}
			return out
		}
		if schedDefer, schedSkip := checkScheduledLaunchFile(dir, st.Start, rec.Active != nil, now); schedDefer != "" {
			out.deferredGrace = true
			return out
		} else if schedSkip != "" && out.terminalReason == "" {
			out.terminalReason = schedSkip
		}
		if out.terminalReason != "" {
			out.skipReason = out.terminalReason
			return out
		}
		if w, werr := workspace.Named(workspaceOfRun(spec.WorkspaceName)); werr != nil || w.RequireHost(hostlabel.Self(os.Hostname)) != nil {
			out.skipReason = "workspace host boundary"
			return out
		}
		ev := evaluateOrchestratorEvidence(dir, name, st, repeat, rec, hasRec, supState, supPID, supCreated, bootID, now)
		if ev.ok && hState == processRecordLiveNow && !liveOrchestratorHarnessExplained(ev, supState, supPID, supCreated) {
			out.blockedProcessRecord = true
			out.skipReason = "unexplained live round harness; refusing duplicate launch"
			return out
		}
		out.ok = ev.ok
		out.bound = ev.bound
		out.skipReason = ev.skipReason
		out.keepSameBootChild = ev.keepSameBootChild
		return out
	}

	admPath := filepath.Join(dir, "admission.json")
	admState, _, _ := inspectProcessRecord(admPath)
	var m Meta
	mErr := readJSONObjectStrict(filepath.Join(dir, "meta.json"), &m)
	var r Result
	resErr := readJSONObjectStrict(filepath.Join(dir, "result.json"), &r)
	hasResult := resErr == nil
	var sched Schedule
	schedPath := filepath.Join(dir, "schedule.json")
	schedErr := error(nil)
	if m.Every != "" && exists(schedPath) {
		schedErr = readJSONObjectStrict(schedPath, &sched)
	}
	if mErr != nil || m.Start.IsZero() || strings.TrimSpace(m.Harness) == "" || (m.Name != "" && m.Name != name) {
		out.terminalReason = "unreadable run metadata"
	} else if m.Imported || m.Forward != nil {
		out.terminalReason = "non-local run record"
	} else if exists(queuePath(name)) {
		out.terminalReason = "queued or partial queue admission"
	} else if resErr != nil && !os.IsNotExist(resErr) {
		out.terminalReason = "malformed result record"
	} else if schedErr != nil {
		out.terminalReason = "malformed schedule record"
	} else if stopData, err := os.ReadFile(filepath.Join(dir, "stop")); err == nil {
		if string(stopData) == "amend" && !m.Start.IsZero() && now.Sub(m.Start) < launchGrace {
			out.deferredGrace = true
		} else {
			out.terminalReason = "explicit stop file present"
		}
	} else if hasResult && r.AdmissionFailed && r.Start.IsZero() {
		out.terminalReason = "admission failed"
	} else if hasResult && r.Start.IsZero() {
		out.terminalReason = "malformed result record"
	} else if hasResult && !workerResultMatchesMeta(m, r) {
		out.terminalReason = "inconsistent result record"
	} else if r.Closed() || r.SupersededBy != "" {
		out.terminalReason = "closed"
	} else if r.Signal == "interrupt" || (rec.Active != nil && rec.Active.Signal == "interrupt") || (rec.LastEnded != nil && rec.LastEnded.Signal == "interrupt") {
		out.terminalReason = "operator interrupt"
	} else if r.LaunchUnconfirmed || strings.HasPrefix(r.Error, "supervisor did not confirm launch") {
		out.terminalReason = "launch unconfirmed"
	} else if r.AdmissionFailed {
		out.terminalReason = "admission failed"
	} else if r.Halted || r.HaltEscalated || workerHalted(dir, r.Start) {
		out.terminalReason = "halted"
	} else if m.Every == "" && r.Timeout {
		out.terminalReason = "timed out"
	} else if r.NeedsReview {
		out.terminalReason = "waiting for review"
	} else if r.Outcome == OutcomeBlocked {
		out.terminalReason = "blocked"
	} else if r.Outcome == OutcomeNeedsDecision {
		out.terminalReason = "waiting for decision"
	} else if m.Every == "" && (r.Outcome == OutcomeDone || workerFinalAttemptSucceeded(r, hasResult) || (m.Parent != "" && hasResult && !r.End.IsZero() && r.Verdict != nil)) {
		out.terminalReason = "completed"
	} else if m.Parent == "" && m.Every == "" {
		if statusBytes, serr := os.ReadFile(filepath.Join(dir, "status.md")); serr == nil {
			if outcome, _, _ := ParseOutcome(string(statusBytes)); outcome != "" {
				out.terminalReason = "status.md already reached " + outcome
			}
		}
	}

	recLive, recBlocked, recBlockReason := inspectRecoveryRecordProcesses(rec, bootID)
	if admState == processRecordLiveNow || (supState == processRecordLiveNow && supervisorLive(dir)) || recLive {
		out.isLive = true
		out.supLive = supState == processRecordLiveNow && supervisorLive(dir)
		out.liveStart = m.Start
		if hasResult && workerResultMatchesMeta(m, r) {
			out.liveStart = r.Start
		}
		out.liveSpan = m.SpanID
		out.livePhase = "running"
		if m.Every != "" && !sched.Next.IsZero() && now.Before(sched.Next) {
			out.livePhase = "asleep"
		}
		out.liveRound = sched.Rounds
		return out
	}
	hState, _, _ := inspectProcessRecord(hPath)
	if recBlocked || admState == processRecordMalformed || admState == processRecordAmbiguous ||
		supState == processRecordMalformed || supState == processRecordAmbiguous || processRecordMayBeLive(supPath) ||
		hState == processRecordMalformed || hState == processRecordAmbiguous || (!processRecordLive(hPath) && processRecordMayBeLive(hPath)) {
		out.blockedProcessRecord = true
		if recBlockReason != "" {
			out.skipReason = recBlockReason
		} else {
			out.skipReason = "ambiguous or malformed process record"
		}
		return out
	}
	if schedDefer, schedSkip := checkScheduledLaunchFile(dir, m.Start, rec.Active != nil, now); schedDefer != "" {
		out.deferredGrace = true
		return out
	} else if schedSkip != "" && out.terminalReason == "" {
		out.terminalReason = schedSkip
	}
	if out.deferredGrace {
		return out
	}
	if out.terminalReason != "" {
		out.skipReason = out.terminalReason
		return out
	}
	if m.Swarm != "" {
		out.skipReason = "retry owned by swarm " + m.Swarm
		return out
	}
	if w, werr := workspace.Named(workspaceOfRun(m.WorkspaceName)); werr != nil || w.RequireHost(hostlabel.Self(os.Hostname)) != nil {
		out.skipReason = "workspace host boundary"
		return out
	}
	ev := evaluateWorkerEvidence(dir, name, m, r, hasResult, sched, rec, hasRec, supState, supPID, supCreated, bootID, now)
	if ev.deferReason != "" {
		out.deferredGrace = true
		return out
	}
	if ev.ok && hState == processRecordLiveNow && !liveWorkerHarnessExplained(ev, m, sched, supState, supPID, supCreated) {
		out.blockedProcessRecord = true
		out.skipReason = "unexplained live harness process; refusing duplicate launch"
		return out
	}
	out.ok = ev.ok
	out.bound = ev.bound
	out.skipReason = ev.skipReason
	out.keepSameBootChild = ev.keepSameBootChild
	out.keepSameBootLegacy = ev.keepSameBootLegacy
	return out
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
	unlockDir, err := lockDirectory(dir)
	if err != nil {
		return RecoveryRecord{}, err
	}
	defer unlockDir()
	rec, hasRec, recErr := loadRecoveryRecordState(dir, kind, name)
	if recErr != nil {
		return RecoveryRecord{}, fmt.Errorf("malformed recovery record for %s: %w", target, recErr)
	}
	now := recoveryNow()
	boot := hostBootID()
	ctl := inspectItemForControl(dir, kind, name, rec, hasRec, boot, now)

	rec.Kind, rec.Name = kind, name
	if rec.FirstSeenAt.IsZero() {
		rec.FirstSeenAt = now
	}
	if disable {
		if !ctl.isLive && !ctl.blockedProcessRecord && !ctl.deferredGrace {
			if ctl.ok {
				if rec.Bound == nil && ctl.bound != nil && (ctl.bound.InterruptionKey == "" || ctl.bound.InterruptionKey != rec.LastInterruptionKey) {
					rec.Bound = cloneRecoveryEvidence(ctl.bound)
				}
			} else {
				if !ctl.keepSameBootLegacy {
					rec.Active = nil
				}
				if !ctl.keepSameBootChild {
					rec.LastEnded = nil
				}
				rec.PendingLaunch = nil
				rec.Bound = nil
				rec.PendingKey = ""
			}
		}
		rec.Disabled = true
		rec.DisabledReason = scrubRecoveryReason(reason, dir)
		if rec.DisabledReason == "" {
			rec.DisabledReason = "disabled by operator"
		}
		rec.Status = "disabled"
		rec.Reason = rec.DisabledReason
		rec.NextAttemptAt = time.Time{}
		appendRecoveryEvent(&rec, now, "disabled", "", rec.Attempts, boot, rec.DisabledReason)
	} else {
		rec.Disabled = false
		rec.DisabledReason = ""
		rec.NextAttemptAt = time.Time{}
		evNote := "recovery enabled by operator"
		if reset {
			evNote = "recovery enabled and attempt counter reset by operator"
		}
		if ctl.isLive {
			if ctl.terminalReason != "" {
				rec.Active = nil
				rec.LastEnded = nil
				rec.PendingLaunch = nil
				rec.Bound = nil
				rec.PendingKey = ""
				if reset {
					rec.Attempts = 0
				}
				rec.Status = "skipped"
				rec.Reason = scrubRecoveryReason(ctl.terminalReason, dir)
			} else {
				if rec.Active == nil && ctl.supLive && ctl.supPID > 0 && isAuthoritativeProcessCreatedToken(ctl.supCreated) && strings.TrimSpace(boot) != "" && canEnrollPreUpgradeRecord(rec, hasRec) {
					rec.Active = &RecoveryLease{
						BootID:         strings.TrimSpace(boot),
						PID:            ctl.supPID,
						Created:        ctl.supCreated,
						AttemptStart:   ctl.liveStart.UTC(),
						SpanID:         ctl.liveSpan,
						Phase:          ctl.livePhase,
						Round:          ctl.liveRound,
						UpdatedAt:      now,
						EnrolledLegacy: true,
					}
				}
				rec.PendingLaunch = nil
				rec.Bound = nil
				if reset {
					rec.Attempts = 0
					rec.PendingKey = ""
				}
				if rec.Attempts > 0 {
					rec.Status = "recovered"
					rec.Reason = "recovery re-enabled by operator"
				} else {
					rec.Status = "active"
					rec.Reason = ""
				}
			}
		} else if ctl.blockedProcessRecord || ctl.deferredGrace {
			if reset {
				rec.Attempts = 0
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
		} else if !ctl.ok || (ctl.bound != nil && ctl.bound.InterruptionKey != "" && ctl.bound.InterruptionKey == rec.LastInterruptionKey) {
			if !ctl.keepSameBootLegacy {
				rec.Active = nil
			}
			if !ctl.keepSameBootChild {
				rec.LastEnded = nil
			}
			rec.PendingLaunch = nil
			rec.Bound = nil
			rec.PendingKey = ""
			if reset {
				rec.Attempts = 0
			}
			skipWhy := ctl.skipReason
			if ctl.ok {
				skipWhy = "interruption already recovered"
			}
			rec.Status = "skipped"
			rec.Reason = scrubRecoveryReason(skipWhy, dir)
		} else {
			if ctl.bound != nil {
				rec.Bound = cloneRecoveryEvidence(ctl.bound)
			}
			if reset {
				rec.Attempts = 0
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
		}
		appendRecoveryEvent(&rec, now, "enabled", "", rec.Attempts, boot, evNote)
	}
	rec.UpdatedAt = now
	if err := saveRecoveryRecord(dir, &rec); err != nil {
		return rec, err
	}
	return rec, nil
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
	name := filepath.Base(dir)
	var m Meta
	if readJSONObjectStrict(filepath.Join(dir, "meta.json"), &m) != nil || m.Imported || m.Forward != nil || m.Start.IsZero() || (m.Name != "" && m.Name != name) {
		return false
	}
	if !workerResultMatchesMeta(m, r) {
		return false
	}
	if m.Every == "" && (workerFinalAttemptSucceeded(r, true) || r.Outcome == OutcomeDone || r.Outcome == OutcomeBlocked || r.Outcome == OutcomeNeedsDecision) {
		return false
	}
	if r.Closed() || r.SupersededBy != "" || r.Halted || r.HaltEscalated || r.Signal == "interrupt" || (m.Every == "" && r.Timeout) || r.NeedsReview || r.LaunchUnconfirmed || r.AdmissionFailed {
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
	rec, ok, recErr := loadRecoveryRecordState(dir, "run", name)
	if recErr != nil || !ok || rec.Disabled {
		return false
	}
	switch rec.Status {
	case "exhausted", "skipped", "failed", "disabled":
		return false
	}
	if rec.Attempts >= policy.Recovery.MaxAttemptsOrDefault() {
		return false
	}
	bootID := hostBootID()
	if _, blocked, _ := inspectRecoveryRecordProcesses(rec, bootID); blocked {
		return false
	}
	now := recoveryNow()
	if rec.PendingLaunch != nil && !rec.PendingLaunch.CommittedAt.IsZero() &&
		!now.Before(rec.PendingLaunch.CommittedAt) && now.Sub(rec.PendingLaunch.CommittedAt) < launchGrace {
		return true
	}
	admState, _, _ := inspectProcessRecord(filepath.Join(dir, "admission.json"))
	if admState == processRecordLiveNow || admState == processRecordMalformed || admState == processRecordAmbiguous {
		return false
	}
	supState, supPID, supCreated := inspectProcessRecord(filepath.Join(dir, "supervisor.json"))
	if supState == processRecordLiveNow || supState == processRecordMalformed || supState == processRecordAmbiguous {
		return false
	}
	hState, _, _ := inspectProcessRecord(filepath.Join(dir, "harness.json"))
	if hState == processRecordMalformed || hState == processRecordAmbiguous {
		return false
	}
	var sched Schedule
	if m.Every != "" {
		schedPath := filepath.Join(dir, "schedule.json")
		if exists(schedPath) && readJSONObjectStrict(schedPath, &sched) != nil {
			return false
		}
	}
	if _, schedSkip := checkScheduledLaunchFile(dir, m.Start, rec.Active != nil, now); schedSkip != "" {
		return false
	}
	ev := evaluateWorkerEvidence(dir, name, m, r, true, sched, rec, true, supState, supPID, supCreated, bootID, now)
	if !ev.ok {
		return false
	}
	if hState == processRecordLiveNow && !liveWorkerHarnessExplained(ev, m, sched, supState, supPID, supCreated) {
		return false
	}
	if ev.interruptionKey != "" && ev.interruptionKey == rec.LastInterruptionKey {
		return false
	}
	return true
}

func queueDirBlocksAdmissionOverwrite(dir string) bool {
	supPath := filepath.Join(dir, "supervisor.json")
	admPath := filepath.Join(dir, "admission.json")
	hPath := filepath.Join(dir, "harness.json")
	return processRecordMayBeLive(admPath) ||
		processRecordBlocksLaunch(admPath) ||
		processRecordMayBeLive(supPath) ||
		processRecordBlocksLaunch(supPath) ||
		processRecordMayBeLive(hPath) ||
		processRecordBlocksLaunch(hPath) ||
		exists(filepath.Join(dir, supervisorLaunchFile)) ||
		recoveryRecordBlocksLaunch(dir) ||
		exists(recoveryRecordPath(dir))
}

func queueMayKillLiveHarness(dir string) bool {
	if exists(filepath.Join(dir, supervisorLaunchFile)) {
		return false
	}
	name := filepath.Base(dir)
	isOrch := orchestratorStateDir(name)
	expectedKind, expectedName := "run", name
	if isOrch {
		expectedKind = "orch"
		expectedName = strings.TrimPrefix(name, "orch-")
	}
	rec, hasRec, recErr := loadRecoveryRecordState(dir, expectedKind, expectedName)
	if recErr != nil {
		return false
	}
	now := recoveryNow()
	if !hasRec {
		if _, herr := CurrentRecoveryHold(now); herr != nil {
			return false
		}
		return true
	}
	if rec.Disabled || rec.Status == "disabled" || rec.Status == "held" || rec.PendingLaunch != nil {
		return false
	}
	if hold, herr := CurrentRecoveryHold(now); herr != nil || hold != nil {
		return false
	}
	policy, perr := recoveryPolicy()
	if perr != nil || !policy.Recovery.EnabledOrDefault() {
		return false
	}
	bootID := strings.TrimSpace(hostBootID())
	if bootID == "" {
		return false
	}
	if _, blocked, _ := inspectRecoveryRecordProcesses(rec, bootID); blocked {
		return false
	}
	supState, supPID, supCreated := inspectProcessRecord(filepath.Join(dir, "supervisor.json"))
	if supState != processRecordDead {
		return false
	}
	if isOrch {
		spec, err := LoadOrchestrator(expectedName)
		if err != nil || exists(filepath.Join(dir, "scope-owner.json")) ||
			exists(filepath.Join(dir, "stop")) || exists(filepath.Join(dir, "pause")) || exists(filepath.Join(dir, "handoff.json")) {
			return false
		}
		var strictSt OrchestratorState
		st, stErr := orchestratorState(expectedName)
		if readJSONObjectStrict(filepath.Join(dir, "state.json"), &strictSt) != nil || stErr != nil ||
			st.State == "broken" || st.Start.IsZero() || (st.Name != "" && st.Name != expectedName) ||
			st.State == "paused" || st.State == "handed-off" || st.State == "stopped" || st.State == "complete" {
			return false
		}
		repeat, _ := orchestratorRepeatPolicy(dir, spec)
		ev := evaluateOrchestratorEvidence(dir, expectedName, st, repeat, rec, true, supState, supPID, supCreated, bootID, now)
		return ev.ok && liveOrchestratorHarnessExplained(ev, supState, supPID, supCreated)
	}
	var m Meta
	if readJSONObjectStrict(filepath.Join(dir, "meta.json"), &m) != nil ||
		m.Start.IsZero() || strings.TrimSpace(m.Harness) == "" || (m.Name != "" && m.Name != expectedName) ||
		m.Imported || m.Forward != nil || m.Swarm != "" || exists(queuePath(expectedName)) || exists(filepath.Join(dir, "stop")) {
		return false
	}
	var r Result
	resErr := readJSONObjectStrict(filepath.Join(dir, "result.json"), &r)
	if resErr != nil && !os.IsNotExist(resErr) {
		return false
	}
	hasResult := resErr == nil
	if hasResult && (r.Start.IsZero() || !workerResultMatchesMeta(m, r)) {
		return false
	}
	var sched Schedule
	if m.Every != "" {
		schedPath := filepath.Join(dir, "schedule.json")
		if exists(schedPath) && readJSONObjectStrict(schedPath, &sched) != nil {
			return false
		}
	}
	ev := evaluateWorkerEvidence(dir, expectedName, m, r, hasResult, sched, rec, true, supState, supPID, supCreated, bootID, now)
	return ev.ok && liveWorkerHarnessExplained(ev, m, sched, supState, supPID, supCreated)
}

func queueReapOrUnlinkHarness(dir string) error {
	supPath := filepath.Join(dir, "supervisor.json")
	admPath := filepath.Join(dir, "admission.json")
	hPath := filepath.Join(dir, "harness.json")
	if !exists(hPath) ||
		processRecordMayBeLive(supPath) ||
		processRecordMayBeLive(admPath) ||
		processRecordBlocksLaunch(supPath) ||
		processRecordBlocksLaunch(admPath) ||
		processRecordUnknownOrMalformed(hPath) ||
		exists(filepath.Join(dir, supervisorLaunchFile)) ||
		recoveryRecordBlocksLaunch(dir) {
		return nil
	}
	unlockDir, err := lockDirectory(dir)
	if err != nil {
		return nil
	}
	defer unlockDir()
	if processRecordMayBeLive(supPath) ||
		processRecordMayBeLive(admPath) ||
		processRecordBlocksLaunch(supPath) ||
		processRecordBlocksLaunch(admPath) ||
		processRecordUnknownOrMalformed(hPath) ||
		exists(filepath.Join(dir, supervisorLaunchFile)) ||
		recoveryRecordBlocksLaunch(dir) {
		return nil
	}
	hState, _, _ := inspectProcessRecord(hPath)
	switch hState {
	case processRecordAbsent, processRecordMalformed, processRecordAmbiguous:
		return nil
	case processRecordDead:
		if !processRecordUnknownOrMalformed(hPath) && !processRecordMayBeLive(hPath) {
			_ = os.Remove(hPath)
		}
		return nil
	case processRecordLiveNow:
		if !queueMayKillLiveHarness(dir) {
			return nil
		}
		if err := stopHarness(dir); err != nil {
			return err
		}
		deadline := time.Now().Add(orphanHarnessReapWait)
		for {
			curState, _, _ := inspectProcessRecord(hPath)
			if curState == processRecordDead && !processRecordUnknownOrMalformed(hPath) && !processRecordMayBeLive(hPath) {
				_ = os.Remove(hPath)
				return nil
			}
			if curState == processRecordAbsent || curState == processRecordMalformed || curState == processRecordAmbiguous || time.Now().After(deadline) {
				return nil
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	return nil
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

	// Resolve lazily, only for eligible items, and share the result across both
	// orchestrators and workers. The next sweep always probes afresh.
	networkChecked, networkOnline := false, false
	networkReady := func() bool {
		if !networkChecked {
			networkOnline = recoveryNetworkReady(ctx)
			networkChecked = true
		}
		return networkOnline
	}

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
		item, err := reconcileOrchestrator(ctx, name, policy, hold, bootID, now, dryRun, networkReady)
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
		item, err := reconcileWorker(ctx, name, policy, hold, bootID, now, dryRun, networkReady)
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

// reapOrphanedHarness terminates a harness whose leased supervisor is confirmed
// dead in both supervisor.json and kernel process inspection, and waits for
// kernel exit confirmation before allowing any relaunch.
func reapOrphanedHarness(ctx context.Context, dir string, expectedLease *RecoveryLease, currentBootID string) (bool, error) {
	supPath := filepath.Join(dir, "supervisor.json")
	if processRecordBlocksLaunch(supPath) || processRecordBlocksLaunch(filepath.Join(dir, "admission.json")) || recoveryRecordBlocksLaunch(dir) {
		return false, fmt.Errorf("active, ambiguous, or malformed process record; refusing duplicate launch")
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
	supState, supPID, supCreated := inspectProcessRecord(supPath)
	if expectedLease == nil || inspectLeaseProcess(expectedLease, currentBootID) != processRecordDead ||
		supState != processRecordDead || supPID != expectedLease.PID || !processCreatedTokensEqual(supCreated, expectedLease.Created) {
		return false, fmt.Errorf("unexplained live harness process; refusing duplicate launch")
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

func liveOrchestratorEligibleForEnrollment(dir, name string, spec OrchestratorSpec, st OrchestratorState, now time.Time) bool {
	if exists(filepath.Join(dir, "stop")) || exists(filepath.Join(dir, "pause")) || st.State == "paused" ||
		exists(filepath.Join(dir, "handoff.json")) || st.State == "handed-off" ||
		st.State == "stopped" || st.State == "complete" || orchestratorHalted(dir, st.Start) {
		return false
	}
	if IsSwarm(name) {
		if _, swSt, err := loadSwarm(name); err != nil || swSt.Down {
			return false
		}
	}
	if IsClimb(name) {
		if _, clSt, err := loadClimb(name); err != nil || clSt.Down || clSt.Stopped {
			return false
		}
	}
	repeat, maxLifetime := orchestratorRepeatPolicy(dir, spec)
	if !repeat && st.Rounds > 0 && st.State == "waiting" && st.Deferred == "" {
		return false
	}
	if maxLifetime != "" {
		if life, err := OrchestratorDuration(maxLifetime); err != nil || life <= 0 || !now.Before(st.Start.Add(life)) {
			return false
		}
	}
	if date, err := time.Parse("2006-01-02", spec.Until); err == nil && !now.Before(date) {
		return false
	}
	return true
}

func liveWorkerEligibleForEnrollment(dir string, m Meta, now time.Time) bool {
	if exists(filepath.Join(dir, "stop")) || m.Compacted || !exists(filepath.Join(dir, "wt")) {
		return false
	}
	var r Result
	resErr := readJSONObjectStrict(filepath.Join(dir, "result.json"), &r)
	if resErr != nil && !os.IsNotExist(resErr) {
		return false
	}
	hasResult := resErr == nil
	if hasResult {
		if r.Start.IsZero() || !workerResultMatchesMeta(m, r) || r.Closed() || r.SupersededBy != "" ||
			r.Stopped || r.Signal == "interrupt" || r.LaunchUnconfirmed ||
			strings.HasPrefix(r.Error, "supervisor did not confirm launch") ||
			r.AdmissionFailed || r.Halted || r.HaltEscalated || workerHalted(dir, r.Start) ||
			r.NeedsReview || r.Outcome == OutcomeBlocked || r.Outcome == OutcomeNeedsDecision {
			return false
		}
		if m.Every == "" && (r.Timeout || r.Outcome == OutcomeDone || workerFinalAttemptSucceeded(r, true) || (m.Parent != "" && !r.End.IsZero() && r.Verdict != nil)) {
			return false
		}
	}
	if m.Parent == "" && m.Every == "" {
		if statusBytes, err := os.ReadFile(filepath.Join(dir, "status.md")); err == nil {
			if outcome, _, _ := ParseOutcome(string(statusBytes)); outcome != "" {
				return false
			}
		}
	}
	return true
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

func reconcileOrchestrator(ctx context.Context, name string, policy Config, hold *RecoveryHold, bootID string, now time.Time, dryRun bool, networkReady func() bool) (RecoveryItem, error) {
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
		if hasRec && rec.PendingLaunch != nil && rec.Active == nil && !dryRun {
			finalizeRecoveryAttemptAfterLaunch(dir)
			rec, hasRec, recErr = loadRecoveryRecordStateLocked(dir, "orch", name)
			if recErr != nil {
				item.Action, item.Reason = "skipped", "malformed recovery record"
				return item, nil
			}
			rec.Kind, rec.Name, rec.MaxAttempts = "orch", name, maxAttempts
		}
		if canEnrollPreUpgradeRecord(rec, hasRec) && liveOrchestratorEligibleForEnrollment(dir, name, spec, st, now) {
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
	if _, recBlocked, recReason := inspectRecoveryRecordProcesses(rec, bootID); recBlocked {
		item.Action, item.Reason = "skipped", recReason
		return item, nil
	}
	schedDefer, schedSkip := checkScheduledLaunchFile(dir, st.Start, rec.Active != nil, now)
	if schedDefer != "" {
		item.Action, item.Reason = "deferred", schedDefer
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

	keepSameBootChild := false
	markSkipped := func(reason string) (RecoveryItem, error) {
		item.Action, item.Reason = "skipped", scrubRecoveryReason(reason, dir)
		if !dryRun && exists(recoveryRecordPath(dir)) {
			_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, ok bool) bool {
				if !ok || processRecordBlocksLaunch(supPath) {
					return false
				}
				if _, blocked, _ := inspectRecoveryRecordProcesses(*cur, bootID); blocked {
					return false
				}
				keepChild := keepSameBootChild && reason == "historical failure" &&
					cur.LastEnded != nil && cur.LastEnded.ChildSignaled &&
					isShutdownSignalName(cur.LastEnded.Signal) &&
					cur.LastEnded.BootID == bootID &&
					!cur.LastEnded.UpdatedAt.IsZero() &&
					now.Sub(cur.LastEnded.UpdatedAt) >= 0 &&
					now.Sub(cur.LastEnded.UpdatedAt) <= sameBootShutdownWindow
				if cur.Active == nil && cur.PendingLaunch == nil && cur.Bound == nil && (cur.LastEnded == nil || keepChild) &&
					cur.Status != "deferred" && cur.Status != "held" && cur.Status != "enabled" && cur.Status != "exhausted" {
					return false
				}
				cur.Active = nil
				cur.PendingLaunch = nil
				cur.Bound = nil
				if !keepChild {
					cur.LastEnded = nil
				}
				cur.PendingKey = ""
				cur.NextAttemptAt = time.Time{}
				if !cur.Disabled {
					cur.Status = "skipped"
					cur.Reason = item.Reason
				}
				if !keepChild {
					appendRecoveryEvent(cur, now, "skipped", "", cur.Attempts, bootID, item.Reason)
				}
				cur.UpdatedAt = now
				return true
			})
		}
		return item, nil
	}

	if schedSkip != "" {
		return markSkipped(schedSkip)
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

	ev := evaluateOrchestratorEvidence(dir, name, st, repeat, rec, hasRec, supState, supPID, supCreated, bootID, now)
	keepSameBootChild = ev.keepSameBootChild
	if !ev.ok {
		return markSkipped(ev.skipReason)
	}
	if hState == processRecordLiveNow && !liveOrchestratorHarnessExplained(ev, supState, supPID, supCreated) {
		item.Action, item.Reason = "skipped", "unexplained live round harness; refusing duplicate launch"
		return item, nil
	}

	if w, err := workspace.Named(workspaceOfRun(spec.WorkspaceName)); err != nil || w.RequireHost(hostlabel.Self(os.Hostname)) != nil {
		return markSkipped("workspace host boundary")
	}

	bound := ev.bound
	interruptionKey := ev.interruptionKey
	if interruptionKey != "" && interruptionKey == rec.LastInterruptionKey {
		item.Action, item.Reason = "skipped", "interruption already recovered"
		return item, nil
	}
	if !dryRun && ev.crossBootChild && rec.LastEnded != nil && rec.LastEnded.AcceptedBootID != bootID {
		pinAcceptedShutdownEvidence(dir, "orch", name, bootID, maxAttempts, now, true, false, bound)
		rec.LastEnded.AcceptedBootID = bootID
		if rec.LastEnded.AcceptedAt.IsZero() {
			rec.LastEnded.AcceptedAt = now
		}
		if rec.Bound == nil {
			rec.Bound = cloneRecoveryEvidence(bound)
		}
	}

	if rec.Disabled {
		if !dryRun && rec.Bound == nil {
			persistBoundRecoveryDisposition(dir, "orch", name, maxAttempts, "", "", bound, now)
		}
		item.Action, item.Reason = "disabled", rec.DisabledReason
		if item.Reason == "" {
			item.Reason = "disabled by operator"
		}
		return item, nil
	}
	if !policy.Recovery.EnabledOrDefault() {
		if !dryRun && rec.Bound == nil {
			persistBoundRecoveryDisposition(dir, "orch", name, maxAttempts, "deferred", "recovery disabled in dispatch.toml", bound, now)
		}
		item.Action, item.Reason = "disabled", "recovery disabled in dispatch.toml"
		return item, nil
	}
	if hold != nil {
		reason := "host recovery hold: " + hold.Reason
		item.Action, item.Reason = "held", scrubRecoveryReason(reason, dir)
		if !dryRun {
			persistBoundRecoveryDisposition(dir, "orch", name, maxAttempts, "held", item.Reason, bound, now)
		}
		return item, nil
	}

	if rec.Attempts >= maxAttempts {
		reason := fmt.Sprintf("recovery attempts exhausted (%d/%d)", rec.Attempts, maxAttempts)
		wasAlreadyExhausted := rec.Status == "exhausted" && rec.Bound != nil && rec.Bound.InterruptionKey == interruptionKey
		if !dryRun && wasAlreadyExhausted {
			item.Action, item.Reason, item.Attempt = "skipped", reason, rec.Attempts
			return item, nil
		}
		item.Action, item.Reason, item.Attempt = "exhausted", reason, rec.Attempts
		if !dryRun {
			_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
				if processRecordBlocksLaunch(supPath) {
					return false
				}
				if _, blocked, _ := inspectRecoveryRecordProcesses(*cur, bootID); blocked {
					return false
				}
				cur.Kind, cur.Name, cur.MaxAttempts = "orch", name, maxAttempts
				if cur.FirstSeenAt.IsZero() {
					cur.FirstSeenAt = now
				}
				if !cur.Disabled {
					cur.Status, cur.Reason = "exhausted", reason
				}
				cur.Bound = cloneRecoveryEvidence(bound)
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
			base := rec.LastRecoveredAt
			if base.IsZero() {
				base = now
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
					cur.Bound = cloneRecoveryEvidence(bound)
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

	if !networkReady() {
		item.Action, item.Reason = "deferred", "waiting for network"
		if !dryRun {
			persistBoundRecoveryDisposition(dir, "orch", name, maxAttempts, "deferred", item.Reason, bound, now)
		}
		return item, nil
	}

	wasMidRound := ev.wasMidRound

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

	reaped, err := reapOrphanedHarness(ctx, dir, ev.activeLease, bootID)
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
			cur.Bound = cloneRecoveryEvidence(bound)
			if !cur.Disabled {
				cur.Status, cur.Reason = "deferred", reason
			}
			cur.UpdatedAt = now
			appendRecoveryEvent(cur, now, "deferred", interruptionKey, cur.Attempts+1, bootID, reason)
			return true
		})
		return item, nil
	}

	// Re-check control markers, bound evidence, and commit the recovery attempt
	// transition under root -> directory lock before launching the detached
	// supervisor so a fast supervisor calling recordRecoveryActive /
	// finishRecoveryActive / markRecoveryInterrupted never loses Attempts or
	// LastInterruptionKey, and no concurrent change can launch mismatched work.
	unlock, err := lockRoot()
	if err != nil {
		return item, err
	}
	if processRecordBlocksLaunch(supPath) || processRecordBlocksLaunch(hPath) || recoveryRecordBlocksLaunch(dir) {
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
		persistBoundRecoveryDisposition(dir, "orch", name, maxAttempts, "held", item.Reason, bound, now)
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
		return markSkipped("state changed before launch")
	}
	latestRec, hasLatestRec, latestRecErr := loadRecoveryRecordStateLocked(dir, "orch", name)
	if latestRecErr != nil {
		unlock()
		item.Action, item.Reason = "skipped", "malformed recovery record"
		return item, nil
	}
	if _, blocked, blockReason := inspectRecoveryRecordProcesses(latestRec, bootID); blocked {
		unlock()
		item.Action, item.Reason = "skipped", blockReason
		return item, nil
	}
	if latestSchedDefer, latestSchedSkip := checkScheduledLaunchFile(dir, latestSt.Start, latestRec.Active != nil, now); latestSchedDefer != "" || latestSchedSkip != "" {
		unlock()
		if latestSchedDefer != "" {
			item.Action, item.Reason = "deferred", latestSchedDefer
			return item, nil
		}
		return markSkipped(latestSchedSkip)
	}
	if (latestRec.Active != nil && latestRec.Active.Signal == "interrupt") || (latestRec.LastEnded != nil && latestRec.LastEnded.Signal == "interrupt") {
		unlock()
		return markSkipped("operator interrupt")
	}
	latestSupState, latestSupPID, latestSupCreated := inspectProcessRecord(supPath)
	if !boundMatchesOrchestrator(bound, latestSt, bootID, latestSupState, latestSupPID, latestSupCreated) {
		unlock()
		return markSkipped("bound recovery evidence mismatch")
	}
	launchEv := evaluateOrchestratorEvidence(dir, name, latestSt, repeat, latestRec, hasLatestRec, latestSupState, latestSupPID, latestSupCreated, bootID, now)
	keepSameBootChild = launchEv.keepSameBootChild
	if !launchEv.ok {
		unlock()
		return markSkipped(launchEv.skipReason)
	}
	if launchEv.interruptionKey != interruptionKey {
		unlock()
		return markSkipped("state changed before launch")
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
	snap, commitErr := commitRecoveryAttemptBeforeLaunch(dir, "orch", name, interruptionKey, bound, bootID, phase, "", reason, latestSt.Start.UTC(), latestSt.Rounds, maxAttempts, now)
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
	if snap.boundMismatch {
		unlock()
		return markSkipped("bound recovery evidence mismatch")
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
	if launchEv.crossBootChild && latestSt.State == "failed" {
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
		rollbackRecoveryAttemptOnLaunchFailure(dir, "orch", name, interruptionKey, bound, bootID, failReason, maxAttempts, policy.Recovery.BackoffOrDefault(), policy.Recovery.MaxBackoffOrDefault(), now, snap, false)
		item.Action, item.Reason, item.Attempt = "failed", failReason, snap.attempt
		return item, err
	}

	finalizeRecoveryAttemptAfterLaunch(dir)
	item.Action, item.Attempt, item.Reason = "recovered", snap.attempt, reason
	return item, nil
}

func orchestratorInterruptionKey(_ string, st OrchestratorState, rec RecoveryRecord, _ string) string {
	if validRecoveryLeaseStruct(rec.Active) {
		canon, _ := canonicalProcessCreatedToken(rec.Active.Created)
		return fmt.Sprintf("orch:%s:%s:%d:%s:%d", st.Start.UTC().Format(time.RFC3339Nano), strings.TrimSpace(rec.Active.BootID), rec.Active.PID, canon, rec.Active.Round)
	}
	if validRecoveryLeaseStruct(rec.LastEnded) {
		canon, _ := canonicalProcessCreatedToken(rec.LastEnded.Created)
		return fmt.Sprintf("orch-child:%s:%s:%d:%s:%d", st.Start.UTC().Format(time.RFC3339Nano), strings.TrimSpace(rec.LastEnded.BootID), rec.LastEnded.PID, canon, rec.LastEnded.Round)
	}
	return ""
}

func reconcileWorker(ctx context.Context, name string, policy Config, hold *RecoveryHold, bootID string, now time.Time, dryRun bool, networkReady func() bool) (RecoveryItem, error) {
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
		if hasRec && rec.PendingLaunch != nil && rec.Active == nil && !dryRun {
			finalizeRecoveryAttemptAfterLaunch(dir)
			rec, hasRec, recErr = loadRecoveryRecordStateLocked(dir, "run", name)
			if recErr != nil {
				item.Action, item.Reason = "skipped", "malformed recovery record"
				return item, nil
			}
			rec.Kind, rec.Name, rec.MaxAttempts = "run", name, maxAttempts
		}
		if canEnrollPreUpgradeRecord(rec, hasRec) && liveWorkerEligibleForEnrollment(dir, m, now) {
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
	if _, recBlocked, recReason := inspectRecoveryRecordProcesses(rec, bootID); recBlocked {
		item.Action, item.Reason = "skipped", recReason
		return item, nil
	}
	schedDefer, schedSkip := checkScheduledLaunchFile(dir, m.Start, rec.Active != nil, now)
	if schedDefer != "" {
		item.Action, item.Reason = "deferred", schedDefer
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

	keepSameBootChild := false
	keepSameBootLegacy := false
	markSkipped := func(reason string) (RecoveryItem, error) {
		item.Action, item.Reason = "skipped", scrubRecoveryReason(reason, dir)
		if !dryRun && exists(recoveryRecordPath(dir)) {
			_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, ok bool) bool {
				if !ok || processRecordBlocksLaunch(supPath) || processRecordBlocksLaunch(admPath) {
					return false
				}
				if _, blocked, _ := inspectRecoveryRecordProcesses(*cur, bootID); blocked {
					return false
				}
				keepChild := keepSameBootChild && reason == "historical failure" &&
					cur.LastEnded != nil && cur.LastEnded.ChildSignaled &&
					isShutdownSignalName(cur.LastEnded.Signal) &&
					cur.LastEnded.BootID == bootID &&
					!cur.LastEnded.UpdatedAt.IsZero() &&
					now.Sub(cur.LastEnded.UpdatedAt) >= 0 &&
					now.Sub(cur.LastEnded.UpdatedAt) <= sameBootShutdownWindow
				keepLegacy := keepSameBootLegacy && reason == "stopped" &&
					cur.Active != nil && cur.Active.EnrolledLegacy &&
					cur.Active.BootID != "" && cur.Active.BootID == bootID &&
					!exists(filepath.Join(dir, "stop")) &&
					isShutdownSignalName(r.Signal) &&
					!r.End.IsZero() &&
					now.Sub(r.End) >= 0 &&
					now.Sub(r.End) <= sameBootShutdownWindow
				if (cur.Active == nil || keepLegacy) && cur.PendingLaunch == nil && cur.Bound == nil && (cur.LastEnded == nil || keepChild) &&
					cur.Status != "deferred" && cur.Status != "held" && cur.Status != "enabled" && cur.Status != "exhausted" {
					return false
				}
				if !keepLegacy {
					cur.Active = nil
				}
				if !keepChild {
					cur.LastEnded = nil
				}
				cur.PendingLaunch = nil
				cur.Bound = nil
				cur.PendingKey = ""
				cur.NextAttemptAt = time.Time{}
				if !cur.Disabled {
					cur.Status = "skipped"
					cur.Reason = item.Reason
				}
				if !keepLegacy && !keepChild {
					appendRecoveryEvent(cur, now, "skipped", "", cur.Attempts, bootID, item.Reason)
				}
				cur.UpdatedAt = now
				return true
			})
		}
		return item, nil
	}

	if schedSkip != "" {
		return markSkipped(schedSkip)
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

	var sched Schedule
	if m.Every != "" {
		schedPath := filepath.Join(dir, "schedule.json")
		if exists(schedPath) {
			if err := readJSONObjectStrict(schedPath, &sched); err != nil {
				return markSkipped("malformed schedule record")
			}
		}
	}

	ev := evaluateWorkerEvidence(dir, name, m, r, hasResult, sched, rec, hasRec, supState, supPID, supCreated, bootID, now)
	keepSameBootChild = ev.keepSameBootChild
	keepSameBootLegacy = ev.keepSameBootLegacy
	if ev.deferReason != "" {
		item.Action, item.Reason = "deferred", ev.deferReason
		return item, nil
	}
	if !ev.ok {
		return markSkipped(ev.skipReason)
	}
	if hState == processRecordLiveNow && !liveWorkerHarnessExplained(ev, m, sched, supState, supPID, supCreated) {
		item.Action, item.Reason = "skipped", "unexplained live harness process; refusing duplicate launch"
		return item, nil
	}
	legacyShutdown := ev.legacyShutdown
	crossBootChildSignal := ev.crossBootChild
	bound := ev.bound

	// Coordinate with SwarmTick / ClimbTick retry ownership.
	if m.Swarm != "" {
		reason := "retry owned by swarm " + m.Swarm
		item.Action, item.Reason = "delegated", reason
		if !dryRun {
			_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
				if processRecordBlocksLaunch(supPath) || processRecordBlocksLaunch(admPath) {
					return false
				}
				if _, blocked, _ := inspectRecoveryRecordProcesses(*cur, bootID); blocked {
					return false
				}
				cur.Kind, cur.Name, cur.MaxAttempts = "run", name, maxAttempts
				if cur.FirstSeenAt.IsZero() {
					cur.FirstSeenAt = now
				}
				if !cur.Disabled {
					cur.Status, cur.Reason = "delegated", reason
				}
				cur.Active, cur.LastEnded, cur.PendingLaunch, cur.Bound = nil, nil, nil, nil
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

	interruptionKey := ev.interruptionKey
	if interruptionKey != "" && interruptionKey == rec.LastInterruptionKey {
		item.Action, item.Reason = "skipped", "interruption already recovered"
		return item, nil
	}
	if !dryRun {
		pinChild := crossBootChildSignal && rec.LastEnded != nil && rec.LastEnded.AcceptedBootID != bootID
		pinLegacy := legacyShutdown && ev.activeLease != nil && ev.activeLease.AcceptedBootID != bootID
		if pinChild || pinLegacy {
			pinAcceptedShutdownEvidence(dir, "run", name, bootID, maxAttempts, now, pinChild, pinLegacy, bound)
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
			if rec.Bound == nil {
				rec.Bound = cloneRecoveryEvidence(bound)
			}
		}
	}

	if rec.Disabled {
		if !dryRun && rec.Bound == nil {
			persistBoundRecoveryDisposition(dir, "run", name, maxAttempts, "", "", bound, now)
		}
		item.Action, item.Reason = "disabled", rec.DisabledReason
		if item.Reason == "" {
			item.Reason = "disabled by operator"
		}
		return item, nil
	}
	if !policy.Recovery.EnabledOrDefault() {
		if !dryRun && rec.Bound == nil {
			persistBoundRecoveryDisposition(dir, "run", name, maxAttempts, "deferred", "recovery disabled in dispatch.toml", bound, now)
		}
		item.Action, item.Reason = "disabled", "recovery disabled in dispatch.toml"
		return item, nil
	}
	if hold != nil {
		reason := "host recovery hold: " + hold.Reason
		item.Action, item.Reason = "held", scrubRecoveryReason(reason, dir)
		if !dryRun {
			persistBoundRecoveryDisposition(dir, "run", name, maxAttempts, "held", item.Reason, bound, now)
		}
		return item, nil
	}

	if rec.Attempts >= maxAttempts {
		reason := fmt.Sprintf("recovery attempts exhausted (%d/%d)", rec.Attempts, maxAttempts)
		wasAlreadyExhausted := rec.Status == "exhausted" && rec.Bound != nil && rec.Bound.InterruptionKey == interruptionKey
		if !dryRun && wasAlreadyExhausted {
			item.Action, item.Reason, item.Attempt = "skipped", reason, rec.Attempts
			return item, nil
		}
		item.Action, item.Reason, item.Attempt = "exhausted", reason, rec.Attempts
		if !dryRun {
			_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
				if processRecordBlocksLaunch(supPath) || processRecordBlocksLaunch(admPath) {
					return false
				}
				if _, blocked, _ := inspectRecoveryRecordProcesses(*cur, bootID); blocked {
					return false
				}
				cur.Kind, cur.Name, cur.MaxAttempts = "run", name, maxAttempts
				if cur.FirstSeenAt.IsZero() {
					cur.FirstSeenAt = now
				}
				if !cur.Disabled {
					cur.Status, cur.Reason = "exhausted", reason
				}
				cur.Bound = cloneRecoveryEvidence(bound)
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
			base := rec.LastRecoveredAt
			if base.IsZero() {
				base = now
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
					cur.Bound = cloneRecoveryEvidence(bound)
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

	if !networkReady() {
		item.Action, item.Reason = "deferred", "waiting for network"
		if !dryRun {
			persistBoundRecoveryDisposition(dir, "run", name, maxAttempts, "deferred", item.Reason, bound, now)
		}
		return item, nil
	}

	if dryRun {
		if processRecordBlocksLaunch(supPath) || processRecordBlocksLaunch(admPath) || recoveryRecordBlocksLaunch(dir) || workerNonHarnessOccupiesSlot(dir) {
			item.Action, item.Reason = "skipped", "run already live"
			return item, nil
		}
		occupied, occErr := occupiedRuns()
		if occErr != nil {
			return item, occErr
		}
		delete(occupied, name)
		if capErr := CheckCap(len(occupied), policy.Cap); capErr != nil {
			item.Action, item.Attempt, item.Reason = "deferred", rec.Attempts+1, scrubRecoveryReason(capErr.Error(), dir)
			return item, nil
		}
		if classErr := admitClass(policy.Classes, m.Class, name, occupied); classErr != nil {
			item.Action, item.Attempt, item.Reason = "deferred", rec.Attempts+1, scrubRecoveryReason(classErr.Error(), dir)
			return item, nil
		}
		if def, skip := checkManagingOrchestratorConcurrency(m, name, occupied); def != "" || skip != "" {
			if skip != "" {
				item.Action, item.Reason = "skipped", scrubRecoveryReason(skip, dir)
			} else {
				item.Action, item.Attempt, item.Reason = "deferred", rec.Attempts+1, scrubRecoveryReason(def, dir)
			}
			return item, nil
		}
		desc := "would recover worker preserving worktree, order, inbox, ownership, and remaining budget"
		if processRecordLive(hPath) {
			desc += " after reaping orphaned live harness"
		}
		item.Action, item.Attempt, item.Reason = "recovered", rec.Attempts+1, desc
		return item, nil
	}

	reaped, err := reapOrphanedHarness(ctx, dir, ev.activeLease, bootID)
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
			cur.Bound = cloneRecoveryEvidence(bound)
			if !cur.Disabled {
				cur.Status, cur.Reason = "deferred", reason
			}
			cur.UpdatedAt = now
			appendRecoveryEvent(cur, now, "deferred", interruptionKey, cur.Attempts+1, bootID, reason)
			return true
		})
		return item, nil
	}

	outcome, err := recoverWorkerWithBoundLocked(name, dir, interruptionKey, bound, bootID, legacyShutdown, policy, now)
	if outcome.disabled {
		if rec.Bound == nil {
			persistBoundRecoveryDisposition(dir, "run", name, maxAttempts, "", "", bound, now)
		}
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
		keepSameBootChild = outcome.keepSameBootChild
		keepSameBootLegacy = outcome.keepSameBootLegacy
		return markSkipped(outcome.skippedReason)
	}
	if outcome.deferredReason != "" {
		reason := scrubRecoveryReason(outcome.deferredReason, dir)
		action := "deferred"
		status := "deferred"
		if strings.HasPrefix(reason, "host recovery hold:") {
			action = "held"
			status = "held"
		}
		item.Action, item.Reason, item.Attempt = action, reason, rec.Attempts+1
		if bound == nil {
			return item, nil
		}
		_, _ = updateRecoveryRecord(dir, func(cur *RecoveryRecord, _ bool) bool {
			cur.Kind, cur.Name, cur.MaxAttempts = "run", name, maxAttempts
			if cur.FirstSeenAt.IsZero() {
				cur.FirstSeenAt = now
			}
			cur.Bound = cloneRecoveryEvidence(bound)
			if !cur.Disabled {
				cur.Status, cur.Reason = status, reason
			}
			cur.UpdatedAt = now
			if action == "deferred" {
				appendRecoveryEvent(cur, now, "deferred", interruptionKey, cur.Attempts+1, bootID, reason)
			}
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
				cur.Bound = cloneRecoveryEvidence(bound)
				cur.Attempts++
				if cur.Attempts >= maxAttempts {
					cur.PendingKey, cur.NextAttemptAt = interruptionKey, time.Time{}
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

func workerInterruptionKey(m Meta, r Result, rec RecoveryRecord, _ string) string {
	start, span := workerAttemptIdentity(m, r, !r.Start.IsZero())
	if validRecoveryLeaseStruct(rec.Active) {
		canon, _ := canonicalProcessCreatedToken(rec.Active.Created)
		return fmt.Sprintf("run:%s:%s:%s:%d:%s:%d", start.UTC().Format(time.RFC3339Nano), span, strings.TrimSpace(rec.Active.BootID), rec.Active.PID, canon, rec.Active.Round)
	}
	if validRecoveryLeaseStruct(rec.LastEnded) {
		canon, _ := canonicalProcessCreatedToken(rec.LastEnded.Created)
		return fmt.Sprintf("run-child:%s:%s:%s:%d:%s", start.UTC().Format(time.RFC3339Nano), span, strings.TrimSpace(rec.LastEnded.BootID), rec.LastEnded.PID, canon)
	}
	return ""
}

func checkManagingOrchestratorConcurrency(m Meta, self string, live map[string]bool) (deferredReason, skippedReason string) {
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
			for n, active := range live {
				if !active || n == self {
					continue
				}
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
	attempt            int
	reason             string
	deferredReason     string
	skippedReason      string
	failReason         string
	rolledBack         bool
	disabled           bool
	disabledReason     string
	exhausted          bool
	keepSameBootChild  bool
	keepSameBootLegacy bool
}

// recoverWorkerLocked performs the atomic in-place relaunch of an interrupted
// worker, preserving order.md, inbox.md, status.md, report.md, wt/, branch,
// ownership, history.json, authority, and original timeout/lifetime budget.
func recoverWorkerLocked(name, dir, interruptionKey, bootID string, legacyShutdown bool, policy Config, now time.Time) (workerRecoveryOutcome, error) {
	return recoverWorkerWithBoundLocked(name, dir, interruptionKey, nil, bootID, legacyShutdown, policy, now)
}

func recoverWorkerWithBoundLocked(name, dir, interruptionKey string, expectedBound *RecoveryEvidence, bootID string, legacyShutdown bool, policy Config, now time.Time) (out workerRecoveryOutcome, err error) {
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
	if processRecordBlocksLaunch(supPath) || processRecordBlocksLaunch(admPath) || processRecordBlocksLaunch(filepath.Join(dir, "harness.json")) || recoveryRecordBlocksLaunch(dir) {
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
	var initSched Schedule
	if m.Every != "" {
		schedPath := filepath.Join(dir, "schedule.json")
		if exists(schedPath) {
			if err := readJSONObjectStrict(schedPath, &initSched); err != nil {
				out.skippedReason = "malformed schedule record"
				return out, nil
			}
		}
	}
	initRec, hasInitRec, initRecErr := loadRecoveryRecordStateLocked(dir, "run", name)
	if initRecErr != nil {
		out.skippedReason = "malformed recovery record"
		return out, nil
	}
	if _, blocked, blockReason := inspectRecoveryRecordProcesses(initRec, bootID); blocked {
		out.skippedReason = blockReason
		return out, nil
	}
	if schedDefer, schedSkip := checkScheduledLaunchFile(dir, m.Start, initRec.Active != nil, now); schedDefer != "" || schedSkip != "" {
		out.deferredReason, out.skippedReason = schedDefer, schedSkip
		return out, nil
	}
	if (initRec.Active != nil && initRec.Active.Signal == "interrupt") || (initRec.LastEnded != nil && initRec.LastEnded.Signal == "interrupt") {
		out.skippedReason = "operator interrupt"
		return out, nil
	}
	initSupState, initSupPID, initSupCreated := inspectProcessRecord(supPath)
	if expectedBound != nil && !boundMatchesWorker(expectedBound, m, latestRes, hasLatestRes, initSched, bootID, initSupState, initSupPID, initSupCreated) {
		out.skippedReason = "bound recovery evidence mismatch"
		return out, nil
	}
	initEv := evaluateWorkerEvidence(dir, name, m, latestRes, hasLatestRes, initSched, initRec, hasInitRec, initSupState, initSupPID, initSupCreated, bootID, now)
	out.keepSameBootChild = initEv.keepSameBootChild
	out.keepSameBootLegacy = initEv.keepSameBootLegacy
	if initEv.deferReason != "" {
		out.deferredReason = initEv.deferReason
		return out, nil
	}
	if !initEv.ok {
		out.skippedReason = initEv.skipReason
		return out, nil
	}
	if legacyShutdown != initEv.legacyShutdown && hasLatestRes && latestRes.Stopped {
		out.skippedReason = "stopped"
		return out, nil
	}
	if expectedBound == nil {
		expectedBound = initEv.bound
	}
	if interruptionKey == "" {
		interruptionKey = initEv.interruptionKey
	} else if initEv.interruptionKey != interruptionKey {
		out.skippedReason = "run state changed before recovery"
		return out, nil
	}
	if err := admitTargetRepo(filepath.Join(dir, "wt"), m.Repo, m.Host); err != nil {
		out.skippedReason = "repository admission refused"
		return out, nil
	}

	occupied, err := occupiedRuns()
	if err != nil {
		return out, err
	}
	if occupied[name] {
		out.skippedReason = "run already live"
		return out, nil
	}
	if err := CheckCap(len(occupied), policy.Cap); err != nil {
		out.deferredReason = err.Error()
		return out, nil
	}
	if err := admitClass(policy.Classes, m.Class, name, occupied); err != nil {
		out.deferredReason = err.Error()
		return out, nil
	}
	if def, skip := checkManagingOrchestratorConcurrency(m, name, occupied); def != "" || skip != "" {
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
	admState, admPID, admCreated := inspectProcessRecord(admPath)
	if admState != processRecordLiveNow || admPID != os.Getpid() || !validProcessCreatedToken(admCreated) {
		_ = os.Remove(admPath)
		return out, fmt.Errorf("admission reservation unconfirmed")
	}
	defer func() {
		if curState, curPID, curCreated := inspectProcessRecord(admPath); curState == processRecordLiveNow && curPID == admPID && processCreatedTokensEqual(curCreated, admCreated) {
			_ = os.Remove(admPath)
		}
	}()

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
	curAdmState, curAdmPID, curAdmCreated := inspectProcessRecord(admPath)
	if curAdmState != processRecordLiveNow || curAdmPID != admPID || !processCreatedTokensEqual(curAdmCreated, admCreated) ||
		processRecordBlocksLaunch(supPath) || processRecordBlocksLaunch(filepath.Join(dir, "harness.json")) || recoveryRecordBlocksLaunch(dir) {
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
	if !launchMeta.Start.UTC().Equal(m.Start.UTC()) || launchMeta.SpanID != m.SpanID || launchMeta.Recovered != m.Recovered {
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
	var launchSched Schedule
	if launchMeta.Every != "" {
		schedPath := filepath.Join(dir, "schedule.json")
		if exists(schedPath) {
			if err := readJSONObjectStrict(schedPath, &launchSched); err != nil {
				out.skippedReason = "malformed schedule record"
				return out, nil
			}
		}
	}
	if (latestRec.Active != nil && latestRec.Active.Signal == "interrupt") || (latestRec.LastEnded != nil && latestRec.LastEnded.Signal == "interrupt") {
		out.skippedReason = "operator interrupt"
		return out, nil
	}
	if _, blocked, blockReason := inspectRecoveryRecordProcesses(latestRec, bootID); blocked {
		out.skippedReason = blockReason
		return out, nil
	}
	if schedDefer, schedSkip := checkScheduledLaunchFile(dir, launchMeta.Start, latestRec.Active != nil, now); schedDefer != "" || schedSkip != "" {
		out.deferredReason, out.skippedReason = schedDefer, schedSkip
		return out, nil
	}
	supState, supPID, supCreated := inspectProcessRecord(supPath)
	if expectedBound != nil && !boundMatchesWorker(expectedBound, launchMeta, launchRes, hasLaunchRes, launchSched, bootID, supState, supPID, supCreated) {
		out.skippedReason = "bound recovery evidence mismatch"
		return out, nil
	}
	launchEv := evaluateWorkerEvidence(dir, name, launchMeta, launchRes, hasLaunchRes, launchSched, latestRec, hasLatestRec, supState, supPID, supCreated, bootID, now)
	out.keepSameBootChild = launchEv.keepSameBootChild
	out.keepSameBootLegacy = launchEv.keepSameBootLegacy
	if launchEv.deferReason != "" {
		out.deferredReason = launchEv.deferReason
		return out, nil
	}
	if !launchEv.ok {
		out.skippedReason = launchEv.skipReason
		return out, nil
	}
	if legacyShutdown != launchEv.legacyShutdown && hasLaunchRes && launchRes.Stopped {
		out.skippedReason = "stopped"
		return out, nil
	}
	if launchEv.interruptionKey != interruptionKey {
		out.skippedReason = "run state changed before launch"
		return out, nil
	}
	occupiedLaunch, occLaunchErr := occupiedRuns()
	if occLaunchErr != nil {
		return out, occLaunchErr
	}
	delete(occupiedLaunch, name)
	if err := CheckCap(len(occupiedLaunch), policy.Cap); err != nil {
		out.deferredReason = err.Error()
		return out, nil
	}
	if err := admitClass(policy.Classes, launchMeta.Class, name, occupiedLaunch); err != nil {
		out.deferredReason = err.Error()
		return out, nil
	}
	if def, skip := checkManagingOrchestratorConcurrency(launchMeta, name, occupiedLaunch); def != "" || skip != "" {
		out.deferredReason, out.skippedReason = def, skip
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
	snap, commitErr := commitRecoveryAttemptBeforeLaunch(dir, "run", name, interruptionKey, expectedBound, bootID, workerPhase, m.SpanID, reason, m.Start.UTC(), sched.Rounds, maxAttempts, now)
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
	if snap.boundMismatch {
		restoreWorkerFiles()
		out.skippedReason = "bound recovery evidence mismatch"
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
		rollbackRecoveryAttemptOnLaunchFailure(dir, "run", name, interruptionKey, expectedBound, bootID, out.failReason, maxAttempts, policy.Recovery.BackoffOrDefault(), policy.Recovery.MaxBackoffOrDefault(), now, snap, unconfirmed)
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
