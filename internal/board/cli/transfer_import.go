package cli

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hev/kit/internal/blob"
	"github.com/hev/kit/internal/board/store"
	"github.com/hev/kit/internal/platformops"
)

const provenanceLabel = "Legacy board import: "

type legacyProvenance struct {
	Key     string       `json:"key"`
	Board   string       `json:"board"`
	Thread  int64        `json:"thread"`
	Post    int          `json:"post"`
	Poster  store.Poster `json:"poster"`
	Created time.Time    `json:"created"`
	Updated *time.Time   `json:"thread_updated,omitempty"`
}

func transferDigest(value string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
}

func (t archiveThread) key() string {
	// Stable across URL, directory and archive sources. The creation time
	// distinguishes the same numeric ID on separate boards with the same slug.
	created := t.Thread.Created
	if created.IsZero() {
		created = t.Posts[0].Created
	}
	identity := fmt.Sprintf("%s/%d/%s", t.Thread.Board, t.Thread.ID, created.UTC().Format(time.RFC3339Nano))
	if created.IsZero() {
		identity += "/" + t.Thread.Title + "/" + t.Posts[0].Body
	}
	return transferDigest(identity)
}

func transferPost(t archiveThread, p store.Post, key string) transferPostInput {
	original := legacyProvenance{
		Key: key, Board: t.Thread.Board, Thread: t.Thread.ID,
		Post: p.N, Poster: p.Poster, Created: p.Created,
	}
	if p.N == 1 {
		updated := t.Thread.Updated
		original.Updated = &updated
	}
	data, _ := json.Marshal(original) // Only JSON primitives and validated timestamps.
	poster := p.Poster
	if poster.Author == "" {
		poster.Author = "legacy-import"
	}
	return transferPostInput{Poster: poster, Body: provenanceLabel + string(data) + "\n\n" + p.Body, Images: p.Images}
}

type transferPostInput struct {
	store.Poster
	Body   string        `json:"body"`
	Images []store.Image `json:"images,omitempty"`
}
type transferThreadInput struct {
	transferPostInput
	Board string   `json:"board"`
	Title string   `json:"title"`
	Tags  []string `json:"tags"`
}

func markerPost(p store.Post, key string, legacyID int64, board string) int {
	first, _, _ := strings.Cut(p.Body, "\n")
	raw, ok := strings.CutPrefix(first, provenanceLabel)
	if !ok {
		return 0
	}
	var marker legacyProvenance
	if json.Unmarshal([]byte(raw), &marker) != nil || marker.Key != key || marker.Thread != legacyID || marker.Board != board || marker.Post < 1 {
		return 0
	}
	return marker.Post
}

type transferProgress struct {
	ID   int64 `json:"thread"`
	Post int   `json:"post"`
}

type transferCheckpoint struct {
	Version int                         `json:"version"`
	Target  string                      `json:"target"`
	Threads map[string]transferProgress `json:"threads"`
}

func loadTransferCheckpoint(path, target string) (transferCheckpoint, error) {
	s := transferCheckpoint{Version: archiveVersion, Target: target, Threads: make(map[string]transferProgress)}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, errors.New("could not open import checkpoint")
	}
	defer file.Close()
	const limit = 16 << 20
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &s) != nil ||
		s.Version != archiveVersion || s.Threads == nil || len(s.Threads) > maxTransferThreads {
		return s, errors.New("invalid import checkpoint")
	}
	if s.Target != target {
		return s, errors.New("import checkpoint belongs to another target board")
	}
	for key, progress := range s.Threads {
		if !blob.ValidHash(key) || progress.ID <= 0 || progress.Post <= 0 {
			return s, errors.New("invalid import checkpoint entry")
		}
	}
	return s, nil
}

type transferSummary struct {
	Threads int
	Replies int
	Images  int
	Skipped int
}

type migrationTarget struct {
	api transferHTTP
	// A dry-run against local files uses a read-only snapshot instead of
	// opening a store, which could initialize or upgrade the target.
	files     []archiveThread
	dryRun    bool
	tagPrefix string
	state     transferCheckpoint
	statePath string
	uploaded  map[string]bool
	limit     int64
	summary   transferSummary
}

