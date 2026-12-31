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
