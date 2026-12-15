package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hev/kit/internal/index"
	"github.com/hev/kit/internal/secrets"
	"github.com/hev/kit/internal/trace"
)

func captureTranscript(t *testing.T, profile, id, dir string) {
	t.Helper()
	root := filepath.Join(profile, "projects", "fixture")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	unit := fmt.Sprintf(`{"type":"user","uuid":%q,"sessionId":%q,"timestamp":"2026-11-22T10:00:00Z","cwd":%q,"message":{"role":"user","content":"capture test prompt"}}`+"\n", id, id, dir)
	if err := os.WriteFile(filepath.Join(root, id+".jsonl"), []byte(unit), 0600); err != nil {
		t.Fatal(err)
	}
}

func awaitCaptureStatus(t *testing.T, done <-chan error, accept func(Status) bool) Status {
	t.Helper()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	ticks := time.NewTicker(10 * time.Millisecond)
	defer ticks.Stop()
	var last Status
	for {
		select {
		case err := <-done:
			t.Fatalf("capture stopped before status was published: %v", err)
		case <-timer.C:
			t.Fatalf("timed out waiting for capture status: %+v", last)
		case <-ticks.C:
			if s, err := ReadStatus(); err == nil {
				last = s
				if accept(s) {
					return s
				}
			}
		}
	}
}

