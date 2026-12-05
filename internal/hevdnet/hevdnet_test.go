package hevdnet

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Rule: one attempt per call, the token never leaves the configured origin,
// and an oversized or malformed reply is an error rather than a partial read.
func TestPostJSONBoundsAndRedirects(t *testing.T) {
	var hits, leaked int
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked++
		}
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		case "/big":
			w.Write([]byte(`{"x":"` + strings.Repeat("a", 2048) + `"}`))
		case "/bad":
			w.Write([]byte("not json"))
		default:
			w.Write([]byte(`{"x":"ok"}`))
		}
	}))
	defer srv.Close()
	ep := Endpoint{URL: srv.URL, Token: "very-secret-token"}
	var out struct{ X string }
	if err := PostJSON(context.Background(), nil, "box", ep, "/ok", map[string]int{}, &out, 1024); err != nil || out.X != "ok" {
		t.Fatal(out, err)
	}
	for _, path := range []string{"/redirect", "/big", "/bad"} {
		before := hits
		err := PostJSON(context.Background(), &http.Client{}, "box", ep, path, map[string]int{}, &out, 1024)
		if err == nil || strings.Contains(err.Error(), "very-secret-token") {
			t.Fatal(path, err)
		}
		if hits-before != 1 {
			t.Fatalf("%s attempted %d times", path, hits-before)
		}
	}
	if leaked != 0 {
		t.Fatal("token followed a redirect")
	}
	for _, bad := range []Endpoint{{URL: "ftp://x", Token: "t"}, {URL: srv.URL}, {URL: "http://user:pw@x", Token: "t"}, {URL: srv.URL + "?q=1", Token: "t"}} {
		if err := PostJSON(context.Background(), nil, "box", bad, "/ok", nil, &out, 1024); err == nil || strings.Contains(err.Error(), "pw") {
			t.Fatal(bad, err)
		}
	}
}

// Rule: a wedged endpoint fails within RequestTimeout even with no caller
// deadline, and the error names neither the token nor the request path.
func TestPostJSONWedgedIsBounded(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	old := []time.Duration{DialTimeout, ResponseHeaderTimeout, RequestTimeout}
	DialTimeout, ResponseHeaderTimeout, RequestTimeout = 200*time.Millisecond, 400*time.Millisecond, 600*time.Millisecond
	defer func() { DialTimeout, ResponseHeaderTimeout, RequestTimeout = old[0], old[1], old[2] }()
	start := time.Now()
	var out struct{}
	err := PostJSON(context.Background(), nil, "box", Endpoint{URL: srv.URL, Token: "very-secret-token"}, "/private/path", nil, &out, 1024)
	var he *Error
	if !errors.As(err, &he) || he.Unreachable || !strings.Contains(err.Error(), "outcome unknown") {
		t.Fatal(err)
	}
	if strings.Contains(err.Error(), "very-secret-token") || strings.Contains(err.Error(), "/private/path") {
		t.Fatal("error leaks request details:", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("took %v", took)
	}
}

// Rule: configuration errors give a line number at most, never the file's
// path or contents.
func TestLoadNetworkConfigRedacts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	for _, body := range []string{"[peers]\ntoken = \"tok-value\"\nlisten = 3\n", "[peers\ntoken = \"tok-value\"\n"} {
		os.WriteFile(path, []byte(body), 0600)
		_, err := LoadNetworkConfig(path)
		if err == nil || strings.Contains(err.Error(), "tok-value") || strings.Contains(err.Error(), path) {
			t.Fatal(err)
		}
	}
	if cfg, err := LoadNetworkConfig(filepath.Join(t.TempDir(), "absent.toml")); err != nil || len(cfg.Hosts) != 0 {
		t.Fatal(cfg, err)
	}
}
