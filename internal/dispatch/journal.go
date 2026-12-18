package dispatch

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hev/kit/internal/redact"
	"github.com/hev/kit/pkg/kitapi"
)

// The order journal is an append-only journal.jsonl in a run directory or an
// orchestrator directory. Workers and orchestrators append to it with
// `hev dispatch journal`; host-side hevd projects it into kitapi.OrderUpdate
// records and publishes them, so an agent needs no network access, retry
// logic or key to make its progress durable in the hosted order ledger.
const (
	JournalFile = "journal.jsonl"
	// JournalMaxText is the per-entry text bound after redaction, the same
	// bound the hosted service enforces on an update.
	JournalMaxText = 4096
	// JournalMaxInput refuses, rather than truncates, unreasonable input.
	JournalMaxInput = 64 << 10
	// journalMaxBytes and journalMaxEntries bound one journal file.
	journalMaxBytes   = 4 << 20
	journalMaxEntries = 4096
	// statusIngestMax bounds the status.md lines one projection ingests.
	statusIngestMax = 64
	statusLinesMax  = 512
)

var (
	journalKind = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	journalHead = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	journalID   = regexp.MustCompile(`^[0-9a-f]{16}$`)

	// ErrJournalInput is an entry refused before anything was written.
	ErrJournalInput = errors.New("invalid journal entry")
	// ErrJournalFull is a journal at its size bound.
	ErrJournalFull = errors.New("order journal is full")
)

// JournalEntry is one line of journal.jsonl.
type JournalEntry struct {
	ID        string    `json:"id"`
	At        time.Time `json:"at"`
	Actor     string    `json:"actor,omitempty"`
	Kind      string    `json:"kind"`
	Text      string    `json:"text"`
	Head      string    `json:"head_sha,omitempty"`
	Round     int       `json:"round,omitempty"`
	Truncated bool      `json:"truncated,omitempty"`
}

func journalScrubber() *redact.Scrubber {
	s, err := redact.New([]byte("hev dispatch mirrored order metadata"))
	if err != nil {
		return nil
	}
	return s
}

func clip(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	return strings.ToValidUTF8(s[:n], ""), true
}

// CleanJournalEntry validates, redacts and bounds an entry. Secrets, kit
// keys and local paths are removed from text and actor; oversized input is
// refused and long text is truncated to JournalMaxText.
func CleanJournalEntry(e JournalEntry, key string) (JournalEntry, error) {
	if len(e.Text) > JournalMaxInput || len(e.Actor) > JournalMaxInput {
		return e, fmt.Errorf("%w: text exceeds %d bytes", ErrJournalInput, JournalMaxInput)
	}
	scrub := journalScrubber()
	if scrub == nil {
		return e, fmt.Errorf("%w: redaction unavailable", ErrJournalInput)
	}
	if e.Kind == "" {
		e.Kind = "note"
	}
	e.Kind = strings.ToLower(strings.TrimSpace(e.Kind))
	if !journalKind.MatchString(e.Kind) {
		return e, fmt.Errorf("%w: kind must match %s", ErrJournalInput, journalKind)
	}
	e.Head = strings.ToLower(strings.TrimSpace(e.Head))
	if e.Head != "" && !journalHead.MatchString(e.Head) {
		return e, fmt.Errorf("%w: head must be a hex commit SHA", ErrJournalInput)
	}
	if e.Round < 0 || e.Round > 1<<20 {
		return e, fmt.Errorf("%w: round out of range", ErrJournalInput)
	}
	e.Text = cleanMirrorText(scrub, e.Text, key)
	if e.Text == "" {
		return e, fmt.Errorf("%w: message required", ErrJournalInput)
	}
	var cut bool
	e.Text, cut = clip(e.Text, JournalMaxText)
	e.Truncated = e.Truncated || cut
	e.Actor, _ = clip(cleanMirrorText(scrub, e.Actor, key), 120)
	if e.At.IsZero() {
		e.At = time.Now().UTC()
	}
	e.At = e.At.UTC()
	if e.ID == "" || !journalID.MatchString(e.ID) {
		sum := sha256.Sum256([]byte(strings.Join([]string{e.Kind, e.At.Format(time.RFC3339Nano), e.Actor, e.Text, e.Head, strconv.Itoa(e.Round)}, "\x00")))
		e.ID = hex.EncodeToString(sum[:8])
	}
	return e, nil
}

