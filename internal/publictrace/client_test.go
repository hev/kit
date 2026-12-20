package publictrace

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPublicHTTP(t *testing.T) {
	key := "hk_abcdefghijklmnopqrstuvwxyz"
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("missing auth")
		}
		methods = append(methods, r.Method+" "+r.URL.Path)
		switch r.Method {
		case "POST":
			if r.Header.Get("Content-Type") != "application/json" {
				t.Error("content type")
			}
			var body io.Reader = r.Body
			if r.Header.Get("Content-Encoding") == "gzip" {
				gz, e := gzip.NewReader(r.Body)
				if e != nil {
					t.Error(e)
					return
				}
				defer gz.Close()
				body = gz
			}
			var s Snapshot
			if e := json.NewDecoder(body).Decode(&s); e != nil {
				t.Error(e)
			}
			w.WriteHeader(201)
			io.WriteString(w, `{"id":"abc","url":"https://hevkit.com/t/abc"}`)
		case "GET":
			io.WriteString(w, `{"traces":[{"id":"abc"}]}`)
		case "DELETE":
			w.WriteHeader(204)
		}
	}))
	defer srv.Close()
	c, e := NewClient(srv.URL, key)
	if e != nil {
		t.Fatal(e)
	}
	for _, gz := range []bool{false, true} {
		if _, e = c.Publish(context.Background(), &Snapshot{}, gz); e != nil {
			t.Fatal(e)
		}
	}
	if rows, e := c.List(context.Background()); e != nil || len(rows) != 1 {
		t.Fatalf("list: %v %v", rows, e)
	}
	if e = c.Unpublish(context.Background(), "abc"); e != nil {
		t.Fatal(e)
	}
	if e = c.Unpublish(context.Background(), "../evil"); e == nil {
		t.Fatal("accepted traversal")
	}
	if len(methods) != 4 {
		t.Fatal(methods)
	}
}
func TestPublicHTTPRefusesRedirectAndLimits(t *testing.T) {
	hits := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 307) }))
	defer srv.Close()
	c, _ := NewClient(srv.URL, "hk_abcdefghijklmnopqrstuv")
	if _, e := c.List(context.Background()); e == nil || hits != 0 {
		t.Fatal("redirect followed")
	}
	if _, e := c.Publish(context.Background(), &Snapshot{}, true); e == nil || hits != 0 {
		t.Fatal("publish redirect followed")
	}
	if e := c.Unpublish(context.Background(), "abc"); e == nil || hits != 0 {
		t.Fatal("delete redirect followed")
	}
	large := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, strings.Repeat("x", MaxResponseBytes+1))
	}))
	defer large.Close()
	c, _ = NewClient(large.URL, "hk_abcdefghijklmnopqrstuv")
	if _, e := c.List(context.Background()); e == nil {
		t.Fatal("unbounded response")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, e := c.List(ctx); e == nil {
		t.Fatal("ignored cancellation")
	}
}
