package peers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func postInventory(h http.Handler, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, InventoryPath, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// Rule: the inventory endpoint needs the peers token, accepts only a host
// label and the -a flag, returns the ls document, and a wedged local
// inventory answers an error within its bound.
func TestInventoryEndpoint(t *testing.T) {
	old, oldTimeout := inventoryRunner, inventoryTimeout
	t.Cleanup(func() { inventoryRunner, inventoryTimeout = old, oldTimeout })
	var gotLabel string
	var gotAll bool
	inventoryRunner = func(ctx context.Context, label string, all bool) ([]byte, error) {
		gotLabel, gotAll = label, all
		if label == "slow" {
			<-ctx.Done()
			return nil, inventoryError("peers inventory timed out on target")
		}
		return []byte(`{"version":1,"host":"` + label + `","at":1,"panes":[]}`), nil
	}
	h := New().Handler(testListener)
	for _, tok := range []string{"", "wrong"} {
		if w := postInventory(h, tok, `{"label":"oven"}`); w.Code != http.StatusUnauthorized {
			t.Fatal(tok, w.Code)
		}
	}
	for _, bad := range []string{`{}`, `{"label":"../x"}`, `{"label":"oven","args":["send"]}`, `{"label":"oven","cmd":"rm"}`, `{"label":"a b"}`, `not json`} {
		if w := postInventory(h, testListener, bad); w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", bad, w.Code)
		}
	}
	if w := postInventory(h, testListener, `{"label":"oven","all":true}`); w.Code != 200 || gotLabel != "oven" || !gotAll || !strings.Contains(w.Body.String(), `"panes":[]`) {
		t.Fatal(w.Code, w.Body.String())
	}
	inventoryTimeout = 200 * time.Millisecond
	start := time.Now()
	if w := postInventory(h, testListener, `{"label":"slow"}`); w.Code != http.StatusBadGateway || time.Since(start) > 2*time.Second {
		t.Fatal(w.Code, time.Since(start))
	}
}