// journalLocks serializes appends within one process; O_APPEND keeps
// separate processes' single-line writes whole.
var journalLocks sync.Map

func appendJournal(dir string, e JournalEntry) error {
	mu, _ := journalLocks.LoadOrStore(dir, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	path := filepath.Join(dir, JournalFile)
	if info, err := os.Stat(path); err == nil && info.Size()+int64(len(line)) > journalMaxBytes {
		return ErrJournalFull
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(line)
	if syncErr := f.Sync(); err == nil {
		err = syncErr
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// readJournal returns the valid entries of dir's journal, first occurrence
// of each ID, bounded by journalMaxEntries.
func readJournal(dir string) []JournalEntry {
	f, err := os.Open(filepath.Join(dir, JournalFile))
	if err != nil {
		return nil
	}
	defer f.Close()
	sc := bufio.NewScanner(io.LimitReader(f, journalMaxBytes))
	sc.Buffer(make([]byte, 0, 64<<10), JournalMaxInput+(8<<10))
	seen := map[string]bool{}
	var out []JournalEntry
	for sc.Scan() && len(out) < journalMaxEntries {
		line := bytes.TrimSpace(sc.Bytes())
		var e JournalEntry
		if len(line) == 0 || json.Unmarshal(line, &e) != nil || !journalID.MatchString(e.ID) || seen[e.ID] ||
			e.At.IsZero() || !journalKind.MatchString(e.Kind) || len(e.Text) > JournalMaxText {
			continue
		}
		seen[e.ID] = true
		out = append(out, e)
	}
	return out
}

// journalDir resolves an order address to its local record directory.
func journalDir(name string) (string, error) {
	if orch, ok := strings.CutPrefix(name, "o-"); ok {
		if !ValidName(orch) || !exists(OrchestratorDir(orch)) {
			return "", fmt.Errorf("orchestrator not found: %s", orch)
		}
		return OrchestratorDir(orch), nil
	}
	if !ValidName(name) {
		return "", fmt.Errorf("invalid name")
	}
	dir := filepath.Join(Root(), name)
	var m Meta
	if readJSON(filepath.Join(dir, "meta.json"), &m) != nil {
		return "", fmt.Errorf("order not found: %s", name)
	}
	if m.Forward != nil {
		return "", fmt.Errorf("run moved to another host")
	}
	return dir, nil
}

// AppendJournal records one entry in the journal of the run or o-NAME
// orchestrator on this host, and marks it for host-side mirroring.
func AppendJournal(name string, e JournalEntry) (JournalEntry, error) {
	dir, err := journalDir(name)
	if err != nil {
		return e, err
	}
	key := ""
	if signIn, ok := orderMirrorSignIn(journalWorkspace(name)); ok {
		key = signIn.Key
	}
	e.ID = ""
	if e, err = CleanJournalEntry(e, key); err != nil {
		return e, err
	}
	if err = appendJournal(dir, e); err != nil {
		return e, err
	}
	MarkMirrorDirty(name)
	return e, nil
}

func journalWorkspace(name string) string {
	if orch, ok := strings.CutPrefix(name, "o-"); ok {
		if spec, err := LoadOrchestrator(orch); err == nil {
			return workspaceOfRun(spec.WorkspaceName)
		}
		return workspaceOfRun("")
	}
	var m Meta
	_ = readJSON(filepath.Join(Root(), name, "meta.json"), &m)
	return workspaceOfRun(m.WorkspaceName)
}

// DetectJournalTarget names the order a worker or orchestrator is working
// on: HEV_RUN, then HEV_ORCHESTRATOR, then a working directory inside a run
// or orchestrator record on this host.
func DetectJournalTarget(cwd string) (string, bool) {
	if n := os.Getenv("HEV_RUN"); ValidName(n) {
		return n, true
	}
	if n := os.Getenv("HEV_ORCHESTRATOR"); ValidName(n) {
		return "o-" + n, true
	}
	if cwd == "" {
		return "", false
	}
	root, err := filepath.EvalSymlinks(Root())
	if err != nil {
		root = Root()
	}
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = real
	}
	rel, err := filepath.Rel(root, cwd)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false
	}
	first := strings.Split(filepath.ToSlash(rel), "/")[0]
	if orch, ok := strings.CutPrefix(first, "orch-"); ok && ValidName(orch) {
		return "o-" + orch, true
	}
	if ValidName(first) && exists(filepath.Join(root, first, "meta.json")) {
		return first, true
	}
	return "", false
}

// ingestStatus copies status.md progress lines not yet journaled into the
// journal, each identified by the attempt and its content, so replays and
// repeated snapshots never duplicate a line.
func ingestStatus(dir string, attempt time.Time, actor string, known map[string]bool) {
	f, err := os.Open(filepath.Join(dir, "status.md"))
	if err != nil {
		return
	}
	defer f.Close()
	raw, _ := io.ReadAll(io.LimitReader(f, 256<<10))
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	if len(lines) > statusLinesMax {
		lines = lines[len(lines)-statusLinesMax:]
	}
	added := 0
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || added >= statusIngestMax {
			continue
		}
		sum := sha256.Sum256([]byte("status\x00" + attempt.UTC().Format(time.RFC3339Nano) + "\x00" + line))
		id := hex.EncodeToString(sum[:8])
		if known[id] {
			continue
		}
		known[id] = true
		e, err := CleanJournalEntry(JournalEntry{ID: id, Kind: "status", Text: line, Actor: actor}, "")
		if err != nil {
			continue
		}
		if appendJournal(dir, e) != nil {
			return
		}
		added++
	}
}

// journalUpdates projects journal entries into hosted order updates.
func journalUpdates(entries []JournalEntry) []kitapi.OrderUpdate {
	out := make([]kitapi.OrderUpdate, 0, len(entries))
	for _, e := range entries {
		text := e.Text
		if e.Round > 0 {
			text, _ = clip(fmt.Sprintf("[round %d] %s", e.Round, text), JournalMaxText)
		}
		out = append(out, kitapi.OrderUpdate{Source: "journal:" + e.ID, At: e.At, Actor: e.Actor, Outcome: e.Kind, Text: text, Head: e.Head})
	}
	return out
}

// firstLine is the first non-empty line of a markdown file, without heading
// markers, bounded.
func firstLine(path string, n int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(io.LimitReader(f, 64<<10))
	sc.Buffer(make([]byte, 0, 8<<10), 64<<10)
	for sc.Scan() {
		if line := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(sc.Text()), "#")); line != "" {
			line, _ = clip(line, n)
			return line
		}
	}
	return ""
}

