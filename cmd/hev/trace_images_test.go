package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hev/kit/internal/blob"
	"github.com/hev/kit/internal/filearchive"
	"github.com/hev/kit/internal/index"
	"github.com/hev/kit/internal/kitcapture"
	"github.com/hev/kit/internal/trace"
	"github.com/hev/kit/pkg/dashboard"
	"github.com/hev/kit/pkg/kitapi"
)

// A second host can recover only referenced bytes after an accepted batch.
// The uploader and reader have different keys, files, and image stores.
func TestTraceImageRoundTrip(t *testing.T) {
	const writer = "hk_syntheticWriterKey"
	const reader = "hk_syntheticReaderKey"
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	files := func() *filearchive.Store {
		f, err := filearchive.Open(t.TempDir(), "team")
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	source, hosted, empty := files(), files(), files()
	local, cloud, other := blob.New(t.TempDir(), 0), blob.New(t.TempDir(), 0), blob.New(t.TempDir(), 0)
	out, err := kitcapture.OpenOutbox(t.TempDir(), "team")
	if err != nil {
		t.Fatal(err)
	}
	archive := kitcapture.New(source, out)
	worker := out.EnableImageSync(local)
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	meta, _ := blob.Inspect(data)
	root := t.TempDir()
	time.Sleep(20 * time.Millisecond) // cross a timestamp tick even on Windows
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	body := fmt.Sprintf(`{"type":"session_meta","payload":{"id":"synthetic"}}
{"timestamp":%q,"type":"response_item","payload":{"type":"message","role":"user","id":"latest","content":[{"type":"input_image","image_url":"data:image/png;base64,%s"}]}}
{"type":"response_item","payload":`, stamp, base64.StdEncoding.EncodeToString(data))
	if err := os.WriteFile(filepath.Join(root, "rollout.jsonl"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	rep, err := index.RunNewest([]trace.Source{&trace.CodexSource{Root: root}}, archive, &index.State{Units: map[string]string{}}, index.Options{Context: ctx, Images: &trace.ImageCapture{Store: local}})
	if err != nil || len(rep.Errors) > 0 || rep.Images.Created != 1 {
		t.Fatalf("capture failed: %v %+v", err, rep)
	}
	var offline atomic.Bool
	offline.Store(true)
	var puts atomic.Int32
	saved := make(chan struct{}, 1)
	reads := dashboard.NewTracesHandlerWithOptions(hosted, dashboard.ReaderOptions{Image: func(ctx context.Context, h string) ([]byte, error) { b, _, err := cloud.Get(h); return b, err }})
	mux := http.NewServeMux()
	mux.Handle("GET /v1/traces/", http.StripPrefix("/v1/traces", reads))
	mux.HandleFunc("GET /v1/whoami", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"team":{"id":"team"}}`) })
	mux.HandleFunc("POST /v1/traces/{kind}", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if bytes.Contains(raw, []byte("base64,")) || bytes.Contains(raw, []byte(root)) {
			t.Error("payload or path in trace text")
		}
		var batch struct {
			Rows []json.RawMessage `json:"rows"`
		}
		if json.Unmarshal(raw, &batch) != nil {
			w.WriteHeader(400)
			return
		}
		switch r.PathValue("kind") {
		case "blocks":
			if offline.Load() {
				w.WriteHeader(503)
				return
			}
			var v struct{ Rows []trace.BlockRow }
			if json.Unmarshal(raw, &v) != nil {
				t.Error("blocks")
			}
			if _, err := hosted.WriteBlocks(v.Rows); err != nil {
				t.Error(err)
			}
		case "sessions":
			var v struct{ Rows []trace.SessionRow }
			if json.Unmarshal(raw, &v) != nil {
				t.Error("sessions")
			}
			if _, err := hosted.WriteSessions(v.Rows); err != nil {
				t.Error(err)
			}
		}
		fmt.Fprintf(w, `{"accepted":%d}`, len(batch.Rows))
	})
	mux.HandleFunc("PUT /v1/traces/images/{hash}", func(w http.ResponseWriter, r *http.Request) {
		puts.Add(1)
		rows, _ := hosted.ListBlockRows(r.Header.Get("X-Kit-Session-ID"))
		if len(rows) != 1 || rows[0].ID != r.Header.Get("X-Kit-Block-ID") || len(rows[0].Images) != 1 || rows[0].Images[0].SHA256 != r.PathValue("hash") || r.Header.Get("Content-Type") != "application/octet-stream" {
			t.Error("missing block reference")
			w.WriteHeader(403)
			return
		}
		m, _, err := cloud.PutReader(r.Body)
		if err != nil || m != meta {
			t.Error("bad upload")
		}
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(m)
		select {
		case saved <- struct{}{}:
		default:
		}
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth != "Bearer "+writer && !(auth == "Bearer "+reader && r.Method == "GET") {
			w.WriteHeader(401)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()
	client := kitapi.New(srv.URL, writer)
	client.Retries = 0
	go worker(ctx, client)
	if _, err := out.Drain(ctx, client, nil); err == nil || puts.Load() != 0 {
		t.Fatal("failed block upload released bytes")
	}
	offline.Store(false)
	if _, err := out.Drain(ctx, client, nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-saved:
	case <-ctx.Done():
		t.Fatal("no referenced upload")
	}
	remote := kitapi.New(srv.URL, reader)
	dest := t.TempDir()
	var result bytes.Buffer
	if err := runTraceImages(ctx, &result, empty, other, remote, "other", "synthetic", dest, true); err != nil {
		t.Fatal(err)
	}
	var got []sessionImage
	if json.Unmarshal(result.Bytes(), &got) != nil || len(got) != 1 || got[0].OnHost || got[0].TurnUUID != "latest" || got[0].SHA256 != meta.SHA256 {
		t.Fatal("lost latest image-only turn")
	}
	b, err := os.ReadFile(got[0].Path)
	if err != nil || !bytes.Equal(b, data) || puts.Load() != 1 {
		t.Fatal("export mismatch")
	}
	for _, key := range []string{reader, "hk_unauthorizedReader"} {
		w := httptest.NewRecorder()
		kitDashboard(kitapi.New(srv.URL, key)).ServeHTTP(w, httptest.NewRequest("GET", "/api/image/"+meta.SHA256, nil))
		if (key == reader) != (w.Code == 200 && bytes.Equal(w.Body.Bytes(), data)) || strings.Contains(w.Body.String(), key) {
			t.Fatal("dashboard scope")
		}
	}
}
