// Package filearchive keeps the trace archive in files on the host, for a
// host with no Layer API key. It writes what the indexer would send Layer, in
// the same row shapes, after the same redaction, and reads it back for
// `hev traces`, `hev browse` and `hev serve`.
//
// Layout under the archive directory (~/.hev/traces/<namespace>/):
//
//	.lock                         held across every read and write
//	meta.json                     the archive's identity and redaction baseline
//	sessions/<shard>/<key>.json   one session row, patched in place by outcomes
//	blocks/<shard>/<key>.jsonl    a session's read-side block rows
//	chunks/<shard>/<key>.jsonl    a session's searchable chunk rows
//	index.jsonl                   one line per session (key, id, start, end,
//	                              harness, workdir) for listing newest first
//	evals.jsonl                   evaluations (`hev eval put`), write-once by id
//	instructions.jsonl            instruction file versions
//	blobs/sha256/<2 hex>/<hash>   image bytes from transcripts (internal/blob),
//	                              created on the first image, kept in Layer
//	                              mode too since Layer has no object store
//
// Every read and write takes the lock and each file is replaced atomically,
// the pattern the board's filesystem store uses, so a reader never sees half a
// file and any number of processes can share the directory. A read-modify-
// write is conditional: the file is renamed into place only if it still holds
// the bytes that were read (casWrite). There is no search index: search is
// grep over the chunk files (search.go). Nothing is embedded and nothing is
// pruned: files grow until the operator removes them.
package filearchive

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/hev/kit/internal/hevpaths"
	"github.com/hev/kit/internal/preval"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/hev/kit/internal/layer"
	"github.com/hev/kit/internal/platformops"
	"github.com/hev/kit/internal/trace"
)

// Store is one namespace's archive directory.
type Store struct {
	dir       string
	namespace string
	id        string

	// lazy is set by OpenLazy while the namespace directory does not exist:
	// reads find nothing and create nothing; the first write creates it.
	mu   sync.Mutex
	lazy bool
}

// DirEnv overrides the archive root (the parent of the namespace directories).
const DirEnv = "HEV_ARCHIVE_DIR"

// DefaultRoot is ~/.hev/traces, or the legacy ~/.hev/archive on a machine
// that has it and no ~/.hev/traces (see internal/hevpaths).
func DefaultRoot() string {
	return hevpaths.ResolveHome(hevpaths.Home(), hevpaths.Traces).Dir
}

// Root resolves the archive root: the environment override, then the
// configured value, then the default.
func Root(configured string) string {
	if v := strings.TrimSpace(os.Getenv(DirEnv)); v != "" {
		return v
	}
	if strings.TrimSpace(configured) != "" {
		return configured
	}
	return DefaultRoot()
}

var safeNamespace = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// Open returns the archive for namespace under root, creating it if needed.
// It never opens a network connection.
func Open(root, namespace string) (*Store, error) {
	if namespace == "" {
		namespace = "hev-traces"
	}
	if !safeNamespace.MatchString(namespace) {
		return nil, fmt.Errorf("archive namespace %q must be letters, digits, '.', '_' or '-'", namespace)
	}
	if root == "" {
		root = DefaultRoot()
	}
	abs, err := filepath.Abs(filepath.Join(root, namespace))
	if err != nil {
		return nil, err
	}
	s := &Store{dir: abs, namespace: namespace}
	if err := s.create(); err != nil {
		return nil, err
	}
	return s, nil
}

// OpenLazy is Open for a command that may only read. When the namespace
// directory already exists it is Open. When it does not, nothing is
// created: every read finds an empty archive, and the first write creates
// the directory as Open would have. A search, a list or a status check on a
// machine with no archive leaves no archive behind.
func OpenLazy(root, namespace string) (*Store, error) {
	if namespace == "" {
		namespace = "hev-traces"
	}
	if !safeNamespace.MatchString(namespace) {
		return nil, fmt.Errorf("archive namespace %q must be letters, digits, '.', '_' or '-'", namespace)
	}
	if root == "" {
		root = DefaultRoot()
	}
	abs, err := filepath.Abs(filepath.Join(root, namespace))
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(abs); err == nil {
		return Open(root, namespace)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("archive directory: %w", err)
	}
	return &Store{dir: abs, namespace: namespace, lazy: true}, nil
}

