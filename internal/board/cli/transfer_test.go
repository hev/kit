package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hev/kit/internal/blob"
	"github.com/hev/kit/internal/board/settings"
	"github.com/hev/kit/internal/board/store"
	"github.com/hev/kit/pkg/board"
	"github.com/hev/kit/pkg/kitapi"
)

const transferTestSecret = "hk_abcdefghijklmnopqrstuvwxyz123456"
const transferTestPath = "/home/private-account/secret-config.toml"

func transferFixture(t *testing.T) (dir string, snapshot store.ThreadSnapshot, image []byte) {
	t.Helper()
	dir = t.TempDir()
	rawPath, _ := writeImage(t, t.TempDir(), "fixture.png", encPNG, 4, 6)
	image = transferReadFile(t, rawPath)
	meta, _, err := blob.New(filepath.Join(dir, "blobs"), 0).Put(image)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.NewFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	opener := store.Poster{Author: "ada", Role: "worker", Host: "mini", Instance: "codex"}
	reply := store.Poster{Author: "grace", Role: "review", Host: "oven"}
	im := store.Image{SHA256: meta.SHA256, Size: meta.Size, Type: meta.Type, Width: meta.Width, Height: meta.Height, Name: "evidence.png"}
	thread, err := st.CreateThread(ctx, store.NewThread{
		Board: "memos", Title: "Legacy thread", Tags: []string{"zebra", "release"},
		Body: "Opening text " + transferTestSecret + " " + transferTestPath, Poster: opener, Images: []store.Image{im},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		_, err := st.Reply(ctx, store.NewPost{ThreadID: thread.ID, Body: fmt.Sprintf("Reply %d", i), Poster: reply, Images: []store.Image{im}})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetPinned(ctx, thread.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := st.SetLocked(ctx, thread.ID, true); err != nil {
		t.Fatal(err)
	}
	thread, err = st.Thread(ctx, thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	posts, err := st.Posts(ctx, thread.ID)
	if err != nil {
		t.Fatal(err)
	}
	return dir, store.ThreadSnapshot{Thread: *thread, Posts: posts}, image
}

func transferReadFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func transferWriteFile(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func transferHandler(t *testing.T, dir string, hosted bool) (*store.Store, http.Handler) {
	t.Helper()
	st, err := store.NewFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	settings.Current.Dir = dir // Serve each test board from its own blob directory.
	var h http.Handler
	if hosted {
		h, err = board.APIHandler(st, board.HandlerOptions{Author: func(r *http.Request) (board.Poster, error) {
			if r.Header.Get("Authorization") != "Bearer "+transferTestSecret {
				return board.Poster{}, fmt.Errorf("missing test sign-in")
			}
			return board.Poster{Author: "authenticated", Role: "human"}, nil
		}})
		if err == nil {
			h = http.StripPrefix("/v1/board", h)
		}
	} else {
		h, err = board.Handler(st, board.HandlerOptions{})
	}
	if err != nil {
		t.Fatal(err)
	}
	return st, h
}

func verifyImportedThread(t *testing.T, st *store.Store, dir string, source store.ThreadSnapshot, image []byte, hosted bool) {
	t.Helper()
	ctx := context.Background()
	rows, err := st.Threads(ctx, store.ListOpts{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("want one imported thread, got %d (%v)", len(rows), err)
	}
	got := rows[0]
	if got.Board != source.Thread.Board || got.Title != source.Thread.Title || !got.Pinned || !got.Locked ||
		got.Replies != 2 || got.ImageCount != 3 || got.Views != 0 || !slices.Contains(got.Tags, "old-zebra") ||
		!slices.Contains(got.Tags, "old-release") || slices.Contains(got.Tags, "zebra") {
		t.Fatalf("imported thread metadata = %+v", got)
	}
	posts, err := st.Posts(ctx, got.ID)
	if err != nil || len(posts) != len(source.Posts) {
		t.Fatalf("want %d imported posts, got %d (%v)", len(source.Posts), len(posts), err)
	}
	for i, p := range posts {
		want := source.Posts[i]
		header, body, _ := strings.Cut(p.Body, "\n\n")
		var original legacyProvenance
		if !strings.HasPrefix(header, provenanceLabel) ||
			json.Unmarshal([]byte(strings.TrimPrefix(header, provenanceLabel)), &original) != nil ||
			original.Thread != source.Thread.ID || original.Board != source.Thread.Board ||
			original.Post != want.N || p.N != want.N || original.Poster != want.Poster || !original.Created.Equal(want.Created) ||
			body != archiveText(want.Body) {
			t.Fatalf("post %d lost original order, text or metadata: %+v", i, p)
		}
		if i == 0 && (original.Updated == nil || !original.Updated.Equal(source.Thread.Updated)) {
			t.Fatalf("opening post lost original update time: %+v", original)
		}
		if hosted && (p.Author != "authenticated" || p.Host != "") {
			t.Fatalf("hosted attribution should belong to the authenticated caller: %+v", p.Poster)
		}
		if !hosted && p.Poster != want.Poster {
			t.Fatalf("original filesystem poster = %+v, want %+v", p.Poster, want.Poster)
		}
		if len(p.Images) != 1 || p.Images[0].Name != "evidence.png" || p.Images[0].SHA256 != want.Images[0].SHA256 {
			t.Fatalf("post %d image references = %+v", i, p.Images)
		}
		b, _, err := blob.New(filepath.Join(dir, "blobs"), 0).Get(p.Images[0].SHA256)
		if err != nil || !bytes.Equal(b, image) {
			t.Fatalf("post %d image bytes differ: %v", i, err)
		}
	}
}

func TestBoardTransferKeepsMetadataOrderingAndImagesAcrossSources(t *testing.T) {
	for _, mode := range []string{"server-to-hosted", "directory-to-server", "file-to-server", "directory-to-files"} {
		t.Run(mode, func(t *testing.T) {
			withoutKey(t)
			dir, source, image := transferFixture(t)
			_, h := transferHandler(t, dir, false)
			src := httptest.NewServer(h)
			t.Cleanup(src.Close)
			targetDir := t.TempDir()
			t.Setenv("HEV_BOARD_DIR", targetDir)
			hosted := mode == "server-to-hosted"
			st, h := transferHandler(t, targetDir, hosted)
			var writes atomic.Int32
			dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					writes.Add(1)
				}
				h.ServeHTTP(w, r)
			}))
			t.Cleanup(dst.Close)
			if hosted {
				KitClient = kitapi.New(dst.URL, transferTestSecret)
				t.Cleanup(func() { KitClient = nil })
			} else if mode != "directory-to-files" {
				t.Setenv("FACTORY_BOARD_URL", dst.URL)
			}
			path := filepath.Join(t.TempDir(), "archive.jsonl")
			var args []string
			switch mode {
			case "server-to-hosted":
				args = []string{"--from-url", src.URL}
			case "file-to-server":
				must(t, "export", "--from-url", src.URL, "--out", path, "--images-dir", path+".images")
				first := transferReadFile(t, path)
				must(t, "export", "--from-dir", dir, "--out", path, "--images-dir", path+".images")
				second := transferReadFile(t, path)
				if !bytes.Equal(first, second) {
					t.Fatalf("HTTP and directory archive bytes differ:\n%s\n%s", first, second)
				}
				for _, secret := range []string{transferTestSecret, transferTestPath, dir, src.URL} {
					if bytes.Contains(first, []byte(secret)) {
						t.Fatal("archive contains private source data")
					}
				}
				args = []string{"--from-file", path}
			default:
				args = []string{"--from-dir", dir}
			}
			state := filepath.Join(t.TempDir(), "state.json")
			args = append([]string{"import", "--tag-prefix", "old-", "--state", state}, args...)
			dry := must(t, append(append([]string{}, args...), "--dry-run")...)
			if !strings.Contains(dry, "threads to create 1, replies to append 2, images to upload 1, posts already imported 0") ||
				writes.Load() != 0 {
				t.Fatalf("dry-run plan or mutations = %q / %d", dry, writes.Load())
			}
			if _, err := os.Stat(state + ".lock"); !os.IsNotExist(err) {
				t.Fatal("dry run created a state lock")
			}
			if _, err := os.Stat(state); !os.IsNotExist(err) {
				t.Fatal("dry run wrote a checkpoint")
			}
			must(t, args...)
			verifyImportedThread(t, st, targetDir, source, image, hosted)
			checkpoint := transferReadFile(t, state)
			for _, secret := range []string{transferTestSecret, transferTestPath, dir, targetDir, dst.URL} {
				if bytes.Contains(checkpoint, []byte(secret)) {
					t.Fatal("state contains private source or target data")
				}
			}
			before := writes.Load()
			second := must(t, args...)
			if !strings.Contains(second, "Imported 0 threads, 0 replies, 0 images; 3 posts already imported") || writes.Load() != before {
				t.Fatalf("repeat import wrote to target: %q / %d new mutations", second, writes.Load()-before)
			}
			if !bytes.Equal(checkpoint, transferReadFile(t, state)) {
				t.Fatal("repeat import changed complete checkpoint")
			}
			// Recovery must still work if a post committed before its local
			// checkpoint was written, or the operator migrates from a file.
			if err := os.Remove(state); err != nil {
				t.Fatal(err)
			}
			must(t, args...)
			if writes.Load() != before {
				t.Fatal("rebuilding checkpoint duplicated target writes")
			}
			verifyImportedThread(t, st, targetDir, source, image, hosted)
		})
	}
}

func TestBoardTransferRetriesTransientFailuresAndResumesPermanentFailure(t *testing.T) {
	withoutKey(t)
	src, source, image := transferFixture(t)
	targetDir := t.TempDir()
	st, handler := transferHandler(t, targetDir, false)
	var creates, replies, reads atomic.Int32
	var failPermanently atomic.Bool
	failPermanently.Store(true)
	errorBody := "internal detail: " + transferTestSecret + " at " + transferTestPath
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/threads":
			if reads.Add(1) == 1 {
				http.Error(w, errorBody, http.StatusServiceUnavailable)
				return
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/threads":
			n := creates.Add(1)
			if n == 1 {
				http.Error(w, errorBody, http.StatusTooManyRequests)
				return
			}
			if n == 2 {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, r)
				if rec.Code != http.StatusCreated {
					t.Errorf("fixture commit returned HTTP %d", rec.Code)
				}
				http.Error(w, errorBody, http.StatusServiceUnavailable)
				return
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/posts"):
			n := replies.Add(1)
			if n == 1 {
				// A network error can arrive after the handler has written.
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, r)
				if rec.Code != http.StatusCreated {
					t.Errorf("fixture reply commit returned HTTP %d", rec.Code)
				}
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				conn.Close()
				return
			}
			if failPermanently.Load() {
				http.Error(w, errorBody, http.StatusBadRequest)
				return
			}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("FACTORY_BOARD_URL", srv.URL)
	state := filepath.Join(t.TempDir(), "progress.json")
	args := []string{"import", "--from-dir", src, "--state", state, "--tag-prefix", "old-"}
	_, err := run(t, args...)
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") ||
		strings.Contains(err.Error(), transferTestPath) || strings.Contains(err.Error(), transferTestSecret) {
		t.Fatalf("permanent failure must report only a safe status: %v", err)
	}
	if creates.Load() != 2 || replies.Load() != 2 {
		t.Fatalf("create/reply attempt counts = %d/%d, want 2/2", creates.Load(), replies.Load())
	}
	raw := transferReadFile(t, state)
	var checkpoint transferCheckpoint
	decode(t, string(raw), &checkpoint)
	if len(checkpoint.Threads) != 1 {
		t.Fatalf("checkpoint = %+v", checkpoint)
	}
	for _, p := range checkpoint.Threads {
		if p.Post != 2 || p.ID == 0 {
			t.Fatalf("checkpoint must include the acknowledged reply: %+v", p)
		}
	}
	failPermanently.Store(false)
	must(t, args...)
	if creates.Load() != 2 || replies.Load() != 3 {
		t.Fatalf("resume rewrote committed posts: %d creates / %d replies", creates.Load(), replies.Load())
	}
	verifyImportedThread(t, st, targetDir, source, image, false)
}

func TestBoardTransferRefusesInvalidArchiveAndNeverWritesDuringDryRun(t *testing.T) {
	withoutKey(t)
	dir, _, _ := transferFixture(t)
	path := filepath.Join(t.TempDir(), "archive.jsonl")
	must(t, "export", "--from-dir", dir, "--out", path, "--images-dir", path+".images")
	valid := transferReadFile(t, path)
	var contacted atomic.Int32
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		contacted.Add(1)
		http.Error(w, "unexpected target request", http.StatusTeapot)
	}))
	t.Cleanup(trap.Close)
	t.Setenv("FACTORY_BOARD_URL", trap.URL)
	for _, bad := range [][]byte{
		slices.Concat(valid, []byte(`{"version":`+transferTestSecret+transferTestPath)),
		slices.Concat(valid, valid), // duplicated record
		bytes.Replace(valid, []byte(`"n":2`), []byte(`"n":1`), 1),
		bytes.Replace(valid, []byte(`"version":1`), []byte(`"version":2`), 1),
	} {
		transferWriteFile(t, path, bad)
		_, err := run(t, "import", "--from-file", path)
		if err == nil || strings.Contains(err.Error(), transferTestSecret) || strings.Contains(err.Error(), transferTestPath) {
			t.Fatalf("archive validation exposed private input or accepted invalid data: %v", err)
		}
	}
	if contacted.Load() != 0 {
		t.Fatal("invalid archive contacted the target")
	}
	transferWriteFile(t, path, valid)
	t.Setenv("FACTORY_BOARD_URL", "")
	missing := filepath.Join(t.TempDir(), "target")
	t.Setenv("HEV_BOARD_DIR", missing)
	must(t, "import", "--from-file", path, "--dry-run")
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("dry run initialized a filesystem target: %v", err)
	}
	_, err := run(t, "export", "--from-url", "http://"+transferTestSecret+"@127.0.0.1:1")
	if err == nil || strings.Contains(err.Error(), transferTestSecret) {
		t.Fatalf("source URL validation leaked credentials or accepted userinfo: %v", err)
	}
}