func matchesImport(t store.ThreadSnapshot, source archiveThread, key string) bool {
	return t.Thread.Board == source.Thread.Board && len(t.Posts) > 0 &&
		t.Posts[0].N == 1 && markerPost(t.Posts[0], key, source.Thread.ID, source.Thread.Board) == 1
}

func (m *migrationTarget) find(t archiveThread, key, tag string, hint int64) (store.ThreadSnapshot, error) {
	if m.files != nil {
		for _, row := range m.files {
			if matchesImport(row.ThreadSnapshot, t, key) {
				return row.ThreadSnapshot, nil
			}
		}
		return store.ThreadSnapshot{}, nil
	}
	if hint != 0 {
		row, err := m.api.thread(hint)
		if err != nil && !transferStatus(err, http.StatusNotFound) {
			return row, err
		}
		if err == nil && matchesImport(row, t, key) {
			return row, nil
		}
	}
	rows, err := m.api.threads(tag)
	if err != nil {
		return store.ThreadSnapshot{}, err
	}
	var existing store.ThreadSnapshot
	for _, info := range rows {
		if info.Board != t.Thread.Board {
			continue
		}
		row, err := m.api.thread(info.ID)
		if err != nil {
			return row, err
		}
		if matchesImport(row, t, key) {
			if existing.Thread.ID != 0 {
				return row, errors.New("target contains multiple copies of this legacy thread")
			}
			existing = row
		}
	}
	return existing, nil
}

func (m *migrationTarget) save(key string, id int64, n int) error {
	p := transferProgress{ID: id, Post: n}
	if m.state.Threads[key] == p {
		return nil
	}
	if _, exists := m.state.Threads[key]; !exists && len(m.state.Threads) >= maxTransferThreads {
		return errors.New("import checkpoint exceeds the thread limit")
	}
	m.state.Threads[key] = p
	raw, err := json.Marshal(m.state)
	if err != nil || platformops.WriteFileAtomic(m.statePath, raw, 0o600) != nil {
		return errors.New("could not save import checkpoint")
	}
	return nil
}

func (m *migrationTarget) images(a *transferArchive, images []store.Image) error {
	if len(images) == 0 {
		return nil
	}
	if m.limit == 0 {
		if m.files != nil {
			m.limit = a.imageLimit
		} else {
			limit, err := archiveImageLimit(m.api)
			if err != nil {
				return fmt.Errorf("read target image limit: %w", err)
			}
			m.limit = limit
		}
	}
	for _, im := range images {
		if m.uploaded[im.SHA256] {
			continue
		}
		data, err := a.imageBytes(im, m.limit)
		if err != nil {
			return err
		}
		if !m.dryRun {
			err := transferRetry(func() error {
				raw, err := m.api.request(http.MethodPost, "/api/blobs", "application/octet-stream", data, 1<<20)
				if err != nil {
					return err
				}
				var result struct {
					SHA256 string `json:"sha256"`
				}
				if json.Unmarshal(raw, &result) != nil || result.SHA256 != im.SHA256 {
					return errors.New("board returned an invalid image upload receipt")
				}
				return nil
			}, nil) // Uploads are content-addressed by the server.
			if err != nil {
				return fmt.Errorf("upload image: %w", err)
			}
		}
		m.uploaded[im.SHA256] = true
		m.summary.Images++
	}
	return nil
}

