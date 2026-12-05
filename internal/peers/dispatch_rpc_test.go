package peers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hev/kit/internal/dispatch"
)

func stubDispatchRPC(t *testing.T) *[]dispatch.Request {
	t.Helper()
	var calls []dispatch.Request
	old := dispatchRPCRunner
	dispatchRPCRunner = func(_ context.Context, q dispatch.Request) dispatch.Response {
		calls = append(calls, q)
		return dispatch.Response{Names: []string{"served-" + q.Action}}
	}
	t.Cleanup(func() { dispatchRPCRunner = old })
	return &calls
}

func postDispatch(h http.Handler, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, DispatchRPCPath, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// Rule: hevd answers only the read-only dispatch actions, only for the
// peers token, and passes on only the fields a read uses.
func TestDispatchRPCEndpointServesReadsOnly(t *testing.T) {
	calls := stubDispatchRPC(t)
	h := New().Handler("secret")
	for _, token := range []string{"", "wrong"} {
		if w := postDispatch(h, token, `{"action":"list"}`); w.Code != http.StatusUnauthorized {
			t.Fatal(token, w.Code)
		}
	}
	refused := []string{"start", "stop", "say", "peer-send", "rework", "close", "clean", "update", "update-hold", "admission-add", "admission-remove", "orders-api", "peers", "peers-api", "orchestrator-apply", "orchestrator-notice-ack", "steer", "logs", "review-fetch", "secrets-summary", ""}
	for _, action := range refused {
		if w := postDispatch(h, "secret", `{"action":"`+action+`","name":"run-a"}`); w.Code != http.StatusForbidden {
			t.Fatalf("%q answered %d", action, w.Code)
		}
	}
	for _, bad := range []string{`{"action":"show","name":"../etc"}`, `{"action":"list","workspace_name":"a b"}`, `{"action":"list"}{"action":"stop"}`, `not json`} {
		if w := postDispatch(h, "secret", bad); w.Code == http.StatusOK {
			t.Fatalf("%s accepted", bad)
		}
	}
	if w := postDispatch(h, "secret", `{"action":"list","note":"`+strings.Repeat("x", 2<<20)+`"}`); w.Code != http.StatusBadRequest {
		t.Fatal("oversized body accepted", w.Code)
	}
	if len(*calls) != 0 {
		t.Fatal("refused requests reached dispatch", *calls)
	}
	for _, action := range []string{"list", "show", "orchestrator-notices"} {
		w := postDispatch(h, "secret", `{"action":"`+action+`","name":"run-a","workspace_name":"hev","cap":4,"transfer":"eA==","dequeue":true,"meta":{"name":"x"}}`)
		var r dispatch.Response
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &r) != nil || r.Names[0] != "served-"+action {
			t.Fatal(action, w.Code, w.Body.String())
		}
	}
	for _, q := range *calls {
		if q.Cap != 0 || q.Transfer != nil || q.Dequeue || q.Meta.Name != "" || q.Name != "run-a" || q.WorkspaceName != "hev" {
			t.Fatalf("request not sanitized: %+v", q)
		}
	}
}

// End to end: dispatch.RPC against this endpoint makes zero ssh calls.
func TestDispatchRPCClientAndEndpointWithoutSSH(t *testing.T) {
	calls := stubDispatchRPC(t)
	srv := httptest.NewServer(New().Handler("a-token-long-enough-for-the-listener"))
	defer srv.Close()
	bin := t.TempDir()
	marker := filepath.Join(bin, "ssh-called")
	os.WriteFile(filepath.Join(bin, "ssh"), []byte("#!/bin/sh\n: > '"+marker+"'\nexit 1\n"), 0700)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(cfg, []byte("[peers.hosts.buildbox]\nurl = \""+srv.URL+"\"\ntoken = \"a-token-long-enough-for-the-listener\"\n"), 0600)
	t.Setenv("HEV_CONFIG", cfg)
	r, err := dispatch.RPC(context.Background(), dispatch.Host{SSH: "buildbox"}, dispatch.Request{Action: "show", Name: "run-a"})
	if err != nil || r.Names[0] != "served-show" || len(*calls) != 1 {
		t.Fatal(r, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("ssh ran for a successful hevd request")
	}
}
