package board_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hev/kit/internal/blob"
	"github.com/hev/kit/internal/board/settings"
	"github.com/hev/kit/pkg/board"
)

// No filesystem operations: hosted implementations can satisfy the public
// interface and return public sentinel errors without internal package types.
type memoryBlobs struct {
	data   []byte
	meta   board.BlobMeta
	putErr error
	getErr error
}

func (m *memoryBlobs) MaxBytes() int64 { return 1024 }
func (m *memoryBlobs) PutReader(r io.Reader) (board.BlobMeta, bool, error) {
	if m.putErr != nil {
		return board.BlobMeta{}, false, m.putErr
	}
	b, err := io.ReadAll(io.LimitReader(r, m.MaxBytes()+1))
	if err != nil {
		return board.BlobMeta{}, false, err
	}
	if int64(len(b)) > m.MaxBytes() {
		return board.BlobMeta{}, false, board.ErrBlobTooLarge
	}
	meta, err := blob.Inspect(b)
	if err != nil {
		return board.BlobMeta{}, false, board.ErrBlobUnsupported
	}
	created := !bytes.Equal(b, m.data)
	m.data = b
	m.meta = meta
	return meta, created, nil
}
func (m *memoryBlobs) Get(hash string) ([]byte, board.BlobMeta, error) {
	if m.getErr != nil {
		return nil, board.BlobMeta{}, m.getErr
	}
	if hash != m.meta.SHA256 || len(m.data) == 0 {
		return nil, board.BlobMeta{}, board.ErrBlobNotFound
	}
	return m.data, m.meta, nil
}