func startCaptureFixture(t *testing.T, cfg *Config, home string, resolve captureKeyResolver, logger *slog.Logger) (<-chan error, func()) {
	t.Helper()
	primary, primaryErr := openPrimary(cfg, logger)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- new(daemonMetrics).runCapture(ctx, cfg, home, primary, primaryErr, resolve, logger)
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("stop capture: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Error("capture did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return done, stop
}

func TestCaptureTargetsIsolateWritesAndDiagnostics(t *testing.T) {
	const (
		firstKey       = "fixture-primary-token"
		mirrorKey      = "fixture-mirror-token"
		slowKey        = "fixture-slow-token"
		brokenRef      = "op://private-vault/private-item/private-field"
		credentialPath = "/private/local/credential-path"
	)
	wantKeys := map[string]string{"primary-traces": firstKey, "mirror-traces": mirrorKey, "slow-traces": slowKey}
	slowInWrite, releaseSlow := make(chan struct{}), make(chan struct{})
	var block, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSlow) }) }
	var writesMu sync.Mutex
	sessionRows := map[string][]json.RawMessage{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(r.URL.Path, "/")
		if len(parts) < 4 {
			http.NotFound(w, r)
			return
		}
		ns := parts[3]
		base := strings.TrimSuffix(strings.TrimSuffix(ns, "-blocks"), "-sessions")
		if key := wantKeys[base]; key == "" || r.Header.Get("Authorization") != "Bearer "+key {
			t.Errorf("wrong credential or namespace for capture request")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body struct {
			Filters []json.RawMessage `json:"filters"`
			Rows    []json.RawMessage `json:"upsert_rows"`
		}
		if r.Method == http.MethodPost {
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error("invalid capture request body")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		switch {
		case r.Method == http.MethodGet:
			io.WriteString(w, "{}")
		case strings.HasSuffix(r.URL.Path, "/query"):
			if ns == "slow-traces-sessions" {
				// Wait inside the session writer, while both index locks used
				// to be held for all destinations.
				block.Do(func() { close(slowInWrite) })
				select {
				case <-releaseSlow:
				case <-r.Context().Done():
					return
				}
				http.Error(w, strings.Join([]string{firstKey, mirrorKey, slowKey, brokenRef, credentialPath}, " "), http.StatusForbidden)
				return
			}
			var rows []json.RawMessage
			if len(body.Filters) > 0 && string(body.Filters[0]) == `"id"` {
				writesMu.Lock()
				rows = sessionRows[ns]
				writesMu.Unlock()
			}
			json.NewEncoder(w).Encode(map[string]any{"rows": rows})
		default:
			if strings.HasSuffix(ns, "-sessions") {
				if ns == "primary-traces-sessions" {
					select {
					case <-slowInWrite:
					case <-r.Context().Done():
						return
					}
				}
				writesMu.Lock()
				sessionRows[ns] = append(sessionRows[ns], body.Rows...)
				writesMu.Unlock()
			}
			io.WriteString(w, `{"status":"OK","rows_upserted":1,"rows_affected":1}`)
		}
	}))
	defer server.Close()
	defer release()

	cfg, root := isolate(t, fmt.Sprintf(`
[layer]
endpoint = %q
namespace = "primary-traces"
api_key = %q

[[capture.targets]]
name = "mirror"
endpoint = %q
namespace = "mirror-traces"
api_key_ref = "env://MIRROR_CAPTURE_KEY"

[[capture.targets]]
name = "slow"
endpoint = %q
namespace = "slow-traces"
api_key_ref = "env://SLOW_CAPTURE_KEY"

[[capture.targets]]
name = "broken"
endpoint = %q
namespace = "broken-traces"
api_key_ref = %q
`, server.URL, firstKey, server.URL, server.URL, server.URL, brokenRef))
	t.Setenv("MIRROR_CAPTURE_KEY", mirrorKey)
	t.Setenv("SLOW_CAPTURE_KEY", slowKey)
	home, _ := os.UserHomeDir()
	captureTranscript(t, filepath.Join(home, ".claude"), "fixture", home)
	var log bytes.Buffer
	resolve := func(_ context.Context, _ string, refs []secrets.Ref) (map[string]string, error) {
		if len(refs) != 1 || refs[0].URI != brokenRef {
			t.Error("unexpected key lookup")
		}
		return nil, fmt.Errorf("provider read failed for %s: %s %s", brokenRef, credentialPath, firstKey)
	}
	done, stop := startCaptureFixture(t, cfg, home, resolve, slog.New(slog.NewJSONHandler(&log, nil)))
	defer stop() // Stop requests before the fixture server closes, even on failure.
	s := awaitCaptureStatus(t, done, func(s Status) bool {
		return len(s.Targets) == 4 && s.Targets[0].UnitsIndexed == 1 && s.Targets[1].UnitsIndexed == 1 && s.Targets[3].LastError != ""
	})
	if !s.Targets[2].LastRun.IsZero() || s.LastError != "" {
		t.Fatalf("healthy destinations did not complete independently of the slow one: %+v", s.Targets)
	}
	writesMu.Lock()
	firstWrites, mirrorWrites := len(sessionRows["primary-traces-sessions"]), len(sessionRows["mirror-traces-sessions"])
	writesMu.Unlock()
	if firstWrites != 1 || mirrorWrites != 1 {
		t.Fatalf("session writes = primary %d, mirror %d", firstWrites, mirrorWrites)
	}
	primary := index.LoadStateAt(filepath.Join(home, ".hev", "index-state.json"))
	mirror := index.LoadStateAt(filepath.Join(home, ".hev", "targets", "mirror", "state.json"))
	if len(primary.Units) == 0 || len(mirror.Units) == 0 {
		t.Fatal("successful targets did not each persist their own cursor")
	}
	for key := range primary.Units {
		if _, shared := mirror.Units[key]; shared {
			t.Fatal("primary and mirror share an index signature")
		}
	}
	release()
	s = awaitCaptureStatus(t, done, func(s Status) bool { return s.Targets[2].LastError != "" })
	stop()
	if s.Targets[3].LastError != "could not resolve API key reference" || s.Targets[2].LastError != "indexing failed in 1 operations or units" {
		t.Fatalf("missing target-specific errors: %+v", s.Targets)
	}
	for _, path := range []string{
		filepath.Join(root, "broken-traces"),
		filepath.Join(home, ".hev", "targets", "broken", "state.json"),
	} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unresolved Layer reference created an archive or cursor: %v", err)
		}
	}
	raw, err := os.ReadFile(StatusPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{firstKey, mirrorKey, slowKey, brokenRef, credentialPath, "MIRROR_CAPTURE_KEY", "SLOW_CAPTURE_KEY"} {
		if strings.Contains(string(raw), forbidden) || strings.Contains(log.String(), forbidden) {
			t.Fatal("credential or local error path was emitted")
		}
	}
	for _, kept := range []string{server.URL, "primary-traces", "mirror-traces", "1Password", "environment", "could not resolve API key reference"} {
		if !bytes.Contains(raw, []byte(kept)) {
			t.Errorf("status did not retain %q", kept)
		}
	}
	if !strings.Contains(log.String(), "capture target failed") || !strings.Contains(log.String(), "indexing failed") {
		t.Fatal("log omitted safe failure diagnostics")
	}
}