// create makes the namespace directory and gives it its identity.
func (s *Store) create() error {
	for _, sub := range []string{"sessions", "blocks", "chunks"} {
		if err := platformops.MkdirAll(filepath.Join(s.dir, sub), 0o700); err != nil {
			return fmt.Errorf("archive directory: %w", err)
		}
	}
	if err := s.ensureID(); err != nil {
		return fmt.Errorf("archive identity: %w", err)
	}
	// An archive written by a 0.7 preview carries the inverted index search
	// used before it was grep. Nothing reads it now.
	if _, err := os.Stat(filepath.Join(s.dir, "index")); err == nil {
		_ = s.withLock(func() error { return os.RemoveAll(filepath.Join(s.dir, "index")) })
	}
	return nil
}

// materialize creates a lazy store's directory. With onlyIfPresent it does
// so only when another process (the daemon) has made the directory since:
// it reports false, creating nothing, when there is still no archive.
//
// A store whose directory has been removed since it was opened (an archive
// reset under a running daemon or hev collect) is lazy again: reads find it
// empty instead of failing on the lock file, and the next write recreates it.
func (s *Store) materialize(onlyIfPresent bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.lazy {
		if _, err := os.Stat(s.dir); !errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		s.lazy = true
	}
	if onlyIfPresent {
		if _, err := os.Stat(s.dir); errors.Is(err, os.ErrNotExist) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
	s.lazy = false
	if err := s.create(); err != nil {
		s.lazy = true
		return false, err
	}
	return true, nil
}

// BlobsDir is where a namespace's image bytes are kept on this host, in
// either storage mode: <root>/<namespace>/blobs. It creates nothing; the
// blob store makes the directory on its first write.
func BlobsDir(root, namespace string) (string, error) {
	if namespace == "" {
		namespace = "hev-traces"
	}
	if !safeNamespace.MatchString(namespace) {
		return "", fmt.Errorf("archive namespace %q must be letters, digits, '.', '_' or '-'", namespace)
	}
	if root == "" {
		root = DefaultRoot()
	}
	return filepath.Abs(filepath.Join(root, namespace, "blobs"))
}

// Dir is the namespace directory.
func (s *Store) Dir() string { return s.dir }

// Namespace is the archive's namespace name.
func (s *Store) Namespace() string { return s.namespace }

// ArchiveID scopes the indexer's unchanged-unit cache to this archive: its
// directory and the identity it was created with.
// It is asked before indexing, so a lazy store is created here.
func (s *Store) ArchiveID() string {
	_, _ = s.materialize(false)
	return "file\x00" + s.dir + "\x00" + s.id
}

// ChunkRunes is the chunk ceiling. Nothing is embedded, so there is no model
// limit to respect; the parser's ceiling keeps chunks the size Layer's are.
func (s *Store) ChunkRunes() int { return trace.MaxRunes }

// locked runs a write under the archive lock, creating a lazy store's
// directory first.
func (s *Store) locked(fn func() error) error {
	if _, err := s.materialize(false); err != nil {
		return err
	}
	return s.withLock(fn)
}

// lockedRead runs a read under the archive lock. On a lazy store whose
// directory still does not exist it runs nothing and creates nothing: the
// archive is empty.
func (s *Store) lockedRead(fn func() error) error {
	if ok, err := s.materialize(true); err != nil || !ok {
		return err
	}
	return s.withLock(fn)
}

func (s *Store) withLock(fn func() error) error {
	unlock, err := platformops.LockPath(filepath.Join(s.dir, ".lock"), false)
	if err != nil {
		return fmt.Errorf("lock trace archive: %w", err)
	}
	defer unlock()
	return fn()
}

// keyOf names a session's files. Lowercase ids that are already safe file
// names are used as they are, so `hev traces show <prefix>` can find them by
// name; anything else is hashed (and the id is read from the file).
var plainKey = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,127}$`)

const instructionsKey = "~instructions"

func keyOf(sessionID string) string {
	if sessionID == "" {
		return instructionsKey
	}
	if plainKey.MatchString(sessionID) {
		return sessionID
	}
	sum := sha256.Sum256([]byte(sessionID))
	return "~" + hex.EncodeToString(sum[:16])
}

func shard(key string) string {
	if strings.HasPrefix(key, "~") {
		return "~" + key[1:3]
	}
	return key[:2]
}

func (s *Store) path(kind, key string) string {
	ext := ".jsonl"
	if kind == "sessions" {
		ext = ".json"
	}
	return filepath.Join(s.dir, kind, shard(key), key+ext)
}

func (s *Store) write(path string, data []byte) error {
	if err := platformops.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return platformops.WriteFileAtomic(path, data, 0o600)
}

func remove(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// readFile reads a whole file; a missing file is nil.
func readFile(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

// errConflict is a conditional write that found the file changed since it
// was read.
var errConflict = errors.New("archive file changed while it was being updated")

// casWrite replaces path with data only if it still holds prev (nil: does
// not exist), compare-and-rename. Every writer holds the archive lock, so a
// conflict means something outside kit changed the file; the write is
// refused rather than losing that change.
func (s *Store) casWrite(path string, prev, data []byte) error {
	cur, err := readFile(path)
	if err != nil {
		return err
	}
	if (cur == nil) != (prev == nil) || !bytes.Equal(cur, prev) {
		return fmt.Errorf("%s: %w", path, errConflict)
	}
	return s.write(path, data)
}

// readLines reads one JSON object per line. A missing file is empty.
func readLines(path string) ([][]byte, error) {
	b, err := readFile(path)
	if err != nil {
		return nil, err
	}
	return splitLines(b)
}

func splitLines(b []byte) ([][]byte, error) {
	if b == nil {
		return nil, nil
	}
	var out [][]byte
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 1<<20), 1<<30)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		out = append(out, append([]byte(nil), line...))
	}
	return out, sc.Err()
}

// idOf reads the "id" attribute of a stored row.
func idOf(line []byte) string {
	var v struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(line, &v)
	return v.ID
}

// upsertLines merges rows into a session's JSONL file by id, keeping the file
// sorted by id so the same rows always produce the same bytes.
func (s *Store) upsertLines(path string, rows map[string][]byte) (bool, error) {
	prev, err := readFile(path)
	if err != nil {
		return false, err
	}
	existing, err := splitLines(prev)
	if err != nil {
		return false, err
	}
	byID := make(map[string][]byte, len(existing)+len(rows))
	for _, line := range existing {
		byID[idOf(line)] = line
	}
	changed := false
	for id, line := range rows {
		if old, ok := byID[id]; !ok || !bytes.Equal(old, line) {
			changed = true
		}
		byID[id] = line
	}
	if !changed {
		return false, nil
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var buf bytes.Buffer
	for _, id := range ids {
		buf.Write(byID[id])
		buf.WriteByte('\n')
	}
	return true, s.casWrite(path, prev, buf.Bytes())
}

// Write upserts chunk rows: the searchable text.
func (s *Store) Write(rows []layer.Row) (layer.WriteResult, error) {
	if len(rows) == 0 {
		return layer.WriteResult{}, nil
	}
	grouped := map[string]map[string][]byte{}
	for _, row := range rows {
		if row.ID == "" {
			return layer.WriteResult{}, fmt.Errorf("chunk row without id")
		}
		b, err := json.Marshal(row)
		if err != nil {
			return layer.WriteResult{}, err
		}
		k := keyOf(row.SessionID)
		if grouped[k] == nil {
			grouped[k] = map[string][]byte{}
		}
		grouped[k][row.ID] = b
	}
	err := s.locked(func() error {
		for k, group := range grouped {
			if _, err := s.upsertLines(s.path("chunks", k), group); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return layer.WriteResult{}, err
	}
	return layer.WriteResult{RowsUpserted: len(rows)}, nil
}

// WriteBlocks upserts the lossless read-side blocks the dashboard renders.
func (s *Store) WriteBlocks(rows []trace.BlockRow) (layer.WriteResult, error) {
	if len(rows) == 0 {
		return layer.WriteResult{}, nil
	}
	grouped := map[string]map[string][]byte{}
	for _, row := range rows {
		if row.ID == "" {
			return layer.WriteResult{}, fmt.Errorf("block row without id")
		}
		b, err := json.Marshal(row)
		if err != nil {
			return layer.WriteResult{}, err
		}
		k := keyOf(row.SessionID)
		if grouped[k] == nil {
			grouped[k] = map[string][]byte{}
		}
		grouped[k][row.ID] = b
	}
	err := s.locked(func() error {
		for k, group := range grouped {
			if _, err := s.upsertLines(s.path("blocks", k), group); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return layer.WriteResult{}, err
	}
	return layer.WriteResult{RowsUpserted: len(rows)}, nil
}

// session is a stored session object and the bytes it was read from, for
// the conditional write that replaces it.
type session struct {
	obj  map[string]json.RawMessage
	prev []byte
}

// readSession returns the stored session object; obj is nil when there is
// none.
func (s *Store) readSession(key string) (session, error) {
	b, err := readFile(s.path("sessions", key))
	if err != nil || b == nil {
		return session{}, err
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(b, &obj); err != nil {
		return session{}, fmt.Errorf("archive session %s: %w", key, err)
	}
	return session{obj: obj, prev: b}, nil
}

func (s *Store) writeSession(key string, cur session, obj map[string]json.RawMessage) error {
	b, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	return s.casWrite(s.path("sessions", key), cur.prev, append(b, '\n'))
}

func objectOf(v any) (map[string]json.RawMessage, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var obj map[string]json.RawMessage
	return obj, json.Unmarshal(b, &obj)
}

// outcomeKeys are the attributes the outcome sweep owns. Capture never
// overwrites them, as on Layer.
func outcomeKeys(row trace.SessionRow) map[string]bool {
	keys := map[string]bool{"outcome_details": true}
	if obj, err := objectOf(row.SessionOutcomes); err == nil {
		for k := range obj {
			keys[k] = true
		}
	}
	return keys
}

func isOutcomeKey(keys map[string]bool, k string) bool {
	return keys[k] || strings.HasPrefix(k, "ci_workflow_") || strings.HasPrefix(k, "commit_outcome_")
}

// WriteSessions advances session rows the way the Layer client does: an
// older source never rolls a newer row back, populated linkage and commits
// are kept and merged, and summaries and outcomes belong to their own
// writers.
func (s *Store) WriteSessions(rows []trace.SessionRow) (layer.WriteResult, error) {
	seen := map[string]bool{}
	for _, row := range rows {
		if row.ID == "" || seen[row.ID] {
			return layer.WriteResult{}, fmt.Errorf("missing or duplicate session ID")
		}
		seen[row.ID] = true
	}
	written := 0
	err := s.locked(func() error {
		// The listing follows every row written, even when a later row
		// fails.
		listed := map[string]*listEntry{}
		err := s.writeSessions(rows, &written, listed)
		if lerr := s.relist(listed); err == nil {
			err = lerr
		}
		return err
	})
	return layer.WriteResult{RowsUpserted: written}, err
}

func (s *Store) writeSessions(rows []trace.SessionRow, written *int, listed map[string]*listEntry) error {
	{
		for _, input := range rows {
			key := keyOf(input.ID)
			stored, err := s.readSession(key)
			if err != nil {
				return err
			}
			current := stored.obj
			row := input
			row.Commits = append(trace.StringList(nil), input.Commits...)
			if current != nil {
				var old trace.SessionRow
				linkage := map[string]json.RawMessage{}
				for _, k := range []string{"id", "session_id", "end", "commits", "pr", "workdir", "repo_url", "branch"} {
					if raw, ok := current[k]; ok {
						linkage[k] = raw
					}
				}
				b, _ := json.Marshal(linkage)
				if err := json.Unmarshal(b, &old); err != nil {
					return err
				}
				if old.End > input.End {
					continue
				}
				if old.SessionID != "" && input.SessionID != "" && old.SessionID != input.SessionID {
					return fmt.Errorf("session identity conflict: %s", input.ID)
				}
				if row.SessionID == "" {
					row.SessionID = old.SessionID
				}
				for _, pair := range []struct {
					dst *string
					src string
				}{{&row.PR, old.PR}, {&row.Workdir, old.Workdir}, {&row.RepoURL, old.RepoURL}, {&row.Branch, old.Branch}} {
					if pair.src != "" {
						*pair.dst = pair.src
					}
				}
				row.Commits = append(row.Commits, old.Commits...)
			}
			row.Commits = uniqueSorted(row.Commits)
			row.Evaluation = nil // Evaluation belongs to the conditional enrichment writer.
			obj, err := objectOf(row)
			if err != nil {
				return err
			}
			if current != nil {
				delete(obj, "summary")
				delete(obj, "summary_reason")
				delete(obj, "summary_backfilled")
				owned := outcomeKeys(row)
				for k := range obj {
					if isOutcomeKey(owned, k) {
						delete(obj, k)
					}
				}
				for k, v := range obj {
					current[k] = v
				}
				obj = current
			}
			if err := s.writeSession(key, stored, obj); err != nil {
				return err
			}
			listed[key] = entryOf(key, obj)
			*written++
		}
		return nil
	}
}

func uniqueSorted(in trace.StringList) trace.StringList {
	sort.Strings(in)
	out := trace.StringList{}
	for _, v := range in {
		if len(out) == 0 || out[len(out)-1] != v {
			out = append(out, v)
		}
	}
	return out
}

// SummariesServed is always nil: files take patches.
func (s *Store) SummariesServed() error { return nil }

// PatchSessionSummaries sets only the summary on existing session rows.
func (s *Store) PatchSessionSummaries(rows []trace.SessionRow) (layer.WriteResult, error) {
	n := 0
	err := s.locked(func() error {
		for _, row := range rows {
			if strings.TrimSpace(row.Summary) == "" {
				continue
			}
			key := keyOf(row.ID)
			stored, err := s.readSession(key)
			if err != nil {
				return err
			}
			current := stored.obj
			if current == nil {
				continue
			}
			current["summary"], _ = json.Marshal(row.Summary)
			current["summary_reason"], _ = json.Marshal("")
			current["summary_backfilled"], _ = json.Marshal(true)
			if err := s.writeSession(key, stored, current); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return layer.WriteResult{RowsUpserted: n}, err
}

// OutcomePage is a bounded id-cursor scan over sessions that ended at or
// after since, as on Layer.
func (s *Store) OutcomePage(ctx context.Context, after string, since int64, limit int) ([]trace.SessionRow, error) {
	if limit < 1 || limit > 1000 {
		return nil, fmt.Errorf("outcome page limit must be 1..1000")
	}
	filter := []any{"And", []any{[]any{"end", "Gte", since}, []any{"id", "Gt", after}}}
	rows, err := s.ListSessionRows(-1, filter)
	if err != nil {
		return nil, err
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	if len(rows) > limit {
		rows = rows[:limit]
	}
	for i := range rows {
		rows[i].FirstPrompt = ""
	}
	return rows, ctx.Err()
}

// PatchOutcomes writes only enrichment: outcomes, the PR and merged commits.
func (s *Store) PatchOutcomes(ctx context.Context, row trace.SessionRow) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.locked(func() error {
		key := keyOf(row.ID)
		stored, err := s.readSession(key)
		if err != nil {
			return err
		}
		current := stored.obj
		if current == nil {
			return fmt.Errorf("session %s is not in the archive", row.ID)
		}
		var old trace.SessionRow
		b, _ := json.Marshal(current)
		if err := json.Unmarshal(b, &old); err != nil {
			return err
		}
		row.Commits = uniqueSorted(append(append(trace.StringList{}, row.Commits...), old.Commits...))
		if row.PR == "" {
			row.PR = old.PR
		}
		patch, err := objectOf(row.SessionOutcomes)
		if err != nil {
			return err
		}
		if len(row.WorkflowAttributes) > 0 {
			details, err := json.Marshal(row.WorkflowAttributes)
			if err != nil {
				return err
			}
			patch["outcome_details"], _ = json.Marshal(string(details))
		}
		patch["pr"], _ = json.Marshal(row.PR)
		patch["commits"], _ = json.Marshal(row.Commits)
		for k, v := range patch {
			current[k] = v
		}
		return s.writeSession(key, stored, current)
	})
}

// sessionFiles lists every session file key on disk.
func (s *Store) keys(kind string) ([]string, error) {
	shards, err := os.ReadDir(filepath.Join(s.dir, kind))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, sh := range shards {
		if !sh.IsDir() {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(s.dir, kind, sh.Name()))
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || strings.HasPrefix(name, ".") {
				continue // temporary files from an atomic write
			}
			ext := filepath.Ext(name)
			if ext != ".json" && ext != ".jsonl" {
				continue
			}
			out = append(out, strings.TrimSuffix(name, ext))
		}
	}
	sort.Strings(out)
	return out, nil
}

// sessionObjects reads every session row in parallel. Files that vanish
// mid-scan (a concurrent delete) are skipped.
func (s *Store) sessionObjects() ([][]byte, error) {
	_, objects, err := s.sessionFiles()
	return objects, err
}

// sessionFiles is sessionObjects with each object's file key.
func (s *Store) sessionFiles() ([]string, [][]byte, error) {
	keys, err := s.keys("sessions")
	if err != nil {
		return nil, nil, err
	}
	out := make([][]byte, len(keys))
	errs := make([]error, len(keys))
	var wg sync.WaitGroup
	next := make(chan int)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				b, err := os.ReadFile(s.path("sessions", keys[i]))
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				out[i], errs[i] = b, err
			}
		}()
	}
	for i := range keys {
		next <- i
	}
	close(next)
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, nil, err
		}
	}
	var keptKeys []string
	kept := out[:0]
	for i, b := range out {
		if len(b) > 0 {
			kept = append(kept, b)
			keptKeys = append(keptKeys, keys[i])
		}
	}
	return keptKeys, kept, nil
}

// ListSessionRows reads session rows that match filter, newest start first.
// A positive topK keeps that many.
func (s *Store) ListSessionRows(topK int, filter any) ([]trace.SessionRow, error) {
	match, err := compileFilter(filter)
	if err != nil {
		return nil, err
	}
	var objects [][]byte
	read := func() (err error) { objects, err = s.sessionObjects(); return err }
	if filter == nil && topK > 0 {
		// The newest few, from the listing: read only their files.
		read = func() (err error) { objects, err = s.newestSessions(topK); return err }
	}
	if err := s.lockedRead(read); err != nil {
		return nil, err
	}
	// Decode in parallel; a filter needs the generic form as well.
	type decoded struct {
		row  trace.SessionRow
		keep bool
		err  error
	}
	out := make([]decoded, len(objects))
	var wg sync.WaitGroup
	next := make(chan int)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				d := &out[i]
				if filter != nil {
					m, err := decodeRow(objects[i])
					if err != nil {
						d.err = err
						continue
					}
					if !match(m) {
						continue
					}
				}
				d.err = json.Unmarshal(objects[i], &d.row)
				d.keep = d.err == nil
			}
		}()
	}
	for i := range objects {
		next <- i
	}
	close(next)
	wg.Wait()
	rows := make([]trace.SessionRow, 0, len(objects))
	for _, d := range out {
		if d.err != nil {
			return nil, fmt.Errorf("archive session: %w", d.err)
		}
		if d.keep {
			rows = append(rows, d.row)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Start != rows[j].Start {
			return rows[i].Start > rows[j].Start
		}
		return rows[i].ID < rows[j].ID
	})
	if topK > 0 && len(rows) > topK {
		rows = rows[:topK]
	}
	return rows, nil
}

// ListBlockRows reads one session's block rows in transcript order.
func (s *Store) ListBlockRows(sessionID string) ([]trace.BlockRow, error) {
	var lines [][]byte
	if err := s.lockedRead(func() (err error) { lines, err = readLines(s.path("blocks", keyOf(sessionID))); return err }); err != nil {
		return nil, err
	}
	rows := make([]trace.BlockRow, 0, len(lines))
	for _, line := range lines {
		var row trace.BlockRow
		if err := json.Unmarshal(line, &row); err != nil {
			return nil, fmt.Errorf("archive block: %w", err)
		}
		if row.SessionID == sessionID {
			rows = append(rows, row)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Seq < rows[j].Seq })
	return rows, nil
}

// chunkRows reads one key's chunk rows.
func (s *Store) chunkRows(key string) ([]layer.Row, error) {
	lines, err := readLines(s.path("chunks", key))
	if err != nil {
		return nil, err
	}
	rows := make([]layer.Row, 0, len(lines))
	for _, line := range lines {
		var row layer.Row
		if err := json.Unmarshal(line, &row); err != nil {
			return nil, fmt.Errorf("archive chunk: %w", err)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// ChunkRowsOf returns exactly one session's chunk rows, in transcript
// order. Unlike SessionRows it takes the empty id too, for chunks that name
// no session (kept under the instructions key), and it reads only that
// session's file.
func (s *Store) ChunkRowsOf(sessionID string) (rows []layer.Row, err error) {
	err = s.lockedRead(func() error {
		all, err := s.chunkRows(keyOf(sessionID))
		for _, r := range all {
			if r.SessionID == sessionID {
				rows = append(rows, r)
			}
		}
		return err
	})
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Seq != rows[j].Seq {
			return rows[i].Seq < rows[j].Seq
		}
		return rows[i].Part < rows[j].Part
	})
	return rows, err
}

// RowSessionIDs lists, sorted and distinct, the session ids of every chunk
// and block file, "" included when chunks name no session. It finds what
// ListSessionRows cannot: rows with no session row, such as instruction
// chunks (session id instruction-<version>) and sessionless chunks. A
// plain file key is its session id; a hashed one is read.
func (s *Store) RowSessionIDs() (ids []string, err error) {
	err = s.lockedRead(func() error {
		seen := map[string]bool{}
		for _, kind := range []string{"chunks", "blocks"} {
			keys, err := s.keys(kind)
			if err != nil {
				return err
			}
			for _, k := range keys {
				if !strings.HasPrefix(k, "~") {
					seen[k] = true
					continue
				}
				lines, err := readLines(s.path(kind, k))
				if err != nil {
					return err
				}
				for _, line := range lines {
					var row struct {
						SessionID string `json:"session_id"`
					}
					if err := json.Unmarshal(line, &row); err != nil {
						return fmt.Errorf("archive %s: %w", kind, err)
					}
					seen[row.SessionID] = true
				}
			}
		}
		for id := range seen {
			ids = append(ids, id)
		}
		return nil
	})
	sort.Strings(ids)
	return ids, err
}

// SessionRows returns the chunks of every session whose id starts with
// prefix, in transcript order: what `hev traces show` reassembles.
func (s *Store) SessionRows(prefix string) (rows []layer.Row, err error) {
	if prefix == "" {
		return nil, nil
	}
	err = s.lockedRead(func() error { rows, err = s.sessionRows(prefix); return err })
	return rows, err
}

func (s *Store) sessionRows(prefix string) ([]layer.Row, error) {
	keys, err := s.keys("chunks")
	if err != nil {
		return nil, err
	}
	var rows []layer.Row
	for _, k := range keys {
		if k == instructionsKey {
			continue
		}
		if !strings.HasPrefix(k, "~") && !strings.HasPrefix(k, prefix) && !strings.HasPrefix(prefix, k) {
			continue
		}
		chunks, err := s.chunkRows(k)
		if err != nil {
			return nil, err
		}
		for _, r := range chunks {
			if strings.HasPrefix(r.SessionID, prefix) {
				rows = append(rows, r)
			}
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].SessionID != rows[j].SessionID {
			return rows[i].SessionID < rows[j].SessionID
		}
		if rows[i].Seq != rows[j].Seq {
			return rows[i].Seq < rows[j].Seq
		}
		return rows[i].Part < rows[j].Part
	})
	return rows, nil
}

// ArchiveIdentityRows lists ownership coordinates for the redaction
// migration: chunks (suffix ""), blocks ("-blocks") or sessions ("-sessions").
func (s *Store) ArchiveIdentityRows(suffix string) (out []layer.Row, err error) {
	err = s.lockedRead(func() error { out, err = s.archiveIdentityRows(suffix); return err })
	return out, err
}

func (s *Store) archiveIdentityRows(suffix string) ([]layer.Row, error) {
	var out []layer.Row
	switch suffix {
	case "-sessions":
		objects, err := s.sessionObjects()
		if err != nil {
			return nil, err
		}
		for _, b := range objects {
			var r layer.Row
			if err := json.Unmarshal(b, &r); err != nil {
				return nil, err
			}
			out = append(out, layer.Row{ID: r.ID, SessionID: r.SessionID, Host: r.Host, Harness: r.Harness})
		}
	case "", "-blocks":
		kind := "chunks"
		if suffix == "-blocks" {
			kind = "blocks"
		}
		keys, err := s.keys(kind)
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			lines, err := readLines(s.path(kind, k))
			if err != nil {
				return nil, err
			}
			for _, line := range lines {
				var r layer.Row
				if err := json.Unmarshal(line, &r); err != nil {
					return nil, err
				}
				id := layer.Row{ID: r.ID, SessionID: r.SessionID}
				if kind == "chunks" {
					id.SourcePath, id.Host, id.Harness = r.SourcePath, r.Host, r.Harness
				}
				out = append(out, id)
			}
		}
	default:
		return nil, fmt.Errorf("unknown archive namespace suffix %q", suffix)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// DeleteSessionArchive removes a session's chunks, blocks and row.
func (s *Store) DeleteSessionArchive(id string) error {
	key := keyOf(id)
	return s.locked(func() error {
		for _, kind := range []string{"chunks", "blocks", "sessions"} {
			if err := remove(s.path(kind, key)); err != nil {
				return err
			}
		}
		if err := s.deleteEvals(id); err != nil {
			return err
		}
		return s.relist(map[string]*listEntry{key: nil})
	})
}

func (s *Store) instructionsPath() string { return filepath.Join(s.dir, "instructions.jsonl") }

// InstructionVersions lists the versions recorded for one file on one host.
func (s *Store) InstructionVersions(path, host string) ([]layer.InstructionVersion, error) {
	var lines [][]byte
	if err := s.lockedRead(func() (err error) { lines, err = readLines(s.instructionsPath()); return err }); err != nil {
		return nil, err
	}
	var out []layer.InstructionVersion
	for _, line := range lines {
		var v layer.InstructionVersion
		if err := json.Unmarshal(line, &v); err != nil {
			return nil, err
		}
		if v.Path == path && v.Host == host {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// WriteInstructionVersions upserts version rows by id.
func (s *Store) WriteInstructionVersions(rows []layer.InstructionVersion) error {
	group := map[string][]byte{}
	for _, r := range rows {
		b, err := json.Marshal(r)
		if err != nil {
			return err
		}
		group[r.ID] = b
	}
	return s.locked(func() error {
		_, err := s.upsertLines(s.instructionsPath(), group)
		return err
	})
}

func (s *Store) ReadEvaluation(id string) (eval *preval.Evaluation, etag string, err error) {
	err = s.lockedRead(func() error {
		stored, err := s.readSession(keyOf(id))
		if err != nil {
			return err
		}
		if stored.obj == nil {
			return os.ErrNotExist
		}
		eval, etag, err = preval.TraceRevision(stored.obj)
		return err
	})
	if etag == "" && err == nil {
		err = os.ErrNotExist
	}
	return
}

// SetEvaluation preserves session contents and verifies the recorded attempt.
func (s *Store) SetEvaluation(id string, eval preval.Evaluation) error {
	_, err := s.SetEvaluationConditional(context.Background(), id, "", eval)
	return err
}

func (s *Store) SetEvaluationConditional(ctx context.Context, id, expected string, eval preval.Evaluation) (etag string, err error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	err = s.locked(func() error {
		key := keyOf(id)
		stored, err := s.readSession(key)
		if err != nil {
			return err
		}
		if stored.obj == nil {
			return os.ErrNotExist
		}
		_, prior, err := preval.TraceRevision(stored.obj)
		if err != nil {
			return err
		}
		if expected != "" && expected != prior || !preval.TraceMatches(stored.obj, id, eval.Provenance) {
			return preval.ErrConflict
		}
		changed, err := preval.Patch(stored.obj, eval)
		if err != nil {
			return err
		}
		if changed {
			if err := s.writeSession(key, stored, stored.obj); err != nil {
				return err
			}
		}
		_, etag, err = preval.TraceRevision(stored.obj)
		return err
	})
	return
}

// EvaluationSample returns a bounded set of text blocks from one session.
func (s *Store) EvaluationSample(ctx context.Context, id string) (sample string, err error) {
	err = s.lockedRead(func() error {
		file, err := os.Open(s.path("blocks", keyOf(id)))
		if err != nil {
			return err
		}
		defer file.Close()
		scanner := bufio.NewScanner(io.LimitReader(file, 192<<10))
		scanner.Buffer(make([]byte, 4096), 64<<10)
		var text strings.Builder
		for text.Len() < 4800 && scanner.Scan() {
			if err := ctx.Err(); err != nil {
				return err
			}
			var row trace.BlockRow
			if json.Unmarshal(scanner.Bytes(), &row) == nil && row.SessionID == id {
				text.WriteString(row.Text[:min(len(row.Text), 4799-text.Len())])
				text.WriteByte('\n')
			}
		}
		sample = text.String()
		return nil
	})
	return sample, err
}
