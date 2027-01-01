package collect

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/hev/kit/internal/layer"
)

func TestConversationPages(t *testing.T) {
	for _, tc := range []struct {
		name        string
		tokens      []string
		empty, fail bool
	}{
		{"complete", []string{"A", ""}, false, false},
		{"missing", []string{""}, false, true},
		{"empty", []string{"A"}, true, true},
		{"cycle", []string{"A", "B", "A"}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var first map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls > len(tc.tokens) {
					t.Error("extra request")
					http.Error(w, "extra", 500)
					return
				}
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				if calls == 1 {
					first = body
				} else {
					if body["after"] != tc.tokens[calls-2] {
						t.Error(body)
					}
					delete(body, "after")
					if !reflect.DeepEqual(first, body) {
						t.Error(body)
					}
				}
				if body["limit"] != float64(1000) || !reflect.DeepEqual(body["rank_by"], []any{"ts", "asc"}) {
					t.Error(body)
				}
				rows := fmt.Sprintf(`[{"turn_id":"%d"}]`, calls)
				if tc.empty {
					rows = "[]"
				}
				fmt.Fprintf(w, `{"rows":%s,"pagination":{"after":%q,"has_more":%t}}`, rows, tc.tokens[calls-1], tc.fail || calls < len(tc.tokens))
			}))
			defer srv.Close()
			l := LayerTurns{Client: layer.New(srv.URL, "k", "ns", "")}
			turns, err := l.Conversation(context.Background(), "owner", "tenant", "chat")
			if calls != len(tc.tokens) || (err != nil) != tc.fail || (!tc.fail && (len(turns) != 2 || turns[1].TurnID != "2")) {
				t.Fatalf("calls=%d turns=%v err=%v", calls, turns, err)
			}
		})
	}
}