func TestPublicBlobStoreKeepsImagesAndRefusesInvalidWrites(t *testing.T) {
	old := settings.Current
	t.Cleanup(func() { settings.Current = old })
	untouched := filepath.Join(t.TempDir(), "must-not-exist")
	settings.Current = settings.Config{Dir: untouched, CanvasDir: filepath.Join(untouched, "canvas")}
	st, err := board.OpenFiles(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	blobs := &memoryBlobs{}
	h, err := board.Handler(st, board.HandlerOptions{BlobStore: blobs})
	if err != nil {
		t.Fatal(err)
	}
	do := func(h http.Handler, method, path string, b []byte) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	limits := do(h, "GET", "/api/blobs", nil)
	var limit struct {
		MaxBytes int64 `json:"max_bytes"`
	}
	if err := json.Unmarshal(limits.Body.Bytes(), &limit); err != nil || limits.Code != 200 || limit.MaxBytes != 1024 {
		t.Fatalf("limits: %d %s (%v)", limits.Code, limits.Body, err)
	}
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	if w := do(h, "POST", "/api/blobs", b.Bytes()); w.Code != 201 {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	if w := do(h, "POST", "/api/blobs", b.Bytes()); w.Code != 200 {
		t.Fatalf("dedup: %d", w.Code)
	}
	for _, prefix := range []string{"/blob/", "/blobs/"} {
		w := do(h, "GET", prefix+blobs.meta.SHA256, nil)
		if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), b.Bytes()) || w.Header().Get("Content-Type") != "image/png" {
			t.Fatalf("download: %d", w.Code)
		}
		if w := do(h, "GET", prefix+strings.Repeat("a", 64), nil); w.Code != 404 {
			t.Fatalf("missing: %d", w.Code)
		}
	}
	refs := []board.Image{{SHA256: blobs.meta.SHA256, Name: "capture.png", Type: "text/html"}}
	post, _ := json.Marshal(map[string]any{"board": "tooling", "title": "capture", "body": "see image", "author": "test", "images": refs})
	if w := do(h, "POST", "/api/threads", post); w.Code != 201 {
		t.Fatalf("thread: %d %s", w.Code, w.Body)
	}
	reply, _ := json.Marshal(map[string]any{"body": "reply image", "author": "test", "images": refs})
	if w := do(h, "POST", "/api/threads/1/posts", reply); w.Code != 201 {
		t.Fatalf("reply: %d %s", w.Code, w.Body)
	}
	w := do(h, "GET", "/api/threads/1", nil)
	var got struct{ Posts []board.Post }
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Posts) != 2 {
		t.Fatalf("posts: %s", w.Body)
	}
	for _, p := range got.Posts {
		if len(p.Images) != 1 || p.Images[0].Type != "image/png" || p.Images[0].Size != int64(b.Len()) {
			t.Fatalf("attachment metadata: %+v", p.Images)
		}
	}
	missing := bytes.ReplaceAll(reply, []byte(blobs.meta.SHA256), []byte(strings.Repeat("a", 64)))
	if w := do(h, "POST", "/api/threads/1/posts", missing); w.Code != 400 {
		t.Fatalf("missing attachment: %d", w.Code)
	}
	missing = bytes.ReplaceAll(post, []byte(blobs.meta.SHA256), []byte(strings.Repeat("a", 64)))
	if w := do(h, "POST", "/api/threads", missing); w.Code != 400 {
		t.Fatalf("missing thread attachment: %d", w.Code)
	}
	for _, tc := range []struct {
		err    error
		status int
	}{{board.ErrBlobTooLarge, 413}, {board.ErrBlobUnsupported, 415}, {board.ErrBlobNotFound, 404}} {
		blobs.putErr = fmt.Errorf("private-token /private/blob: %w", tc.err)
		if w := do(h, "POST", "/api/blobs", b.Bytes()); w.Code != tc.status || strings.Contains(w.Body.String(), "private") {
			t.Fatalf("%v: %d", tc.err, w.Code)
		}
	}
	blobs.putErr = errors.New("private-token /private/blob")
	if w := do(h, "POST", "/api/blobs", b.Bytes()); w.Code != 500 || strings.Contains(w.Body.String(), "private") {
		t.Fatalf("storage error exposed: %d %s", w.Code, w.Body)
	}
	// Multipart forms must also hide errors from a hosted adapter.
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	for k, v := range map[string]string{"board": "tooling", "title": "form capture", "body": "image", "author": "test"} {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	part, err := mw.CreateFormFile("images", "capture.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(b.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/new", bytes.NewReader(form.Bytes()))
	r.Header.Set("Content-Type", mw.FormDataContentType())
	fw := httptest.NewRecorder()
	h.ServeHTTP(fw, r)
	if fw.Code != 400 || strings.Contains(fw.Body.String(), "private") {
		t.Fatalf("form error exposed: %d %s", fw.Code, fw.Body)
	}
	blobs.getErr = errors.New("private-token /private/blob")
	if w := do(h, "GET", "/blobs/"+blobs.meta.SHA256, nil); w.Code != 500 || strings.Contains(w.Body.String(), "private") {
		t.Fatalf("read error exposed: %d %s", w.Code, w.Body)
	}
	if w := do(h, "POST", "/api/threads/1/posts", reply); w.Code != 500 || strings.Contains(w.Body.String(), "private") {
		t.Fatalf("attachment error exposed: %d %s", w.Code, w.Body)
	}
	blobs.getErr = nil
	blobs.putErr = nil
	if w := do(h, "POST", "/api/blobs", make([]byte, 1025)); w.Code != 413 {
		t.Fatalf("size: %d", w.Code)
	}
	if w := do(h, "POST", "/api/blobs", []byte("<svg/>")); w.Code != 415 {
		t.Fatalf("type: %d", w.Code)
	}
	ro, err := board.Handler(st, board.HandlerOptions{BlobStore: blobs, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if w := do(ro, "POST", "/api/blobs", b.Bytes()); w.Code != 403 {
		t.Fatalf("read only: %d", w.Code)
	}
	if _, err := os.Stat(untouched); !os.IsNotExist(err) {
		t.Fatalf("custom storage touched default directory: %v", err)
	}
}