func TestWorkspaceCaptureKeepsOnlyOwnedSessions(t *testing.T) {
	cfg, _ := isolate(t, `
[workspaces.bcc]
dir = "~/clients"
archive_dir = "~/bcc-archive"
traces_namespace = "bcc-scoped"

[workspaces.bcc.subscriptions]
claude_config_dir = "~/bcc-claude"

[workspaces.cloud]
dir = "~/clients/cloud"
archive_dir = "~/cloud-archive"
traces_namespace = "cloud-scoped"
`)
	home, _ := os.UserHomeDir()
	owned := filepath.Join(home, "clients", "repo")
	nested := filepath.Join(home, "clients", "cloud", "repo")
	captureTranscript(t, filepath.Join(home, "bcc-claude"), "bcc-session", owned)
	captureTranscript(t, filepath.Join(home, ".claude"), "cloud-session", nested)
	captureTranscript(t, filepath.Join(home, ".claude"), "prefix-session", filepath.Join(home, "clients-other"))
	captureTranscript(t, filepath.Join(home, ".claude"), "unknown-session", "")
	for _, target := range cfg.captureTargets {
		if target.Name != "bcc" {
			continue
		}
		mixed := []trace.Turn{
			{SessionID: "bcc", Workdir: owned}, {SessionID: "bcc"},
			{SessionID: "mixed", Workdir: owned}, {SessionID: "mixed", Workdir: nested},
			{SessionID: "unknown"}, {SessionID: "", Workdir: owned},
		}
		if got := target.filterTurns(mixed); len(got) != 2 || got[0].SessionID != "bcc" || got[1].SessionID != "bcc" {
			t.Fatalf("incorrect filtering of a multi-session unit: %+v", got)
		}
	}
	done, stop := startCaptureFixture(t, cfg, home, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	awaitCaptureStatus(t, done, func(s Status) bool {
		return len(s.Targets) == 3 && !s.Targets[0].LastRun.IsZero() && !s.Targets[1].LastRun.IsZero() && !s.Targets[2].LastRun.IsZero()
	})
	status, err := ReadStatus()
	if err != nil {
		t.Fatal(err)
	}
	stop()
	for i, name := range []string{"bcc", "cloud"} {
		if target := status.Targets[i+1]; target.Name != name || target.LastError != "" || target.UnitsIndexed != 1 {
			t.Fatalf("%s capture: %+v", name, target)
		}
		path := filepath.Join(home, name+"-archive", name+"-scoped", "index.jsonl")
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var row trace.SessionRow
		if err := json.Unmarshal(raw, &row); err != nil || row.SessionID != name+"-session" {
			t.Fatalf("%s archive must contain exactly its owned session: %v, %q", name, err, raw)
		}
	}
}

func TestPrimaryCaptureExcludesNonDefaultWorkspacesAndProfiles(t *testing.T) {
	t.Setenv("HEVD_HOST", "macbook")
	_, primaryRoot := isolate(t, `
[capture]
instructions = true

[workspaces.hev]
dir = "~/workspace"

[workspaces.bcc]
dir = "~/workspace/clients/bristlecone"
hosts = ["win-oven"]
login = "own"

[workspaces.bcc.subscriptions]
claude_config_dir = "~/.local/share/client-agent/bcc/claude"

[workspaces.bcc.layer]
traces_namespace = "bcc-traces"
`)
	home, _ := os.UserHomeDir()
	hevRepo := filepath.Join(home, "workspace", "kit")
	bccRepo := filepath.Join(home, "workspace", "clients", "bristlecone")
	for _, dir := range []string{filepath.Join(hevRepo, ".git"), filepath.Join(bccRepo, ".git")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(hevRepo, "AGENTS.md"), []byte("hev-instruction-canary\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bccRepo, "AGENTS.md"), []byte("bcc-secret-instruction-canary\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// Reload config after local directories exist on this FOH host.
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}

	// 1. hev session under ~/workspace/kit in shared ~/.claude/projects (MUST be kept by primary).
	captureTranscript(t, filepath.Join(home, ".claude"), "hev-kit-session", hevRepo)

	// 2. bcc session under ~/workspace/clients/bristlecone sitting in shared ~/.claude/projects,
	// including a follow-up turn without cwd (MUST be refused by primary, captured by bcc).
	sharedProject := filepath.Join(home, ".claude", "projects", "shared-bristlecone")
	if err := os.MkdirAll(sharedProject, 0700); err != nil {
		t.Fatal(err)
	}
	bccSharedTurns := fmt.Sprintf(
		`{"type":"user","uuid":"u1","sessionId":"bcc-in-shared-claude","timestamp":"2026-11-22T10:00:00Z","cwd":%q,"message":{"role":"user","content":"bcc confidential shared prompt"}}`+"\n"+
			`{"type":"assistant","uuid":"u2","sessionId":"bcc-in-shared-claude","timestamp":"2026-11-22T10:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"bcc confidential follow-up without cwd"}]}}`+"\n",
		bccRepo,
	)
	if err := os.WriteFile(filepath.Join(sharedProject, "bcc-in-shared-claude.jsonl"), []byte(bccSharedTurns), 0600); err != nil {
		t.Fatal(err)
	}

	// 3. bcc session inside subscription profile ~/.local/share/client-agent/bcc/claude (even with empty cwd).
	subProfile := filepath.Join(home, ".local", "share", "client-agent", "bcc", "claude")
	captureTranscript(t, subProfile, "bcc-sub-profile-session", "")

	// 4. Direct unit check on primaryFilterTurns for transcripts originating from
	// ~/.hev/workspaces/bcc/harnesses/claude (even if cwd is empty or ~/workspace/kit).
	ownHarnessTranscript := filepath.Join(home, ".hev", "workspaces", "bcc", "harnesses", "claude", "projects", "p", "s.jsonl")
	filter := primaryFilterTurns(cfg.workspaces)
	if filter == nil {
		t.Fatal("expected non-nil primaryFilterTurns when bcc workspace is configured")
	}
	filtered := filter([]trace.Turn{
		{SessionID: "hev-kept", Workdir: hevRepo, SourcePath: filepath.Join(home, ".claude", "projects", "p", "hev.jsonl")},
		{SessionID: "bcc-harness-refused", Workdir: "", SourcePath: ownHarnessTranscript},
		{SessionID: "bcc-cwd-refused", Workdir: bccRepo, SourcePath: filepath.Join(home, ".claude", "projects", "p", "bcc.jsonl")},
		{SessionID: "bcc-cwd-refused", Workdir: "", SourcePath: filepath.Join(home, ".claude", "projects", "p", "bcc.jsonl")},
	})
	if len(filtered) != 1 || filtered[0].SessionID != "hev-kept" {
		t.Fatalf("primaryFilterTurns failed both-sided check: got %+v", filtered)
	}

	done, stop := startCaptureFixture(t, cfg, home, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	awaitCaptureStatus(t, done, func(s Status) bool {
		return len(s.Targets) == 2 && !s.Targets[0].LastRun.IsZero() && !s.Targets[1].LastRun.IsZero()
	})
	status, err := ReadStatus()
	if err != nil {
		t.Fatal(err)
	}
	stop()

	if status.Targets[0].Name != "primary" || status.Targets[0].LastError != "" {
		t.Fatalf("primary capture failed: %+v", status.Targets[0])
	}
	if status.Targets[1].Name != "bcc" || status.Targets[1].LastError != "" {
		t.Fatalf("bcc local archive capture failed: %+v", status.Targets[1])
	}

	// Primary archive (hev-traces) MUST contain hev-kit-session and hev instructions,
	// and MUST NOT contain any bcc session ID, bcc prompt text, or bcc instruction canary
	// anywhere in sessions/, blocks/, chunks/, index.jsonl, or instructions.jsonl.
	primaryArchive := filepath.Join(primaryRoot, "hev-traces")
	primaryIndex, err := os.ReadFile(filepath.Join(primaryArchive, "index.jsonl"))
	if err != nil {
		t.Fatalf("read primary index.jsonl: %v", err)
	}
	if !strings.Contains(string(primaryIndex), `"hev-kit-session"`) {
		t.Fatalf("primary archive missed hev session: %s", primaryIndex)
	}
	foundHevInstruction := false
	err = filepath.WalkDir(primaryArchive, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		text := string(data)
		if strings.Contains(text, "hev-instruction-canary") {
			foundHevInstruction = true
		}
		for _, forbidden := range []string{
			"bcc-in-shared-claude",
			"bcc-sub-profile-session",
			"bcc confidential",
			"bcc-secret-instruction-canary",
		} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("primary archive file %s leaked %q:\n%s", p, forbidden, text)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !foundHevInstruction {
		t.Fatalf("primary archive missed hev instruction capture")
	}

	// Workspace local archive (~/.hev/workspaces/bcc/archive/bcc-traces) MUST contain bcc sessions
	// and MUST NOT contain hev-kit-session, even though bcc.Hosts only lists remote ["win-oven"].
	bccArchiveIndex := filepath.Join(home, ".hev", "workspaces", "bcc", "archive", "bcc-traces", "index.jsonl")
	bccIndex, err := os.ReadFile(bccArchiveIndex)
	if err != nil {
		t.Fatalf("read bcc isolated archive index: %v", err)
	}
	for _, want := range []string{"bcc-in-shared-claude", "bcc-sub-profile-session"} {
		if !strings.Contains(string(bccIndex), want) {
			t.Fatalf("bcc isolated archive missed %q:\n%s", want, bccIndex)
		}
	}
	if strings.Contains(string(bccIndex), "hev-kit-session") {
		t.Fatalf("bcc isolated archive leaked hev session:\n%s", bccIndex)
	}
}

func TestWorkspaceCaptureSkipsRemoteWorkspaceWithoutLocalDir(t *testing.T) {
	t.Setenv("HEVD_HOST", "oven")
	cfg, _ := isolate(t, `
[workspaces.bcc]
dir = "~/workspace/clients/bristlecone"
hosts = ["win-oven"]

[workspaces.bcc.layer]
traces_namespace = "bcc-traces"
`)
	if len(cfg.captureTargets) != 0 {
		t.Fatalf("expected remote-only workspace without local dir on oven to be skipped, got %+v", cfg.captureTargets)
	}
}