func TestBoardTransferReadsLegacyFilesWithoutUpgrading(t *testing.T) {
	withoutKey(t)
	dir := t.TempDir()
	threadDir := filepath.Join(dir, "threads")
	if err := os.Mkdir(threadDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(threadDir, "19.json")
	old := []byte(`{"id":19,"board":"research","title":"Older layout","tags":["native"],"author":"ava","role":"worker","host":"mini","body":"opener","created":"2021-02-03T01:02:03Z","pinned":true,"locked":true,"replies":[{"n":2,"author":"bart","host":"oven","body":"reply","created":"2021-02-03T01:04:05Z"}]}`)
	transferWriteFile(t, path, old)
	got := must(t, "export", "--from-dir", dir)
	var a transferArchive
	if err := readBoardArchive(strings.NewReader(got), &a); err != nil || len(a.threads) != 1 {
		t.Fatalf("legacy archive = %q, %v", got, err)
	}
	thread := a.threads[0]
	if thread.Thread.ID != 19 || !thread.Thread.Pinned || !thread.Thread.Locked || len(thread.Posts) != 2 ||
		thread.Posts[1].Host != "oven" || !thread.Thread.Updated.Equal(time.Date(2021, 2, 3, 1, 4, 5, 0, time.UTC)) {
		t.Fatalf("legacy snapshot lost data: %+v", thread)
	}
	if !bytes.Equal(old, transferReadFile(t, path)) {
		t.Fatal("export modified the legacy source")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "threads" {
		t.Fatal("export initialized, locked, or upgraded the legacy source")
	}
}

func TestBoardTransferReadsAllPagesAndBoundsTransientRetries(t *testing.T) {
	withoutKey(t)
	st, handler := transferHandler(t, t.TempDir(), false)
	for i := range 5 {
		_, err := st.CreateThread(context.Background(), store.NewThread{
			Board: "research", Title: fmt.Sprintf("Thread %d", i), Body: "opener", Poster: store.Poster{Author: "ada"},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var pages atomic.Int32
	var reject atomic.Bool
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/threads" {
			pages.Add(1)
			if reject.Load() {
				http.Error(w, transferTestSecret+transferTestPath, http.StatusServiceUnavailable)
				return
			}
			q := r.URL.Query()
			q.Set("limit", "2")
			r.URL.RawQuery = q.Encode()
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(src.Close)
	raw := must(t, "export", "--from-url", src.URL)
	var a transferArchive
	if err := readBoardArchive(strings.NewReader(raw), &a); err != nil || len(a.threads) != 5 || pages.Load() != 4 {
		t.Fatalf("export must follow pages through the empty page: %d threads, %d pages, %v", len(a.threads), pages.Load(), err)
	}
	pages.Store(0)
	reject.Store(true)
	_, err := run(t, "export", "--from-url", src.URL)
	if err == nil || !strings.Contains(err.Error(), "HTTP 503") || strings.Contains(err.Error(), transferTestSecret) ||
		strings.Contains(err.Error(), transferTestPath) || pages.Load() != transferAttempts {
		t.Fatalf("transient failure must stop after %d safe attempts: got %d, %v", transferAttempts, pages.Load(), err)
	}
}