// roundUpdates projects an orchestrator's completed rounds: each round's
// reply.md, when it wrote one, as one update keyed by its round number.
func roundUpdates(dir string) []kitapi.OrderUpdate {
	paths, _ := filepath.Glob(filepath.Join(dir, "rounds", "*", "reply.md"))
	sort.Strings(paths)
	if len(paths) > 512 {
		paths = paths[len(paths)-512:]
	}
	var out []kitapi.OrderUpdate
	for _, p := range paths {
		round := filepath.Base(filepath.Dir(p))
		n, err := strconv.Atoi(round)
		if err != nil || n <= 0 {
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		text := strings.TrimSpace(readHead(p, JournalMaxInput))
		if text == "" {
			continue
		}
		out = append(out, kitapi.OrderUpdate{Source: fmt.Sprintf("round:%d", n), At: info.ModTime().UTC(), Actor: "orchestrator", Outcome: "round", Text: text})
	}
	return out
}

// readHead reads at most n bytes of a file.
func readHead(p string, n int64) string {
	f, err := os.Open(p)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, n))
	return string(b)
}

// timeline orders updates by time, then source, for display.
func timeline(updates []kitapi.OrderUpdate) []kitapi.OrderUpdate {
	out := append([]kitapi.OrderUpdate(nil), updates...)
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.Before(out[j].At)
		}
		return out[i].Source < out[j].Source
	})
	if len(out) > journalMaxEntries {
		out = out[len(out)-journalMaxEntries:]
	}
	return out
}
