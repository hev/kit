package kitcapture

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/blob"
	"github.com/hev/kit/internal/trace"
)

// A known hash, even in an accepted batch, is not evidence of fresh capture.
func TestImageSyncRequiresExactLiveReference(t *testing.T) {
	o := &Outbox{}
	o.EnableImageSync(blob.New(t.TempDir(), 0))
	s := o.images
	hash := strings.Repeat("a", 64)
	row := trace.BlockRow{SessionID: "s", ID: "b", End: time.Now().UnixMilli(), Images: trace.Images{{SHA256: hash}}}
	s.since = row.End - 1
	s.remember([]trace.BlockRow{row})
	if len(s.pending) != 0 {
		t.Fatal("metadata authorized a read")
	}
	s.pending[imageRef{"s", "b", hash}] = true
	for _, mode := range []string{"wrong block", "wrong session", "skipped", "no image", "partial", "wrong kind", "exact", "repeat"} {
		r := row
		n, kind := 1, KindBlocks
		switch mode {
		case "wrong block":
			r.ID = "other"
		case "wrong session":
			r.SessionID = "other"
		case "skipped":
			r.Images = trace.Images{{SHA256: hash, Skipped: trace.SkipCaptureOff}}
		case "no image":
			r.Images = nil
		case "partial":
			n = 0
		case "wrong kind":
			kind = KindSessions
		}
		raw, _ := json.Marshal(map[string]any{"rows": []trace.BlockRow{r}})
		s.accepted(kind, raw, n)
		select {
		case <-s.ready:
			if mode != "exact" {
				t.Fatalf("%s released bytes", mode)
			}
		default:
			if mode == "exact" {
				t.Fatal("accepted reference was lost")
			}
		}
	}
}

// Even a first scan that creates a new disk blob must keep old screenshots
// local. Re-reading it after opt-in cannot promote it to a fresh capture.
func TestNoHistoricalImageSync(t *testing.T) {
	store := blob.New(t.TempDir(), 0)
	o := &Outbox{}
	o.EnableImageSync(store)
	root := t.TempDir()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	data := base64.StdEncoding.EncodeToString(buf.Bytes())
	body := `{"type":"session_meta","payload":{"id":"old"}}
{"type":"response_item","timestamp":"2020-01-01T00:00:00Z","payload":{"id":"message","type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,` + data + `"}]}}`
	path := filepath.Join(root, "rollout.jsonl")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"off", "old", "existing"} {
		turns, err := (&trace.CodexSource{}).Read(trace.Unit{Key: path})
		if err != nil {
			t.Fatal(err)
		}
		st, err := trace.CaptureImages(turns, &trace.ImageCapture{Store: store, Off: mode == "off"})
		if err != nil || st.Seen != 1 || (st.Created == 1) != (mode == "old") {
			t.Fatal("unexpected local capture")
		}
		rows := trace.Blocks(turns)
		if mode != "old" {
			o.images.since = 0
		} else {
			o.images.since = time.Now().UnixMilli()
		}
		o.images.remember(rows)
		if len(o.images.pending) > 0 {
			t.Fatal("unapproved image scheduled", mode)
		}
	}
}
