package codesearch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTransportAuthenticatesAndHidesForbiddenErrors(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer synthetic" {
			t.Error("missing authentication")
		}
		w.WriteHeader(403)
		w.Write([]byte("secret /private/path query code"))
	}))
	defer s.Close()
	e := (Client{Endpoint: s.URL, Key: "synthetic"}).Post(context.Background(), "/v2/git/search", map[string]string{"query": "synthetic"}, nil)
	if e != ErrUnavailable || strings.Contains(e.Error(), "private") {
		t.Fatal(e)
	}
}
func TestTransportKeepsSuccessfulResponsesAndRefusesRedirects(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/success", 302)
			return
		}
		w.Write([]byte(`{"version":1}`))
	}))
	defer s.Close()
	var got struct{ Version int }
	c := Client{Endpoint: s.URL, Key: "synthetic"}
	if e := c.Post(context.Background(), "/success", nil, &got); e != nil || got.Version != 1 {
		t.Fatal(e)
	}
	if c.Post(context.Background(), "/redirect", nil, nil) != ErrUnavailable {
		t.Fatal("redirect followed")
	}
	for _, endpoint := range []string{"http://remote.invalid", "https://user:password@example.invalid", "https://example.invalid?secret=x"} {
		if (Client{Endpoint: endpoint, Key: "synthetic"}).Post(context.Background(), "/", nil, nil) != ErrUnavailable {
			t.Fatal("unsafe endpoint accepted")
		}
	}
}
