package kitapi

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hev/kit/internal/blob"
)

func TestTraceImageTrustBoundary(t *testing.T) {
	const key = "hk_syntheticReaderKey"
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	data := pngData.Bytes()
	meta, _ := blob.Inspect(data)
	for _, mode := range []string{"valid", "corrupt", "oversize", "type", "redirect", "forbidden", "offline", "bad response", "bad digest", "missing reference", "bad bytes", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if r.Header.Get("Authorization") != "Bearer "+key || r.URL.Path != "/v1/traces/images/"+meta.SHA256 {
					t.Error("request escaped scope")
				}
				w.Header().Set("Content-Type", "image/png")
				switch mode {
				case "corrupt":
					w.Write(append(bytes.Clone(data), 0))
				case "oversize":
					w.Write(make([]byte, blob.DefaultMaxBytes+1))
				case "type":
					w.Header().Set("Content-Type", "image/svg+xml")
					w.Write(data)
				case "redirect":
					http.Redirect(w, r, "/private", 302)
				case "forbidden":
					http.Error(w, key+" /private/secret", 403)
				case "offline":
					http.Error(w, key, 503)
				case "bad response":
					fmt.Fprint(w, `{"sha256":"other"}`)
				default:
					w.Write(data)
				}
			}))
			defer srv.Close()
			c := New(srv.URL, key)
			ctx := t.Context()
			var err error
			want := int32(1)
			switch mode {
			case "bad response":
				err = c.PutTraceImage(ctx, "s", "b", meta.SHA256, data)
			case "missing reference":
				want = 0
				err = c.PutTraceImage(ctx, "s", "", meta.SHA256, data)
			case "bad bytes":
				want = 0
				err = c.PutTraceImage(ctx, "s", "b", meta.SHA256, []byte("not an image"))
			case "bad digest":
				want = 0
				_, err = c.GetTraceImage(ctx, "../private")
			case "canceled":
				want = 0
				ctx, cancel := context.WithCancel(ctx)
				cancel()
				_, err = c.GetTraceImage(ctx, meta.SHA256)
			default:
				if mode == "offline" {
					want = 3
				}
				var b []byte
				b, err = c.GetTraceImage(ctx, meta.SHA256)
				if mode == "valid" && !bytes.Equal(b, data) {
					t.Error("wrong bytes")
				}
			}
			if (err == nil) != (mode == "valid") || hits.Load() != want {
				t.Fatalf("success=%t requests=%d", err == nil, hits.Load())
			}
			if err != nil && (strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "/private")) {
				t.Fatal("unsafe error")
			}
		})
	}
}