func (m *migrationTarget) importThread(a *transferArchive, t archiveThread) error {
	key := t.key()
	tag := "legacy-board-" + key
	target, err := m.find(t, key, tag, m.state.Threads[key].ID)
	if err != nil {
		return fmt.Errorf("check target thread: %w", err)
	}
	seen := make(map[int]bool)
	for _, p := range target.Posts {
		n := markerPost(p, key, t.Thread.ID, t.Thread.Board)
		if n > 0 {
			if seen[n] {
				return errors.New("target contains duplicate legacy post markers")
			}
			seen[n] = true
		}
	}
	if target.Thread.Locked {
		for _, p := range t.Posts {
			if !seen[p.N] {
				return errors.New("target thread is locked with legacy replies still missing; unlock it before resuming")
			}
		}
	}
	for _, p := range t.Posts {
		if seen[p.N] {
			m.summary.Skipped++
		} else {
			if err := m.images(a, p.Images); err != nil {
				return fmt.Errorf("post #%d images: %w", p.N, err)
			}
			if p.N == 1 {
				m.summary.Threads++
			} else {
				m.summary.Replies++
			}
			if !m.dryRun {
				input := transferPost(t, p, key)
				if p.N == 1 {
					target, err = m.create(t, input, key, tag)
				} else {
					err = m.reply(t, input, p.N, key, target.Thread.ID)
				}
				if err != nil {
					return fmt.Errorf("write post #%d: %w", p.N, err)
				}
			}
		}
		// Only checkpoint forward progress. Reads always verify the target,
		// including when a previous run wrote a post but lost its response.
		prior := m.state.Threads[key]
		if !m.dryRun && (prior.ID != target.Thread.ID || p.N > prior.Post) {
			if err := m.save(key, target.Thread.ID, p.N); err != nil {
				return err
			}
		}
	}
	if m.dryRun {
		return nil
	}
	path := transferThreadPath(target.Thread.ID)
	for _, flag := range []struct {
		name      string
		old, want bool
	}{
		{"pin", target.Thread.Pinned, t.Thread.Pinned},
		{"lock", target.Thread.Locked, t.Thread.Locked},
	} {
		if flag.old == flag.want {
			continue
		}
		err := m.api.post(path+"/"+flag.name, map[string]bool{"on": flag.want}, nil, nil)
		if err != nil {
			return fmt.Errorf("set %s: %w", flag.name, err)
		}
	}
	return nil
}

func (m *migrationTarget) create(t archiveThread, post transferPostInput, key, tag string) (store.ThreadSnapshot, error) {
	tags := make([]string, 0, len(t.Thread.Tags)+1)
	for _, original := range t.Thread.Tags {
		tags = append(tags, m.tagPrefix+original)
	}
	tags = append(tags, tag)
	in := transferThreadInput{transferPostInput: post, Board: t.Thread.Board, Title: t.Thread.Title, Tags: tags}
	var target store.ThreadSnapshot
	check := func() (bool, error) {
		var err error
		target, err = m.find(t, key, tag, 0)
		return target.Thread.ID > 0, err
	}
	err := m.api.post("/api/threads", in, &target.Thread, check)
	if err == nil && (target.Thread.ID <= 0 || target.Thread.Board != t.Thread.Board) {
		found, verifyErr := check()
		err = verifyErr
		if err == nil && !found {
			err = errors.New("could not verify thread creation receipt")
		}
	}
	return target, err
}

func (m *migrationTarget) reply(t archiveThread, input transferPostInput, n int, key string, id int64) error {
	path := transferThreadPath(id)
	check := func() (bool, error) {
		existing, err := m.api.thread(id)
		if err != nil {
			return false, err
		}
		if !matchesImport(existing, t, key) {
			return false, errors.New("target thread no longer matches the legacy opener")
		}
		for _, p := range existing.Posts {
			if markerPost(p, key, t.Thread.ID, t.Thread.Board) == n {
				return true, nil
			}
		}
		return false, nil
	}
	var receipt store.Post
	err := m.api.post(path+"/posts", input, &receipt, check)
	if err != nil {
		return err
	}
	if receipt.ThreadID == id && markerPost(receipt, key, t.Thread.ID, t.Thread.Board) == n {
		return nil
	}
	found, err := check()
	if err == nil && !found {
		err = errors.New("could not verify reply receipt")
	}
	return err
}

func checkpointLock(path string) (func(), error) {
	if platformops.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return nil, errors.New("could not create import checkpoint directory")
	}
	unlock, err := platformops.LockPath(path+".lock", true)
	if platformops.IsLockBusy(err) {
		return nil, errors.New("another import is using this checkpoint")
	}
	if err != nil {
		return nil, errors.New("could not lock import checkpoint")
	}
	return unlock, nil
}
