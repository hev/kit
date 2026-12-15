package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hev/kit/internal/daemon"
	"github.com/hev/kit/pkg/kitapi"
	"github.com/spf13/pflag"
)

// Run the signed-in command with its real flag bindings and a disposable key.
func signedSearch(t *testing.T, handler http.HandlerFunc, args ...string) (string, error) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	doc := readTOML(t, kitTestHome(t))
	if err := daemon.WriteKitConfig(doc, daemon.KitConfig{API: srv.URL, Key: fakeKitKey, TeamID: "team_1"}); err != nil {
		t.Fatal(err)
	}
	cmd := queryCmd
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetContext(context.Background())
	t.Cleanup(func() {
		cmd.SetOut(nil)
		cmd.SetContext(nil)
		queryOrder = ""
		cmd.Flags().Visit(func(f *pflag.Flag) {
			if s, ok := f.Value.(pflag.SliceValue); ok {
				_ = s.Replace(nil)
			} else {
				_ = f.Value.Set(f.DefValue)
			}
			f.Changed = false
		})
	})
	if err := cmd.ParseFlags(args); err != nil {
		t.Fatal(err)
	}
	err := cmd.RunE(cmd, cmd.Flags().Args())
	return out.String(), err
}

// Every phrasing must scope before the server limits results. Omitting
// --order must still allow the higher scoring session from another order.
func TestKitSearchOrder(t *testing.T) {
	for _, order := range []string{"build-1", "", "missing"} {
		t.Run("order="+order, func(t *testing.T) {
			var calls atomic.Int32
			args := []string{"needle", "--also", "second", "--json", "--top", "1", "--harness", "codex", "--since", "8d"}
			if order != "" {
				args = append(args, "--order", order)
			}
			out, err := signedSearch(t, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.Method != "GET" || r.URL.Path != "/v1/traces/search" || r.Header.Get("Authorization") != "Bearer "+fakeKitKey ||
					q.Get("mode") != "hybrid" || q.Get("top") != "1" || q.Get("harness") != "codex" || q.Get("window") != "30d" ||
					q.Get("order") != order || q.Has("order") != (order != "") {
					t.Error("wrong authenticated request or filters")
				}
				n := calls.Add(1)
				if (n == 1 && q.Get("q") != "needle") || (n == 2 && q.Get("q") != "second") {
					t.Error("wrong phrasing")
				}
				hits := []map[string]any{}
				for _, name := range []string{"build-10", "build-1"} {
					if q.Has("order") && q.Get("order") != name {
						continue
					}
					hits = append(hits, map[string]any{"order": name, "id": "session-" + name, "score": n})
					break
				}
				json.NewEncoder(w).Encode(map[string]any{"sessions": hits})
			}, args...)
			var hits []kitapi.SearchHit
			if err != nil || calls.Load() != 2 || json.Unmarshal([]byte(out), &hits) != nil || strings.Contains(out, `"order"`) {
				t.Fatalf("unexpected result: %v", err)
			}
			if order == "missing" {
				if strings.TrimSpace(out) != "[]" {
					t.Error("empty scope must stay empty")
				}
				return
			}
			want := "session-build-1"
			if order == "" {
				want += "0"
			}
			if len(hits) != 1 || hits[0].ID != want || hits[0].Score != 2 {
				t.Error("wrong session or best phrasing")
			}
		})
	}
}

// Invalid or incompatible scopes must fail before any request.
func TestKitSearchRejectsScopes(t *testing.T) {
	for _, flag := range []string{"--order=", "--order= ", "--order=/private/path", "--order=o-reserved", "--tag=map-42", "--tag=", "--tag=/private/path", "--plan=x", "--context=x", "--workdir=/private/path", "--host=x", "--regex", "--namespace=other", "--since=/private/path", "--since=", "--harness=", "--order=second"} {
		t.Run(flag, func(t *testing.T) {
			args := []string{"needle", "--order=build-1"}
			if strings.HasPrefix(flag, "--order=") && flag != "--order=second" {
				args = args[:1]
			}
			out, err := signedSearch(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }, append(args, flag)...)
			if err == nil || out != "" || strings.Contains(err.Error(), "/private") {
				t.Error("scope accepted or private data exposed")
			}
		})
	}
}

// Never print partial results or retry without scope when a server ignores
// the filter, omits order metadata, or returns an error on a later phrasing.
func TestKitSearchFailsClosed(t *testing.T) {
	for _, reply := range []string{`{"sessions":[{"order":"build-10","id":"private"}]}`, `{"sessions":[{"id":"private"}]}`, `{}`, `{"sessions":null}`, `invalid`, "denied"} {
		t.Run(reply, func(t *testing.T) {
			var calls atomic.Int32
			out, err := signedSearch(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("order") != "build-1" {
					t.Error("broadened request")
				}
				if calls.Add(1) == 1 {
					w.Write([]byte(`{"sessions":[{"order":"build-1","id":"first"}]}`))
					return
				}
				if reply == "denied" {
					http.Error(w, "/private/path "+fakeKitKey, 403)
					return
				}
				w.Write([]byte(reply))
			}, "needle", "--order=build-1", "--also=second")
			if calls.Load() != 2 || err == nil || out != "" || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), fakeKitKey) {
				t.Error("did not fail closed")
			}
		})
	}
}
