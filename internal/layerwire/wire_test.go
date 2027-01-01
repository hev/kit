package layerwire

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	sdk "github.com/hev/layer/clients/go"
)

func TestRequestRejectsRedirect(t *testing.T) {
	for _, status := range []int{302, 307} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", "/redirected")
				w.WriteHeader(status)
			}))
			defer server.Close()
			err := Request(context.Background(), server.Client(), server.URL, "key", "POST", Prefix+"ns/query", map[string]any{}, nil, 0)
			var failure *sdk.HevlayerError
			if !errors.As(err, &failure) || failure.StatusCode != status {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestDeleteNamespace(t *testing.T) {
	const path = Prefix + "scratch"
	for _, status := range []int{200, 204, 307, 403, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodDelete || r.RequestURI != path || r.Header.Get("Authorization") != "Bearer key" {
					t.Errorf("unexpected request %s %s or authorization", r.Method, r.RequestURI)
				}
				if status == 307 {
					w.Header().Set("Location", "/redirected")
				}
				w.WriteHeader(status)
				if status == 200 {
					_, _ = w.Write([]byte(`{"status":"deleted"}`))
				}
			}))
			defer server.Close()
			var out struct{ Status string }
			err := Request(context.Background(), server.Client(), server.URL, "key", "DELETE", path, nil, &out, 0)
			if status < 300 {
				if err != nil || (status == 200 && out.Status != "deleted") {
					t.Fatalf("got %+v, %v", out, err)
				}
				return
			}
			var failure *sdk.HevlayerError
			if !errors.As(err, &failure) || failure.StatusCode != status {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestRejectInvalidNamespacePaths(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s %s", r.Method, r.RequestURI)
	}))
	defer server.Close()
	for _, tc := range []struct{ method, path string }{
		{"DELETE", Prefix},
		{"DELETE", Prefix + "scratch/"},
		{"POST", Prefix + "scratch"},
		{"GET", Prefix + "scratch"},
	} {
		if err := Request(context.Background(), server.Client(), server.URL, "key", tc.method, tc.path, nil, nil, 0); err == nil {
			t.Errorf("accepted %s %s", tc.method, tc.path)
		}
	}
}
